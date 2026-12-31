package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/keyset"
	"github.com/prest/prest/v2/rowbudget"
)

const keysetClause = "LIMIT 3 OFFSET 0"

var (
	keysetRef      = keyset.Ref{Database: "db", Schema: "public", Table: "users"}
	keysetNotNull  = keyset.Column{Kind: "int4"}
	keysetNullable = keyset.Column{Kind: "int4", Nullable: true}
)

func keysetText(s string) *string { return &s }

type keysetReadCase struct {
	read      keyset.Read
	wantSQL   string
	wantArgs  []any
	wantRow   string
	wantAfter string
}

func keysetReads() map[string]keysetReadCase {
	const everyRow = "c.*"
	byID, idColumn := []keyset.Term{{Column: "id"}}, []keyset.Column{keysetNotNull}
	byAge := []keyset.Term{{Column: "age"}, {Column: "id"}}
	return map[string]keysetReadCase{
		"every column by key": {
			read:      keyset.Read{Fields: []string{"*"}, Order: byID, Columns: idColumn, Page: keysetClause},
			wantSQL:   `SELECT * FROM "db"."public"."users" ORDER BY "users"."id" LIMIT 3 OFFSET 0`,
			wantRow:   everyRow,
			wantAfter: `ARRAY[c."id"::text]::text[]`,
		},
		"a list keeps its duplicates outside and adds the order columns": {
			read: keyset.Read{Fields: []string{"name", "age", "name"}, Order: []keyset.Term{{Column: "age", Desc: true}, {Column: "id"}},
				Columns: []keyset.Column{keysetNullable, keysetNotNull}, Page: keysetClause},
			wantSQL:   `SELECT "name","age","id" FROM "db"."public"."users" ORDER BY "users"."age" DESC, "users"."id" LIMIT 3 OFFSET 0`,
			wantRow:   `(SELECT "prest:row" FROM (SELECT c."name",c."age",c."name") AS "prest:row")`,
			wantAfter: `ARRAY[c."age"::text,c."id"::text]::text[]`,
		},
		"a filter is in parentheses and keeps its arguments": {
			read: keyset.Read{Fields: []string{"id"}, Where: `"a" = $1 OR "b" = $2`, Values: []any{"x", 7},
				Order: byID, Columns: idColumn, Page: keysetClause},
			wantSQL:   `SELECT "id" FROM "db"."public"."users" WHERE ("a" = $1 OR "b" = $2) ORDER BY "users"."id" LIMIT 3 OFFSET 0`,
			wantArgs:  []any{"x", 7},
			wantRow:   `(SELECT "prest:row" FROM (SELECT c."id") AS "prest:row")`,
			wantAfter: `ARRAY[c."id"::text]::text[]`,
		},
		"a cursor binds its values again at each use, after the filter": {
			read: keyset.Read{Fields: []string{"*"}, Where: `"a" = $1`, Values: []any{"x"},
				Order: []keyset.Term{{Column: "age", Desc: true}, {Column: "id"}}, Columns: []keyset.Column{keysetNotNull, keysetNotNull},
				After: keyset.Position{keysetText("30"), keysetText("7")}, Page: keysetClause},
			wantSQL: `SELECT * FROM "db"."public"."users" WHERE ("a" = $1) AND ` +
				`("users"."age" <= $2 AND ("users"."age" < $3 OR ("users"."age" = $4 AND "users"."id" > $5)))` +
				` ORDER BY "users"."age" DESC, "users"."id" LIMIT 3 OFFSET 0`,
			wantArgs:  []any{"x", "30", "30", "30", "7"},
			wantRow:   everyRow,
			wantAfter: `ARRAY[c."age"::text,c."id"::text]::text[]`,
		},
		"a nullable first column gets no floor": {
			read: keyset.Read{Fields: []string{"*"}, Order: byAge, Columns: []keyset.Column{keysetNullable, keysetNotNull},
				After: keyset.Position{keysetText("30"), keysetText("7")}, Page: keysetClause},
			wantSQL: `SELECT * FROM "db"."public"."users" WHERE ` +
				`(("users"."age" > $1 OR "users"."age" IS NULL) OR ("users"."age" = $2 AND "users"."id" > $3))` +
				` ORDER BY "users"."age", "users"."id" LIMIT 3 OFFSET 0`,
			wantArgs:  []any{"30", "30", "7"},
			wantRow:   everyRow,
			wantAfter: `ARRAY[c."age"::text,c."id"::text]::text[]`,
		},
		"a NULL position binds nothing": {
			read: keyset.Read{Fields: []string{"*"}, Order: byAge, Columns: []keyset.Column{keysetNullable, keysetNotNull},
				After: keyset.Position{nil, keysetText("7")}, Page: keysetClause},
			wantSQL: `SELECT * FROM "db"."public"."users" WHERE ("users"."age" IS NULL AND "users"."id" > $1)` +
				` ORDER BY "users"."age", "users"."id" LIMIT 3 OFFSET 0`,
			wantArgs:  []any{"7"},
			wantRow:   everyRow,
			wantAfter: `ARRAY[c."age"::text,c."id"::text]::text[]`,
		},
		"a skip is the offset of the page clause": {
			read: keyset.Read{Fields: []string{"*"}, Order: byID, Columns: idColumn,
				After: keyset.Position{keysetText("7")}, Page: "LIMIT 3 OFFSET 12"},
			wantSQL: `SELECT * FROM "db"."public"."users" WHERE ("users"."id" >= $1 AND "users"."id" > $2)` +
				` ORDER BY "users"."id" LIMIT 3 OFFSET 12`,
			wantArgs:  []any{"7", "7"},
			wantRow:   everyRow,
			wantAfter: `ARRAY[c."id"::text]::text[]`,
		},
		// lib/pq sends a string for a bytea parameter as its raw bytes, so the
		// text of a bytea is hex and the argument is the bytes themselves.
		"a bytea is read as hex and bound as bytes": {
			read: keyset.Read{Fields: []string{"*"}, Order: []keyset.Term{{Column: "raw"}, {Column: "id"}},
				Columns: []keyset.Column{{Kind: "bytea", Nullable: true}, keysetNotNull},
				After:   keyset.Position{keysetText("00ff"), keysetText("7")}, Page: keysetClause},
			wantSQL: `SELECT * FROM "db"."public"."users" WHERE ` +
				`(("users"."raw" > $1 OR "users"."raw" IS NULL) OR ("users"."raw" = $2 AND "users"."id" > $3))` +
				` ORDER BY "users"."raw", "users"."id" LIMIT 3 OFFSET 0`,
			wantArgs:  []any{[]byte{0x00, 0xff}, []byte{0x00, 0xff}, "7"},
			wantRow:   everyRow,
			wantAfter: `CASE WHEN coalesce(greatest(octet_length(c."raw")), 0) <= 1024 THEN ARRAY[encode(c."raw", 'hex'),c."id"::text]::text[] END`,
		},
		"a text too long for a cursor is never sent": {
			read: keyset.Read{Fields: []string{"*"}, Order: []keyset.Term{{Column: "name"}, {Column: "id"}, {Column: "code"}},
				Columns: []keyset.Column{{Kind: "text"}, keysetNotNull, {Kind: "bpchar"}}, Page: keysetClause},
			wantSQL: `SELECT * FROM "db"."public"."users" ORDER BY "users"."name", "users"."id", "users"."code" LIMIT 3 OFFSET 0`,
			wantRow: everyRow,
			wantAfter: `CASE WHEN coalesce(greatest(octet_length(c."name"),octet_length(c."code")), 0) <= 1024 ` +
				`THEN ARRAY[c."name"::text,c."id"::text,c."code"::text]::text[] END`,
		},
		"a key name with a quote is escaped": {
			read:      keyset.Read{Fields: []string{"*"}, Order: []keyset.Term{{Column: `we"ird`}}, Columns: idColumn, Page: keysetClause},
			wantSQL:   `SELECT * FROM "db"."public"."users" ORDER BY "users"."we""ird" LIMIT 3 OFFSET 0`,
			wantRow:   everyRow,
			wantAfter: `ARRAY[c."we""ird"::text]::text[]`,
		},
	}
}

