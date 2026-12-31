package rowjson

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// keyedRows has a hidden column named like a visible one, so a scan that drops
// hidden columns by name fails.
func keyedRows(rows int) *sqlmock.Rows {
	out := sqlmock.NewRowsWithColumnDefinition(
		sqlmock.NewColumn("v").OfType("JSON", ""),
		sqlmock.NewColumn("id").OfType("INTEGER", int64(0)),
		sqlmock.NewColumn("v").OfType("", ""),
		sqlmock.NewColumn("?").OfType("", ""),
	)
	for i := range rows {
		out.AddRow(`{"a":1}`, int64(i), "thidden", int64(100+i))
	}
	return out
}

func TestKeyed(t *testing.T) {
	t.Parallel()
	const row0, row1 = `{"id":0,"v":{"a":1}}`, `{"id":1,"v":{"a":1}}`
	tests := map[string]struct {
		rows, limit int
		body        string
		last        []any
		n           int
		more        bool
	}{
		"one row past the page gives the last returned row": {3, 2, `[` + row0 + `,` + row1 + `]`, []any{"thidden", int64(101)}, 2, true},
		"a short page gives its last row":                   {1, 2, `[` + row0 + `]`, []any{"thidden", int64(100)}, 1, false},
		"no row gives none":                                 {0, 2, `[]`, nil, 0, false},
		"a page of nothing gives none":                      {1, 0, `[]`, nil, 0, true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			buf, last, n, more, err := Keyed(queryRows(t, keyedRows(tc.rows)), tc.limit, 2, NoCharge)
			require.NoError(t, err)
			require.Equal(t, tc.body, string(buf))
			require.Equal(t, tc.last, last)
			require.Equal(t, tc.n, n)
			require.Equal(t, tc.more, more)
		})
	}
}

func TestKeyedError(t *testing.T) {
	t.Parallel()
	buf, last, _, _, err := Keyed(queryRows(t, keyedRows(2).RowError(1, errConstraint)), 5, 2, NoCharge)
	require.ErrorIs(t, err, errConstraint)
	require.Nil(t, buf)
	require.Nil(t, last)
}
