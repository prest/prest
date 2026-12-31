package mysql

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mysql/statements"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/keyset"
	"github.com/prest/prest/v2/rowbudget"
)

var itemsRef = keyset.Ref{Database: "shop", Schema: "shop", Table: "items"}

func text(s string) *string { return &s }

func shopCtx() context.Context {
	return context.WithValue(context.Background(), pctx.DBNameKey, "shop")
}

// keysetRead is a one-term read of shop.items ordered by c.
func keysetRead(kind string, term keyset.Term, nullable bool, after *string) keyset.Read {
	return keyset.Read{
		Ref:     itemsRef,
		Fields:  []string{"id"},
		Order:   []keyset.Term{term},
		Columns: []keyset.Column{{Kind: kind, Nullable: nullable}},
		After:   keyset.Position{after},
		Page:    "LIMIT 3 OFFSET 0",
	}
}

// Every row of the type table: how the value is read, compared and bound.
// The inner CAST AS CHAR is for prepare mode: MySQL gives a bare parameter a
// type of its own, so 18446744073709551615 and '100:00:00' would arrive as
// something else. DECIMAL is read with a length, because MySQL counts
// "0.99999" of a DECIMAL(5,5) UNSIGNED as six characters and drops the last.
func TestMySQLKeysetSelectSQL(t *testing.T) {
	t.Parallel()
	const page = " LIMIT 3 OFFSET 0"
	up, down := keyset.Term{Column: "c"}, keyset.Term{Column: "c", Desc: true}
	head := func(read string) string {
		return "SELECT `id`, " + read + " AS `prest:k1` FROM `shop`.`items` WHERE "
	}
	const cast = "CAST(`items`.`c` AS CHAR)"
	testCases := []struct {
		description string
		read        keyset.Read
		wantSQL     string
		wantValues  []any
	}{
		{
			description: "signed integer",
			read:        keysetRead("SIGNED", up, false, text("-7")),
			wantSQL: head(cast) + "(`items`.`c` >= CAST(CAST(? AS CHAR) AS SIGNED) AND `items`.`c` > CAST(CAST(? AS CHAR) AS SIGNED))" +
				" ORDER BY `items`.`c`" + page,
			wantValues: []any{"-7", "-7"},
		},
		{
			description: "unsigned integer above the signed range, descending",
			read:        keysetRead("UNSIGNED", down, false, text("18446744073709551615")),
			wantSQL: head(cast) + "(`items`.`c` <= CAST(CAST(? AS CHAR) AS UNSIGNED) AND `items`.`c` < CAST(CAST(? AS CHAR) AS UNSIGNED))" +
				" ORDER BY `items`.`c` DESC" + page,
			wantValues: []any{"18446744073709551615", "18446744073709551615"},
		},
		{
			description: "decimal keeps its precision and scale",
			read:        keysetRead("DECIMAL(10,2)", up, false, text("-12.30")),
			wantSQL: head("CAST(`items`.`c` AS CHAR(13))") + "(`items`.`c` >= CAST(CAST(? AS CHAR) AS DECIMAL(10,2)) AND `items`.`c` > CAST(CAST(? AS CHAR) AS DECIMAL(10,2)))" +
				" ORDER BY `items`.`c`" + page,
			wantValues: []any{"-12.30", "-12.30"},
		},
		{
			description: "text is bound bare, so the column's collation decides",
			read:        keysetRead("CHAR(1024,0)", up, false, text("a' OR 1=1 -- ")),
			wantSQL:     head(cast) + "(`items`.`c` >= ? AND `items`.`c` > ?) ORDER BY `items`.`c`" + page,
			wantValues:  []any{"a' OR 1=1 -- ", "a' OR 1=1 -- "},
		},
		{
			description: "text whose sort key can reach max_sort_length is read with a mark",
			read:        keysetRead("CHAR(1024,514)", down, true, text("a")),
			wantSQL: head("CONCAT(IF(LENGTH(WEIGHT_STRING(`items`.`c`)) >= 514, '!', '='), CAST(`items`.`c` AS CHAR))") +
				"(`items`.`c` < ? OR `items`.`c` IS NULL) ORDER BY `items`.`c` DESC" + page,
			wantValues: []any{"a"},
		},
		{
			description: "binary travels as hex",
			read:        keysetRead("BINARY", up, false, text("00FF")),
			wantSQL:     head("HEX(`items`.`c`)") + "(`items`.`c` >= UNHEX(?) AND `items`.`c` > UNHEX(?)) ORDER BY `items`.`c`" + page,
			wantValues:  []any{"00FF", "00FF"},
		},
		{
			description: "date",
			read:        keysetRead("DATE", up, false, text("2024-02-29")),
			wantSQL:     head(cast) + "(`items`.`c` >= CAST(CAST(? AS CHAR) AS DATE) AND `items`.`c` > CAST(CAST(? AS CHAR) AS DATE)) ORDER BY `items`.`c`" + page,
			wantValues:  []any{"2024-02-29", "2024-02-29"},
		},
		{
			description: "datetime with fractional seconds",
			read:        keysetRead("DATETIME(3)", up, false, text("2024-02-29 23:59:59.999")),
			wantSQL:     head(cast) + "(`items`.`c` >= CAST(CAST(? AS CHAR) AS DATETIME(3)) AND `items`.`c` > CAST(CAST(? AS CHAR) AS DATETIME(3))) ORDER BY `items`.`c`" + page,
			wantValues:  []any{"2024-02-29 23:59:59.999", "2024-02-29 23:59:59.999"},
		},
		{
			description: "time",
			read:        keysetRead("TIME(0)", up, false, text("-838:59:59")),
			wantSQL:     head(cast) + "(`items`.`c` >= CAST(CAST(? AS CHAR) AS TIME(0)) AND `items`.`c` > CAST(CAST(? AS CHAR) AS TIME(0))) ORDER BY `items`.`c`" + page,
			wantValues:  []any{"-838:59:59", "-838:59:59"},
		},
		{
			description: "timestamp compares seconds since the epoch and has a floor a day wide",
			read:        keysetRead("TIMESTAMP", up, true, text("1730613599.999999")),
			wantSQL: head("UNIX_TIMESTAMP(`items`.`c`)") +
				"`items`.`c` >= FROM_UNIXTIME(CAST(? AS SIGNED)) AND UNIX_TIMESTAMP(`items`.`c`) > CAST(CAST(? AS CHAR) AS DECIMAL(20,6))" +
				" ORDER BY `items`.`c`" + page,
			wantValues: []any{int64(1730613599 - 86400), "1730613599.999999"},
		},
		{
			description: "a descending timestamp that is never NULL has a ceiling",
			read:        keysetRead("TIMESTAMP", down, false, text("1730613599")),
			wantSQL: head("UNIX_TIMESTAMP(`items`.`c`)") +
				"`items`.`c` <= FROM_UNIXTIME(CAST(? AS SIGNED)) AND UNIX_TIMESTAMP(`items`.`c`) < CAST(CAST(? AS CHAR) AS DECIMAL(20,6))" +
				" ORDER BY `items`.`c` DESC" + page,
			wantValues: []any{int64(1730613599 + 86400), "1730613599"},
		},
		{
			description: "a descending nullable timestamp has no ceiling: it would drop the NULL rows",
			read:        keysetRead("TIMESTAMP", down, true, text("1730613599")),
			wantSQL: head("UNIX_TIMESTAMP(`items`.`c`)") +
				"(UNIX_TIMESTAMP(`items`.`c`) < CAST(CAST(? AS CHAR) AS DECIMAL(20,6)) OR UNIX_TIMESTAMP(`items`.`c`) IS NULL)" +
				" ORDER BY `items`.`c` DESC" + page,
			wantValues: []any{"1730613599"},
		},
		{
			description: "the first two days of the epoch have no floor",
			read:        keysetRead("TIMESTAMP", up, false, text("172799")),
			wantSQL: head("UNIX_TIMESTAMP(`items`.`c`)") + "UNIX_TIMESTAMP(`items`.`c`) > CAST(CAST(? AS CHAR) AS DECIMAL(20,6))" +
				" ORDER BY `items`.`c`" + page,
			wantValues: []any{"172799"},
		},
		{
			description: "the last day of TIMESTAMP has no ceiling",
			read:        keysetRead("TIMESTAMP", down, false, text("2147483647")),
			wantSQL: head("UNIX_TIMESTAMP(`items`.`c`)") + "UNIX_TIMESTAMP(`items`.`c`) < CAST(CAST(? AS CHAR) AS DECIMAL(20,6))" +
				" ORDER BY `items`.`c` DESC" + page,
			wantValues: []any{"2147483647"},
		},
		{
			description: "the first second that has a floor",
			read:        keysetRead("TIMESTAMP", up, false, text("172800")),
			wantSQL: head("UNIX_TIMESTAMP(`items`.`c`)") + "`items`.`c` >= FROM_UNIXTIME(CAST(? AS SIGNED)) AND" +
				" UNIX_TIMESTAMP(`items`.`c`) > CAST(CAST(? AS CHAR) AS DECIMAL(20,6)) ORDER BY `items`.`c`" + page,
			wantValues: []any{int64(86400), "172800"},
		},
		{
			description: "the last second that has a ceiling",
			read:        keysetRead("TIMESTAMP", down, false, text("2147397247")),
			wantSQL: head("UNIX_TIMESTAMP(`items`.`c`)") + "`items`.`c` <= FROM_UNIXTIME(CAST(? AS SIGNED)) AND" +
				" UNIX_TIMESTAMP(`items`.`c`) < CAST(CAST(? AS CHAR) AS DECIMAL(20,6)) ORDER BY `items`.`c` DESC" + page,
			wantValues: []any{int64(2147483647), "2147397247"},
		},
		{
			description: "no filter and no position: no WHERE",
			read: keyset.Read{
				Ref: itemsRef, Fields: []string{"id"}, Page: "LIMIT 3 OFFSET 0",
				Order: []keyset.Term{{Column: "id"}}, Columns: []keyset.Column{{Kind: "SIGNED"}},
			},
			wantSQL: "SELECT `id`, CAST(`items`.`id` AS CHAR) AS `prest:k1` FROM `shop`.`items` ORDER BY `items`.`id` LIMIT 3 OFFSET 0",
		},
		{
			description: "a NULL timestamp position binds nothing",
			read:        keysetRead("TIMESTAMP", up, true, nil),
			wantSQL: head("UNIX_TIMESTAMP(`items`.`c`)") + "UNIX_TIMESTAMP(`items`.`c`) IS NOT NULL" +
				" ORDER BY `items`.`c`" + page,
		},
		{
			description: "all columns, a filter, two terms and no position",
			read: keyset.Read{
				Ref: itemsRef, Fields: []string{"*"}, Where: "`a` = ? OR `b` = ?", Values: []any{"1", "2"},
				Order:   []keyset.Term{{Column: "grp", Desc: true}, {Column: "id"}},
				Columns: []keyset.Column{{Kind: "SIGNED", Nullable: true}, {Kind: "SIGNED"}},
				Page:    "LIMIT 3 OFFSET 6",
			},
			wantSQL: "SELECT *, CAST(`items`.`grp` AS CHAR) AS `prest:k1`, CAST(`items`.`id` AS CHAR) AS `prest:k2`" +
				" FROM `shop`.`items` WHERE (`a` = ? OR `b` = ?) ORDER BY `items`.`grp` DESC, `items`.`id` LIMIT 3 OFFSET 6",
			wantValues: []any{"1", "2"},
		},
		{
			description: "filter values come before the position, in text order",
			read: keyset.Read{
				Ref: itemsRef, Fields: []string{"name", "id"}, Where: "`a` = ?", Values: []any{"x"},
				Order:   []keyset.Term{{Column: "grp", Desc: true}, {Column: "id"}},
				Columns: []keyset.Column{{Kind: "SIGNED", Nullable: true}, {Kind: "UNSIGNED"}},
				After:   keyset.Position{text("4"), text("9")},
				Page:    "LIMIT 3 OFFSET 0",
			},
			wantSQL: "SELECT `name`,`id`, CAST(`items`.`grp` AS CHAR) AS `prest:k1`, CAST(`items`.`id` AS CHAR) AS `prest:k2`" +
				" FROM `shop`.`items` WHERE (`a` = ?) AND" +
				" ((`items`.`grp` < CAST(CAST(? AS CHAR) AS SIGNED) OR `items`.`grp` IS NULL) OR" +
				" (`items`.`grp` = CAST(CAST(? AS CHAR) AS SIGNED) AND `items`.`id` > CAST(CAST(? AS CHAR) AS UNSIGNED)))" +
				" ORDER BY `items`.`grp` DESC, `items`.`id` LIMIT 3 OFFSET 0",
			wantValues: []any{"x", "4", "4", "9"},
		},
	}
	a := New(testCfg()).(adapters.KeysetReader)
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			before := append([]any(nil), tc.read.Values...)
			st, err := a.KeysetSelect(tc.read)
			require.NoError(t, err)
			require.Equal(t, tc.wantSQL, st.SQL)
			require.Equal(t, tc.wantValues, st.Values)
			require.Equal(t, len(tc.read.Order), st.Hidden)
			require.Equal(t, strings.Count(st.SQL, "?"), len(st.Values))
			require.True(t, strings.HasSuffix(st.SQL, tc.read.Page))
			require.Equal(t, before, tc.read.Values)
		})
	}
}

