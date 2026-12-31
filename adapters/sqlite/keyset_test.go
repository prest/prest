package sqlite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ncruces/go-sqlite3"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/sqlite/internal/catalog"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlerr"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/keyset"
	"github.com/prest/prest/v2/rowbudget"
)

var itemsRef = keyset.Ref{Database: "shop", Schema: "main", Table: "items"}

func str(s string) *string { return &s }

func itemsRead(after keyset.Position, terms ...keyset.Term) keyset.Read {
	columns := map[string]keyset.Column{
		"id":   {Kind: "INTEGER"},
		"rank": {Kind: "NUMERIC", Nullable: true},
	}
	read := keyset.Read{
		Ref: itemsRef, Fields: []string{"name"}, Order: terms, After: after, Page: "LIMIT 2 OFFSET 0",
	}
	for _, term := range terms {
		read.Columns = append(read.Columns, columns[term.Column])
	}
	return read
}

func hidden(column string) string {
	c := `"items"."` + column + `"`
	return `CASE WHEN typeof(` + c + `) NOT IN ('text', 'blob') THEN ` + c + ` WHEN octet_length(` + c + `) > 2048 THEN ''` +
		` WHEN typeof(` + c + `) = 'text' THEN 't' || ` + c + ` ELSE 'b' || hex(` + c + `) END`
}

func TestSQLiteKeysetSelectSQL(t *testing.T) {
	t.Parallel()
	id, rank, rankDesc := keyset.Term{Column: "id"}, keyset.Term{Column: "rank"}, keyset.Term{Column: "rank", Desc: true}
	filtered := itemsRead(keyset.Position{str("t:x"), str("i:7")}, rank, id)
	filtered.Where, filtered.Values = `"name" = ? OR "name" = ?`, []any{"a", "b"}
	filtered.Page = "LIMIT 2 OFFSET 5"
	star := itemsRead(nil, id)
	star.Fields = []string{"*"}
	onlyWhere := itemsRead(nil, id)
	onlyWhere.Where, onlyWhere.Values = `"name" = ?`, []any{"a"}
	keyWithoutNull := `SELECT "name", ` + hidden("rank") + `, ` + hidden("id") + ` FROM "main"."items"`

	tests := map[string]struct {
		read   keyset.Read
		sql    string
		values []any
	}{
		"first page": {
			read: itemsRead(nil, id),
			sql:  `SELECT "name", ` + hidden("id") + ` FROM "main"."items" ORDER BY "items"."id" LIMIT 2 OFFSET 0`,
		},
		"every column": {
			read: star,
			sql:  `SELECT *, ` + hidden("id") + ` FROM "main"."items" ORDER BY "items"."id" LIMIT 2 OFFSET 0`,
		},
		"a filter on the first page": {
			read:   onlyWhere,
			sql:    `SELECT "name", ` + hidden("id") + ` FROM "main"."items" WHERE ("name" = ?) ORDER BY "items"."id" LIMIT 2 OFFSET 0`,
			values: []any{"a"},
		},
		"a filter and a cursor bind in text order": {
			read: filtered,
			sql: keyWithoutNull + ` WHERE ("name" = ? OR "name" = ?) AND (("items"."rank" >= ? AND ("items"."rank" > ? OR ("items"."rank" = ? AND "items"."id" > ?))))` +
				` ORDER BY "items"."rank", "items"."id" LIMIT 2 OFFSET 5`,
			values: []any{"a", "b", "x", "x", "x", int64(7)},
		},
		"NULLs come last in a descending order": {
			read: itemsRead(keyset.Position{str("r:1.5"), str("i:7")}, rankDesc, id),
			sql: keyWithoutNull + ` WHERE ((("items"."rank" < ? OR "items"."rank" IS NULL) OR ("items"."rank" = ? AND "items"."id" > ?)))` +
				` ORDER BY "items"."rank" DESC, "items"."id" LIMIT 2 OFFSET 0`,
			values: []any{1.5, 1.5, int64(7)},
		},
		"a NULL position binds nothing": {
			read: itemsRead(keyset.Position{nil, str("i:7")}, rank, id),
			sql: keyWithoutNull + ` WHERE (("items"."rank" IS NOT NULL OR ("items"."rank" IS NULL AND "items"."id" > ?)))` +
				` ORDER BY "items"."rank", "items"."id" LIMIT 2 OFFSET 0`,
			values: []any{int64(7)},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, err := New(testCfg()).(*Adapter).KeysetSelect(tc.read)
			require.NoError(t, err)
			require.Equal(t, tc.sql, st.SQL)
			require.Equal(t, tc.values, st.Values)
			require.Equal(t, len(tc.read.Order), st.Hidden)
			require.True(t, strings.HasSuffix(st.SQL, " "+tc.read.Page))
			require.Equal(t, len(tc.values), strings.Count(st.SQL, "?"))
		})
	}
}

