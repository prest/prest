package mysql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBindValueJSONAsString(t *testing.T) {
	// Objects and arrays bind as strings so interpolateParams does not send
	// them as _binary literals, which JSON columns reject (error 3144).
	got, err := bindValue(map[string]interface{}{"kind": "apparel"})
	require.NoError(t, err)
	require.Equal(t, `{"kind":"apparel"}`, got)

	got, err = bindValue([]interface{}{1, "a"})
	require.NoError(t, err)
	require.Equal(t, `[1,"a"]`, got)

	got, err = bindValue([2]int{1, 2})
	require.NoError(t, err)
	require.Equal(t, `[1,2]`, got)

	got, err = bindValue([]byte("raw"))
	require.NoError(t, err)
	require.Equal(t, []byte("raw"), got)

	got, err = bindValue(nil)
	require.NoError(t, err)
	require.Nil(t, got)

	_, err = bindValue(map[string]interface{}{"bad": make(chan int)})
	require.Error(t, err)
}

// Aggregates without an explicit alias get the lowercase function name, so the
// JSON key matches Postgres ("sum") instead of "SUM(`n`)".
func TestNormalizeGroupFunctionDefaultAlias(t *testing.T) {
	t.Parallel()
	got, err := normalizeGroupFunction("sum:n")
	require.NoError(t, err)
	require.Equal(t, "SUM(`n`) AS `sum`", got)

	got, err = normalizeGroupFunction("avg:*")
	require.NoError(t, err)
	require.Equal(t, "AVG(*) AS `avg`", got)

	got, err = normalizeGroupFunction("sum:n:total")
	require.NoError(t, err)
	require.Equal(t, "SUM(`n`) AS `total`", got)

	a := New(testCfg()).(*Adapter)
	sel, err := a.SelectFields([]string{"status", "max:age"})
	require.NoError(t, err)
	require.Equal(t, "SELECT `status`,MAX(`age`) AS `max` FROM", sel)
}

// Repeated _returning values name each column once in the read-back SELECT, so
// a URL cannot multiply a column in one returned row (S100). Every value is
// validated first: an invalid one fails even when it repeats a valid column.
// Column names are case-insensitive in MySQL, so the key is the lowercased
// last dotted segment, and the first spelling wins. Any * means * alone.
func TestReturningByRequestDedupMySQL(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)
	cases := []struct {
		name    string
		values  []string
		want    string
		invalid bool
	}{
		{"no _returning", nil, "", false},
		{"distinct columns unchanged", []string{"id", "name"}, "`id`, `name`", false},
		{"qualified column unchanged", []string{"items.qty"}, "`items`.`qty`", false},
		{"exact repeat sent once", []string{"name", "name"}, "`name`", false},
		{"case-folded repeat keeps the first spelling", []string{"Name", "name"}, "`Name`", false},
		{"qualified repeat of a bare column", []string{"qty", "items.qty"}, "`qty`", false},
		{"bare repeat of a qualified column", []string{"shop.items.qty", "qty", "id"}, "`shop`.`items`.`qty`, `id`", false},
		{"many repeats stay one column", repeatValue("name", 500), "`name`", false},
		{"star after a column is star alone", []string{"id", "*"}, "*", false},
		{"star before a column is star alone", []string{"*", "id"}, "*", false},
		{"repeated star", []string{"*", "*"}, "*", false},
		{"invalid name after star", []string{"*", "a b"}, "", true},
		{"invalid duplicate is never dropped", []string{"name", "a;b.name"}, "", true},
		{"invalid repeat of an invalid name", []string{"a b", "a b"}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := req("/t")
			q := r.URL.Query()
			for _, v := range tc.values {
				q.Add("_returning", v)
			}
			r.URL.RawQuery = q.Encode()
			got, err := a.ReturningByRequest(r)
			if tc.invalid {
				require.ErrorIs(t, err, errInvalidIdentifier)
				require.Empty(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func repeatValue(v string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = v
	}
	return out
}

// HAVING must use the bare aggregate expression, never the aliased form.
func TestGroupByHavingUsesBareAggregate(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)
	require.Equal(t, "GROUP BY `status` HAVING AVG(`age`) > 18",
		a.GroupByClause(req("/t?_groupby=status->>having:avg:age:$gt:18")))
	clause, vals := a.GroupByClauseValues(req("/t?_groupby=status->>having:sum:n:$gte:5"), 1)
	require.Equal(t, "GROUP BY `status` HAVING SUM(`n`) >= ?", clause)
	require.Equal(t, []any{"5"}, vals)
}
