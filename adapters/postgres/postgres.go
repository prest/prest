package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/prest/prest/v2/access"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/postgres/formatters"
	"github.com/prest/prest/v2/adapters/postgres/internal/connection"
	"github.com/prest/prest/v2/adapters/postgres/statements"
	"github.com/prest/prest/v2/adapters/queryplan"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/internal/logsafe"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/prest/prest/v2/rowbudget"
	"github.com/prest/prest/v2/scanner"
	"github.com/prest/prest/v2/template"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/pkg/errors"
)

// postgres adapter
type postgres struct {
	cfg     *config.Prest
	conn    *connection.Manager
	stmts   *Stmt
	stmtsMu sync.Mutex
	planner queryplan.Planner
}

// Option customizes an adapter built by New.
type Option func(*postgres)

// WithQueryPlanner injects the execution plan source. New installs the postgres
// planner by default; override it for engines whose EXPLAIN output differs, or to
// supply a stub in tests.
func WithQueryPlanner(planner queryplan.Planner) Option {
	return func(p *postgres) { p.planner = planner }
}

var removeOperatorRegex *regexp.Regexp
var insertTableNameQuotesRegex *regexp.Regexp
var insertTableNameRegex *regexp.Regexp
var groupRegex *regexp.Regexp

// Stmt statement representation
type Stmt struct {
	Mtx        *sync.Mutex
	PrepareMap map[string]map[string]*sql.Stmt
	pgCache    bool
	cache      *stmtCache
}

var (
	_ adapters.Adapter                  = (*postgres)(nil)
	_ adapters.DatabaseConnector        = (*postgres)(nil)
	_ adapters.DatabaseAccessor         = (*postgres)(nil)
	_ adapters.DatabasePinger           = (*postgres)(nil)
	_ adapters.QueryRegistry            = (*postgres)(nil)
	_ adapters.ScriptPermissionsChecker = (*postgres)(nil)
	_ adapters.RequestColumnsLister     = (*postgres)(nil)
	_ adapters.SchemaJoinBuilder        = (*postgres)(nil)
)

// New creates a Postgres adapter without connecting.
func New(cfg *config.Prest, opts ...Option) adapters.Adapter {
	adapter := &postgres{
		cfg:  cfg,
		conn: connection.NewManager(cfg, otelManagerOptions(cfg)...),
	}
	// The planner reaches the database through the adapter's own pool, so it is
	// wired after construction and can be replaced by an option.
	adapter.planner = queryplan.NewPostgres(adapter)
	for _, opt := range opts {
		opt(adapter)
	}
	return adapter
}

// Connect initializes the database connection pool and verifies connectivity.
func (p *postgres) Connect() error {
	if p.conn.GetDatabase() == "" {
		p.conn.SetDatabase(p.cfg.PGDatabase)
	}
	db, err := p.conn.Get()
	if err != nil {
		return err
	}
	return db.Ping()
}

// DB returns the current database connection.
func (p *postgres) DB() (*sqlx.DB, error) {
	return p.conn.Get()
}

// Ping verifies the default database connection is alive.
func (p *postgres) Ping(ctx context.Context) error {
	db, err := p.conn.Get()
	if err != nil {
		return err
	}
	return db.PingContext(ctx)
}