func TestSQLiteKeysetSelectLeavesTheRequestValuesAlone(t *testing.T) {
	t.Parallel()
	read := itemsRead(keyset.Position{str("i:7")}, keyset.Term{Column: "id"})
	backing := []any{"a", "untouched", "untouched"}
	read.Where, read.Values = `"name" = ?`, backing[:1]
	_, err := New(testCfg()).(*Adapter).KeysetSelect(read)
	require.NoError(t, err)
	require.Equal(t, []any{"a", "untouched", "untouched"}, backing)
}

func TestSQLiteKeysetSelectRefuses(t *testing.T) {
	t.Parallel()
	id := keyset.Term{Column: "id"}
	noFields := itemsRead(nil, id)
	noFields.Fields = nil
	noColumns := itemsRead(nil, id)
	noColumns.Columns = nil
	tests := map[string]struct {
		read    keyset.Read
		invalid bool
	}{
		"no field":                      {read: noFields},
		"no column description":         {read: noColumns},
		"no order":                      {read: itemsRead(nil)},
		"a column that is not a name":   {read: itemsRead(nil, keyset.Term{Column: `id" --`})},
		"a position of another length":  {read: itemsRead(keyset.Position{str("i:1"), str("i:2")}, id), invalid: true},
		"a position that does not read": {read: itemsRead(keyset.Position{str("i:x")}, id), invalid: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, err := New(testCfg()).(*Adapter).KeysetSelect(tc.read)
			require.Error(t, err)
			require.Equal(t, tc.invalid, errors.Is(err, keyset.ErrInvalid))
			require.Zero(t, st)
		})
	}
}

func TestSQLiteKeysetValues(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		read any
		text string
		bind any
	}{
		"small integer":                 {int64(-5), "i:-5", int64(-5)},
		"integer above 2^53":            {int64(1<<53 + 1), "i:9007199254740993", int64(1<<53 + 1)},
		"smallest integer":              {int64(math.MinInt64), "i:-9223372036854775808", int64(math.MinInt64)},
		"real":                          {0.1, "r:0.1", 0.1},
		"whole real stays a real":       {2.0, "r:2", 2.0},
		"large real":                    {math.MaxFloat64, "r:1.7976931348623157e+308", math.MaxFloat64},
		"infinity":                      {math.Inf(-1), "r:-Inf", math.Inf(-1)},
		"text":                          {"tabc", "t:abc", "abc"},
		"empty text":                    {"t", "t:", ""},
		"text like a time":              {"t2024-03-02T10:20:30Z", "t:2024-03-02T10:20:30Z", "2024-03-02T10:20:30Z"},
		"text like a tag, and NUL byte": {"tb:\x00é", "t:b:\x00é", "b:\x00é"},
		"blob":                          {"b00FF", "b:00FF", []byte{0x00, 0xff}},
		"empty blob is not NULL":        {"b", "b:", []byte{}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			position := positionOf([]any{tc.read})
			require.Equal(t, keyset.Position{&tc.text}, position)
			bound, err := bindPosition(position)
			require.NoError(t, err)
			require.Equal(t, []any{tc.bind}, bound)
		})
	}
	require.Equal(t, keyset.Position{nil, str("i:1")}, positionOf([]any{nil, int64(1)}), "NULL is an element, not a missing position")
}

// A nil element means SQL NULL, so one value that cannot be written must drop
// the whole position: as an element it would make the walk lose rows.
func TestSQLiteUnwritableValueGivesNoPosition(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]any{
		"text that is not UTF-8":     "t\xffabc",
		"cut multi-byte text":        "tab\xc3",
		"untagged text":              "x",
		"a value too long to be one": "",
		"another type":               true,
		"not a number":               math.NaN(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Nil(t, positionOf([]any{value, int64(1)}))
			require.Nil(t, positionOf([]any{int64(1), value}))
		})
	}
	require.Nil(t, positionOf(nil))
}

