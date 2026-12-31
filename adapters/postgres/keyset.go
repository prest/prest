package postgres

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lib/pq"

	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/keyset"
)

const keysetColumns = `SELECT a.attname,
	CASE WHEN (d.typtype = 'e' OR t.typcollation <> 0) AND current_setting('server_encoding') = 'SQL_ASCII' THEN ''
		WHEN d.typtype = 'e' THEN 'enum'
		WHEN t.typtype = 'b' AND t.typnamespace = 'pg_catalog'::regnamespace THEN t.typname
		ELSE '' END AS kind,
	NOT (a.attnotnull AND NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_constraint x
		WHERE x.conrelid = a.attrelid AND x.contype = 'n' AND NOT x.convalidated AND a.attnum = ANY(x.conkey))) AS nullable,
	has_column_privilege(c.oid, a.attnum, 'SELECT') AS readable,
	coalesce(k.ord, 0) AS key_order,
	(c.relkind = 'p' OR %[1]s) AS unordered
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
JOIN pg_catalog.pg_index i ON i.indrelid = c.oid AND i.indisprimary AND i.indisvalid AND i.indimmediate
JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
JOIN pg_catalog.pg_type d ON d.oid = a.atttypid
JOIN pg_catalog.pg_type t ON t.oid = CASE WHEN d.typtype = 'd' THEN d.typbasetype ELSE d.oid END
LEFT JOIN LATERAL unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
	ON k.attnum = a.attnum AND k.ord <= i.indnkeyatts
WHERE n.nspname = $1 AND c.relname = $2
	AND (c.relkind = 'p' OR (c.relkind = 'r' AND (NOT c.relhassubclass OR %[1]s)))
ORDER BY key_order, a.attnum`

const isHypertable = `EXISTS (SELECT 1 FROM timescaledb_information.hypertables h ` +
	`WHERE h.hypertable_schema = n.nspname AND h.hypertable_name = c.relname)`

const (
	datePattern  = `\d{4,}-\d{2}-\d{2}`
	clockPattern = `\d{2}:\d{2}:\d{2}(\.\d{1,6})?`
	zonePattern  = `[+-]\d{2}(:\d{2}){0,2}`
)

var errKeysetRead = errors.New("keyset read needs an order with one column description per term")