func TestMySQLKeysetSelectRefuses(t *testing.T) {
	t.Parallel()
	valid := func() keyset.Read { return keysetRead("SIGNED", keyset.Term{Column: "c"}, false, text("1")) }
	testCases := []struct {
		description string
		change      func(*keyset.Read)
		invalid     bool
	}{
		{description: "a position with another number of terms", change: func(r *keyset.Read) { r.After = keyset.Position{text("1"), text("2")} }, invalid: true},
		{description: "no order", change: func(r *keyset.Read) { r.Order, r.Columns, r.After = nil, nil, nil }},
		{description: "columns that do not match the order", change: func(r *keyset.Read) { r.Columns = nil }},
		{description: "a kind with too many arguments", change: func(r *keyset.Read) { r.Columns[0].Kind = "DATE(3)" }},
		{description: "a kind this engine never reported", change: func(r *keyset.Read) { r.Columns[0].Kind = "SIGNED), SLEEP(1" }},
		{description: "a column name with a backtick", change: func(r *keyset.Read) { r.Order[0].Column = "c`; DROP" }},
		{description: "a column name with a dot", change: func(r *keyset.Read) { r.Order[0].Column = "a.b" }},
		{description: "a table name with a dot", change: func(r *keyset.Read) { r.Table = "a.b" }},
		{description: "a schema name with a backtick", change: func(r *keyset.Read) { r.Schema = "a`b" }},
		{description: "no fields", change: func(r *keyset.Read) { r.Fields = nil }},
		{description: "a field that is not a name", change: func(r *keyset.Read) { r.Fields = []string{"id`"} }},
	}
	a := New(testCfg()).(adapters.KeysetReader)
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			read := valid()
			tc.change(&read)
			st, err := a.KeysetSelect(read)
			require.Error(t, err)
			require.Equal(t, tc.invalid, errors.Is(err, keyset.ErrInvalid))
			require.Empty(t, st)
		})
	}
}