func TestKeysetSelectSQL(t *testing.T) {
	t.Parallel()
	for name, tc := range keysetReads() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc.read.Ref = keysetRef
			got, err := testAdapter().KeysetSelect(tc.read)
			require.NoError(t, err)
			require.Equal(t, tc.wantSQL, got.SQL)
			require.Len(t, got.Values, len(tc.wantArgs))
			for i, want := range tc.wantArgs {
				require.Equal(t, want, got.Values[i])
			}
			require.Equal(t, tc.wantRow, got.Row)
			require.Equal(t, tc.wantAfter, got.Position)
			require.Zero(t, got.Hidden)
		})
	}
}

func TestKeysetSelectInRegistryModeOmitsTheDatabase(t *testing.T) {
	t.Parallel()
	got, err := testAdapter(registryTestConf("db")).KeysetSelect(keyset.Read{Ref: keysetRef, Fields: []string{"*"},
		Order: []keyset.Term{{Column: "id"}}, Columns: []keyset.Column{keysetNotNull}, Page: keysetClause})
	require.NoError(t, err)
	require.Equal(t, `SELECT * FROM "public"."users" ORDER BY "users"."id" LIMIT 3 OFFSET 0`, got.SQL)
}

// The cursor's arguments must not be written into the caller's filter slice.
func TestKeysetSelectLeavesTheFilterValuesAlone(t *testing.T) {
	t.Parallel()
	values := append(make([]any, 0, 8), "x")
	_, err := testAdapter().KeysetSelect(keyset.Read{Ref: keysetRef, Fields: []string{"*"}, Where: `"a" = $1`, Values: values,
		Order: []keyset.Term{{Column: "id"}}, Columns: []keyset.Column{keysetNotNull},
		After: keyset.Position{keysetText("7")}, Page: keysetClause})
	require.NoError(t, err)
	require.Equal(t, []any{"x", nil}, values[:2])
}