func TestSQLiteBadPositionIsInvalid(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"", "i", "7", "x:1", "I:1", "i:", "i:+7", "i:07", "i:-0", "i: 7", "i:7.0", "i:0x7", "i:9223372036854775808",
		"r:", "r:NaN", "r:0x1p-2", "r:1.50", "r:1e999", "r:Infinity", "r:inf", "r:1_0",
		"b:0", "b:zz", "b:ff", "t:\xff",
	} {
		t.Run(fmt.Sprintf("%q", text), func(t *testing.T) {
			t.Parallel()
			bound, err := bindPosition(keyset.Position{nil, &text})
			require.ErrorIs(t, err, keyset.ErrInvalid)
			require.Nil(t, bound)
		})
	}
}

func keyRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"name", "type", "pk", "notnull", "wr", "sql"})
}

func TestSQLiteKeysetTable(t *testing.T) {
	a, mock := withMock(t)
	now := time.Unix(1000, 0)
	a.keys = keyset.NewCache(func() time.Time { return now })
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	expect := func() *sqlmock.ExpectedQuery {
		return mock.ExpectQuery(catalog.KeyColumns).WithArgs("items", "main")
	}
	want := keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{
		"id": {Kind: "INTEGER"}, "name": {Kind: "TEXT", Nullable: true},
	}}
	rows := func() *sqlmock.Rows {
		return keyRows().
			AddRow("id", "INTEGER", 1, 0, 0, "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT)").
			AddRow("name", "TEXT", 0, 0, 0, "")
	}

	// A failed lookup is mapped and not remembered: the next call asks again.
	expect().WillReturnError(sqlite3.BUSY)
	got, err := a.KeysetTable(ctx, itemsRef)
	require.ErrorIs(t, err, dberr.ErrUnavailable)
	require.Zero(t, got)

	expect().WillReturnRows(rows())
	for range 2 {
		got, err = a.KeysetTable(ctx, itemsRef)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}

	now = now.Add(time.Minute)
	expect().WillReturnRows(rows())
	_, err = a.KeysetTable(ctx, itemsRef)
	require.NoError(t, err)

	require.True(t, a.KeysetStale(itemsRef, errors.New("no such column: items.name")))
	expect().WillReturnRows(rows())
	_, err = a.KeysetTable(ctx, itemsRef)
	require.NoError(t, err)
}

func TestSQLiteKeysetTableWithoutKeyIsRemembered(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectQuery(catalog.KeyColumns).WithArgs("items", "main").WillReturnRows(keyRows())
	for range 2 {
		got, err := a.KeysetTable(context.Background(), itemsRef)
		require.NoError(t, err)
		require.Zero(t, got)
	}
}

func TestSQLiteKeysetTableErrors(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectQuery(catalog.KeyColumns).WithArgs("items", "main").
		WillReturnRows(keyRows().AddRow("id", "INTEGER", "one", 0, 0, ""))
	_, err := a.KeysetTable(context.Background(), itemsRef)
	require.Error(t, err)

	mock.ExpectQuery(catalog.KeyColumns).WithArgs("items", "main").
		WillReturnRows(keyRows().AddRow("id", "INTEGER", 1, 0, 0, "").RowError(0, sqlite3.IOERR))
	_, err = a.KeysetTable(context.Background(), itemsRef)
	require.ErrorIs(t, err, dberr.ErrUnavailable)

	closed := New(testCfg()).(*Adapter)
	closed.cfg.SQLitePath = t.TempDir() + "/missing.db"
	_, err = closed.KeysetTable(context.Background(), itemsRef)
	require.Error(t, err)
}

func TestSQLiteKeysetStale(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)
	tests := map[string]struct {
		err  error
		want bool
	}{
		"a missing column":  {errors.New("no such column: items.gone"), true},
		"no error":          {nil, false},
		"out of memory":     {sqlerr.Wrap(context.Background(), sqlite3.NOMEM), true},
		"a missing table":   {fmt.Errorf("%w: no such table: main.items", dberr.ErrRelationNotFound), false},
		"an outage":         {dberr.ErrUnavailable, false},
		"too many rows":     {dberr.ErrTooManyRows, false},
		"a value like that": {errors.New("malformed JSON: no such column"), false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, a.KeysetStale(itemsRef, tc.err))
		})
	}
}

func keysetCtx(t *testing.T, a *Adapter, budget int) (context.Context, *rowbudget.Budget, *rowbudget.Truncation, keyset.Statement) {
	t.Helper()
	reader, ok := adapters.Adapter(a).(adapters.KeysetReader)
	require.True(t, ok)
	st, err := reader.KeysetSelect(itemsRead(nil, keyset.Term{Column: "rank"}, keyset.Term{Column: "id"}))
	require.NoError(t, err)
	ctx, b, truncation := truncatedCtx(budget)
	truncation.Expect(st)
	return ctx, b, truncation, st
}

