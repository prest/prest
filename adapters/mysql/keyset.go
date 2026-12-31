package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/prest/prest/v2/adapters/mysql/statements"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/keyset"
)

const (
	timestampSlack = 86400
	timestampMax   = 1<<31 - 1
)

var errKeysetRead = errors.New("keyset read does not match its table")

var permanentLookupErrors = map[uint16]bool{1044: true, 1142: true, 1143: true, 1146: true}

func (a *Adapter) KeysetTable(ctx context.Context, ref keyset.Ref) (keyset.Table, error) {
	if table, ok := a.keys.Get(ref); ok {
		return table, nil
	}
	db, err := a.dbFromCtx(ctx)
	if err != nil {
		return keyset.Table{}, err
	}
	table, err := a.lookupKeyset(ctx, db, ref)
	if number := mysqlErrorNumber(err); permanentLookupErrors[number] {
		slog.Warn("primary key lookup refused: paging this table by page number",
			"schema", ref.Schema, "table", ref.Table, "code", number)
		table, err = keyset.Table{}, nil
	}
	if err != nil {
		return keyset.Table{}, wrapDriver(err)
	}
	a.keys.Put(ref, table)
	return table, nil
}

func (a *Adapter) KeysetStale(ref keyset.Ref, err error) bool {
	number := mysqlErrorNumber(err)
	var refused *dberr.IntegrityError
	denied := errors.As(err, &refused) && refused.Kind == dberr.IntegrityPrivilege
	if number != 1054 && number != 1143 && !denied {
		return false
	}
	a.keys.Drop(ref)
	return true
}

func (a *Adapter) KeysetSelect(read keyset.Read) (keyset.Statement, error) {
	list, err := selectList(read.Fields)
	if err != nil {
		return keyset.Statement{}, err
	}
	schema, err := quoteSegment(read.Schema)
	if err != nil {
		return keyset.Statement{}, err
	}
	table, err := quoteSegment(read.Table)
	if err != nil {
		return keyset.Statement{}, err
	}
	columns, err := orderedColumns(table, read)
	if err != nil {
		return keyset.Statement{}, err
	}
	var conditions []string
	values := append([]any(nil), read.Values...)
	if read.Where != "" {
		conditions = append(conditions, "("+read.Where+")")
	}
	if len(read.After) > 0 {
		after, bound, err := afterPosition(columns, read.After)
		if err != nil {
			return keyset.Statement{}, err
		}
		conditions = append(conditions, after...)
		values = append(values, bound...)
	}
	order, kinds := make([]string, len(columns)), make([]string, len(columns))
	for i, column := range columns {
		list += fmt.Sprintf(", %s AS `prest:k%d`", column.kind.read(column.name), i+1)
		order[i], kinds[i] = column.name, read.Columns[i].Kind
		if column.desc {
			order[i] += " DESC"
		}
	}
	text := "SELECT " + list + " FROM " + schema + "." + table
	if len(conditions) > 0 {
		text += " WHERE " + strings.Join(conditions, " AND ")
	}
	return keyset.Statement{
		SQL:      text + " ORDER BY " + strings.Join(order, ", ") + " " + read.Page,
		Values:   values,
		Hidden:   len(columns),
		Position: strings.Join(kinds, ";"),
	}, nil
}

type orderedColumn struct {
	name           string
	kind           keyKind
	desc, nullable bool
}

func orderedColumns(table string, read keyset.Read) ([]orderedColumn, error) {
	if len(read.Order) == 0 || len(read.Columns) != len(read.Order) {
		return nil, errKeysetRead
	}
	columns := make([]orderedColumn, len(read.Order))
	for i, term := range read.Order {
		name, err := quoteSegment(term.Column)
		if err != nil {
			return nil, err
		}
		kind, ok := parseKeyKind(read.Columns[i].Kind)
		if !ok {
			return nil, errKeysetRead
		}
		columns[i] = orderedColumn{name: table + "." + name, kind: kind, desc: term.Desc, nullable: read.Columns[i].Nullable}
	}
	return columns, nil
}

func afterPosition(columns []orderedColumn, after keyset.Position) ([]string, []any, error) {
	if len(after) != len(columns) {
		return nil, nil, fmt.Errorf("%w: %d values for %d terms", keyset.ErrInvalid, len(after), len(columns))
	}
	terms := make([]keyset.Compare, len(columns))
	for i, column := range columns {
		if after[i] != nil && !column.kind.valid(*after[i]) {
			return nil, nil, fmt.Errorf("%w: a value does not fit its column", keyset.ErrInvalid)
		}
		terms[i] = keyset.Compare{
			Expr:     column.kind.compared(column.name),
			Desc:     column.desc,
			Nullable: column.nullable,
			Null:     after[i] == nil,
			NoFloor:  column.kind.base == kindTimestamp,
		}
	}
	var conditions []string
	var values []any
	if bound, seconds, ok := columns[0].timestampFloor(after[0]); ok {
		conditions, values = append(conditions, bound), append(values, seconds)
	}
	conditions = append(conditions, keyset.After(terms, false, func(term int) string {
		values = append(values, *after[term])
		return columns[term].kind.bound()
	}))
	return conditions, values, nil
}

