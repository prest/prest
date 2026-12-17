package mysql

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsSafeSQLExpression(t *testing.T) {
	t.Parallel()

	tests := []struct {
		expr     string
		expected bool
	}{
		// Valid expressions
		{"lower(name)", true},
		{"upper('it''s')", true},
		{"coalesce('a''')", true},
		{"date_trunc('day', created_at)", true},
		{"extract(year FROM ts)", true},

		// GHSA-p3g9-5vc2-f2f9: groupByParts splits _groupby on "," and joins the
		// validated fields back with ",", so a field with an odd number of quotes
		// leaves a literal open that swallows the next field and turns it into a
		// boolean predicate on a hidden column.
		{"coalesce('a)", false},
		{"coalesce(' IS NOT NULL AND id BETWEEN 1 AND 2 AND ssn BETWEEN '123' AND '124')", false},
		{"coalesce('''a)", false},

		// MySQL treats a backslash as an escape inside a literal; the character
		// allowlist rejects it.
		{`coalesce('\')`, false},

		// Pre-existing rejections
		{"upper(name)--x", false},
		{"upper(name);drop", false},
		{"upper((SELECT 1))", false},
		{"pg_sleep(1)", false},
		{"unknown_func(name)", false},
	}

	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.expected, isSafeSQLExpression(tt.expr), "expr=%s", tt.expr)
		})
	}
}

// TestGroupByClause_UnbalancedQuote proves the split-quote _groupby payload
// (GHSA-p3g9-5vc2-f2f9 variant 1) yields no GROUP BY clause at all, while a
// plain allowlisted function still does.
func TestGroupByClause_UnbalancedQuote(t *testing.T) {
	t.Parallel()

	a := New(testCfg()).(*Adapter)

	t.Run("split quote across two fields rejected", func(t *testing.T) {
		t.Parallel()
		r := httptest.NewRequest(http.MethodGet, "/?_groupby=coalesce(%27a),"+
			"coalesce(%27%20IS%20NOT%20NULL%20AND%20id%20BETWEEN%201%20AND%202"+
			"%20AND%20ssn%20BETWEEN%20%27123%27%20AND%20%27124%27)", nil)
		require.Equal(t, "", a.GroupByClause(r))
	})

	t.Run("balanced function kept", func(t *testing.T) {
		t.Parallel()
		r := httptest.NewRequest(http.MethodGet, "/?_groupby=lower(name)", nil)
		require.NotEmpty(t, a.GroupByClause(r))
	})
}