func TestSQLiteKeysetQuery(t *testing.T) {
	tests := map[string]struct {
		budget    int
		rows      [][3]any
		body      string
		last      keyset.Position
		hit       bool
		tooMany   bool
		remaining int
	}{
		"a value too long to be a position gives none": {
			budget: 10,
			rows:   [][3]any{{"a", "tx", int64(1)}, {"b", "", int64(2)}, {"c", nil, int64(3)}},
			body:   `[{"name":"a"},{"name":"b"}]`, hit: true, remaining: 8,
		},
		"another row gives the last returned one": {
			budget: 10,
			rows:   [][3]any{{"a", "tx", int64(1)}, {"b", 1.5, int64(2)}, {"c", nil, int64(3)}},
			body:   `[{"name":"a"},{"name":"b"}]`, last: keyset.Position{str("r:1.5"), str("i:2")}, hit: true, remaining: 8,
		},
		"a full last page has no hit": {
			budget: 10,
			rows:   [][3]any{{"a", nil, int64(1)}, {"b", nil, int64(2)}},
			body:   `[{"name":"a"},{"name":"b"}]`, last: keyset.Position{nil, str("i:2")}, remaining: 8,
		},
		"a value that cannot be written gives no position": {
			budget: 10,
			rows:   [][3]any{{"a", "tx", int64(1)}, {"b", "t\xff", int64(2)}, {"c", nil, int64(3)}},
			body:   `[{"name":"a"},{"name":"b"}]`, hit: true, remaining: 8,
		},
		"an empty page": {budget: 10, body: `[]`, remaining: 10},
		"a partly spent budget still refuses": {
			budget: 1, rows: [][3]any{{"a", nil, int64(1)}, {"b", nil, int64(2)}}, tooMany: true, remaining: 1,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			a, mock := withMock(t)
			a.cfg.HTTPMaxRows = 10
			ctx, budget, truncation, st := keysetCtx(t, a, tc.budget)
			rows := sqlmock.NewRows([]string{"name", "h1", "name"})
			for _, row := range tc.rows {
				rows.AddRow(row[0], row[1], row[2])
			}
			mock.ExpectBegin()
			mock.ExpectQuery(strings.Replace(st.SQL, "LIMIT 2 ", "LIMIT 3 ", 1)).WillReturnRows(rows)
			mock.ExpectRollback()

			sc := a.QueryCtx(ctx, st.SQL, st.Values...)

			if tc.tooMany {
				require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
			} else {
				require.NoError(t, sc.Err())
				require.Equal(t, tc.body, string(sc.Bytes()))
			}
			require.Equal(t, tc.last, truncation.Last())
			require.Equal(t, tc.hit, truncation.Hit())
			require.Equal(t, tc.remaining, budget.Remaining())
		})
	}
}

func TestSQLiteKeysetQueryLeavesOtherStatementsAlone(t *testing.T) {
	a, mock := withMock(t)
	ctx, _, truncation, _ := keysetCtx(t, a, 10)
	earlier := keyset.Position{nil, str("i:9")}
	truncation.Keep(earlier)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT a, b, c FROM t LIMIT 3 OFFSET 0").
		WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c"}).AddRow(1, 2, 3))
	mock.ExpectRollback()
	sc := a.QueryCtx(ctx, "SELECT a, b, c FROM t LIMIT 2 OFFSET 0")
	require.NoError(t, sc.Err())
	require.Equal(t, `[{"a":1,"b":2,"c":3}]`, string(sc.Bytes()))
	require.Equal(t, earlier, truncation.Last())
}

func TestSQLiteKeysetQueryError(t *testing.T) {
	a, mock := withMock(t)
	a.cfg.HTTPMaxRows = 10
	ctx, budget, truncation, st := keysetCtx(t, a, 10)
	mock.ExpectBegin()
	mock.ExpectQuery(strings.Replace(st.SQL, "LIMIT 2 ", "LIMIT 3 ", 1)).WillReturnError(sqlite3.BUSY)
	mock.ExpectRollback()
	require.ErrorIs(t, a.QueryCtx(ctx, st.SQL).Err(), dberr.ErrUnavailable)
	require.Nil(t, truncation.Last())
	require.Equal(t, 10, budget.Remaining())
}