// MySQL turns a value it cannot convert into 0 or NULL with a warning, so the
// adapter has to refuse it before it is sent.
func TestMySQLKeysetValues(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		kind string
		good []string
		bad  []string
	}{
		{"SIGNED", []string{"0", "-1", "00005", "9223372036854775807", "-9223372036854775808"},
			[]string{"", " 1", "1 ", "+1", "1.0", "1e3", "0x10", "1_000", "9223372036854775808", "-9223372036854775809", "1 OR 1=1"}},
		{"UNSIGNED", []string{"0", "2024", "18446744073709551615"},
			[]string{"", "-1", "+1", "18446744073709551616", "a"}},
		{"DECIMAL(5,2)", []string{"0", "-0.01", "999.99", "-999.99", "000001.50", "12", "12.5"},
			[]string{"", ".", "1.", ".5", "-", "1000.00", "1.234", "1e2", "NaN", "1,5", "+1", "--1", "1.5\n"}},
		{"DECIMAL(2,2)", []string{"0.99", "-0.10"}, []string{"1.00"}},
		{"CHAR(1024,0)", []string{"", "a", "Ünï ", "a\x00b", "' OR 1=1"}, []string{"\xff"}},
		{"BINARY", []string{"", "00", "00FFab"}, []string{"0", "0g", " 00", "0x00"}},
		{"DATE", []string{"2024-02-29", "9999-12-31", "0001-01-01"},
			[]string{"", "0000-00-00", "0000-02-29", "2024-00-00", "2024-01-00", "2023-02-29", "2024-2-9", "24-02-29", "2024-02-29 00:00:00", "2024-02-29\n"}},
		{"DATETIME(0)", []string{"2024-02-29 23:59:59"},
			[]string{"2024-02-29", "2024-02-29T23:59:59", "2024-02-29 24:00:00", "2024-02-29 23:59:59.5", "2024-02-29 23:59:59+02:00", "0000-00-00 00:00:00"}},
		{"DATETIME(6)", []string{"2024-02-29 23:59:59.000001"},
			[]string{"2024-02-29 23:59:59", "2024-02-29 23:59:59.1", "2024-02-29 23:59:59,000001", "2024-02-29 23:59:59.0000001"}},
		{"TIME(0)", []string{"00:00:00", "-00:00:01", "838:59:59", "-838:59:59"},
			[]string{"", "1:00:00", "839:00:00", "23:60:00", "23:00:60", "23:00", "00:00:00.1", "1 00:00:00", "0838:00:00"}},
		{"TIME(3)", []string{"00:00:00.001", "-838:59:59.000"}, []string{"00:00:00", "00:00:00.0001"}},
		{"TIMESTAMP", []string{"1", "1.000000", "0.500000", "2147483647.999999"},
			[]string{"", "0", "0.000000", "-1", "2147483648", "1.0000001", "1e9", "2024-02-29 00:00:00"}},
	}
	a := New(testCfg()).(adapters.KeysetReader)
	for _, tc := range testCases {
		for _, value := range tc.good {
			t.Run(fmt.Sprintf("%s takes %q", tc.kind, value), func(t *testing.T) {
				t.Parallel()
				_, err := a.KeysetSelect(keysetRead(tc.kind, keyset.Term{Column: "c"}, false, text(value)))
				require.NoError(t, err)
			})
		}
		for _, value := range tc.bad {
			t.Run(fmt.Sprintf("%s refuses %q", tc.kind, value), func(t *testing.T) {
				t.Parallel()
				st, err := a.KeysetSelect(keysetRead(tc.kind, keyset.Term{Column: "c"}, false, text(value)))
				require.ErrorIs(t, err, keyset.ErrInvalid)
				require.Empty(t, st)
				require.Equal(t, "invalid cursor: a value does not fit its column", err.Error(), "the value must not reach a log")
			})
		}
	}
}