// PingAll verifies the default and all registered database connections are alive.
func (p *postgres) PingAll(ctx context.Context) error {
	if err := p.Ping(ctx); err != nil {
		return err
	}
	if !p.cfg.HasDatabaseRegistry() {
		return nil
	}
	for _, dbConf := range p.cfg.Databases {
		conn, err := p.conn.AddDatabaseToPool(dbConf.Alias)
		if err != nil {
			return err
		}
		if err := conn.PingContext(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Aliases returns the served databases: the registry aliases, or without a
// registry pg.database plus pg.allowed_databases (nil when none).
func (p *postgres) Aliases() []string {
	if p.cfg.HasDatabaseRegistry() {
		aliases := make([]string, 0, len(p.cfg.Databases))
		for _, dbConf := range p.cfg.Databases {
			aliases = append(aliases, dbConf.Alias)
		}
		return aliases
	}
	if served := p.servedDatabases(); len(served) > 0 {
		return served
	}
	return nil
}

// IsRegistered reports whether alias is a served database.
func (p *postgres) IsRegistered(alias string) bool {
	if !p.cfg.HasDatabaseRegistry() {
		// Without a registry only the configured database and the explicit
		// allow-list are reachable; any other name would open a new pool on the host.
		return slices.Contains(p.servedDatabases(), alias)
	}
	_, ok := p.cfg.ProfileByAlias(alias)
	return ok
}

// PhysicalName resolves a registry alias to its physical database name.
func (p *postgres) PhysicalName(alias string) string {
	if conf, ok := p.cfg.ProfileByAlias(alias); ok && conf.Database != "" {
		return conf.Database
	}
	if alias == "" {
		return p.cfg.PGDatabase
	}
	return alias
}

func (p *postgres) getStmts() *Stmt {
	p.stmtsMu.Lock()
	defer p.stmtsMu.Unlock()
	if p.stmts == nil {
		p.stmts = &Stmt{
			Mtx:        &sync.Mutex{},
			PrepareMap: make(map[string]map[string]*sql.Stmt),
			pgCache:    p.cfg.PGCache,
			cache:      processStmts,
		}
	}
	return p.stmts
}

// ClearStmt used to reset the cache and allow multiple tests
func (p *postgres) ClearStmt() {
	p.stmtsMu.Lock()
	old := p.stmts
	p.stmts = nil
	p.stmtsMu.Unlock()
	if old != nil && old.cache != nil {
		old.cache.dropOwner(old)
	}
}

// GetStmt get statement cache (for tests).
func (p *postgres) GetStmt() *Stmt {
	s := p.getStmts()
	return &Stmt{
		Mtx:        &sync.Mutex{},
		PrepareMap: s.cache.snapshot(s),
		pgCache:    s.pgCache,
		cache:      s.cache,
	}
}

func init() {
	// Anchored so only a leading $op token is an operator: the rest of the value
	// is user data and may itself contain "$word." sequences. The separator is
	// optional so value-less operators like $null match.
	removeOperatorRegex = regexp.MustCompile(`^\$[a-z]+(?:[. ]|$)`)
	insertTableNameRegex = regexp.MustCompile(`(?i)INTO\s+([\w|\.|-]*\.)*([\w|-]+)\s*\(`)
	insertTableNameQuotesRegex = regexp.MustCompile(`(?i)INTO\s+([\w|\.|"|-]*\.)*"([\w|-]+)"\s*\(`)
	groupRegex = regexp.MustCompile(`\"(.+?)\"`)
}

// GetTransaction get transaction
func (adapter *postgres) GetTransaction() (tx *sql.Tx, err error) {
	db, err := adapter.conn.Get()
	if err != nil {
		logErr(slog.LevelInfo, "log details", err)
		return
	}
	return db.Begin()
}

// GetTransactionCtx get transaction
func (adapter *postgres) GetTransactionCtx(ctx context.Context) (tx *sql.Tx, err error) {
	db, err := adapter.dbFromCtx(ctx)
	if err != nil {
		logErr(slog.LevelError, "error details", err)
		return
	}
	return db.BeginTx(ctx, nil)
}

// chkInvalidIdentifier return true if identifier is invalid
func chkInvalidIdentifier(identifier ...string) bool {
	for _, ival := range identifier {
		if ival == "" || unicode.IsDigit([]rune(ival)[0]) {
			return true
		}

		ivalSplit := strings.Split(ival, ".")
		if len(ivalSplit) == 2 && len(ivalSplit[len(ivalSplit)-1]) > 63 {
			return true
		}

		if !strings.Contains(ival, ".") && len(ival) > 63 {
			return true
		}

		count := 0
		for _, v := range ival {
			if !unicode.IsLetter(v) &&
				!unicode.IsDigit(v) &&
				v != '(' &&
				v != ')' &&
				v != '_' &&
				v != '.' &&
				v != '-' &&
				v != '*' &&
				v != '[' &&
				v != ']' &&
				v != '"' {
				return true
			}
			if unicode.Is(unicode.Quotation_Mark, v) {
				count++
			}
		}
		if count%2 != 0 {
			return true
		}
	}
	return false
}

// WhereByRequest create interface for queries + where
func (adapter *postgres) WhereByRequest(r *http.Request, initialPlaceholderID int) (whereSyntax string, values []interface{}, err error) {
	whereKey := []string{}
	whereValues := []interface{}{}
	orClauses := []string{}

	pid := initialPlaceholderID
	for key, val := range r.URL.Query() {
		if !strings.HasPrefix(key, "_") {
			// keep the original key untouched to avoid invalid identifier errors
			rawKey := key
			for _, v := range val {
				var k string
				var vls []interface{}
				k, vls, err = adapter.whereKeyAndValue(rawKey, v, &pid)
				if err != nil {
					return
				}
				if k != "" {
					whereKey = append(whereKey, k)
					whereValues = append(whereValues, vls...)
				}
			}
		} else if key == "_or" {
			for _, v := range val {
				v = strings.TrimSpace(v)
				if v == "" {
					continue
				}
				parts := splitTopLevelOrGroup(v)
				for _, part := range parts {
					part = strings.TrimSpace(part)
					if part == "" {
						continue
					}
					// part is expected to be field=condition
					// we look for the first "="
					pos := strings.Index(part, "=")
					if pos <= 0 {
						continue
					}
					field := part[:pos]
					condition := part[pos+1:]

					var k string
					var vls []interface{}
					k, vls, err = adapter.whereKeyAndValue(field, condition, &pid)
					if err != nil {
						return
					}
					if k != "" {
						orClauses = append(orClauses, k)
						whereValues = append(whereValues, vls...)
					}
				}
			}
		}
	}

	if len(orClauses) > 0 {
		whereKey = append(whereKey, fmt.Sprintf("(%s)", strings.Join(orClauses, " OR ")))
	}

	for i := 0; i < len(whereKey); i++ {
		if whereSyntax == "" {
			whereSyntax += whereKey[i]
		} else {
			whereSyntax += " AND " + whereKey[i]
		}
	}

	values = append(values, whereValues...)
	return
}

// splitTopLevelOrGroup splits a string into a slice of strings, each representing a top-level OR group.
func splitTopLevelOrGroup(v string) []string {
	parts := make([]string, 0)
	var current strings.Builder

	inSingleQuote := false
	inDoubleQuote := false

	flush := func() {
		part := strings.TrimSpace(current.String())
		if part != "" {
			parts = append(parts, part)
		}
		current.Reset()
	}

	for i := 0; i < len(v); {
		ch := v[i]

		if inSingleQuote {
			current.WriteByte(ch)
			if ch == '\'' {
				if i+1 < len(v) && v[i+1] == '\'' {
					current.WriteByte(v[i+1])
					i += 2
					continue
				}
				inSingleQuote = false
			}
			i++
			continue
		}

		if inDoubleQuote {
			current.WriteByte(ch)
			if ch == '"' {
				if i+1 < len(v) && v[i+1] == '"' {
					current.WriteByte(v[i+1])
					i += 2
					continue
				}
				inDoubleQuote = false
			}
			i++
			continue
		}

		if isTopLevelLegacySeparator(v, i) {
			flush()
			i += 2
			continue
		}

		if ch == '\'' {
			inSingleQuote = true
			current.WriteByte(ch)
			i++
			continue
		}

		if ch == '"' {
			inDoubleQuote = true
			current.WriteByte(ch)
			i++
			continue
		}

		if isTopLevelOrSeparator(v, i) {
			flush()
			i += 2
			for i < len(v) && isWhitespace(v[i]) {
				i++
			}
			continue
		}

		current.WriteByte(ch)
		i++
	}

	flush()
	return parts
}

func isTopLevelOrSeparator(v string, i int) bool {
	if i+1 >= len(v) {
		return false
	}

	if !strings.EqualFold(v[i:i+2], "OR") {
		return false
	}

	if i > 0 && !isWhitespace(v[i-1]) {
		return false
	}

	if i+2 >= len(v) || !isWhitespace(v[i+2]) {
		return false
	}

	return true
}

func isTopLevelLegacySeparator(v string, i int) bool {
	return i+1 < len(v) && v[i] == '|' && v[i+1] == '|'
}

func isWhitespace(b byte) bool {
	return unicode.IsSpace(rune(b))
}

// whereKeyAndValue splits a string into a key and a value, and returns the key and the values.
func (adapter *postgres) whereKeyAndValue(rawKey, v string, pid *int) (key string, values []interface{}, err error) {
	var value, op string
	if v == "" {
		err = ErrInvalidOperator
		return
	}

	op = removeOperatorRegex.FindString(v)
	op = strings.Replace(op, ".", "", -1)
	if op == "" {
		op = "$eq"
	}
	value = removeOperatorRegex.ReplaceAllString(v, "")
	op, err = GetQueryOperator(op)
	if err != nil {
		return
	}

	keyInfo := strings.Split(rawKey, ":")

	if len(keyInfo) > 1 {
		switch keyInfo[1] {
		case "jsonb":
			jsonField := strings.Split(keyInfo[0], "->>")
			if len(jsonField) != 2 || !ident.IsValid(jsonField[0]) || !ident.IsValid(jsonField[1]) {
				err = errors.Wrapf(ErrInvalidIdentifier, "%v", jsonField)
				return
			}
			fields := strings.Split(jsonField[0], ".")
			jsonField[0] = fmt.Sprintf(`"%s"`, strings.Join(fields, `"."`))
			// escape single quotes in json attribute key
			safeAttr := strings.ReplaceAll(jsonField[1], "'", "''")
			jsonLeft := fmt.Sprintf(`%s->>'%s'`, jsonField[0], safeAttr)
			switch op {
			case "IN", "NOT IN":
				v := strings.Split(value, ",")
				keyParams := make([]string, len(v))
				for i := 0; i < len(v); i++ {
					values = append(values, v[i])
					keyParams[i] = fmt.Sprintf(`$%d`, *pid+i)
				}
				*pid += len(v)
				key = fmt.Sprintf(`%s %s (%s)`, jsonLeft, op, strings.Join(keyParams, ","))
			case "ANY", "SOME", "ALL":
				key = fmt.Sprintf(`%s = %s ($%d)`, jsonLeft, op, *pid)
				values = append(values, formatters.FormatArray(strings.Split(value, ",")))
				*pid++
			case "CONTAINS":
				// ->> yields text, which has no array containment.
				err = ErrInvalidOperator
				return
			case "IS NULL", "IS NOT NULL", "IS TRUE", "IS NOT TRUE", "IS FALSE", "IS NOT FALSE":
				key = fmt.Sprintf(`%s %s`, jsonLeft, op)
			default: // "=", "!=", ">", ">=", "<", "<="
				key = fmt.Sprintf(`%s %s $%d`, jsonLeft, op, *pid)
				values = append(values, value)
				*pid++
			}
		case "tsquery":
			tsQueryField := strings.Split(keyInfo[0], "$")
			tsQueryColumn, quoteErr := ident.Quote(tsQueryField[0])
			if quoteErr != nil {
				err = errors.Wrapf(ErrInvalidIdentifier, "%s", tsQueryField[0])
				return
			}
			if len(tsQueryField) == 2 {
				if !ident.IsValid(tsQueryField[1]) {
					err = errors.Wrapf(ErrInvalidIdentifier, "%s", tsQueryField[1])
					return
				}
				key = fmt.Sprintf(`%s @@ to_tsquery($%d::regconfig, $%d)`, tsQueryColumn, *pid, *pid+1)
				values = append(values, tsQueryField[1], value)
				*pid += 2
			} else {
				key = fmt.Sprintf(`%s @@ to_tsquery($%d)`, tsQueryColumn, *pid)
				values = append(values, value)
				*pid++
			}
		case "vecdist":
			// pgvector distance-threshold filter:
			// embedding:vecdist=<metric>:<comparison>:<vector>:<threshold>
			key, values, err = buildVectorFilter(keyInfo[0], value, pid)
			return
		default:
			if !ident.IsValid(keyInfo[0]) {
				err = errors.Wrapf(ErrInvalidIdentifier, "%s", keyInfo[0])
				return
			}
			err = errors.Errorf("unknown type suffix: %s", keyInfo[1])
			return
		}
		return
	}

	if !ident.IsValid(rawKey) {
		err = errors.Wrapf(ErrInvalidIdentifier, "%s", rawKey)
		return
	}

	// always quote the field for SQL usage without mutating the original key
	fields := strings.Split(rawKey, ".")
	quotedKey := fmt.Sprintf(`"%s"`, strings.Join(fields, `"."`))

	switch op {
	case "IN", "NOT IN":
		v := strings.Split(value, ",")
		keyParams := make([]string, len(v))
		for i := 0; i < len(v); i++ {
			values = append(values, v[i])
			keyParams[i] = fmt.Sprintf(`$%d`, *pid+i)
		}
		*pid += len(v)
		key = fmt.Sprintf(`%s %s (%s)`, quotedKey, op, strings.Join(keyParams, ","))
	case "ANY", "SOME", "ALL":
		key = fmt.Sprintf(`%s = %s ($%d)`, quotedKey, op, *pid)
		values = append(values, formatters.FormatArray(strings.Split(value, ",")))
		*pid++
	case "CONTAINS":
		key = fmt.Sprintf(`%s @> $%d`, quotedKey, *pid)
		values = append(values, formatters.FormatArray(strings.Split(value, ",")))
		*pid++
	case "IS NULL", "IS NOT NULL", "IS TRUE", "IS NOT TRUE", "IS FALSE", "IS NOT FALSE":
		key = fmt.Sprintf(`%s %s`, quotedKey, op)
	default: // "=", "!=", ">", ">=", "<", "<="
		key = fmt.Sprintf(`%s %s $%d`, quotedKey, op, *pid)
		values = append(values, value)
		*pid++
	}
	return
}

// ReturningByRequest create interface for queries + returning
func (adapter *postgres) ReturningByRequest(r *http.Request) (returningSyntax string, err error) {
	// TODO: write documentation:
	// https://docs.prestd.com/api-reference/parameters
	queries := r.URL.Query()["_returning"]
	if len(queries) > 0 {
		cols := make([]string, 0, len(queries))
		seen := make(map[string]struct{}, len(queries))
		star := false
		for _, q := range queries {
			if q == "*" {
				star = true
				continue
			}
			if !ident.IsValid(q) {
				err = errors.Wrap(ErrInvalidIdentifier, "Returning")
				return
			}
			quoted, _ := ident.Quote(q)
			key := q
			if i := strings.LastIndexByte(q, '.'); i >= 0 {
				key = q[i+1:]
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			cols = append(cols, quoted)
		}
		if star {
			return "*", nil
		}
		returningSyntax = strings.Join(cols, ", ")
	}
	return
}

// SetByRequest create a set clause for SQL
func (adapter *postgres) SetByRequest(r *http.Request, initialPlaceholderID int) (setSyntax string, values []interface{}, err error) {
	body, err := batchvalues.DecodeObject(batchvalues.NewChargedDecoder(r.Body, requestbudget.TransientFunc(requestbudget.From(r.Context()))), bodyDecodeOptions(r))
	if err != nil {
		return
	}
	defer r.Body.Close()

	if len(body) == 0 {
		err = ErrBodyEmpty
		return
	}
	fields := make([]string, 0)
	for key, value := range body {
		if !ident.IsValid(key) {
			err = errors.Wrap(ErrInvalidIdentifier, "Set")
			return
		}
		keys := strings.Split(key, ".")
		key = fmt.Sprintf(`"%s"`, strings.Join(keys, `"."`))
		fields = append(fields, fmt.Sprintf(`%s=$%d`, key, initialPlaceholderID))

		switch reflect.ValueOf(value).Kind() {
		case reflect.Interface:
			values = append(values, formatters.FormatArray(value))
		case reflect.Map:
			jsonData, encErr := batchvalues.EncodeJSON(value, requestbudget.From(r.Context()).Charge)
			if encErr != nil {
				return "", nil, encErr
			}
			values = append(values, jsonData)
		case reflect.Slice:
			list, encErr := sliceToJSONList(value, requestbudget.From(r.Context()).Charge)
			if encErr != nil {
				return "", nil, encErr
			}
			values = append(values, list)
		default:
			values = append(values, value)
		}
		initialPlaceholderID++
	}
	setSyntax = strings.Join(fields, ", ")
	return
}

// logErr logs err with credentials redacted. Callers keep returning the raw err.
func logErr(level slog.Level, msg string, err error) {
	slog.Log(context.Background(), level, msg, "err", logsafe.Error(err))
}

func closer(body io.Closer) {
	err := body.Close()
	if err != nil {
		logErr(slog.LevelError, "error details", err)
	}
}

// ParseBatchInsertRequest create insert SQL to batch request
func (adapter *postgres) ParseBatchInsertRequest(r *http.Request) (colsName string, placeholders string, values []interface{}, err error) {
	maxRecords := adapter.cfg.MaxBatchRecords()
	opts := bodyDecodeOptions(r)
	recordSet, err := batchvalues.DecodeArray(batchvalues.NewChargedDecoder(r.Body, requestbudget.TransientFunc(requestbudget.From(r.Context()))), maxRecords, opts)
	if err != nil {
		return
	}
	defer closer(r.Body)
	if len(recordSet) == 0 {
		err = ErrBodyEmpty
		return
	}
	recordKeys, err := adapter.batchKeys(recordSet)
	if err != nil {
		return
	}
	if err = batchvalues.CheckCells(len(recordSet), len(recordKeys), maxRecords); err != nil {
		return
	}
	if err = batchvalues.ChargeCells(opts.Charge, len(recordSet), len(recordKeys)); err != nil {
		return
	}
	colsName = strings.Join(recordKeys, ",")
	values, placeholders, err = adapter.operationValues(recordSet, recordKeys)
	return
}

// batchKeys returns the sorted union of every record's keys, so a key present
// only in a later record is not dropped.
func (adapter *postgres) batchKeys(recordSet []map[string]interface{}) (keys []string, err error) {
	union := make(map[string]interface{})
	for _, record := range recordSet {
		for key := range record {
			if !ident.IsValid(key) {
				err = errors.Wrap(ErrInvalidIdentifier, "BatchInsert")
				return
			}
			union[key] = nil
		}
	}
	keys = adapter.tableKeys(union)
	return
}

// errCopyRequiresUniformKeys is returned when COPY receives DEFAULT markers:
// COPY has no DEFAULT keyword, so every record must carry every column.
var errCopyRequiresUniformKeys = errors.New("copy batch requires every record to have the same keys")

// operationValues renders one VALUES tuple per record over the union of keys.
// Present keys get the next $n placeholder; a missing key renders DEFAULT (the
// column default applies, so NOT NULL columns with a default still insert) and
// a batchvalues.DefaultValue marker keeps values aligned (len = records*keys).
// Executors drop the markers before binding.
func (adapter *postgres) operationValues(recordSet []map[string]interface{}, recordKeys []string) (values []interface{}, placeholders string, err error) {
	columns := make([]string, len(recordKeys))
	for i, key := range recordKeys {
		columns[i], err = strconv.Unquote(key)
		if err != nil {
			return
		}
	}
	tuples := make([]string, 0, len(recordSet))
	placeholderID := 1
	for _, record := range recordSet {
		row := make([]string, 0, len(columns))
		for _, column := range columns {
			value, ok := record[column]
			if !ok {
				row = append(row, "DEFAULT")
				values = append(values, batchvalues.DefaultValue{})
				continue
			}
			switch value.(type) {
			case []interface{}:
				values = append(values, formatters.FormatArray(value))
			default:
				values = append(values, value)
			}
			row = append(row, fmt.Sprintf("$%d", placeholderID))
			placeholderID++
		}
		tuples = append(tuples, "("+strings.Join(row, ",")+")")
	}
	placeholders = strings.Join(tuples, ",")
	return
}

func (adapter *postgres) tableKeys(json map[string]interface{}) (keys []string) {
	for key := range json {
		keys = append(keys, strconv.Quote(key))
	}
	sort.Strings(keys)
	return
}

func (adapter *postgres) createPlaceholders(initial, lenValues int) string {
	var b strings.Builder
	if count := lenValues - initial + 1; count > 0 {
		b.Grow(2 + count*(len(strconv.Itoa(lenValues))+2))
	}
	var digits [20]byte
	b.WriteByte('(')
	for i := initial; i <= lenValues; i++ {
		if i > initial {
			b.WriteByte(',')
		}
		b.WriteByte('$')
		b.Write(strconv.AppendInt(digits[:0], int64(i), 10))
	}
	b.WriteByte(')')
	return b.String()
}

func bodyDecodeOptions(r *http.Request) batchvalues.DecodeOptions {
	return batchvalues.DecodeOptions{
		MaxKeys: batchvalues.MaxColumns,
		Charge:  requestbudget.From(r.Context()).Charge,
		Stack:   requestbudget.StackFunc(requestbudget.From(r.Context())),
	}
}

// ParseInsertRequest create insert SQL
func (adapter *postgres) ParseInsertRequest(r *http.Request) (colsName string, colsValue string, values []interface{}, err error) {
	body, err := batchvalues.DecodeObject(batchvalues.NewChargedDecoder(r.Body, requestbudget.TransientFunc(requestbudget.From(r.Context()))), bodyDecodeOptions(r))
	if err != nil {
		return
	}
	defer closer(r.Body)

	if len(body) == 0 {
		err = ErrBodyEmpty
		return
	}

	fields := make([]string, 0)
	for key, value := range body {
		if !ident.IsValid(key) {
			err = errors.Wrap(ErrInvalidIdentifier, "Insert")
			return
		}
		fields = append(fields, fmt.Sprintf(`"%s"`, key))

		switch value.(type) {
		case []interface{}:
			values = append(values, formatters.FormatArray(value))
		default:
			values = append(values, value)
		}
	}

	colsName = strings.Join(fields, ", ")
	colsValue = adapter.createPlaceholders(1, len(values))
	return
}

// DatabaseClause return a SELECT `query`
func (adapter *postgres) DatabaseClause(req *http.Request) (query string, hasCount bool) {
	queries := req.URL.Query()
	countQuery := queries.Get("_count")

	query = fmt.Sprintf(statements.DatabasesSelect, statements.FieldDatabaseName)
	if countQuery != "" {
		hasCount = true
		query = fmt.Sprintf(statements.DatabasesSelect, statements.FieldCountDatabaseName)
	}
	return
}

// SchemaClause return a SELECT `query`
func (adapter *postgres) SchemaClause(req *http.Request) (query string, hasCount bool) {
	queries := req.URL.Query()
	countQuery := queries.Get("_count")

	query = fmt.Sprintf(statements.SchemasSelect, statements.FieldSchemaName)
	if countQuery != "" {
		hasCount = true
		query = fmt.Sprintf(statements.SchemasSelect, statements.FieldCountSchemaName)
	}
	return
}

// JoinByRequest implements join in queries. A request may repeat _join, and
// every clause becomes its own JOIN, in the order it was given.
//
// This rejects a table two clauses would both bring in, which needs nothing but
// the clauses themselves. A clause joining the *queried* table is the same kind
// of collision but needs to know which table that is, so it is rejected by
// FieldsPermissions instead, which already receives it.
func (adapter *postgres) JoinByRequest(r *http.Request) (values []string, err error) {
	return adapter.JoinByRequestInSchema(r, "")
}

func (adapter *postgres) JoinByRequestInSchema(r *http.Request, schema string) (values []string, err error) {
	joined := make(map[string]bool)
	for _, clause := range r.URL.Query()["_join"] {
		if clause == "" {
			continue
		}
		var joinQuery, exposed string
		joinQuery, exposed, err = joinClauseSQL(clause, schema)
		if err != nil {
			// One bad clause rejects the whole request; a partial join list
			// would silently widen the result set.
			return nil, err
		}
		if joined[exposed] {
			return nil, errDuplicateJoin(exposed)
		}
		joined[exposed] = true
		values = append(values, joinQuery)
	}
	return
}

// errDuplicateJoin reports a table the statement would name more than once --
// either joined twice, or joined to the very table being queried. A _join
// carries no alias, so Postgres would reject it as "table name %q specified
// more than once"; saying so before the query is built keeps the driver's
// error off the response.
func errDuplicateJoin(table string) error {
	return errors.Wrapf(ErrInvalidJoinClause, "table %q is joined more than once", table)
}

// joinExposedTable is the name a clause's join target answers to in the rest of
// the statement: the bare table for "table" and "schema.table", and the whole
// string for anything else, which joinClauseSQL quotes as a single identifier.
func joinExposedTable(target string) string {
	if parts := strings.Split(target, "."); len(parts) == 2 {
		return parts[1]
	}
	return target
}

// joinClauseSQL turns a single _join value into its JOIN ... ON ... fragment,
// along with the table name that fragment exposes.
func joinClauseSQL(clause, schema string) (query, exposed string, err error) {
	joinArgs := strings.Split(clause, ":")

	if len(joinArgs) != 5 {
		return "", "", ErrJoinInvalidNumberOfArgs
	}

	// whitelist join types
	jt := strings.ToUpper(joinArgs[0])
	allowed := map[string]bool{"INNER": true, "LEFT": true, "RIGHT": true, "FULL": true, "CROSS": true}
	if !allowed[jt] {
		return "", "", ErrInvalidJoinClause
	}

	if !ident.IsValid(joinArgs[1]) || !ident.IsValid(joinArgs[2]) || !ident.IsValid(joinArgs[4]) {
		return "", "", ErrInvalidIdentifier
	}

	op, err := GetQueryOperator(joinArgs[3])
	if err != nil {
		return "", "", err
	}
	errJoin := ErrInvalidJoinClause
	exposed = joinExposedTable(joinArgs[1])
	if joinWith := strings.Split(joinArgs[1], "."); len(joinWith) == 2 {
		joinArgs[1] = fmt.Sprintf(`%s"."%s`, joinWith[0], joinWith[1])
	} else if schema != "" {
		if len(joinWith) != 1 || !ident.IsSafeSegment(schema) {
			return "", "", ErrInvalidIdentifier
		}
		joinArgs[1] = fmt.Sprintf(`%s"."%s`, schema, joinArgs[1])
	}
	spl := strings.Split(joinArgs[2], ".")
	if len(spl) != 2 {
		return "", "", errJoin
	}
	splj := strings.Split(joinArgs[4], ".")
	if len(splj) != 2 {
		return "", "", errJoin
	}
	return fmt.Sprintf(` %s JOIN "%s" ON "%s"."%s" %s "%s"."%s" `, jt, joinArgs[1], spl[0], spl[1], op, splj[0], splj[1]), exposed, nil
}

// SelectFields query
func (adapter *postgres) SelectFields(fields []string) (sql string, err error) {
	if len(fields) == 0 {
		err = ErrMustSelectOneField
		return
	}
	var aux []string

	for _, field := range fields {
		q, ferr := sanitizeSelectField(field)
		if ferr != nil {
			err = ferr
			return
		}
		aux = append(aux, q)
	}
	sql = fmt.Sprintf("SELECT %s FROM", strings.Join(aux, ","))
	return
}

// OrderByRequest implements ORDER BY in queries
func (adapter *postgres) OrderByRequest(r *http.Request) (values string, err error) {
	queries := r.URL.Query()
	reqOrder := queries.Get("_order")
	reqKOrder := queries.Get("_korder")

	if reqOrder == "" && reqKOrder == "" {
		return
	}

	terms := []string{}

	// _korder must lead the ORDER BY so pgvector can use an ANN index for the
	// nearest-neighbor scan; a preceding regular _order term would force an
	// exact sort. e.g. _korder=embedding:l2:[1,2,3] -> "embedding" <-> '[1,2,3]'::vector
	if reqKOrder != "" {
		term, kerr := buildVectorOrderTerm(reqKOrder)
		if kerr != nil {
			err = kerr
			return
		}
		terms = append(terms, term)
	}

	if reqOrder != "" {
		for _, fld := range strings.Split(reqOrder, ",") {
			desc := false
			field := fld
			if strings.HasPrefix(field, "-") {
				desc = true
				field = field[1:]
			}
			if !ident.IsValid(field) {
				err = ErrInvalidIdentifier
				return
			}
			q, _ := ident.Quote(field)
			if desc {
				q = fmt.Sprintf("%s DESC", q)
			}
			terms = append(terms, q)
		}
	}

	values = " ORDER BY " + strings.Join(terms, " , ")
	return
}

// CountByRequest implements COUNT(fields) OPERTATION
func (adapter *postgres) CountByRequest(req *http.Request) (countQuery string, err error) {
	queries := req.URL.Query()
	countFields := queries.Get("_count")
	selectFields := queries.Get("_select")
	if countFields == "" {
		return
	}
	if selectFields != "" {
		parts := strings.Split(selectFields, ",")
		for i, p := range parts {
			s, ferr := sanitizeSelectField(strings.TrimSpace(p))
			if ferr != nil {
				err = ErrInvalidIdentifier
				return
			}
			parts[i] = s
		}
		selectFields = fmt.Sprintf(", %s", strings.Join(parts, ","))
	}
	fields := strings.Split(countFields, ",")
	for i, field := range fields {
		if field != "*" && !ident.IsValid(field) {
			err = ErrInvalidIdentifier
			return
		}
		if field != `*` {
			q, _ := ident.Quote(field)
			fields[i] = q
		}
	}
	countQuery = fmt.Sprintf("SELECT COUNT(%s)%s FROM", strings.Join(fields, ","), selectFields)
	return
}

// QueryCtx process queries using the DB name from Context
//
// allows setting timeout
func (adapter *postgres) QueryCtx(ctx context.Context, SQL string, params ...interface{}) (sc adapters.Scanner) {
	if copyRefused(SQL) {
		return &scanner.PrestScanner{Error: errCopyStatement}
	}
	// use the db_name that was set on request to avoid runtime collisions
	db, err := adapter.dbFromCtx(ctx)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	// The statement itself is deliberately not logged here. Script templates render
	// request headers and query parameters directly into the SQL text before it
	// reaches this function, so the string is caller-controlled data rather than a
	// fixed pREST-built statement. INSERT/UPDATE/DELETE, which scripts cannot reach
	// through this path, still log their SQL at debug level.
	slog.Debug("generated SQL", "parameter_count", len(params))
	if b, ok := rowbudget.FromContext(ctx); ok {
		return adapter.budgetedQuery(ctx, db, b, SQL, params...)
	}
	wrapped := adapter.cappedAggregate(SQL)
	return adapter.inRequestTx(ctx, db, func(db *sqlx.DB, tx *sql.Tx) adapters.Scanner {
		sc, _ := adapter.query(ctx, db, tx, SQL, wrapped, false, params...)
		return sc
	})
}

func (adapter *postgres) budgetedQuery(ctx context.Context, db *sqlx.DB, b *rowbudget.Budget, SQL string, params ...interface{}) adapters.Scanner {
	granted, err := b.Reserve(adapter.cfg.MaxRows())
	if err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	wrapped := budgetedSQL(adapter.cfg.JSONAggType, SQL, len(params))
	args := append(append(make([]interface{}, 0, len(params)+2), params...), granted+1, granted)
	used := 0
	sc := adapter.inRequestTx(ctx, db, func(db *sqlx.DB, tx *sql.Tx) adapters.Scanner {
		sc, n := adapter.query(ctx, db, tx, SQL, wrapped, true, args...)
		if sc.Err() == nil && n > granted {
			return &scanner.PrestScanner{Error: dberr.ErrTooManyRows}
		}
		used = n
		return sc
	})
	if sc.Err() != nil {
		_ = b.Settle(granted, 0)
		return sc
	}
	if err := b.Settle(granted, used); err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	return sc
}

func budgetedSQL(aggType, SQL string, nParams int) string {
	return fmt.Sprintf("WITH prest_capped AS (SELECT * FROM (%s\n) s LIMIT $%d) "+
		"SELECT (SELECT %s(c.*) FROM (SELECT * FROM prest_capped LIMIT $%d) c), "+
		"(SELECT count(*) FROM prest_capped)", SQL, nParams+1, aggType, nParams+2)
}

// query runs the aggregated SELECT built by QueryCtx on tx, or on db when tx
// is nil.
func (adapter *postgres) query(ctx context.Context, db *sqlx.DB, tx *sql.Tx, bare, SQL string, counted bool, params ...interface{}) (adapters.Scanner, int) {
	p, release, err := adapter.acquireGuardedStmt(ctx, db, tx, bare, SQL)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}, 0
	}
	defer release()
	if err = chargeSend(ctx, params); err != nil {
		return &scanner.PrestScanner{Error: err}, 0
	}
	var jsonData []byte
	var n int
	dest := []interface{}{&jsonData}
	if counted {
		dest = append(dest, &n)
	}
	err = p.QueryRowContext(ctx, params...).Scan(dest...)
	if len(jsonData) == 0 {
		jsonData = []byte("[]")
	}
	return &scanner.PrestScanner{
		Error:   err,
		Buff:    bytes.NewBuffer(jsonData),
		IsQuery: true,
	}, n
}

func (adapter *postgres) Query(SQL string, params ...interface{}) (sc adapters.Scanner) {
	if copyRefused(SQL) {
		return &scanner.PrestScanner{Error: errCopyStatement}
	}
	db, err := adapter.conn.Get()
	if err != nil {
		logErr(slog.LevelInfo, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	// Not logged, for the same reason as QueryCtx above: scripts render request
	// data into this statement before it arrives.
	slog.Debug("generated SQL", "parameter_count", len(params))
	p, release, err := adapter.acquireGuardedStmt(context.Background(), db, nil, SQL, adapter.cappedAggregate(SQL))
	if err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	defer release()
	var jsonData []byte
	err = p.QueryRow(params...).Scan(&jsonData)
	if len(jsonData) == 0 {
		jsonData = []byte("[]")
	}
	return &scanner.PrestScanner{
		Error:   err,
		Buff:    bytes.NewBuffer(jsonData),
		IsQuery: true,
	}
}

func (adapter *postgres) cappedAggregate(SQL string) string {
	return fmt.Sprintf("SELECT %s(s.*) FROM (SELECT * FROM (%s) s LIMIT %d) s", adapter.cfg.JSONAggType, SQL, adapter.cfg.MaxRows())
}

// QueryCount process queries with count
func (adapter *postgres) QueryCount(SQL string, params ...interface{}) (sc adapters.Scanner) {
	db, err := adapter.conn.Get()
	if err != nil {
		return &scanner.PrestScanner{Error: err}
	}

	slog.Debug("generated SQL", "sql", logsafe.Redact(SQL), "parameter_count", len(params))
	p, release, err := adapter.acquireUncachedStmt(context.Background(), db, nil, SQL)
	if err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	defer release()

	var result struct {
		Count int64 `json:"count"`
	}

	row := p.QueryRow(params...)
	if err = row.Scan(&result.Count); err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	var byt []byte
	byt, err = json.Marshal(result)
	return &scanner.PrestScanner{
		Error: err,
		Buff:  bytes.NewBuffer(byt),
	}
}

// QueryCount process queries with count
func (adapter *postgres) QueryCountCtx(ctx context.Context, SQL string, params ...interface{}) (sc adapters.Scanner) {
	db, err := adapter.dbFromCtx(ctx)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	slog.Debug("generated SQL", "sql", logsafe.Redact(SQL), "parameter_count", len(params))
	return adapter.inRequestTx(ctx, db, func(db *sqlx.DB, tx *sql.Tx) adapters.Scanner {
		return adapter.queryCount(ctx, db, tx, SQL, params...)
	})
}

// queryCount runs the count query of QueryCountCtx on tx, or on db when tx is
// nil.
func (adapter *postgres) queryCount(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string, params ...interface{}) adapters.Scanner {
	p, release, err := adapter.acquireUncachedStmt(ctx, db, tx, SQL)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	defer release()

	var result struct {
		Count int64 `json:"count"`
	}

	if err = chargeSend(ctx, params); err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	row := p.QueryRowContext(ctx, params...)
	if err = row.Scan(&result.Count); err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	var byt []byte
	byt, err = json.Marshal(result)
	return &scanner.PrestScanner{
		Error: err,
		Buff:  bytes.NewBuffer(byt),
	}
}

// PaginateIfPossible when passing non-valid paging parameters (conversion to integer) the query will be made with default value
func (adapter *postgres) PaginateIfPossible(r *http.Request) (paginatedQuery string, err error) {
	return template.Paginate(r.URL.Query(), adapter.cfg.MaxRows())
}

// BatchInsertCopy execute batch insert sql into a table unsing copy
func (adapter *postgres) BatchInsertCopy(dbname, schema, table string, keys []string, values ...interface{}) (sc adapters.Scanner) {
	if batchvalues.HasDefaults(values) {
		return &scanner.PrestScanner{Error: errCopyRequiresUniformKeys}
	}
	db, err := adapter.conn.Get()
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	tx, err := db.Begin()
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	defer func() {
		var txerr error
		if err != nil {
			txerr = tx.Rollback()
			if txerr != nil {
				logErr(slog.LevelError, "log details", txerr)
				return
			}
			return
		}
		txerr = tx.Commit()
		if txerr != nil {
			logErr(slog.LevelError, "log details", txerr)
			return
		}
	}()
	for i := range keys {
		if strings.HasPrefix(keys[i], `"`) {
			keys[i], err = strconv.Unquote(keys[i])
			if err != nil {
				logErr(slog.LevelError, "log details", err)
				return &scanner.PrestScanner{Error: err}
			}
		}
	}
	//lint:ignore SA1019 it quotes the schema, table and column names for us
	stmt, err := tx.Prepare(pq.CopyInSchema(schema, table, keys...))
	if err != nil {
		logErr(slog.LevelInfo, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	initOffSet := 0
	limitOffset := len(keys)
	for limitOffset <= len(values) {
		_, err = stmt.Exec(values[initOffSet:limitOffset]...)
		if err != nil {
			logErr(slog.LevelError, "log details", err)
			return &scanner.PrestScanner{Error: err}
		}
		initOffSet = limitOffset
		limitOffset += len(keys)
	}
	_, err = stmt.Exec()
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	err = stmt.Close()
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	return &scanner.PrestScanner{}
}

// BatchInsertCopyCtx execute batch insert sql into a table unsing copy
func (adapter *postgres) BatchInsertCopyCtx(ctx context.Context, dbname, schema, table string, keys []string, values ...interface{}) (sc adapters.Scanner) {
	if batchvalues.HasDefaults(values) {
		return &scanner.PrestScanner{Error: errCopyRequiresUniformKeys}
	}
	db, err := adapter.dbFromCtx(ctx)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	defer func() {
		var txerr error
		if err != nil {
			txerr = tx.Rollback()
			if txerr != nil {
				logErr(slog.LevelError, "log details", txerr)
				return
			}
			return
		}
		txerr = tx.Commit()
		if txerr != nil {
			logErr(slog.LevelError, "log details", txerr)
			return
		}
	}()
	if settings, ok := pctx.RequestSettingsFromContext(ctx); ok {
		if err = applyRequestSettings(ctx, tx, settings); err != nil {
			logErr(slog.LevelError, "could not apply request settings", err)
			return &scanner.PrestScanner{Error: err}
		}
	}
	for i := range keys {
		if strings.HasPrefix(keys[i], `"`) {
			keys[i], err = strconv.Unquote(keys[i])
			if err != nil {
				logErr(slog.LevelError, "log details", err)
				return &scanner.PrestScanner{Error: err}
			}
		}
	}
	//lint:ignore SA1019 it quotes the schema, table and column names for us
	stmt, err := tx.PrepareContext(ctx, pq.CopyInSchema(schema, table, keys...))
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	initOffSet := 0
	limitOffset := len(keys)
	for limitOffset <= len(values) {
		if err = chargeCopyRow(ctx, values[initOffSet:limitOffset]); err != nil {
			return &scanner.PrestScanner{Error: err}
		}
		_, err = stmt.ExecContext(ctx, values[initOffSet:limitOffset]...)
		if err != nil {
			logErr(slog.LevelError, "log details", err)
			return &scanner.PrestScanner{Error: err}
		}
		initOffSet = limitOffset
		limitOffset += len(keys)
	}
	_, err = stmt.ExecContext(ctx)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	err = stmt.Close()
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	return &scanner.PrestScanner{}
}

// BatchInsertValues execute batch insert sql into a table unsing multi values
func (adapter *postgres) BatchInsertValues(SQL string, values ...interface{}) (sc adapters.Scanner) {
	db, err := adapter.conn.Get()
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	return adapter.batchInsertValues(context.Background(), db, nil, SQL, values...)
}

// BatchInsertValuesCtx execute batch insert sql into a table unsing multi values
func (adapter *postgres) BatchInsertValuesCtx(ctx context.Context, SQL string, values ...interface{}) (sc adapters.Scanner) {
	db, err := adapter.dbFromCtx(ctx)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	return adapter.inRequestTx(ctx, db, func(db *sqlx.DB, tx *sql.Tx) adapters.Scanner {
		return adapter.batchInsertValues(ctx, db, tx, SQL, values...)
	})
}

// batchInsertValues runs the multi-row INSERT of BatchInsertValuesCtx on tx,
// or on db when tx is nil.
func (adapter *postgres) batchInsertValues(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string, values ...interface{}) adapters.Scanner {
	return adapter.fullInsert(ctx, db, tx, SQL, batchvalues.BoundValues(values), true, collectAnswer)
}

func (adapter *postgres) fullInsert(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string, params []interface{}, isQuery bool, read insertReader) adapters.Scanner {
	capped, err := insertReturningSQL(SQL, adapter.cfg.MaxRows())
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	if tx != nil {
		return adapter.queryInsert(ctx, tx, capped, params, isQuery, read)
	}
	own, err := db.BeginTx(ctx, nil)
	if err != nil {
		logErr(slog.LevelError, "could not begin transaction", err)
		return &scanner.PrestScanner{Error: err}
	}
	return finishTx(own, adapter.queryInsert(ctx, own, capped, params, isQuery, read))
}

func (adapter *postgres) queryInsert(ctx context.Context, tx *sql.Tx, SQL string, params []interface{}, isQuery bool, read insertReader) adapters.Scanner {
	stmt, release, err := adapter.acquireUncachedStmt(ctx, nil, tx, SQL)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	defer release()
	if err = chargeSend(ctx, params); err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	rows, err := stmt.QueryContext(ctx, params...)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	defer rows.Close()
	jsonData, err := read(newCountedRows(rows, insertAnswerColumns, adapter.cfg.MaxRows()), requestbudget.From(ctx).Charge)
	if err == nil {
		err = rows.Close()
	}
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err, Buff: &bytes.Buffer{}}
	}
	return &scanner.PrestScanner{Buff: bytes.NewBuffer(jsonData), IsQuery: isQuery}
}

func insertReturningSQL(SQL string, maxRows int) (string, error) {
	tableName := insertTableNameQuotesRegex.FindStringSubmatch(SQL)
	if len(tableName) < 2 {
		tableName = insertTableNameRegex.FindStringSubmatch(SQL)
		if len(tableName) < 2 {
			return "", ErrNoTableName
		}
	}
	return fmt.Sprintf(`WITH prest_insert AS (%s RETURNING row_to_json("%s") AS j) `+
		`SELECT c.n, r.j FROM (SELECT count(*) AS n FROM prest_insert) c `+
		`LEFT JOIN LATERAL (SELECT j FROM prest_insert LIMIT %d) r ON c.n <= %d`,
		SQL, tableName[2], maxRows, maxRows), nil
}

// Insert execute insert sql into a table
func (adapter *postgres) Insert(SQL string, params ...interface{}) (sc adapters.Scanner) {
	db, err := adapter.conn.Get()
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	return adapter.insert(context.Background(), db, nil, SQL, params...)
}

// InsertCtx execute insert sql into a table
func (adapter *postgres) InsertCtx(ctx context.Context, SQL string, params ...interface{}) (sc adapters.Scanner) {
	db, err := adapter.dbFromCtx(ctx)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	return adapter.inRequestTx(ctx, db, func(db *sqlx.DB, tx *sql.Tx) adapters.Scanner {
		return adapter.insert(ctx, db, tx, SQL, params...)
	})
}

// InsertWithTransaction execute insert sql into a table
func (adapter *postgres) InsertWithTransaction(tx *sql.Tx, SQL string, params ...interface{}) (sc adapters.Scanner) {
	return adapter.insert(context.Background(), nil, tx, SQL, params...)
}

func (adapter *postgres) insert(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string, params ...interface{}) (sc adapters.Scanner) {
	slog.Debug("generated SQL", "parameter_count", len(params))
	return adapter.fullInsert(ctx, db, tx, SQL, params, false, firstRowAnswer)
}

// Delete execute delete sql into a table
func (adapter *postgres) Delete(SQL string, params ...interface{}) (sc adapters.Scanner) {
	db, err := adapter.conn.Get()
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	return adapter.delete(context.Background(), db, nil, SQL, params...)
}

// Delete execute delete sql into a table
func (adapter *postgres) DeleteCtx(ctx context.Context, SQL string, params ...interface{}) (sc adapters.Scanner) {
	db, err := adapter.dbFromCtx(ctx)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	return adapter.inRequestTx(ctx, db, func(db *sqlx.DB, tx *sql.Tx) adapters.Scanner {
		return adapter.delete(ctx, db, tx, SQL, params...)
	})
}

// DeleteWithTransaction execute delete sql into a table
func (adapter *postgres) DeleteWithTransaction(tx *sql.Tx, SQL string, params ...interface{}) (sc adapters.Scanner) {
	return adapter.delete(context.Background(), nil, tx, SQL, params...)
}

func (adapter *postgres) delete(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string, params ...interface{}) (sc adapters.Scanner) {
	slog.Debug("generated SQL", "sql", logsafe.Redact(SQL), "parameter_count", len(params))
	if strings.Contains(SQL, "RETURNING") {
		return adapter.returning(ctx, db, tx, SQL, marshalReturning, params...)
	}
	stmt, release, err := adapter.acquireUncachedStmt(ctx, db, tx, SQL)
	if err != nil {
		logErr(slog.LevelError, "could not prepare sql", err)
		logFailedSQL(SQL)
		return &scanner.PrestScanner{Error: err}
	}
	defer release()
	var result sql.Result
	var rowsAffected int64
	if err = chargeSend(ctx, params); err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	result, err = stmt.ExecContext(ctx, params...)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	rowsAffected, err = result.RowsAffected()
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	data := make(map[string]interface{})
	data["rows_affected"] = rowsAffected
	var jsonData []byte
	jsonData, err = json.Marshal(data)
	return &scanner.PrestScanner{
		Error: err,
		Buff:  bytes.NewBuffer(jsonData),
	}
}

// queryReturning runs a DELETE or UPDATE that has a RETURNING clause and
// encodes the returned rows as a JSON array. A statement that fails, whether
// when it starts (a constraint violation, a value of the wrong type) or while
// its rows are read, is reported through the scanner like the Exec path does.
func (adapter *postgres) queryReturning(ctx context.Context, tx *sql.Tx, SQL string, encode returningEncoder, params ...interface{}) adapters.Scanner {
	maxRows := adapter.cfg.MaxRows()
	stmt, release, err := adapter.acquireUncachedStmt(ctx, nil, tx, returningSQL(SQL, maxRows))
	if err != nil {
		logErr(slog.LevelError, "could not prepare sql", err)
		logFailedSQL(SQL)
		return &scanner.PrestScanner{Error: err}
	}
	defer release()
	if err = chargeSend(ctx, params); err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	rows, err := stmt.QueryContext(ctx, params...)
	if err != nil {
		logErr(slog.LevelError, "could not execute sql", err)
		logFailedSQL(SQL)
		return &scanner.PrestScanner{Error: err}
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err == nil && len(cols) == 0 {
		err = errReturningShape
	}
	if err != nil {
		logErr(slog.LevelError, "could not read returned columns", err)
		return &scanner.PrestScanner{Error: err}
	}
	jsonData, err := encode(newCountedRows(rows, len(cols), maxRows), cols[1:])
	if err != nil {
		logErr(slog.LevelError, "could not read returned rows", err)
		logFailedSQL(SQL)
		return &scanner.PrestScanner{Error: err}
	}
	return &scanner.PrestScanner{
		Error: err,
		Buff:  bytes.NewBuffer(jsonData),
	}
}

func (adapter *postgres) returning(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string, encode returningEncoder, params ...interface{}) adapters.Scanner {
	if tx != nil {
		return adapter.queryReturning(ctx, tx, SQL, encode, params...)
	}
	own, err := db.BeginTx(ctx, nil)
	if err != nil {
		logErr(slog.LevelError, "could not begin transaction", err)
		return &scanner.PrestScanner{Error: err}
	}
	return finishTx(own, adapter.queryReturning(ctx, own, SQL, encode, params...))
}

func returningSQL(SQL string, maxRows int) string {
	return fmt.Sprintf("WITH prest_returning AS (%s) SELECT c.n, r.* FROM (SELECT count(*) AS n FROM prest_returning) c "+
		"LEFT JOIN LATERAL (SELECT * FROM prest_returning LIMIT %d) r ON c.n <= %d", SQL, maxRows, maxRows)
}

// Update execute update sql into a table
func (adapter *postgres) Update(SQL string, params ...interface{}) (sc adapters.Scanner) {
	db, err := adapter.conn.Get()
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	return adapter.update(context.Background(), db, nil, SQL, params...)
}

// Update execute update sql into a table
func (adapter *postgres) UpdateCtx(ctx context.Context, SQL string, params ...interface{}) (sc adapters.Scanner) {
	db, err := adapter.dbFromCtx(ctx)
	if err != nil {
		logErr(slog.LevelError, "log details", err)
		return &scanner.PrestScanner{Error: err}
	}
	return adapter.inRequestTx(ctx, db, func(db *sqlx.DB, tx *sql.Tx) adapters.Scanner {
		return adapter.update(ctx, db, tx, SQL, params...)
	})
}

// UpdateWithTransaction execute update sql into a table
func (adapter *postgres) UpdateWithTransaction(tx *sql.Tx, SQL string, params ...interface{}) (sc adapters.Scanner) {
	return adapter.update(context.Background(), nil, tx, SQL, params...)
}

func (adapter *postgres) update(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string, params ...interface{}) (sc adapters.Scanner) {
	if strings.Contains(SQL, "RETURNING") {
		slog.Debug("generated SQL", "sql", logsafe.Redact(SQL), "parameter_count", len(params))
		return adapter.returning(ctx, db, tx, SQL, chargedReturning(requestbudget.From(ctx).Charge), params...)
	}
	stmt, release, err := adapter.acquireUncachedStmt(ctx, db, tx, SQL)
	if err != nil {
		logErr(slog.LevelError, "could not prepare sql", err)
		logFailedSQL(SQL)
		return &scanner.PrestScanner{Error: err}
	}
	defer release()
	slog.Debug("generated SQL", "sql", logsafe.Redact(SQL), "parameter_count", len(params))
	var result sql.Result
	var rowsAffected int64
	if err = chargeSend(ctx, params); err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	result, err = stmt.ExecContext(ctx, params...)
	if err != nil {
		logErr(slog.LevelError, "could not execute sql", err)
		logFailedSQL(SQL)
		return &scanner.PrestScanner{Error: err}
	}
	rowsAffected, err = result.RowsAffected()
	if err != nil {
		logErr(slog.LevelError, "could not get rows affected", err)
		logFailedSQL(SQL)
		return &scanner.PrestScanner{Error: err}
	}
	data := make(map[string]interface{})
	data["rows_affected"] = rowsAffected
	var jsonData []byte
	jsonData, err = json.Marshal(data)
	return &scanner.PrestScanner{
		Error: err,
		Buff:  bytes.NewBuffer(jsonData),
	}
}

// GetQueryOperator identify operator on a join
func GetQueryOperator(op string) (string, error) {
	op = strings.Replace(op, "$", "", -1)
	op = strings.Replace(op, " ", "", -1)

	switch op {
	case "eq":
		return "=", nil
	case "ne":
		return "!=", nil
	case "gt":
		return ">", nil
	case "gte":
		return ">=", nil
	case "lt":
		return "<", nil
	case "lte":
		return "<=", nil
	case "in":
		return "IN", nil
	case "nin":
		return "NOT IN", nil
	case "any":
		return "ANY", nil
	case "some":
		return "SOME", nil
	case "all":
		return "ALL", nil
	case "contains":
		// Rendered as @> with an array parameter by whereKeyAndValue; the ltree
		// operators also map to @> but bind a scalar, so it needs its own token.
		return "CONTAINS", nil
	case "notnull":
		return "IS NOT NULL", nil
	case "null":
		return "IS NULL", nil
	case "true":
		return "IS TRUE", nil
	case "nottrue":
		return "IS NOT TRUE", nil
	case "false":
		return "IS FALSE", nil
	case "notfalse":
		return "IS NOT FALSE", nil
	case "like":
		return "LIKE", nil
	case "ilike":
		return "ILIKE", nil
	case "nlike":
		return "NOT LIKE", nil
	case "nilike":
		return "NOT ILIKE", nil
	// ltree features
	case "ltreelanc":
		return "@>", nil
	case "ltreerdesc":
		return "<@", nil
	case "ltreematch":
		return "~", nil
	case "ltreematchtxt":
		return "@", nil
	}

	return "", ErrInvalidOperator
}

// TablePermissions get tables permissions based in prest configuration
func (adapter *postgres) TablePermissions(database, schema, table, op, userName string) bool {
	return access.TableAllowed(adapter.cfg, database, schema, table, op, userName)
}

// fieldsByPermission returns a list of fields that a user is allowed to access
// for a given table and operation based on the configuration.
//
// Parameters:
//   - table: The name of the table to check permissions for.
//   - operation: The type of operation (e.g., "read", "write") to check permissions for.
//   - userName: The name of the user to check permissions for.
//
// Returns:
//   - fields: A slice of strings representing the fields the user is allowed to access.
//     If no specific permissions are found, it defaults to returning all fields ("*").
func (adapter *postgres) fieldsByPermission(database, schema, table, operation, userName string) []string {
	return access.FieldsFor(adapter.cfg, database, schema, table, operation, userName)
}

func containsAsterisk(arr []string) bool {
	for _, e := range arr {
		if e == "*" {
			return true
		}
	}
	return false
}

func intersection(set, other []string) (intersection []string) {
	for _, field := range set {
		pField := checkField(field, other)
		if pField != "" {
			intersection = append(intersection, pField)
		}
	}
	return
}

// FieldsPermissions get fields permissions based in prest configuration
func (adapter *postgres) FieldsPermissions(r *http.Request, database, schema, table, op, userName string) (fields []string, err error) {
	cols, err := columnsByRequest(r)
	if err != nil {
		err = fmt.Errorf("error on parse columns from request: %s", err)
		return
	}
	// A _join puts more tables in the FROM clause. Resolving them here, above
	// the restrict check, serves two purposes: it rejects a join the query
	// builder could never honour -- one naming the queried table, which
	// JoinByRequest cannot see -- identically in both restrict modes, and it
	// gives the restricted branch below the tables whose permitted columns the
	// select list has to carry. Building that list from the queried table alone
	// is what made a restricted join return only its own columns (issue #364).
	targets, err := joinTargetsByRequest(r, schema, table)
	if err != nil {
		return nil, err
	}

	// Control-plane tables (stored queries, auth) are never readable through
	// data routes, as the queried table or a join target. Runs before the
	// restrict check so it applies in both restrict modes.
	if access.ReservedTable(adapter.cfg, table) {
		return nil, access.ErrReservedTable
	}
	for _, target := range targets {
		if access.ReservedTable(adapter.cfg, target.table) {
			return nil, access.ErrReservedTable
		}
	}

	restrict := adapter.cfg.AccessConf.Restrict
	if !restrict {
		if len(cols) > 0 {
			fields = cols
			return
		}
		fields = []string{"*"}
		return
	}
	allowedFields := adapter.fieldsByPermission(database, schema, table, op, userName)

	if len(targets) > 0 {
		fields = adapter.joinedFields(database, schema, table, targets, allowedFields, cols, op, userName)
		return
	}

	if containsAsterisk(allowedFields) {
		fields = []string{"*"}
		if len(cols) > 0 {
			fields = cols
		}
		return
	}
	fields = intersection(cols, allowedFields)
	if len(cols) == 0 && len(allowedFields) > 0 {
		fields = allowedFields
	}
	return
}

// joinTarget is the table a _join clause brings into the query.
type joinTarget struct {
	schema string
	table  string
}

// joinTargetsByRequest resolves the tables referenced by the _join clauses, in
// request order. A target inherits the queried schema unless it names one, and
// a table the statement would name twice -- joined twice, or joined to the
// queried table itself -- is rejected the same way JoinByRequest rejects it, so
// a request the query builder cannot honour never reaches column resolution. A
// clause that cannot be resolved at all is left alone: JoinByRequest is the
// single place that turns _join into SQL and rejects the request there.
func joinTargetsByRequest(r *http.Request, schema, table string) (targets []joinTarget, err error) {
	for _, clause := range r.URL.Query()["_join"] {
		target, ok := joinTargetByClause(clause, schema)
		if !ok {
			continue
		}
		if target.table == table ||
			slices.ContainsFunc(targets, func(t joinTarget) bool { return t.table == target.table }) {
			return nil, errDuplicateJoin(target.table)
		}
		targets = append(targets, target)
	}
	return
}

func joinTargetByClause(clause, schema string) (target joinTarget, ok bool) {
	joinArgs := strings.Split(clause, ":")
	if len(joinArgs) != 5 {
		return
	}
	parts := strings.Split(joinArgs[1], ".")
	for _, part := range parts {
		if !ident.IsValid(part) {
			return
		}
	}
	switch len(parts) {
	case 1:
		return joinTarget{schema: schema, table: parts[0]}, true
	case 2:
		return joinTarget{schema: parts[0], table: parts[1]}, true
	}
	return
}

// joinedTable is one table of a joined query and the columns its own
// permissions allow the caller to read.
type joinedTable struct {
	schema  string
	table   string
	allowed []string
}

// joinedFields builds the select list of a query that carries a _join: every
// table contributes only the columns its own permissions allow, qualified with
// its table name so a column present in more than one of them is never
// ambiguous. The queried table always comes first.
func (adapter *postgres) joinedFields(database, schema, table string, targets []joinTarget, allowedFields, cols []string, op, userName string) (fields []string) {
	tables := make([]joinedTable, 0, len(targets)+1)
	tables = append(tables, joinedTable{schema: schema, table: table, allowed: allowedFields})
	for _, target := range targets {
		var joinAllowed []string
		if adapter.TablePermissions(database, target.schema, target.table, op, userName) {
			joinAllowed = adapter.fieldsByPermission(database, target.schema, target.table, op, userName)
		}
		tables = append(tables, joinedTable{schema: target.schema, table: target.table, allowed: joinAllowed})
	}
	if len(cols) == 0 {
		return allJoinedFields(tables)
	}
	for _, col := range cols {
		if col == "*" {
			fields = append(fields, allJoinedFields(tables)...)
			continue
		}
		if field, permitted := permittedJoinedField(col, tables); permitted {
			fields = append(fields, field)
		}
	}
	return
}

// allJoinedFields is the select list of a join without _select: every permitted
// column of every joined table.
func allJoinedFields(tables []joinedTable) (fields []string) {
	for _, t := range tables {
		fields = append(fields, tableFields(t.table, t.allowed)...)
	}
	return
}

// tableFields renders one side of a join. A table allowed every column yields
// "<table>.*" rather than a bare "*", which would also expand the other side of
// the join and defeat its restrictions.
func tableFields(table string, allowed []string) (fields []string) {
	if len(allowed) == 0 {
		return
	}
	if containsAsterisk(allowed) {
		return []string{table + ".*"}
	}
	for _, field := range allowed {
		fields = append(fields, qualifyField(table, field))
	}
	return
}

// permittedJoinedField resolves one _select entry against the joined tables. A
// qualified entry is checked against the table it names; a bare entry belongs
// to the queried table, so a joined table's columns must be selected as
// "<table>.<column>" or "<schema>.<table>.<column>". A dotted entry that names
// none of the tables is refused: it must never reach the queried table's "*"
// (GHSA-vcmj-hc24-8wfw).
func permittedJoinedField(col string, tables []joinedTable) (field string, permitted bool) {
	queried := tables[0]
	if checkField(col, queried.allowed) != "" {
		return qualifyField(queried.table, col), true
	}
	if i := strings.LastIndex(col, "."); i >= 0 {
		for _, t := range tables {
			if prefix := col[:i]; prefix == t.table || prefix == t.schema+"."+t.table {
				return col, permits(t.allowed, col[i+1:])
			}
		}
		return "", false
	}
	return qualifyField(queried.table, col), containsAsterisk(queried.allowed)
}

// permits reports whether an ACL field list covers field.
func permits(allowed []string, field string) bool {
	return containsAsterisk(allowed) || checkField(field, allowed) != ""
}

// qualifyField prefixes a column with the table it belongs to so it cannot be
// ambiguous in a join. Anything that is not a plain identifier -- an aggregate,
// an already qualified column -- is kept as the caller wrote it.
func qualifyField(table, field string) string {
	if strings.Contains(field, ".") || !ident.IsValid(field) || !ident.IsValid(table) {
		return field
	}
	return table + "." + field
}

func checkField(col string, fields []string) (p string) {
	// regex get field from func group
	fieldName := groupRegex.FindStringSubmatch(col)
	for _, f := range fields {
		if len(fieldName) == 2 && fieldName[1] == f {
			p = col
			return
		}
		if col == f {
			p = col
			return
		}
	}
	return
}

func normalizeAll(cols []string) (pCols []string, err error) {
	for _, col := range cols {
		var gf string
		gf, err = normalizeColumn(col)
		if err != nil {
			return
		}
		pCols = append(pCols, gf)
	}
	return
}

func normalizeColumn(col string) (gf string, err error) {
	if strings.Contains(col, ":") {
		gf, err = NormalizeGroupFunction(col)
		return
	}
	gf = col
	return
}

// columnsByRequest extract columns and return as array of strings
func columnsByRequest(r *http.Request) (columns []string, err error) {
	queries := r.URL.Query()
	columnsArr := queries["_select"]
	for _, j := range columnsArr {
		cArgs := strings.Split(j, ",")
		for _, arg := range cArgs {
			field := strings.TrimSpace(arg)
			if field != "" {
				columns = append(columns, field)
			}
		}
	}
	if queries.Get("_groupby") != "" {
		columns, err = normalizeAll(columns)
		if err != nil {
			return
		}
	}
	return
}

// DistinctClause get params in request to add distinct clause
func (adapter *postgres) DistinctClause(r *http.Request) (distinctQuery string, err error) {
	queries := r.URL.Query()
	checkQuery := queries.Get("_distinct")
	distinctQuery = ""

	if checkQuery == "true" {
		distinctQuery = "SELECT DISTINCT"
	}
	return
}

// GroupByClause get params in request to add group by clause.
// HAVING literals stay interpolated so existing string callers keep working.
func (adapter *postgres) GroupByClause(r *http.Request) (groupBySQL string) {
	groupBy, groupFunc, operator, val, hasVal := groupByParts(r.URL.Query().Get("_groupby"))
	if !hasVal {
		return groupBy
	}
	// sanitize having value: numeric stays raw, string gets single-quoted and escaped
	if _, errNum := strconv.ParseFloat(val, 64); errNum == nil {
		havingQuery := fmt.Sprintf(statements.Having, groupFunc, operator, val)
		return fmt.Sprintf("%s %s", groupBy, havingQuery)
	}
	safe := strings.ReplaceAll(val, "'", "''")
	havingQuery := fmt.Sprintf(statements.Having, groupFunc, operator, fmt.Sprintf("'%s'", safe))
	return fmt.Sprintf("%s %s", groupBy, havingQuery)
}

// GroupByClauseValues binds the HAVING literal as $initialPlaceholderID.
func (adapter *postgres) GroupByClauseValues(r *http.Request, initialPlaceholderID int) (string, []any) {
	groupBy, groupFunc, operator, val, hasVal := groupByParts(r.URL.Query().Get("_groupby"))
	if !hasVal {
		return groupBy, nil
	}
	placeholder := fmt.Sprintf("$%d", initialPlaceholderID)
	havingQuery := fmt.Sprintf(statements.Having, groupFunc, operator, placeholder)
	return fmt.Sprintf("%s %s", groupBy, havingQuery), []any{val}
}

// groupByParts parses _groupby. hasVal is set only when HAVING is valid; val is the raw literal.
func groupByParts(groupQuery string) (groupBy, groupFunc, operator, val string, hasVal bool) {
	if groupQuery == "" {
		return
	}
	if strings.Contains(groupQuery, "->>having") {
		params := strings.Split(groupQuery, ":")
		groupFieldQuery := strings.Split(groupQuery, "->>having")
		fields := strings.Split(groupFieldQuery[0], ",")
		for i, field := range fields {
			if !ident.IsValid(field) {
				return "", "", "", "", false
			}
			q, _ := ident.Quote(field)
			fields[i] = q
		}
		groupBy = fmt.Sprintf(statements.GroupBy, strings.Join(fields, ","))
		if len(params) != 5 {
			return groupBy, "", "", "", false
		}
		var err error
		groupFunc, err = NormalizeGroupFunction(fmt.Sprintf("%s:%s", params[1], params[2]))
		if err != nil {
			return groupBy, "", "", "", false
		}
		operator, err = GetQueryOperator(params[3])
		if err != nil {
			return groupBy, "", "", "", false
		}
		return groupBy, groupFunc, operator, params[4], true
	}
	fields := strings.Split(groupQuery, ",")
	for i, field := range fields {
		field = strings.TrimSpace(field)
		// Handle function calls (e.g., time_bucket('1 minute', time)) for TimescaleDB support.
		// If field contains parentheses, treat it as a raw SQL expression (must already be safe).
		if strings.Contains(field, "(") && strings.Contains(field, ")") {
			if !isSafeSQLExpression(field) {
				return "", "", "", "", false
			}
			fields[i] = field
			continue
		}
		if !ident.IsValid(field) {
			return "", "", "", "", false
		}
		q, _ := ident.Quote(field)
		fields[i] = q
	}
	return fmt.Sprintf(statements.GroupBy, strings.Join(fields, ",")), "", "", "", false
}

// TimeBucketClause is not supported in the base postgres adapter.
// This is a TimescaleDB-specific feature; the TimescaleDB adapter overrides this method.
func (adapter *postgres) TimeBucketClause(r *http.Request) (groupBySQL string, err error) {
	return
}

// allowedGroupByFunctions is the explicit allowlist for function expressions in _groupby.
var allowedGroupByFunctions = map[string]struct{}{
	"time_bucket": {},
	"date_trunc":  {},
	"extract":     {},
	"upper":       {},
	"lower":       {},
	"length":      {},
	"coalesce":    {},
	"nullif":      {},
	"trim":        {},
	"abs":         {},
	"round":       {},
	"floor":       {},
	"ceil":        {},
}

// isSafeSQLExpression validates that a SQL expression used in GROUP BY is an
// allowlisted function call with safe characters (no comments, no pg_* funcs).
// The expression must be exactly one allowlisted call with no nested parens in
// its arguments and nothing trailing after the closing paren: this is what
// rules out subqueries (which always need their own parens), inner function
// calls (e.g. pg_sleep(...) used as an argument), and appended statements
// (e.g. a trailing "UNION SELECT ...") from riding along in the same field.
func isSafeSQLExpression(expr string) bool {
	if strings.Contains(expr, "--") || strings.Contains(expr, ";") || strings.Contains(expr, "/*") {
		return false
	}
	if !strings.HasSuffix(expr, ")") {
		return false
	}

	idx := strings.Index(expr, "(")
	if idx <= 0 {
		return false
	}
	funcName := strings.ToLower(strings.TrimSpace(expr[:idx]))
	if strings.HasPrefix(funcName, "pg_") {
		return false
	}
	if _, ok := allowedGroupByFunctions[funcName]; !ok {
		return false
	}

	args := expr[idx+1 : len(expr)-1]
	if strings.ContainsAny(args, "()") {
		return false
	}
	if strings.Count(args, "'")%2 != 0 {
		return false
	}

	for _, ch := range args {
		if !((ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '_' || ch == ',' ||
			ch == '\'' || ch == ' ' || ch == '.' || ch == '-') {
			return false
		}
	}
	return true
}

// quotedAggRegex matches a NormalizeGroupFunction-produced aggregate expression:
// FUNC("ident") or FUNC("a"."b") with an optional  AS "alias". Anchored and strict:
// only the six aggregate functions, quoted simple identifiers (or *), no subselects,
// no extra parens/spaces. Rejects (SELECT ...)"x", pg_read_file(...)"f", etc.
var quotedAggRegex = regexp.MustCompile(
	`^(SUM|AVG|MAX|MIN|STDDEV|VARIANCE)` +
		`\((\*|"[A-Za-z_]\w*"(\."[A-Za-z_]\w*")*)\)` +
		`( AS "[A-Za-z_]\w*")?$`)

// sanitizeSelectField returns the safe SQL form of one _select field, or an error
// if it is neither "*", a valid identifier, nor a whitelisted aggregate expression.
// It is the single validation gate shared by SelectFields and CountByRequest so that
// no attacker-controlled _select value ever reaches raw SQL concatenation.
func sanitizeSelectField(field string) (string, error) {
	if field == "*" {
		return "*", nil
	}
	// "<table>.*" is how a join asks for every column of one of its tables.
	if prefix, found := strings.CutSuffix(field, ".*"); found {
		q, qerr := ident.Quote(prefix)
		if qerr != nil {
			return "", errors.Wrapf(ErrInvalidIdentifier, "%s", field)
		}
		return q + ".*", nil
	}
	if groupFunc, _ := NormalizeGroupFunction(field); groupFunc != "" {
		return groupFunc, nil // colon-syntax: already validated + quoted
	}
	if quotedAggRegex.MatchString(field) {
		return field, nil // pre-quoted aggregate from the _groupby path
	}
	if !ident.IsValid(field) {
		return "", errors.Wrapf(ErrInvalidIdentifier, "%s", field)
	}
	q, _ := ident.Quote(field)
	return q, nil
}

// NormalizeGroupFunction normalize url params values to sql group functions
func NormalizeGroupFunction(paramValue string) (groupFuncSQL string, err error) {
	values := strings.Split(paramValue, ":")
	groupFunc := strings.ToUpper(values[0])
	switch groupFunc {
	case "SUM", "AVG", "MAX", "MIN", "STDDEV", "VARIANCE":
		// A bare aggregate keyword (no ":field") is not a group function; reject
		// it here so callers treat it as an ordinary field instead of panicking.
		if len(values) < 2 {
			err = errors.Wrapf(ErrInvalidGroupFn, "%s", groupFunc)
			return
		}
		// values[1] it's a field in table
		v := values[1]
		if v != "*" {
			if !ident.IsValid(v) {
				return "", ErrInvalidIdentifier
			}
			q, _ := ident.Quote(v)
			values[1] = q
		}
		groupFuncSQL = fmt.Sprintf(`%s(%s)`, groupFunc, values[1])
		if len(values) == 3 {
			alias := values[2]
			// alias must be a simple identifier (no dot)
			if !ident.IsValid(alias) || strings.Contains(alias, ".") {
				return "", ErrInvalidIdentifier
			}
			groupFuncSQL = fmt.Sprintf(`%s AS "%s"`, groupFuncSQL, alias)
		}
		return
	default:
		err = errors.Wrapf(ErrInvalidGroupFn, "%s", groupFunc)
		return
	}
}

// tableReference returns a quoted table identifier for SQL generation.
// With a database registry, the connection is already scoped to the physical
// database so only schema.table is qualified. Legacy mode uses database.schema.table.
func (adapter *postgres) tableReference(database, schema, table string) string {
	if adapter.cfg.HasDatabaseRegistry() {
		return fmt.Sprintf(`"%s"."%s"`, schema, table)
	}
	return fmt.Sprintf(`"%s"."%s"."%s"`, database, schema, table)
}

// SelectSQL generate select sql
func (adapter *postgres) SelectSQL(selectStr string, database string, schema string, table string) string {
	return fmt.Sprintf(`%s %s`, selectStr, adapter.tableReference(database, schema, table))
}

// InsertSQL generate insert sql
func (adapter *postgres) InsertSQL(database string, schema string, table string, names string, placeholders string) string {
	return fmt.Sprintf(`INSERT INTO %s(%s) VALUES%s`, adapter.tableReference(database, schema, table), names, placeholders)
}

// DeleteSQL generate delete sql
func (adapter *postgres) DeleteSQL(database string, schema string, table string) string {
	return fmt.Sprintf(`DELETE FROM %s`, adapter.tableReference(database, schema, table))
}

// UpdateSQL generate update sql
func (adapter *postgres) UpdateSQL(database string, schema string, table string, setSyntax string) string {
	return fmt.Sprintf(`UPDATE %s SET %s`, adapter.tableReference(database, schema, table), setSyntax)
}

// DatabaseWhere generates the catalog WHERE clause. Without a registry it is
// limited to the served databases so /databases does not list the whole host.
func (adapter *postgres) DatabaseWhere(requestWhere string) (whereSyntax string) {
	whereSyntax = statements.DatabasesWhere
	if served := adapter.servedDatabases(); served != nil {
		whereSyntax = fmt.Sprint(whereSyntax, " AND ", servedFilter(statements.FieldDatabaseName, served))
	}
	if requestWhere != "" {
		whereSyntax = fmt.Sprint(whereSyntax, " AND ", requestWhere)
	}
	return
}

// DatabaseOrderBy generate database order by
func (adapter *postgres) DatabaseOrderBy(order string, hasCount bool) (orderBy string) {
	if order != "" {
		orderBy = order
	} else if !hasCount {
		orderBy = fmt.Sprintf(statements.DatabasesOrderBy, statements.FieldDatabaseName)
	}
	return
}

// SchemaOrderBy generate schema order by
func (adapter *postgres) SchemaOrderBy(order string, hasCount bool) (orderBy string) {
	if order != "" {
		orderBy = order
	} else if !hasCount {
		orderBy = fmt.Sprintf(statements.SchemasOrderBy, statements.FieldSchemaName)
	}
	return
}

// TableClause generate table clause
func (adapter *postgres) TableClause() (query string) {
	query = statements.TablesSelect
	return
}

// TableWhere generate table where syntax
func (adapter *postgres) TableWhere(requestWhere string) (whereSyntax string) {
	whereSyntax = statements.TablesWhere
	if requestWhere != "" {
		whereSyntax = fmt.Sprint(whereSyntax, " AND ", requestWhere)
	}
	return
}

// TableOrderBy generate table order by
func (adapter *postgres) TableOrderBy(order string) (orderBy string) {
	if order != "" {
		orderBy = order
	} else {
		orderBy = statements.TablesOrderBy
	}
	return
}

// SchemaTablesClause generate schema tables clause
func (adapter *postgres) SchemaTablesClause() (query string) {
	query = statements.SchemaTablesSelect
	return
}

// SchemaTablesWhere generate schema tables where syntax
func (adapter *postgres) SchemaTablesWhere(requestWhere string) (whereSyntax string) {
	whereSyntax = statements.SchemaTablesWhere
	if requestWhere != "" {
		whereSyntax = fmt.Sprint(whereSyntax, " AND ", requestWhere)
	}
	return
}

// SchemaTablesOrderBy generate schema tables order by
func (adapter *postgres) SchemaTablesOrderBy(order string) (orderBy string) {
	if order != "" {
		orderBy = order
	} else {
		orderBy = statements.SchemaTablesOrderBy
	}
	return
}

// ShowTable shows table structure
func (adapter *postgres) ShowTable(schema, table string) adapters.Scanner {
	query := `SELECT table_schema, table_name, ordinal_position as position, column_name,data_type,
			  	CASE WHEN character_maximum_length is not null
					THEN character_maximum_length
					ELSE numeric_precision end as max_length,
			  	is_nullable,
			  	is_generated,
			  	is_updatable,
			  	column_default as default_value
			 FROM information_schema.columns
			 WHERE table_name=$1 AND table_schema=$2
			 ORDER BY table_schema, table_name, ordinal_position`
	return adapter.Query(query, table, schema)
}

// ShowTableCtx shows table structure
func (adapter *postgres) ShowTableCtx(ctx context.Context, schema, table string) adapters.Scanner {
	query := `SELECT table_schema, table_name, ordinal_position as position, column_name,data_type,
			  	CASE WHEN character_maximum_length is not null
					THEN character_maximum_length
					ELSE numeric_precision end as max_length,
			  	is_nullable,
			  	is_generated,
			  	is_updatable,
			  	column_default as default_value
			 FROM information_schema.columns
			 WHERE table_name=$1 AND table_schema=$2
			 ORDER BY table_schema, table_name, ordinal_position`
	return adapter.QueryCtx(ctx, query, table, schema)
}

// ShowColumnsCtx shows all user table structures in the current database.
func (adapter *postgres) ShowColumnsCtx(ctx context.Context) adapters.Scanner {
	query := `SELECT table_schema, table_name, ordinal_position as position, column_name,data_type,
			  	CASE WHEN character_maximum_length is not null
					THEN character_maximum_length
					ELSE numeric_precision end as max_length,
			  	is_nullable,
			  	is_generated,
			  	is_updatable,
			  	column_default as default_value
			 FROM information_schema.columns
			 WHERE table_schema NOT IN ('pg_catalog', 'information_schema')
			 ORDER BY table_schema, table_name, ordinal_position`
	return adapter.QueryCtx(ctx, query)
}

// GetDatabase returns the current DB name
func (adapter *postgres) GetDatabase() string {
	return adapter.conn.GetDatabase()
}

// dbFromCtx tries to get the DB from context adding it to the pool if not
// present, unless DB name is unset in the context - it will then fallback to
// the current DB has been set via `SetDatabase(...)`
func (adapter *postgres) dbFromCtx(ctx context.Context) (db *sqlx.DB, err error) {
	dbName, ok := ctx.Value(pctx.DBNameKey).(string)
	if ok {
		DB, err := adapter.conn.GetFromPool(dbName)
		if err == nil {
			return DB, err
		}
		return adapter.conn.AddDatabaseToPool(dbName)
	}
	return adapter.conn.Get()
}