func (c orderedColumn) timestampFloor(after *string) (string, int64, bool) {
	if c.kind.base != kindTimestamp || after == nil {
		return "", 0, false
	}
	seconds, _ := timestampSeconds(*after)
	operator, limit := " >= ", seconds-timestampSlack
	if c.desc {
		operator, limit = " <= ", seconds+timestampSlack
	}
	if limit < timestampSlack || limit > timestampMax || (c.desc && c.nullable) {
		return "", 0, false
	}
	return c.name + operator + "FROM_UNIXTIME(CAST(? AS SIGNED))", limit, true
}

func quoteSegment(name string) (string, error) {
	if strings.Contains(name, ".") {
		return "", fmt.Errorf("%w: %s", errInvalidIdentifier, name)
	}
	return quoteIdent(name)
}

func (a *Adapter) lookupKeyset(ctx context.Context, db queryer, ref keyset.Ref) (keyset.Table, error) {
	rows, err := a.execQuery(ctx, db, statements.KeysetColumns, ref.Schema, ref.Table, ref.Schema, ref.Table)
	if err != nil {
		return keyset.Table{}, err
	}
	defer rows.Close()
	table := keyset.Table{Columns: map[string]keyset.Column{}}
	for rows.Next() {
		var part int
		var name string
		var nullable sql.NullString
		var column catalogColumn
		if err := rows.Scan(&part, &name, &column.dataType, &column.columnType, &nullable, &column.length,
			&column.precision, &column.scale, &column.fraction, &column.charset, &column.sortlen, &column.sortLimit); err != nil {
			return keyset.Table{}, err
		}
		if part > 0 {
			table.Key = append(table.Key, name)
			continue
		}
		if _, err := quoteSegment(name); err != nil {
			continue
		}
		if kind, ok := column.kind(); ok {
			table.Columns[name] = keyset.Column{Kind: kind, Nullable: nullable.String != "NO"}
		}
	}
	if err := rows.Err(); err != nil {
		return keyset.Table{}, err
	}
	if len(table.Key) == 0 {
		return keyset.Table{}, nil
	}
	for _, name := range table.Key {
		if _, ok := table.Columns[name]; !ok {
			return keyset.Table{}, nil
		}
	}
	return table, nil
}

type hiddenKeys struct {
	kinds []keyKind
	last  []sql.NullString
	rows  int
	cut   bool
	whole bool
}

func newHiddenKeys(st keyset.Statement) *hiddenKeys {
	keys := &hiddenKeys{}
	for _, text := range strings.Split(st.Position, ";") {
		kind, _ := parseKeyKind(text)
		keys.kinds = append(keys.kinds, kind)
	}
	keys.last = make([]sql.NullString, len(keys.kinds))
	return keys
}

func (k *hiddenKeys) sortedWhole() *hiddenKeys {
	return &hiddenKeys{kinds: k.kinds, last: make([]sql.NullString, len(k.last)), whole: true}
}

func (k *hiddenKeys) pinSortLength(stmt string) string {
	limit := 0
	if k != nil {
		for _, kind := range k.kinds {
			switch {
			case kind.base != kindChar:
			case k.whole:
				limit = max(limit, kind.wholeSortLength())
			default:
				limit = max(limit, kind.precision)
			}
		}
	}
	if limit == 0 {
		return stmt
	}
	return fmt.Sprintf("SELECT /*+ SET_VAR(max_sort_length=%d) */", limit) + strings.TrimPrefix(stmt, "SELECT")
}

func (k *hiddenKeys) count() int {
	if k == nil {
		return 0
	}
	return len(k.kinds)
}

func (k *hiddenKeys) pointers() []any {
	if k == nil {
		return nil
	}
	pointers := make([]any, len(k.last))
	for i := range k.last {
		pointers[i] = &k.last[i]
	}
	return pointers
}

func (k *hiddenKeys) scanned() {
	if k == nil {
		return
	}
	if k.rows == 0 {
		k.cut = k.lastCut()
	}
	k.rows++
}

func (k *hiddenKeys) lastCut() bool {
	for i, kind := range k.kinds {
		if kind.marked() && k.last[i].Valid && strings.HasPrefix(k.last[i].String, markCut) {
			return true
		}
	}
	return false
}

func (k *hiddenKeys) sortWasCut() bool {
	return k != nil && !k.whole && k.rows > 0 && (k.cut || k.lastCut())
}

func (k *hiddenKeys) position() keyset.Position {
	if k.rows == 0 {
		return nil
	}
	position := make(keyset.Position, len(k.last))
	for i, value := range k.last {
		if !value.Valid {
			continue
		}
		text, ok := k.kinds[i].unmarked(value.String)
		if !ok || !k.kinds[i].valid(text) {
			return nil
		}
		position[i] = &text
	}
	return position
}