// keysetScan is one read of two rows' page: what the database answers and what
// must come out.
func TestMySQLKeysetQueryDropsHiddenColumns(t *testing.T) {
	t.Parallel()
	const page = "LIMIT 2 OFFSET 0"
	read := keyset.Read{
		Ref: itemsRef, Fields: []string{"*"},
		Order:   []keyset.Term{{Column: "day"}, {Column: "id"}},
		Columns: []keyset.Column{{Kind: "DATE", Nullable: true}, {Kind: "SIGNED"}},
		Page:    page,
	}
	st, err := New(testCfg()).(adapters.KeysetReader).KeysetSelect(read)
	require.NoError(t, err)
	probed := strings.TrimSuffix(st.SQL, page) + "LIMIT 3 OFFSET 0"
	header := []string{"id", "name", "prest:k1", "prest:k2", "COUNT(*) OVER ()"}
	row := func(id int64, day any, count int64) []driver.Value {
		var hidden driver.Value
		if day != nil {
			hidden = []byte(day.(string))
		}
		return []driver.Value{id, []byte("n"), hidden, []byte(fmt.Sprint(id)), count}
	}
	const body = `[{"id":1,"name":"n"},{"id":2,"name":"n"}]`

	testCases := []struct {
		description string
		rows        [][]driver.Value
		wantBody    string
		wantLast    keyset.Position
		wantHit     bool
		wantLeft    int
	}{
		{description: "more rows: the position is that of the last returned row", rows: [][]driver.Value{row(1, "2024-01-01", 3), row(2, "2024-01-02", 3)}, wantBody: body, wantLast: keyset.Position{text("2024-01-02"), text("2")}, wantHit: true, wantLeft: 8},
		{description: "an exactly full page is not a hit", rows: [][]driver.Value{row(1, "2024-01-01", 2), row(2, "2024-01-02", 2)}, wantBody: body, wantLast: keyset.Position{text("2024-01-02"), text("2")}, wantLeft: 8},
		{description: "NULL is a position", rows: [][]driver.Value{row(1, nil, 3), row(2, nil, 3)}, wantBody: body, wantLast: keyset.Position{nil, text("2")}, wantHit: true, wantLeft: 8},
		{description: "a zero date is not a position", rows: [][]driver.Value{row(1, "0000-00-00", 3), row(2, "0000-00-00", 3)}, wantBody: body, wantHit: true, wantLeft: 8},
		{description: "a partial date is not a position", rows: [][]driver.Value{row(1, "2024-01-01", 3), row(2, "2024-02-00", 3)}, wantBody: body, wantHit: true, wantLeft: 8},
		{description: "no rows, no position", wantBody: `[]`, wantLeft: 10},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			a, mock := withMock(t)
			a.cfg.HTTPMaxRows = 10
			rows := sqlmock.NewRows(header)
			for _, values := range tc.rows {
				rows.AddRow(values...)
			}
			// The page size is reserved, not http.max_rows.
			expectGuardedQuery(mock, bounded(probed, "")).WithArgs(int64(3), int64(2)).WillReturnRows(rows)

			b := rowbudget.New(10)
			truncation := rowbudget.NewTruncation(2, page)
			truncation.Expect(st)
			sc := a.QueryCtx(rowbudget.WithTruncation(rowbudget.WithBudget(shopCtx(), b), truncation), st.SQL, st.Values...)
			require.NoError(t, sc.Err())
			require.Equal(t, tc.wantBody, string(sc.Bytes()))
			require.Equal(t, tc.wantLast, truncation.Last())
			require.Equal(t, tc.wantHit, truncation.Hit())
			require.Equal(t, tc.wantLeft, b.Remaining())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// ORDER BY compares max_sort_length bytes of a text's sort key and the position
// all of it, so rows can tie in one and not in the other. The statement pins the
// length its kinds were computed for; the hint works only in the outermost
// statement. A page that begins or ends with a marked text is read again with
// the whole keys sorted.
func TestMySQLKeysetQueryPinsTheSortLength(t *testing.T) {
	t.Parallel()
	const long = "CHAR(1024,514)"
	type answer struct {
		hint   string
		values []string
		err    error
	}
	pinned, whole := "/*+ SET_VAR(max_sort_length=1024) */ ", "/*+ SET_VAR(max_sort_length=4080) */ "
	testCases := []struct {
		description string
		kind        string
		answers     []answer
		wantErr     error
		wantBody    string
		wantLast    keyset.Position
	}{
		{
			description: "text that is never cut", kind: "CHAR(4000,0)",
			answers:  []answer{{hint: "/*+ SET_VAR(max_sort_length=4000) */ ", values: []string{"a", "b"}}},
			wantBody: `[{"id":0},{"id":1}]`, wantLast: keyset.Position{text("b"), text("1")},
		},
		{
			description: "short text", kind: long,
			answers:  []answer{{hint: pinned, values: []string{"=a", "=!b"}}},
			wantBody: `[{"id":0},{"id":1}]`, wantLast: keyset.Position{text("!b"), text("1")},
		},
		{
			description: "a long last text: the second read is the one returned", kind: long,
			answers:  []answer{{hint: pinned, values: []string{"=a", "!b"}}, {hint: whole, values: []string{"!c"}}},
			wantBody: `[{"id":0}]`, wantLast: keyset.Position{text("c"), text("0")},
		},
		{
			description: "a long first text", kind: long,
			answers:  []answer{{hint: pinned, values: []string{"!a", "=b"}}, {hint: whole, values: []string{"!a", "=c"}}},
			wantBody: `[{"id":0},{"id":1}]`, wantLast: keyset.Position{text("c"), text("1")},
		},
		{
			description: "a long text in the middle does not matter", kind: long,
			answers:  []answer{{hint: pinned, values: []string{"=a", "!b", "=c"}}},
			wantBody: `[{"id":0},{"id":1},{"id":2}]`, wantLast: keyset.Position{text("c"), text("2")},
		},
		{
			description: "no sort memory for whole keys: an error, never a page that could lose rows", kind: long,
			answers: []answer{{hint: pinned, values: []string{"=a", "!b"}}, {hint: whole, err: &mysql.MySQLError{Number: 1038}}},
			wantErr: &mysql.MySQLError{Number: 1038},
		},
		{
			description: "another error of the second read is returned", kind: long,
			answers: []answer{{hint: pinned, values: []string{"!b"}}, {hint: whole, err: &mysql.MySQLError{Number: 1205}}},
			wantErr: &mysql.MySQLError{Number: 1205},
		},
		{
			description: "a text without its mark is not a position", kind: long,
			answers:  []answer{{hint: pinned, values: []string{"=a", ""}}},
			wantBody: `[{"id":0},{"id":1}]`,
		},
		{
			description: "no text, no hint", kind: "SIGNED",
			answers:  []answer{{values: []string{"7"}}},
			wantBody: `[{"id":0}]`, wantLast: keyset.Position{text("7"), text("0")},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			a, mock := withMock(t)
			a.cfg.HTTPMaxRows = 10
			st, err := a.KeysetSelect(keyset.Read{
				Ref: itemsRef, Fields: []string{"id", "id"}, Page: "LIMIT 4 OFFSET 0",
				Order:   []keyset.Term{{Column: "c"}, {Column: "id"}},
				Columns: []keyset.Column{{Kind: tc.kind}, {Kind: "SIGNED"}},
			})
			require.NoError(t, err)
			probed := strings.TrimSuffix(st.SQL, "LIMIT 4 OFFSET 0") + "LIMIT 5 OFFSET 0"
			for i, answer := range tc.answers {
				hinted := func(columns string) guardedQuery {
					g := bounded(probed, columns)
					if i > 0 {
						g.inner = ""
					}
					g.wrap = strings.Replace(g.wrap, "SELECT ", "SELECT "+answer.hint, 1)
					return g
				}
				expectGuardedQuery(mock, hinted("")).WillReturnError(&mysql.MySQLError{Number: 1060})
				mock.ExpectQuery("(\n" + probed + "\n) LIMIT 0").
					WillReturnRows(sqlmock.NewRows([]string{"id", "id", "prest:k1", "prest:k2"}))
				second := expectGuardedQuery(mock, hinted(" (`prest_c1`, `prest_c2`, `prest_c3`, `prest_c4`)"))
				if answer.err != nil {
					second.WillReturnError(answer.err)
					continue
				}
				rows := sqlmock.NewRows([]string{"prest_c1", "prest_c2", "prest_c3", "prest_c4", "n"})
				for id, value := range answer.values {
					rows.AddRow(int64(id), int64(id), []byte(value), []byte(fmt.Sprint(id)), int64(len(answer.values)))
				}
				second.WillReturnRows(rows)
			}
			b := rowbudget.New(10)
			truncation := rowbudget.NewTruncation(4, "LIMIT 4 OFFSET 0")
			truncation.Expect(st)
			sc := a.QueryCtx(rowbudget.WithTruncation(rowbudget.WithBudget(shopCtx(), b), truncation), st.SQL)
			require.Equal(t, tc.wantLast, truncation.Last())
			require.NoError(t, mock.ExpectationsWereMet())
			require.Equal(t, tc.wantBody, string(sc.Bytes()))
			if tc.wantErr != nil {
				require.ErrorAs(t, sc.Err(), new(*mysql.MySQLError))
				require.Equal(t, 10, b.Remaining())
				return
			}
			require.NoError(t, sc.Err())
			require.Equal(t, 10-strings.Count(tc.wantBody, "id"), b.Remaining())
		})
	}
}

// Only one of two text columns can outgrow the sort: its length decides the
// second read, and only its value carries a mark.
func TestMySQLKeysetMarkedAndUnmarkedText(t *testing.T) {
	t.Parallel()
	const stmt = "SELECT 1"
	for _, kinds := range [][]string{{"CHAR(1024,514)", "CHAR(1024,0)"}, {"CHAR(1024,0)", "CHAR(1024,514)"}} {
		keys := newHiddenKeys(keyset.Statement{Hidden: 2, Position: strings.Join(kinds, ";")})
		require.Equal(t, "SELECT /*+ SET_VAR(max_sort_length=1024) */ 1", keys.pinSortLength(stmt))
		whole := keys.sortedWhole()
		require.Equal(t, "SELECT /*+ SET_VAR(max_sort_length=4080) */ 1", whole.pinSortLength(stmt))
		for _, target := range whole.pointers() {
			require.NoError(t, target.(*sql.NullString).Scan("!b"))
		}
		whole.scanned()
		want := keyset.Position{text("b"), text("!b")}
		if kinds[0] == "CHAR(1024,0)" {
			want[0], want[1] = want[1], want[0]
		}
		require.Equal(t, want, whole.position())
	}
	unmarked := newHiddenKeys(keyset.Statement{Hidden: 1, Position: "CHAR(1024,0)"}).sortedWhole()
	require.Equal(t, "SELECT /*+ SET_VAR(max_sort_length=1024) */ 1", unmarked.pinSortLength(stmt))
}

// A duplicate name makes MySQL refuse the derived table with 1060; the second
// statement names the columns by position, hidden ones included.
func TestMySQLKeysetQueryWithDuplicateNames(t *testing.T) {
	t.Parallel()
	const page = "LIMIT 2 OFFSET 0"
	a, mock := withMock(t)
	a.cfg.HTTPMaxRows = 10
	read := keysetRead("SIGNED", keyset.Term{Column: "id"}, false, text("4"))
	read.Fields, read.Page = []string{"id", "id"}, page
	st, err := a.KeysetSelect(read)
	require.NoError(t, err)
	probed := strings.TrimSuffix(st.SQL, page) + "LIMIT 3 OFFSET 0"

	expectGuardedQuery(mock, bounded(probed, "")).WithArgs("4", "4", int64(3), int64(2)).
		WillReturnError(&mysql.MySQLError{Number: 1060})
	mock.ExpectQuery("("+"\n"+probed+"\n) LIMIT 0").WithArgs("4", "4").
		WillReturnRows(sqlmock.NewRows([]string{"id", "id", "prest:k1"}))
	expectGuardedQuery(mock, bounded(probed, " (`prest_c1`, `prest_c2`, `prest_c3`)")).
		WithArgs("4", "4", int64(3), int64(2)).
		WillReturnRows(sqlmock.NewRows([]string{"prest_c1", "prest_c2", "prest_c3", "COUNT(*) OVER ()"}).
			AddRow(int64(5), int64(5), []byte("5"), int64(3)).
			AddRow(int64(6), int64(6), []byte("6"), int64(3)))

	truncation := rowbudget.NewTruncation(2, page)
	truncation.Expect(st)
	sc := a.QueryCtx(rowbudget.WithTruncation(rowbudget.WithBudget(shopCtx(), rowbudget.New(10)), truncation), st.SQL, st.Values...)
	require.NoError(t, sc.Err())
	require.Equal(t, `[{"id":5},{"id":6}]`, string(sc.Bytes()))
	require.Equal(t, keyset.Position{text("6")}, truncation.Last())
	require.True(t, truncation.Hit())
	require.NoError(t, mock.ExpectationsWereMet())
}

// A NULL element means SQL NULL to keyset.Positions, so a value that cannot be
// bound again must take the whole position with it, whichever term it is in.
func TestMySQLKeysetPositionIsWholeOrNil(t *testing.T) {
	t.Parallel()
	valid := map[string]string{"SIGNED": "4", "DATE": "2024-01-02", "DATETIME(0)": "2024-01-02 03:04:05", "TIMESTAMP": "1730613599.5", "CHAR(1024,0)": "x"}
	broken := map[string][]string{
		"DATE":         {"0000-00-00", "2024-00-10", "2024-02-00", "2023-02-31", "0000-05-05"},
		"DATETIME(0)":  {"0000-00-00 00:00:00", "2024-00-00 10:00:00"},
		"TIMESTAMP":    {"0", "0.000000"},
		"CHAR(1024,0)": {"\xff"},
	}
	position := func(kinds []string, values ...any) keyset.Position {
		keys := newHiddenKeys(keyset.Statement{Hidden: len(kinds), Position: strings.Join(kinds, ";")})
		for i, target := range keys.pointers() {
			require.NoError(t, target.(*sql.NullString).Scan(values[i]))
		}
		keys.scanned()
		return keys.position()
	}
	for kind, values := range broken {
		for _, value := range values {
			require.Nil(t, position([]string{kind, "SIGNED"}, value, "4"), "%s %q first", kind, value)
			require.Nil(t, position([]string{"SIGNED", kind}, "4", value), "%s %q last", kind, value)
			require.Nil(t, position([]string{kind, "SIGNED", "SIGNED"}, value, nil, "4"), "%s %q beside a NULL", kind, value)
		}
		require.Equal(t, keyset.Position{text(valid[kind]), text("4")}, position([]string{kind, "SIGNED"}, valid[kind], "4"))
		require.Equal(t, keyset.Position{nil, text("4")}, position([]string{kind, "SIGNED"}, nil, "4"))
	}
}

func TestMySQLKeysetLeavesOtherStatementsAlone(t *testing.T) {
	t.Parallel()
	const page = "LIMIT 2 OFFSET 0"
	read := keysetRead("SIGNED", keyset.Term{Column: "id"}, false, nil)
	read.After, read.Page = nil, page

	testCases := []struct {
		description string
		sent        string
		budget      int
		columns     []string
		count       int64
		wantArgs    []driver.Value
		wantErr     error
		wantBody    string
	}{
		{description: "another statement keeps all its columns and leaves no position", sent: "SELECT `id` FROM `shop`.`other` " + page, budget: 10, columns: []string{"id"}, count: 2, wantArgs: []driver.Value{int64(3), int64(2)}, wantBody: `[{"id":1},{"id":2}]`},
		{description: "a partly spent budget refuses a longer page", budget: 1, columns: []string{"id", "prest:k1"}, count: 2, wantArgs: []driver.Value{int64(2), int64(1)}, wantErr: dberr.ErrTooManyRows},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			a, mock := withMock(t)
			a.cfg.HTTPMaxRows = 10
			st, err := a.KeysetSelect(read)
			require.NoError(t, err)
			sent := tc.sent
			if sent == "" {
				sent = st.SQL
			}
			expectGuardedQuery(mock, bounded(strings.TrimSuffix(sent, page)+"LIMIT 3 OFFSET 0", "")).
				WithArgs(tc.wantArgs...).
				WillReturnRows(countedRows(tc.columns, min(2, tc.budget), tc.count))
			truncation := rowbudget.NewTruncation(2, page)
			truncation.Expect(st)
			sc := a.QueryCtx(rowbudget.WithTruncation(rowbudget.WithBudget(shopCtx(), rowbudget.New(tc.budget)), truncation), sent)
			require.ErrorIs(t, sc.Err(), tc.wantErr)
			require.Equal(t, tc.wantBody, string(sc.Bytes()))
			require.Nil(t, truncation.Last())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

var keysetHeader = []string{"seq", "name", "data_type", "column_type", "nullable", "length", "num", "scale", "fsp", "charset", "sortlen", "sort_limit"}

type catalogRow = []driver.Value

func column(name, dataType, columnType, nullable string, length, precision, scale, fsp, charset any) catalogRow {
	return catalogRow{int64(0), name, dataType, columnType, nullable, length, precision, scale, fsp, charset, nil, int64(1024)}
}

// sorted is a text column of a collation with the given SORTLEN, read on a
// server with the given max_sort_length (1024 at least).
func sorted(columnType string, length int64, charset string, sortlen, limit any) catalogRow {
	dataType, _, _ := strings.Cut(columnType, "(")
	row := column("c", dataType, columnType, "NO", length, nil, nil, nil, charset)
	row[10], row[11] = sortlen, limit
	return row
}

func intColumn(name, nullable string) catalogRow {
	return column(name, "int", "int", nullable, nil, int64(10), int64(0), nil, nil)
}

func keyPart(seq int64, name string) catalogRow {
	return catalogRow{seq, name, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil}
}

func expectKeysetLookup(mock sqlmock.Sqlmock, ref keyset.Ref) *sqlmock.ExpectedQuery {
	return mock.ExpectQuery(statements.KeysetColumns).WithArgs(ref.Schema, ref.Table, ref.Schema, ref.Table)
}

func catalogRows(rows ...catalogRow) *sqlmock.Rows {
	out := sqlmock.NewRows(keysetHeader)
	for _, r := range rows {
		out.AddRow(r...)
	}
	return out
}

func TestMySQLKeysetTable(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		description string
		rows        []catalogRow
		want        keyset.Table
	}{
		{
			description: "a composite key comes back in index order, with the nullable flags",
			rows:        []catalogRow{intColumn("a", "NO"), intColumn("b", "NO"), intColumn("c", "YES"), keyPart(1, "b"), keyPart(2, "a")},
			want: keyset.Table{Key: []string{"b", "a"}, Columns: map[string]keyset.Column{
				"a": {Kind: "SIGNED"}, "b": {Kind: "SIGNED"}, "c": {Kind: "SIGNED", Nullable: true},
			}},
		},
		{
			description: "half a key is no key: the user cannot read column b",
			rows:        []catalogRow{intColumn("a", "NO"), keyPart(1, "a"), keyPart(2, "b")},
		},
		{
			description: "a key of a type that cannot be compared exactly is no key",
			rows:        []catalogRow{column("id", "double", "double", "NO", nil, int64(22), nil, nil, nil), keyPart(1, "id")},
		},
		{description: "no key", rows: []catalogRow{intColumn("a", "NO")}},
		{description: "no such table"},
		{
			description: "a column whose name cannot be quoted is left out",
			rows:        []catalogRow{intColumn("id", "NO"), intColumn("a.b", "NO"), intColumn("a`b", "NO"), keyPart(1, "id")},
			want:        keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{"id": {Kind: "SIGNED"}}},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			a, mock := withMock(t)
			expectKeysetLookup(mock, itemsRef).WillReturnRows(catalogRows(tc.rows...))
			for range 2 {
				table, err := a.KeysetTable(shopCtx(), itemsRef)
				require.NoError(t, err)
				require.Equal(t, tc.want, table)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestMySQLKeysetKinds(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		row  catalogRow
		want string
	}{
		{column("c", "tinyint", "tinyint(1)", "NO", nil, 3, 0, nil, nil), "SIGNED"},
		{column("c", "smallint", "smallint unsigned", "NO", nil, 5, 0, nil, nil), "UNSIGNED"},
		{column("c", "mediumint", "mediumint", "NO", nil, 7, 0, nil, nil), "SIGNED"},
		{column("c", "int", "int(10) unsigned zerofill", "NO", nil, 10, 0, nil, nil), "UNSIGNED"},
		{column("c", "bigint", "bigint unsigned", "NO", nil, 20, 0, nil, nil), "UNSIGNED"},
		{column("c", "year", "year", "NO", nil, nil, nil, nil, nil), "UNSIGNED"},
		{column("c", "decimal", "decimal(20,5) unsigned", "NO", nil, 20, 5, nil, nil), "DECIMAL(20,5)"},
		// PAD SPACE sort keys are cut at max_sort_length. One weight for a
		// character always fits; the collations with SORTLEN 8 can need sixteen
		// bytes for one, so from 65 characters on the row is checked.
		{sorted("char(36)", 36, "ascii", 1, 1024), "CHAR(1024,0)"},
		{sorted("varchar(255)", 255, "utf8mb4", 1, 1024), "CHAR(1024,0)"},
		{sorted("varchar(255)", 255, "utf8mb4", 0, 1024), "CHAR(1024,0)"},
		{sorted("varchar(255)", 255, "latin1", 2, 1024), "CHAR(1024,0)"},
		{sorted("varchar(64)", 64, "utf8mb4", 8, 1024), "CHAR(1024,0)"},
		{sorted("varchar(65)", 65, "utf8mb4", 8, 1024), "CHAR(1024,894)"},
		{sorted("varchar(255)", 255, "utf8mb3", 8, 1024), "CHAR(1024,514)"},
		{sorted("varchar(255)", 255, "utf8mb4", 8, 4000), "CHAR(4000,3490)"},
		{sorted("varchar(255)", 255, "utf8mb4", 8, 8388608), "CHAR(8388608,0)"},
		{sorted("varchar(255)", 255, "utf8mb4", 24, 1024), "CHAR(1024,0)"},
		{sorted("varchar(20)", 20, "utf8mb4", nil, 1024), ""},
		{column("c", "binary", "binary(16)", "NO", 16, nil, nil, nil, nil), "BINARY"},
		{column("c", "varbinary", "varbinary(255)", "NO", 255, nil, nil, nil, nil), "BINARY"},
		{column("c", "date", "date", "NO", nil, nil, nil, nil, nil), "DATE"},
		{column("c", "datetime", "datetime(6)", "NO", nil, nil, nil, 6, nil), "DATETIME(6)"},
		{column("c", "time", "time", "NO", nil, nil, nil, 0, nil), "TIME(0)"},
		{column("c", "timestamp", "timestamp(3)", "NO", nil, nil, nil, 3, nil), "TIMESTAMP"},

		{sorted("varchar(256)", 256, "utf8mb4", 1, 1024), ""},
		{sorted("varchar(20)", 20, "sjis", 1, 1024), ""},
		{column("c", "varbinary", "varbinary(256)", "NO", 256, nil, nil, nil, nil), ""},
		{column("c", "float", "float", "NO", nil, 12, nil, nil, nil), ""},
		{column("c", "double", "double", "NO", nil, 22, nil, nil, nil), ""},
		{column("c", "text", "text", "NO", 65535, nil, nil, nil, "utf8mb4"), ""},
		{column("c", "blob", "blob", "NO", 65535, nil, nil, nil, nil), ""},
		{column("c", "enum", "enum('b','a')", "NO", 1, nil, nil, nil, "utf8mb4"), ""},
		{column("c", "set", "set('b','a')", "NO", 3, nil, nil, nil, "utf8mb4"), ""},
		{column("c", "bit", "bit(1)", "NO", nil, 1, nil, nil, nil), ""},
		{column("c", "json", "json", "NO", nil, nil, nil, nil, nil), ""},
		{column("c", "geometry", "geometry", "NO", nil, nil, nil, nil, nil), ""},
		{column("c", "vector", "vector(3)", "NO", 12, nil, nil, nil, nil), ""},
	}
	for _, tc := range testCases {
		t.Run(fmt.Sprint(tc.row[3], tc.row[9:]), func(t *testing.T) {
			t.Parallel()
			a, mock := withMock(t)
			expectKeysetLookup(mock, itemsRef).WillReturnRows(catalogRows(intColumn("id", "NO"), tc.row, keyPart(1, "id")))
			table, err := a.KeysetTable(shopCtx(), itemsRef)
			require.NoError(t, err)
			got, listed := table.Columns["c"]
			require.Equal(t, tc.want, got.Kind)
			require.Equal(t, tc.want != "", listed)
			if !listed {
				return
			}
			// Every reported kind is one KeysetSelect knows.
			_, err = a.KeysetSelect(keysetRead(got.Kind, keyset.Term{Column: "c"}, false, nil))
			require.NoError(t, err)
		})
	}
}

// Not parallel: it replaces the default logger.
func TestMySQLKeysetTableErrors(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	for _, number := range []uint16{1044, 1142, 1143, 1146} {
		t.Run(fmt.Sprintf("%d is logged once and cached as no key", number), func(t *testing.T) {
			logged.Reset()
			a, mock := withMock(t)
			expectKeysetLookup(mock, itemsRef).WillReturnError(&mysql.MySQLError{Number: number, Message: "denied to app@host"})
			for range 3 {
				table, err := a.KeysetTable(shopCtx(), itemsRef)
				require.NoError(t, err)
				require.Empty(t, table)
			}
			require.NoError(t, mock.ExpectationsWereMet())
			require.Equal(t, 1, strings.Count(logged.String(), "\n"))
			require.NotContains(t, logged.String(), "app@host")
		})
	}

	passing := []struct {
		description string
		err         error
		want        error
	}{
		{"unavailable", mysql.ErrInvalidConn, dberr.ErrUnavailable},
		{"cancelled", context.Canceled, context.Canceled},
		{"timeout", context.DeadlineExceeded, context.DeadlineExceeded},
		{"unknown", &mysql.MySQLError{Number: 1105}, &mysql.MySQLError{Number: 1105}},
	}
	for _, tc := range passing {
		t.Run(tc.description+" is returned and not cached", func(t *testing.T) {
			a, mock := withMock(t)
			expectKeysetLookup(mock, itemsRef).WillReturnError(tc.err)
			expectKeysetLookup(mock, itemsRef).WillReturnRows(catalogRows(intColumn("id", "NO"), keyPart(1, "id")))
			table, err := a.KeysetTable(shopCtx(), itemsRef)
			require.ErrorIs(t, err, tc.want)
			require.Empty(t, table)
			table, err = a.KeysetTable(shopCtx(), itemsRef)
			require.NoError(t, err)
			require.Equal(t, []string{"id"}, table.Key)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("a broken row is returned and not cached", func(t *testing.T) {
		a, mock := withMock(t)
		boom := errors.New("boom")
		expectKeysetLookup(mock, itemsRef).WillReturnRows(catalogRows(intColumn("id", "NO"), keyPart(1, "id")).RowError(1, boom))
		_, err := a.KeysetTable(shopCtx(), itemsRef)
		require.ErrorIs(t, err, boom)
		expectKeysetLookup(mock, itemsRef).WillReturnRows(catalogRows(catalogRow{"x", "id", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil}))
		_, err = a.KeysetTable(shopCtx(), itemsRef)
		require.Error(t, err)
	})

	t.Run("an unknown alias is an error", func(t *testing.T) {
		a, _ := withMock(t)
		_, err := a.KeysetTable(context.WithValue(context.Background(), pctx.DBNameKey, "elsewhere"), itemsRef)
		require.Error(t, err)
	})
}

// Each part of the lookup keeps rows from being lost; the mock cannot show it.
func TestMySQLKeysetLookupText(t *testing.T) {
	t.Parallel()
	for reason, part := range map[string]string{
		"COLUMNS hides key parts the user cannot read":               "FROM information_schema.STATISTICS",
		"a view has no key of its own":                               "t.TABLE_TYPE = 'BASE TABLE'",
		"a padded CHAR does not compare the way its index is sorted": "AND NOT (c.DATA_TYPE = 'char' AND FIND_IN_SET('PAD_CHAR_TO_FULL_LENGTH', @@SESSION.sql_mode))",
		"a server that cuts sort keys shorter is raised to 1024":     "GREATEST(@@SESSION.max_sort_length, 1024)",
		"the key order is the index order":                           "ORDER BY 1",
	} {
		require.Contains(t, statements.KeysetColumns, part, reason)
	}
}

func TestMySQLKeysetTableExpires(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	now := time.Unix(0, 0)
	a.keys = keyset.NewCache(func() time.Time { return now })
	for range 2 {
		expectKeysetLookup(mock, itemsRef).WillReturnRows(catalogRows(intColumn("id", "NO"), keyPart(1, "id")))
	}
	for _, after := range []time.Duration{0, 29 * time.Second, 31 * time.Second} {
		now = time.Unix(0, 0).Add(after)
		_, err := a.KeysetTable(shopCtx(), itemsRef)
		require.NoError(t, err)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestMySQLKeysetStale(t *testing.T) {
	t.Parallel()
	raw := func(number uint16) error {
		return &mysql.MySQLError{Number: number, SQLState: [5]byte{'4', '2', '0', '0', '0'}}
	}
	testCases := []struct {
		description string
		err         error
		want        bool
	}{
		{"unknown column", raw(1054), true},
		{"unknown column as QueryCtx returns it", wrapDriver(raw(1054)), true},
		{"unknown column inside another error", fmt.Errorf("guard: %w", raw(1054)), true},
		{"column denied", raw(1143), true},
		{"column denied as QueryCtx returns it", wrapDriver(raw(1143)), true},
		{"column denied inside another error", fmt.Errorf("guard: %w", wrapDriver(raw(1143))), true},
		{"no error", nil, false},
		{"another integrity error", &dberr.IntegrityError{Kind: dberr.IntegrityUnique}, false},
		{"syntax error", raw(1064), false},
		{"missing table", wrapDriver(raw(1146)), false},
		{"unavailable", dberr.ErrUnavailable, false},
		{"too many rows", dberr.ErrTooManyRows, false},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			a, _ := withMock(t)
			a.keys.Put(itemsRef, keyset.Table{Key: []string{"id"}})
			require.Equal(t, tc.want, a.KeysetStale(itemsRef, tc.err))
			_, cached := a.keys.Get(itemsRef)
			require.Equal(t, !tc.want, cached)
		})
	}
}

func FuzzMySQLKeysetValue(f *testing.F) {
	kinds := []string{"SIGNED", "UNSIGNED", "DECIMAL(10,2)", "CHAR(1024,514)", "BINARY", "DATE", "DATETIME(6)", "TIME(3)", "TIMESTAMP"}
	for i, seed := range []string{"1", "-1", "1.50", "a", "00FF", "2024-02-29", "2024-02-29 00:00:00.000000", "-01:00:00.000", "1730613599.5"} {
		f.Add(uint8(i), seed)
	}
	a := New(testCfg()).(adapters.KeysetReader)
	f.Fuzz(func(t *testing.T, kind uint8, value string) {
		read := keysetRead(kinds[int(kind)%len(kinds)], keyset.Term{Column: "c"}, false, &value)
		st, err := a.KeysetSelect(read)
		if err != nil {
			require.ErrorIs(t, err, keyset.ErrInvalid)
			return
		}
		require.Equal(t, strings.Count(st.SQL, "?"), len(st.Values))
		for _, bound := range st.Values {
			if seconds, ok := bound.(int64); ok {
				require.Positive(t, seconds)
				require.LessOrEqual(t, seconds, int64(math.MaxInt32))
				continue
			}
			require.Equal(t, value, bound)
		}
	})
}