// The page query is plain: rows and position text are built above the CTE that
// holds the page, never for a row that is only a candidate.
func TestKeysetPagesBeforeProjecting(t *testing.T) {
	t.Parallel()
	for name, tc := range keysetReads() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc.read.Ref = keysetRef
			got, err := testAdapter().KeysetSelect(tc.read)
			require.NoError(t, err)
			require.True(t, strings.HasSuffix(got.SQL, " "+tc.read.Page))
			for _, projected := range []string{`"prest:row"`, "::text", "ARRAY"} {
				require.NotContains(t, got.SQL, projected)
			}
			_, above, found := strings.Cut(keysetBudgetedSQL("json_agg", got.SQL, len(got.Values), got), got.SQL)
			require.True(t, found)
			require.Contains(t, above, "json_agg("+tc.wantRow+") FROM (SELECT * FROM prest_capped")
			require.Contains(t, above, "(SELECT "+tc.wantAfter+" FROM prest_capped")
		})
	}
}

func TestKeysetSelectRefusesABadRead(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		change  func(*keyset.Read)
		wantErr error
	}{
		"no order":              {func(r *keyset.Read) { r.Order, r.Columns = nil, nil }, errKeysetRead},
		"a term without a type": {func(r *keyset.Read) { r.Columns = nil }, errKeysetRead},
		"no fields":             {func(r *keyset.Read) { r.Fields = nil }, ErrMustSelectOneField},
		"a star among names":    {func(r *keyset.Read) { r.Fields = []string{"id", "*"} }, ErrInvalidIdentifier},
		"a dotted name":         {func(r *keyset.Read) { r.Fields = []string{"users.id"} }, ErrInvalidIdentifier},
		"an expression":         {func(r *keyset.Read) { r.Fields = []string{"max(id)"} }, ErrInvalidIdentifier},
		"a position of the wrong length": {func(r *keyset.Read) {
			r.After = keyset.Position{keysetText("1"), keysetText("2")}
		}, keyset.ErrInvalid},
		"a value of the wrong type": {func(r *keyset.Read) {
			r.After = keyset.Position{keysetText("1 OR 1=1")}
		}, keyset.ErrInvalid},
		"a type the engine does not list": {func(r *keyset.Read) {
			r.Columns = []keyset.Column{{Kind: "float8"}}
			r.After = keyset.Position{keysetText("1")}
		}, keyset.ErrInvalid},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			read := keyset.Read{Ref: keysetRef, Fields: []string{"*"}, Order: []keyset.Term{{Column: "id"}},
				Columns: []keyset.Column{keysetNotNull}, Page: keysetClause}
			tc.change(&read)
			got, err := testAdapter().KeysetSelect(read)
			require.ErrorIs(t, err, tc.wantErr)
			require.Zero(t, got)
		})
	}
}

