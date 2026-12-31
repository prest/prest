package sqlite

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/ncruces/go-sqlite3"

	"github.com/prest/prest/v2/adapters/sqlite/internal/catalog"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlerr"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlgen"
	"github.com/prest/prest/v2/keyset"
)

var errKeysetOrder = errors.New("keyset read does not describe its order")

func (a *Adapter) KeysetTable(ctx context.Context, ref keyset.Ref) (keyset.Table, error) {
	if table, ok := a.keys.Get(ref); ok {
		return table, nil
	}
	table, err := a.lookupKey(ctx, ref)
	if err != nil {
		return keyset.Table{}, sqlerr.Wrap(ctx, err)
	}
	a.keys.Put(ref, table)
	return table, nil
}

func (a *Adapter) KeysetSelect(read keyset.Read) (keyset.Statement, error) {
	if len(read.Order) == 0 || len(read.Columns) != len(read.Order) {
		return keyset.Statement{}, errKeysetOrder
	}
	selected, err := a.SelectFields(read.Fields)
	if err != nil {
		return keyset.Statement{}, err
	}
	if len(read.After) > 0 && len(read.After) != len(read.Order) {
		return keyset.Statement{}, keyset.ErrInvalid
	}
	bound, err := bindPosition(read.After)
	if err != nil {
		return keyset.Statement{}, err
	}
	terms := make([]keyset.Compare, len(read.Order))
	hidden := make([]string, len(read.Order))
	order := make([]string, len(read.Order))
	for i, term := range read.Order {
		column, err := sqlgen.QuoteIdent(read.Table + "." + term.Column)
		if err != nil {
			return keyset.Statement{}, err
		}
		terms[i] = keyset.Compare{Expr: column, Desc: term.Desc, Nullable: read.Columns[i].Nullable}
		hidden[i] = taggedValue(column)
		order[i] = column
		if term.Desc {
			order[i] += " DESC"
		}
	}
	values := slices.Clone(read.Values)
	var where []string
	if read.Where != "" {
		where = append(where, "("+read.Where+")")
	}
	if len(read.After) > 0 {
		for i, value := range read.After {
			terms[i].Null = value == nil
		}
		where = append(where, "("+keyset.After(terms, false, func(term int) string {
			values = append(values, bound[term])
			return a.Placeholder(len(values))
		})+")")
	}
	sql := strings.TrimSuffix(selected, " FROM") + ", " + strings.Join(hidden, ", ") +
		" FROM " + sqlgen.TableRef(read.Schema, read.Table)
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	sql += " ORDER BY " + strings.Join(order, ", ") + " " + read.Page
	return keyset.Statement{SQL: sql, Values: values, Hidden: len(hidden)}, nil
}

func (a *Adapter) KeysetStale(ref keyset.Ref, err error) bool {
	if err == nil || (!errors.Is(err, sqlite3.NOMEM) && !strings.HasPrefix(err.Error(), "no such column")) {
		return false
	}
	a.keys.Drop(ref)
	return true
}

func (a *Adapter) lookupKey(ctx context.Context, ref keyset.Ref) (keyset.Table, error) {
	db, err := a.dbFromCtx(ctx)
	if err != nil {
		return keyset.Table{}, err
	}
	rows, err := db.QueryContext(ctx, catalog.KeyColumns, ref.Table, ref.Schema)
	if err != nil {
		return keyset.Table{}, err
	}
	defer func() { _ = rows.Close() }()
	var (
		columns      []catalog.KeyColumn
		ddl          strings.Builder
		withoutRowID bool
	)
	for rows.Next() {
		var (
			column catalog.KeyColumn
			text   string
		)
		if err := rows.Scan(&column.Name, &column.Type, &column.KeyRank, &column.NotNull, &withoutRowID, &text); err != nil {
			return keyset.Table{}, err
		}
		ddl.WriteString(text)
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		return keyset.Table{}, err
	}
	return catalog.KeysetTable(ddl.String(), withoutRowID, columns), nil
}
