package rowbudget

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/keyset"
)

const lastPage = "LIMIT 5 OFFSET 10"

// Probe widens only the clause that ends the statement: anywhere else one more
// row could change what the statement computes.
func TestTruncationProbe(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, sql, want string
		clauses         []string
		probed          bool
	}{
		{"clause at the end", "SELECT * FROM t " + lastPage, "SELECT * FROM t LIMIT 6 OFFSET 10", []string{lastPage}, true},
		{"trailing newline", "SELECT 1 " + lastPage + "\n", "SELECT 1 LIMIT 6 OFFSET 10\n", []string{lastPage}, true},
		{"trailing semicolon", "SELECT 1 " + lastPage + " ;\n", "SELECT 1 LIMIT 6 OFFSET 10 ;\n", []string{lastPage}, true},
		{"clause in a subquery", "SELECT count(*) FROM (SELECT 1 " + lastPage + ") s", "SELECT count(*) FROM (SELECT 1 " + lastPage + ") s", []string{lastPage}, false},
		{"no clause", "SELECT 1", "SELECT 1", nil, false},
		{"another clause", "SELECT 1 LIMIT 3 OFFSET 0", "SELECT 1 LIMIT 3 OFFSET 0", []string{lastPage}, false},
		// a page the caller sized is not the cap's cut, so it is not widened
		{"clause with another size", "SELECT 1 LIMIT 3 OFFSET 0", "SELECT 1 LIMIT 3 OFFSET 0", []string{"LIMIT 3 OFFSET 0"}, false},
		// the same text twice: the capped one may be the inner one
		{"capped clause repeated", "SELECT * FROM (SELECT 1 " + lastPage + ") s " + lastPage,
			"SELECT * FROM (SELECT 1 " + lastPage + ") s LIMIT 6 OFFSET 10", []string{lastPage}, false},
		// the inner cut stays invisible, so the statement does not count as probed
		{"two capped clauses", "SELECT * FROM (SELECT 1 LIMIT 5 OFFSET 0) s " + lastPage,
			"SELECT * FROM (SELECT 1 LIMIT 5 OFFSET 0) s LIMIT 6 OFFSET 10", []string{"LIMIT 5 OFFSET 0", lastPage}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			trunc := NewTruncation(5, tc.clauses...)
			require.Equal(t, tc.want, trunc.Probe(tc.sql))
			require.Equal(t, tc.probed, trunc.Probed())
			require.False(t, trunc.Hit())
		})
	}
}

// Cut accepts only the limit itself. A budget that earlier statements spent
// grants fewer rows, and cutting there would skip rows between pages.
func TestTruncationCut(t *testing.T) {
	t.Parallel()

	trunc := NewTruncation(5)
	require.False(t, trunc.Cut(4))
	require.False(t, trunc.Cut(0))
	require.False(t, trunc.Cut(6))
	require.False(t, trunc.Hit())
	require.True(t, trunc.Cut(5))
	require.True(t, trunc.Hit())

	require.False(t, NewTruncation(0).Cut(0), "a zero limit never cuts")
}

func TestTruncationContext(t *testing.T) {
	t.Parallel()

	none := TruncationFrom(context.Background())
	require.Nil(t, none)
	require.Equal(t, "SELECT 1", none.Probe("SELECT 1"))
	require.False(t, none.Cut(5))
	require.False(t, none.Hit())
	require.False(t, none.Probed())

	trunc := NewTruncation(5)
	require.Same(t, trunc, TruncationFrom(WithTruncation(context.Background(), trunc)))
	require.Nil(t, TruncationFrom(WithTruncation(context.Background(), nil)))
}

// Want is what a read reserves: its own page, or everything when it did not opt in.
func TestTruncationWant(t *testing.T) {
	t.Parallel()

	var none *Truncation
	require.Equal(t, 10000, none.Want(10000))
	require.Equal(t, 10000, NewTruncation(0).Want(10000), "a zero limit has no page")
	require.Equal(t, 10000, NewTruncation(-1).Want(10000))
	require.Equal(t, 7, NewTruncation(7).Want(10000))
	require.Equal(t, 10000, NewTruncation(10000).Want(10000))
	require.Equal(t, 50, NewTruncation(51).Want(50), "never over max_rows")
}

func TestTruncationExpected(t *testing.T) {
	t.Parallel()

	st := keyset.Statement{SQL: "SELECT a LIMIT 5 OFFSET 0", Values: []any{1}, Hidden: 2, Row: "r", Position: "p"}
	trunc := NewTruncation(5, "LIMIT 5 OFFSET 0")
	_, ok := trunc.Expected("")
	require.False(t, ok, "nothing was expected")

	trunc.Expect(st)
	got, ok := trunc.Expected(st.SQL)
	require.True(t, ok)
	require.Equal(t, st, got)
	for _, sql := range []string{"", "SELECT b LIMIT 5 OFFSET 0", st.SQL + " ", st.SQL + ";", trunc.Probe(st.SQL)} {
		got, ok = trunc.Expected(sql)
		require.False(t, ok, sql)
		require.Zero(t, got)
	}

	var none *Truncation
	none.Expect(st)
	_, ok = none.Expected(st.SQL)
	require.False(t, ok)
}

func TestTruncationKeepsPosition(t *testing.T) {
	t.Parallel()

	trunc := NewTruncation(5)
	require.Nil(t, trunc.Last())
	last := keyset.Position{nil, new("7")}
	trunc.Keep(last)
	require.Equal(t, last, trunc.Last())
	require.False(t, trunc.Hit(), "a position alone does not mean more rows")
	trunc.Keep(nil)
	require.Nil(t, trunc.Last(), "a row that cannot be a position clears the one before")

	var none *Truncation
	none.Keep(last)
	require.Nil(t, none.Last())
}