// Every listed type accepts the text PostgreSQL prints for it and refuses text
// that cannot be one of its values.
func TestKeysetValueFitsItsType(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ good, bad []string }{
		"int2":    {[]string{"-32768", "32767"}, []string{"32768", "", "1.0", "x"}},
		"int4":    {[]string{"-2147483648", "0"}, []string{"2147483648", " 1"}},
		"int8":    {[]string{"-9223372036854775808", "9223372036854775807"}, []string{"9223372036854775808"}},
		"oid":     {[]string{"0", "4294967295"}, []string{"-1", "4294967296"}},
		"numeric": {[]string{"-1.50", "12345678901234567890.000000001", "NaN", "Infinity", "-Infinity"}, []string{"1e5", "nan1", "."}},
		"text":    {[]string{"", "it's; --", "é"}, []string{"a\x00b", "\xff"}},
		"varchar": {[]string{"a"}, []string{"\x00"}},
		"bpchar":  {[]string{"a"}, []string{"\x00"}},
		"enum":    {[]string{"happy"}, []string{"\x00"}},
		"uuid":    {[]string{"6fa459ea-ee8a-3ca4-894e-db77e160355e"}, []string{"6fa459ea", "zfa459ea-ee8a-3ca4-894e-db77e160355e"}},
		"bool":    {[]string{"true", "false"}, []string{"maybe", ""}},
		"date":    {[]string{"2026-01-31", "0044-03-15 BC", "10000-01-01", "infinity", "-infinity"}, []string{"now", "2026-1-1", "01/02/2026"}},
		"time":    {[]string{"23:59:59.999999", "24:00:00"}, []string{"now", "10"}},
		"timestamp": {[]string{"2026-01-01 00:00:00.000001", "0044-03-15 12:00:00 BC", "infinity"},
			[]string{"now", "2026-01-01", "2026-01-01 00:00:00+00"}},
		"timestamptz": {[]string{"2026-01-01 00:00:00+00", "2026-01-01 00:00:00.5+05:30", "1900-01-01 00:00:00-00:36:32",
			"0044-03-15 12:00:00+00 BC", "-infinity"}, []string{"now", "2026-01-01 00:00:00"}},
		"bytea": {[]string{"", "00ff"}, []string{`\x00ff`, "0", "zz", "\x00"}},
		"inet":  {[]string{"10.0.0.1/32", "::1/128", "::ffff:1.2.3.4/96"}, []string{"10.0.0.1", "host"}},
	}
	require.Len(t, cases, len(keysetKinds))
	for kind, tc := range cases {
		for _, value := range tc.good {
			require.True(t, keysetFits(kind, value), "%s %q", kind, value)
		}
		for _, value := range tc.bad {
			require.False(t, keysetFits(kind, value), "%s %q", kind, value)
		}
	}
}

func keysetWrap(inner string, st keyset.Statement) guardedWrap {
	n := len(st.Values)
	return guardedWrap{inner: inner, wrap: exactSQL(fmt.Sprintf(
		"WITH prest_capped AS (SELECT * FROM (%s\n) s LIMIT $%d) "+
			"SELECT (SELECT json_agg(%s) FROM (SELECT * FROM prest_capped LIMIT $%d) c), "+
			"(SELECT count(*) FROM prest_capped), "+
			"(SELECT %s FROM prest_capped c OFFSET greatest($%d::bigint - 1, 0) LIMIT 1)",
		inner, n+1, st.Row, n+2, st.Position, n+2))}
}

func keysetRows(body any, count int64, position any) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"json_agg", "count", "array"}).AddRow(body, count, position)
}

func keysetStatement(t *testing.T, adapter *postgres) keyset.Statement {
	t.Helper()
	st, err := adapter.KeysetSelect(keyset.Read{Ref: keysetRef, Fields: []string{"name"}, Where: `"a" = $1`, Values: []any{"x"},
		Order: []keyset.Term{{Column: "age"}, {Column: "id"}}, Columns: []keyset.Column{keysetNullable, keysetNotNull}, Page: keysetClause})
	require.NoError(t, err)
	return st
}

