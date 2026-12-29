package rowjson

import (
	"database/sql"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func queryRows(t *testing.T, mocked *sqlmock.Rows) *sql.Rows {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery("SELECT").WillReturnRows(mocked)
	rows, err := db.Query("SELECT")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rows.Close() })
	return rows
}

func typedRows(declared string, values ...any) *sqlmock.Rows {
	out := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("v").OfType(declared, ""))
	for _, v := range values {
		out.AddRow(v)
	}
	return out
}

func TestObjectValueKinds(t *testing.T) {
	t.Parallel()
	when := time.Date(2024, 3, 2, 10, 20, 30, 123000000, time.UTC)
	cases := []struct {
		name     string
		declared string
		value    any
		want     string
	}{
		{"null", "TEXT", nil, `{"v":null}`},
		{"int64", "INTEGER", int64(math.MinInt64), `{"v":-9223372036854775808}`},
		{"float64", "REAL", 1.5, `{"v":1.5}`},
		{"bool", "BOOLEAN", true, `{"v":true}`},
		{"positive infinity", "REAL", math.Inf(1), `{"v":"Infinity"}`},
		{"negative infinity", "", math.Inf(-1), `{"v":"-Infinity"}`},
		{"text", "TEXT", "a<b", `{"v":"a\u003cb"}`},
		{"date text is unchanged", "DATE", "2024-03-02", `{"v":"2024-03-02"}`},
		{"time", "VARCHAR", when, `{"v":"2024-03-02T10:20:30.123Z"}`},
		{"time in datetime column", "DATETIME", when, `{"v":"2024-03-02T10:20:30.123Z"}`},
		{"blob", "BLOB", []byte{0x00, 0xab}, `{"v":"\\x00ab"}`},
		{"blob in text column", "TEXT", []byte("A"), `{"v":"\\x41"}`},
		{"blob in json column", "JSON", []byte("{}"), `{"v":"\\x7b7d"}`},
		{"empty blob", "", []byte{}, `{"v":"\\x"}`},
		{"valid json", "JSON", `{"a": [1, 2]}`, `{"v":{"a":[1,2]}}`},
		{"valid jsonb, lower case", "jsonb", `[true]`, `{"v":[true]}`},
		{"invalid json", "JSON", `{oops`, `{"v":"{oops"}`},
		{"json text in text column", "TEXT", `[1]`, `{"v":"[1]"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := Object(queryRows(t, typedRows(tc.declared, tc.value)), NoCharge)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(got))
		})
	}
}

func TestArray(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		values  []any
		maxRows int
		want    string
		n       int
		more    bool
	}{
		{"none", nil, 5, `[]`, 0, false},
		{"under the cap", []any{int64(1)}, 5, `[{"v":1}]`, 1, false},
		{"exactly the cap", []any{int64(1), int64(2)}, 2, `[{"v":1},{"v":2}]`, 2, false},
		{"over the cap", []any{int64(1), int64(2), int64(3)}, 2, `[{"v":1},{"v":2}]`, 2, true},
		{"zero cap with a row", []any{int64(1)}, 0, `[]`, 0, true},
		{"zero cap without a row", nil, 0, `[]`, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			buf, n, more, err := Array(queryRows(t, typedRows("INTEGER", tc.values...)), tc.maxRows, NoCharge)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(buf))
			require.Equal(t, tc.n, n)
			require.Equal(t, tc.more, more)
		})
	}
}

func TestObjectNoRow(t *testing.T) {
	t.Parallel()
	got, err := Object(queryRows(t, typedRows("INTEGER")), NoCharge)
	require.NoError(t, err)
	require.Equal(t, "null", string(got))
}

var errConstraint = errors.New("constraint failed")

func failingAtEnd() *sqlmock.Rows {
	return typedRows("INTEGER", int64(1), int64(2)).RowError(1, errConstraint)
}

func TestEndOfRowsError(t *testing.T) {
	t.Parallel()
	buf, n, more, err := Array(queryRows(t, failingAtEnd()), 10, NoCharge)
	require.ErrorIs(t, err, errConstraint)
	require.Nil(t, buf)
	require.Zero(t, n)
	require.False(t, more)

	buf, _, _, err = Array(queryRows(t, failingAtEnd()), 1, NoCharge)
	require.ErrorIs(t, err, errConstraint)
	require.Nil(t, buf)

	buf, err = Object(queryRows(t, failingAtEnd()), NoCharge)
	require.ErrorIs(t, err, errConstraint)
	require.Nil(t, buf)

	buf, _, _, err = Array(queryRows(t, typedRows("INTEGER", int64(1)).RowError(0, errConstraint)), 0, NoCharge)
	require.ErrorIs(t, err, errConstraint)
	require.Nil(t, buf)
}

func TestClosedRows(t *testing.T) {
	t.Parallel()
	rows := queryRows(t, typedRows("INTEGER", int64(1)))
	require.NoError(t, rows.Close())
	_, _, _, err := Array(rows, 1, NoCharge)
	require.Error(t, err)
}