var keysetKinds = map[string]func(string) bool{
	"int2":        fitsSigned(16),
	"int4":        fitsSigned(32),
	"int8":        fitsSigned(64),
	"oid":         fitsOID,
	"numeric":     fitsPattern(`NaN|-?Infinity|-?\d+(\.\d+)?`),
	"text":        fitsAny,
	"varchar":     fitsAny,
	"bpchar":      fitsAny,
	"enum":        fitsAny,
	"bytea":       fitsPattern(`([0-9a-f]{2})*`),
	"uuid":        fitsPattern(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`),
	"bool":        fitsPattern(`true|false`),
	"date":        fitsPattern(`-?infinity|` + datePattern + `( BC)?`),
	"time":        fitsPattern(clockPattern),
	"timestamp":   fitsPattern(`-?infinity|` + datePattern + ` ` + clockPattern + `( BC)?`),
	"timestamptz": fitsPattern(`-?infinity|` + datePattern + ` ` + clockPattern + zonePattern + `( BC)?`),
	"inet":        fitsPattern(`[0-9a-f:.]+/\d{1,3}`),
}

func WithHypertables() Option {
	return func(p *postgres) { p.hypertables = true }
}

func (adapter *postgres) KeysetTable(ctx context.Context, ref keyset.Ref) (keyset.Table, error) {
	if table, ok := adapter.keys.Get(ref); ok {
		return table, nil
	}
	var pqErr *pq.Error
	table, err := adapter.lookupKey(ctx, ref, adapter.hypertables)
	if adapter.hypertables && errors.As(err, &pqErr) && pqErr.Code == "42P01" {
		table, err = adapter.lookupKey(ctx, ref, false)
	}
	if err != nil {
		if !errors.As(err, &pqErr) || pqErr.Code.Class() != "42" {
			return keyset.Table{}, err
		}
		logErr(slog.LevelWarn, "key lookup refused, reads get page links", err)
	}
	adapter.keys.Put(ref, table)
	return table, nil
}

func (adapter *postgres) lookupKey(ctx context.Context, ref keyset.Ref, hypertables bool) (keyset.Table, error) {
	db, err := adapter.dbFromCtx(ctx)
	if err != nil {
		return keyset.Table{}, err
	}
	rows, err := db.QueryContext(ctx, keysetLookupSQL(hypertables), ref.Schema, ref.Table)
	if err != nil {
		return keyset.Table{}, err
	}
	defer func() { _ = rows.Close() }()
	table := keyset.Table{Columns: map[string]keyset.Column{}}
	for rows.Next() {
		var name string
		var column keyset.Column
		var readable bool
		var keyOrder int
		if err := rows.Scan(&name, &column.Kind, &column.Nullable, &readable, &keyOrder, &table.Unordered); err != nil {
			return keyset.Table{}, err
		}
		if keyOrder > 0 {
			table.Key = append(table.Key, name)
		}
		if _, listed := keysetKinds[column.Kind]; listed && readable {
			table.Columns[name] = column
		}
	}
	if err := rows.Err(); err != nil {
		return keyset.Table{}, err
	}
	return table, nil
}

func keysetLookupSQL(hypertables bool) string {
	hypertable := "false"
	if hypertables {
		hypertable = isHypertable
	}
	return fmt.Sprintf(keysetColumns, hypertable)
}

func (adapter *postgres) KeysetStale(ref keyset.Ref, err error) bool {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || (pqErr.Code != "42703" && pqErr.Code != "42501") {
		return false
	}
	adapter.keys.Drop(ref)
	return true
}

func (adapter *postgres) KeysetSelect(read keyset.Read) (keyset.Statement, error) {
	if len(read.Order) == 0 || len(read.Columns) != len(read.Order) {
		return keyset.Statement{}, errKeysetRead
	}
	columns, row, err := keysetProjection(read)
	if err != nil {
		return keyset.Statement{}, err
	}
	after, values, err := keysetAfter(read)
	if err != nil {
		return keyset.Statement{}, err
	}
	var where []string
	if read.Where != "" {
		where = append(where, "("+read.Where+")")
	}
	if after != "" {
		where = append(where, after)
	}
	var query strings.Builder
	fmt.Fprintf(&query, "SELECT %s FROM %s", columns, adapter.tableReference(read.Database, read.Schema, read.Table))
	if len(where) > 0 {
		fmt.Fprintf(&query, " WHERE %s", strings.Join(where, " AND "))
	}
	order := make([]string, len(read.Order))
	for i, term := range read.Order {
		order[i] = keysetColumn(read.Table, term.Column)
		if term.Desc {
			order[i] += " DESC"
		}
	}
	fmt.Fprintf(&query, " ORDER BY %s %s", strings.Join(order, ", "), read.Page)
	return keyset.Statement{
		SQL:      query.String(),
		Values:   values,
		Row:      row,
		Position: keysetPositionSQL(read),
	}, nil
}

func keysetPositionSQL(read keyset.Read) string {
	var texts, sizes []string
	for i, term := range read.Order {
		kind := read.Columns[i].Kind
		texts = append(texts, keysetReadText(kind, term.Column))
		if slices.Contains([]string{"text", "varchar", "bpchar", "bytea"}, kind) {
			sizes = append(sizes, "octet_length(c."+pq.QuoteIdentifier(term.Column)+")")
		}
	}
	position := "ARRAY[" + strings.Join(texts, ",") + "]::text[]"
	if len(sizes) == 0 {
		return position
	}
	return fmt.Sprintf("CASE WHEN coalesce(greatest(%s), 0) <= %d THEN %s END", strings.Join(sizes, ","), keyset.MaxCursor, position)
}

func keysetProjection(read keyset.Read) (columns, row string, err error) {
	if len(read.Fields) == 0 {
		return "", "", ErrMustSelectOneField
	}
	if len(read.Fields) == 1 && read.Fields[0] == "*" {
		return "*", "c.*", nil
	}
	var page, list []string
	for _, field := range read.Fields {
		if !ident.IsValid(field) || strings.Contains(field, ".") {
			return "", "", fmt.Errorf("%w: %s", ErrInvalidIdentifier, field)
		}
		quoted := pq.QuoteIdentifier(field)
		list = append(list, "c."+quoted)
		if !slices.Contains(page, quoted) {
			page = append(page, quoted)
		}
	}
	for _, term := range read.Order {
		if quoted := pq.QuoteIdentifier(term.Column); !slices.Contains(page, quoted) {
			page = append(page, quoted)
		}
	}
	row = `(SELECT "prest:row" FROM (SELECT ` + strings.Join(list, ",") + `) AS "prest:row")`
	return strings.Join(page, ","), row, nil
}

func keysetAfter(read keyset.Read) (string, []any, error) {
	values := slices.Clone(read.Values)
	if len(read.After) == 0 {
		return "", values, nil
	}
	if len(read.After) != len(read.Order) {
		return "", nil, keyset.ErrInvalid
	}
	terms, bound := make([]keyset.Compare, len(read.Order)), make([]any, len(read.Order))
	for i, term := range read.Order {
		value := read.After[i]
		if value != nil {
			var err error
			if bound[i], err = keysetArgument(read.Columns[i].Kind, *value); err != nil {
				return "", nil, err
			}
		}
		terms[i] = keyset.Compare{
			Expr:     keysetColumn(read.Table, term.Column),
			Desc:     term.Desc,
			Nullable: read.Columns[i].Nullable,
			Null:     value == nil,
		}
	}
	after := keyset.After(terms, true, func(term int) string {
		values = append(values, bound[term])
		return "$" + strconv.Itoa(len(values))
	})
	return after, values, nil
}

func keysetColumn(table, column string) string {
	return pq.QuoteIdentifier(table) + "." + pq.QuoteIdentifier(column)
}

func keysetReadText(kind, column string) string {
	quoted := "c." + pq.QuoteIdentifier(column)
	if kind == "bytea" {
		return "encode(" + quoted + ", 'hex')"
	}
	return quoted + "::text"
}

func keysetArgument(kind, value string) (any, error) {
	if !keysetFits(kind, value) {
		return nil, keyset.ErrInvalid
	}
	if kind == "bytea" {
		return hex.DecodeString(value)
	}
	return value, nil
}

func keysetBudgetedSQL(aggType, SQL string, nParams int, st keyset.Statement) string {
	return fmt.Sprintf("WITH prest_capped AS (SELECT * FROM (%s\n) s LIMIT $%d) "+
		"SELECT (SELECT %s(%s) FROM (SELECT * FROM prest_capped LIMIT $%[5]d) c), "+
		"(SELECT count(*) FROM prest_capped), "+
		"(SELECT %[6]s FROM prest_capped c OFFSET greatest($%[5]d::bigint - 1, 0) LIMIT 1)",
		SQL, nParams+1, aggType, st.Row, nParams+2, st.Position)
}

func keysetPosition(values []sql.NullString) keyset.Position {
	var position keyset.Position
	for _, value := range values {
		switch {
		case !value.Valid:
			position = append(position, nil)
		case !utf8.ValidString(value.String):
			return nil
		default:
			position = append(position, &value.String)
		}
	}
	return position
}

func keysetFits(kind, value string) bool {
	fits, listed := keysetKinds[kind]
	return listed && fitsAny(value) && fits(value)
}

func fitsAny(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func fitsSigned(bits int) func(string) bool {
	return func(value string) bool {
		_, err := strconv.ParseInt(value, 10, bits)
		return err == nil
	}
}

func fitsOID(value string) bool {
	_, err := strconv.ParseUint(value, 10, 32)
	return err == nil
}

func fitsPattern(pattern string) func(string) bool {
	return regexp.MustCompile(`^(?:` + pattern + `)$`).MatchString
}