func keysetWidened(st keyset.Statement) string {
	return strings.Replace(st.SQL, "LIMIT 3", "LIMIT 4", 1)
}

func TestKeysetQueryReturnsPositionAndTrims(t *testing.T) {
	t.Parallel()
	errBoom := errors.New("boom")
	cases := map[string]struct {
		budget   int
		body     any
		count    int64
		position any
		dbErr    error
		wantErr  error
		wantBody string
		wantHit  bool
		wantLast keyset.Position
		wantLeft int
	}{
		"one row more than the page": {budget: 10, body: []byte(`[1,2,3]`), count: 4, position: []byte(`{30,"a \"b\""}`),
			wantBody: `[1,2,3]`, wantHit: true, wantLast: keyset.Position{keysetText("30"), keysetText(`a "b"`)}, wantLeft: 7},
		// A nil element means SQL NULL and nothing else.
		"a NULL in the position": {budget: 10, body: []byte(`[1,2,3]`), count: 4, position: []byte(`{NULL,"NULL"}`),
			wantBody: `[1,2,3]`, wantHit: true, wantLast: keyset.Position{nil, keysetText("NULL")}, wantLeft: 7},
		// Text a cursor cannot carry makes the whole position nil: a nil element
		// would read as SQL NULL and the walk would lose rows.
		"a value that is not UTF-8 is no position": {budget: 10, body: []byte(`[1,2,3]`), count: 4, position: []byte("{\"\xff\",7}"),
			wantBody: `[1,2,3]`, wantHit: true, wantLeft: 7},
		"rows without a position": {budget: 10, body: []byte(`[1,2,3]`), count: 4,
			wantBody: `[1,2,3]`, wantHit: true, wantLeft: 7},
		"exactly the page": {budget: 10, body: []byte(`[1,2,3]`), count: 3, position: []byte(`{30,7}`),
			wantBody: `[1,2,3]`, wantLast: keyset.Position{keysetText("30"), keysetText("7")}, wantLeft: 7},
		"an empty page": {budget: 10, wantBody: `[]`, wantLeft: 10},
		"a partly spent budget refuses": {budget: 2, body: []byte(`[1,2]`), count: 3, position: []byte(`{30,7}`),
			wantErr: dberr.ErrTooManyRows, wantLeft: 2},
		"a database error keeps no position": {budget: 10, dbErr: errBoom, wantErr: errBoom, wantLeft: 10},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			adapter.cfg.HTTPMaxRows = 5
			st := keysetStatement(t, adapter)
			b := rowbudget.New(tc.budget)
			truncation := rowbudget.NewTruncation(3, keysetClause)
			truncation.Expect(st)
			ctx := rowbudget.WithTruncation(rowbudget.WithBudget(context.Background(), b), truncation)

			granted := int64(min(3, tc.budget))
			query := expectGuarded(mock, keysetWrap(keysetWidened(st), st)).
				ExpectQuery().WithArgs("x", granted+1, granted)
			if tc.dbErr != nil {
				query.WillReturnError(tc.dbErr)
			} else {
				query.WillReturnRows(keysetRows(tc.body, tc.count, tc.position))
			}

			sc := adapter.QueryCtx(ctx, st.SQL, st.Values...)
			if tc.wantErr != nil {
				require.ErrorIs(t, sc.Err(), tc.wantErr)
			} else {
				require.NoError(t, sc.Err())
				require.JSONEq(t, tc.wantBody, string(sc.Bytes()))
			}
			require.Equal(t, tc.wantHit, truncation.Hit())
			require.Equal(t, tc.wantLast, truncation.Last())
			require.Equal(t, tc.wantLeft, b.Remaining())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// Another statement of the same request keeps today's wrap and reports no
// position, even while a keyset statement is expected.
func TestKeysetLeavesOtherStatementsAlone(t *testing.T) {
	t.Parallel()
	adapter, mock := withSQLMock(t)
	adapter.cfg.HTTPMaxRows = 5
	truncation := rowbudget.NewTruncation(3, keysetClause)
	truncation.Expect(keysetStatement(t, adapter))
	ctx := rowbudget.WithTruncation(rowbudget.WithBudget(context.Background(), rowbudget.New(5)), truncation)

	expectGuarded(mock, budgetedWrap("SELECT 1", 0)).
		ExpectQuery().WithArgs(int64(4), int64(3)).WillReturnRows(budgetedRows(`[1]`, 1))

	sc := adapter.QueryCtx(ctx, "SELECT 1")
	require.NoError(t, sc.Err())
	require.Nil(t, truncation.Last())
	require.NoError(t, mock.ExpectationsWereMet())
}

// A failed keyset read must not leave its transaction behind: the caller's
// retry runs in a new one with the settings applied again.
func TestKeysetFailureRollsBackAndTheNextReadStartsAgain(t *testing.T) {
	t.Parallel()
	adapter, mock := withSQLMock(t)
	adapter.cfg.HTTPMaxRows = 3
	st := keysetStatement(t, adapter)
	stale := &pq.Error{Code: "42703"}
	keyed := rowbudget.NewTruncation(3, keysetClause)
	keyed.Expect(st)
	b := rowbudget.New(3)
	ctx := rowbudget.WithBudget(requestSettingsCtx(), b)

	expectRequestSettings(mock)
	mock.ExpectPrepare(exactSQL(keysetWidened(st))).WillReturnError(stale)
	mock.ExpectRollback()
	expectRequestSettings(mock)
	expectGuarded(mock, budgetedWrap("SELECT 1 LIMIT 4 OFFSET 0", 0)).
		ExpectQuery().WithArgs(int64(4), int64(3)).WillReturnRows(budgetedRows(`[1]`, 1))
	mock.ExpectCommit()

	err := adapter.QueryCtx(rowbudget.WithTruncation(ctx, keyed), st.SQL, st.Values...).Err()
	require.ErrorIs(t, err, stale)
	require.True(t, adapter.KeysetStale(keysetRef, err))
	sc := adapter.QueryCtx(rowbudget.WithTruncation(ctx, rowbudget.NewTruncation(3, keysetClause)), "SELECT 1 "+keysetClause)
	require.NoError(t, sc.Err())
	require.Equal(t, 2, b.Remaining())
	require.NoError(t, mock.ExpectationsWereMet())
}

func keyRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"attname", "kind", "nullable", "readable", "key_order", "unordered"})
}

func expectKeyLookup(mock sqlmock.Sqlmock) *sqlmock.ExpectedQuery {
	return mock.ExpectQuery(regexp.QuoteMeta("pg_catalog.pg_index")).WithArgs("public", "users")
}

func TestKeysetTable(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		rows *sqlmock.Rows
		want keyset.Table
	}{
		"key order differs from column order": {
			rows: keyRows().AddRow("note", "text", true, true, 0, false).AddRow("must", "text", false, true, 0, false).
				AddRow("b", "enum", false, true, 1, false).AddRow("a", "int4", false, true, 2, false),
			want: keyset.Table{Key: []string{"b", "a"}, Columns: map[string]keyset.Column{
				"a": {Kind: "int4"}, "b": {Kind: "enum"}, "note": {Kind: "text", Nullable: true}, "must": {Kind: "text"}}},
		},
		"a NOT VALID column is nullable": {
			rows: keyRows().AddRow("id", "int4", false, true, 1, false).AddRow("rank", "int4", true, true, 0, false),
			want: keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{
				"id": {Kind: "int4"}, "rank": {Kind: "int4", Nullable: true}}},
		},
		"a partitioned table has no default order": {
			rows: keyRows().AddRow("id", "int8", false, true, 1, true),
			want: keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{"id": {Kind: "int8"}}, Unordered: true},
		},
		"no key": {rows: keyRows()},
		"a type outside the list is left out": {
			rows: keyRows().AddRow("id", "int4", false, true, 1, false).AddRow("f", "float8", true, true, 0, false).
				AddRow("d", "", true, true, 0, false),
			want: keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{"id": {Kind: "int4"}}},
		},
		"an unreadable key stays in the key and out of the columns": {
			rows: keyRows().AddRow("id", "int4", false, false, 1, false).AddRow("name", "text", true, true, 0, false),
			want: keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{"name": {Kind: "text", Nullable: true}}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			expectKeyLookup(mock).WillReturnRows(tc.rows)

			got, err := adapter.KeysetTable(context.Background(), keysetRef)
			require.NoError(t, err)
			require.Equal(t, tc.want.Key, got.Key)
			require.Equal(t, tc.want.Unordered, got.Unordered)
			require.Len(t, got.Columns, len(tc.want.Columns))
			for column, want := range tc.want.Columns {
				require.Equal(t, want, got.Columns[column], column)
			}
			_, err = adapter.KeysetTable(context.Background(), keysetRef)
			require.NoError(t, err)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// The lookup proves NOT NULL from a validated constraint, keeps INCLUDE columns
// out of the key and names no TimescaleDB catalog by default.
func TestKeysetLookupText(t *testing.T) {
	t.Parallel()
	plain := keysetLookupSQL(testAdapter().hypertables)
	require.Contains(t, plain, "NOT x.convalidated")
	require.Contains(t, plain, "k.ord <= i.indnkeyatts")
	require.Contains(t, plain, "i.indisprimary AND i.indisvalid AND i.indimmediate")
	// A SQL_ASCII server refuses to send text that is not UTF-8, so its text
	// cannot be read as a position.
	require.Contains(t, plain, "WHEN (d.typtype = 'e' OR t.typcollation <> 0) AND current_setting('server_encoding') = 'SQL_ASCII' THEN ''")
	// d is the column's own type: a domain over an enum has no operator that
	// takes an untyped argument.
	require.Contains(t, plain, "WHEN d.typtype = 'e' THEN 'enum'")
	require.True(t, strings.HasSuffix(plain, "ORDER BY key_order, a.attnum"))
	require.NotContains(t, plain, "timescaledb_information")

	hyper := keysetLookupSQL(New(defaultTestConf(), WithHypertables()).(*postgres).hypertables)
	require.Equal(t, 2, strings.Count(hyper, "timescaledb_information.hypertables"))
	require.NotContains(t, hyper, "%!")
}

func TestKeysetTableReadsTheContextDatabase(t *testing.T) {
	t.Parallel()
	adapter, defaultMock, ctxMock := withSQLMocks(t)
	expectKeyLookup(ctxMock).WillReturnRows(keyRows().AddRow("id", "int4", false, true, 1, false))

	got, err := adapter.KeysetTable(context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB), keysetRef)
	require.NoError(t, err)
	require.Equal(t, []string{"id"}, got.Key)
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestKeysetTableIsReadAgainAfterTheTTLOrADrop(t *testing.T) {
	t.Parallel()
	adapter, mock := withSQLMock(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	adapter.keys = keyset.NewCache(func() time.Time { return now })
	lookup := func(column string) {
		t.Helper()
		got, err := adapter.KeysetTable(context.Background(), keysetRef)
		require.NoError(t, err)
		require.Equal(t, []string{column}, got.Key)
	}

	expectKeyLookup(mock).WillReturnRows(keyRows().AddRow("a", "int4", false, true, 1, false))
	lookup("a")
	lookup("a")
	now = now.Add(30 * time.Second)
	expectKeyLookup(mock).WillReturnRows(keyRows().AddRow("b", "int4", false, true, 1, false))
	lookup("b")
	require.True(t, adapter.KeysetStale(keysetRef, &pq.Error{Code: "42703"}))
	expectKeyLookup(mock).WillReturnRows(keyRows().AddRow("c", "int4", false, true, 1, false))
	lookup("c")
	require.NoError(t, mock.ExpectationsWereMet())
}

// A lookup the server refuses for good costs one query and one log line until
// the entry expires. Not parallel: it captures the default logger.
func TestKeysetTableCachesAPermanentRefusal(t *testing.T) {
	logs := captureDebugLogs(t)
	adapter, mock := withSQLMock(t)
	expectKeyLookup(mock).WillReturnError(&pq.Error{Code: "42P01", Message: "no such catalog"})

	for range 3 {
		got, err := adapter.KeysetTable(context.Background(), keysetRef)
		require.NoError(t, err)
		require.Empty(t, got.Key)
	}
	require.Equal(t, 1, strings.Count(logs(), "level="+slog.LevelWarn.String()))
	require.NoError(t, mock.ExpectationsWereMet())
}

// The extension is installed per database. Without it the hypertable catalog is
// missing, and only then is the key looked up again without that check. Not
// parallel: it captures the default logger.
func TestKeysetTableInADatabaseWithoutTimescaleDB(t *testing.T) {
	noCatalog := &pq.Error{Code: "42P01", Message: "no hypertables"}
	denied := &pq.Error{Code: "42501", Message: "denied"}
	keyed := func() *sqlmock.Rows { return keyRows().AddRow("id", "int4", false, true, 1, false) }
	cases := map[string]struct {
		first     error
		second    func(*sqlmock.ExpectedQuery)
		wantKey   []string
		wantErr   error
		wantWarns int
	}{
		"an ordinary table keeps its key and nothing is logged": {first: noCatalog,
			second: func(q *sqlmock.ExpectedQuery) { q.WillReturnRows(keyed()) }, wantKey: []string{"id"}},
		"a second missing relation is a permanent refusal": {first: noCatalog,
			second: func(q *sqlmock.ExpectedQuery) { q.WillReturnError(noCatalog) }, wantWarns: 1},
		"a second lookup that is unavailable is returned": {first: noCatalog,
			second: func(q *sqlmock.ExpectedQuery) { q.WillReturnError(dberr.ErrUnavailable) }, wantErr: dberr.ErrUnavailable},
		"a denied check is never skipped": {first: denied, wantWarns: 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			logs := captureDebugLogs(t)
			adapter, mock := withSQLMock(t)
			adapter.hypertables = true
			mock.ExpectQuery("timescaledb_information.hypertables").WithArgs("public", "users").WillReturnError(tc.first)
			if tc.second != nil {
				tc.second(mock.ExpectQuery(regexp.QuoteMeta("(c.relkind = 'p' OR false) AS unordered")).WithArgs("public", "users"))
			}

			got, err := adapter.KeysetTable(context.Background(), keysetRef)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.wantKey, got.Key)
			_, cached := adapter.keys.Get(keysetRef)
			require.Equal(t, tc.wantErr == nil, cached)
			require.Equal(t, tc.wantWarns, strings.Count(logs(), "level="+slog.LevelWarn.String()))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestKeysetTableReturnsOtherErrorsAndAsksAgain(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*sqlmock.ExpectedQuery){
		"unavailable": func(q *sqlmock.ExpectedQuery) { q.WillReturnError(dberr.ErrUnavailable) },
		"cancelled":   func(q *sqlmock.ExpectedQuery) { q.WillReturnError(&pq.Error{Code: "57014"}) },
		"a row that does not scan": func(q *sqlmock.ExpectedQuery) {
			q.WillReturnRows(keyRows().AddRow("id", "int4", "neither", true, 1, false))
		},
		"a result cut short": func(q *sqlmock.ExpectedQuery) {
			q.WillReturnRows(keyRows().AddRow("id", "int4", false, true, 1, false).
				AddRow("x", "int4", false, true, 0, false).RowError(1, dberr.ErrUnavailable))
		},
	}
	for name, fail := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			fail(expectKeyLookup(mock))
			expectKeyLookup(mock).WillReturnRows(keyRows().AddRow("id", "int4", false, true, 1, false))

			got, err := adapter.KeysetTable(context.Background(), keysetRef)
			require.Error(t, err)
			require.Zero(t, got)
			got, err = adapter.KeysetTable(context.Background(), keysetRef)
			require.NoError(t, err)
			require.Equal(t, []string{"id"}, got.Key)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestKeysetTableConnectFailure(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	_, err := adapter.KeysetTable(context.Background(), keysetRef)
	require.ErrorContains(t, err, "connect failed")
}

func TestKeysetStale(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		err  error
		want bool
	}{
		"a missing column":     {&pq.Error{Code: "42703"}, true},
		"a denied permission":  {&pq.Error{Code: "42501"}, true},
		"wrapped by the guard": {fmt.Errorf("explain: %w", fmt.Errorf("prepare: %w", &pq.Error{Code: "42703"})), true},
		"a missing table":      {&pq.Error{Code: "42P01"}, false},
		"a cancelled query":    {&pq.Error{Code: "57014"}, false},
		"not from the server":  {errors.New("boom"), false},
		"no error":             {nil, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adapter := testAdapter()
			adapter.keys.Put(keysetRef, keyset.Table{Key: []string{"id"}})
			require.Equal(t, tc.want, adapter.KeysetStale(keysetRef, tc.err))
			_, cached := adapter.keys.Get(keysetRef)
			require.Equal(t, !tc.want, cached)
		})
	}
}
