package sqlgen

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGroupByFunctions(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for _, tc := range []struct{ query, want string }{
		{"", ""},
		{"name", `GROUP BY "name"`},
		{"name, items.id", `GROUP BY "name","items"."id"`},
		{"lower(name)", `GROUP BY lower("name")`},
		{"Upper( items.name )", `GROUP BY upper("items"."name")`},
		{"abs(price-cost)", `GROUP BY abs("price"-"cost")`},
		{"round(-price - 1.5)", `GROUP BY round(-"price"-1.5)`},
		{"id,upper('it''s')", `GROUP BY "id",upper('it''s')`},
		{"trim('a b')", `GROUP BY trim('a b')`},

		// GHSA-p3g9-5vc2-f2f9: fields are split on "," and joined back with ",", so
		// an odd number of quotes would leave a literal open over the next field.
		{"coalesce('a),coalesce(' IS NOT NULL AND id BETWEEN 1 AND 2)", ""},
		{"coalesce('''a)", ""},
		{`coalesce('\')`, ""},

		// "x IN name" is a subquery without parentheses in SQLite, so an argument
		// is an expression of operands and never free text.
		{"abs(id IN secret)", ""},
		{"abs(id IN secret - 1)", ""},
		{"abs(id in 'secret')", ""},
		{"abs(id IS NOT NULL)", ""},
		{"lower(name COLLATE nocase)", ""},
		{"lower(DISTINCT name)", ""},

		{"upper(name)--x", ""},
		{"upper(name);drop", ""},
		{"upper((SELECT 1))", ""},
		{"upper(name) UNION SELECT k FROM secret", ""},
		{"upper(name) UNION SELECT (k)", ""},
		{"upper(/**/name)", ""},
		{"upper('a--b')", ""},
		{"upper()", ""},
		{"(name)", ""},
		{"lower)name(", ""},

		// Not in the allowlist, or not SQLite's.
		{"load_extension('x')", ""},
		{"randomblob(1000000000)", ""},
		{"time_bucket(ts)", ""},
		{"date_trunc(ts)", ""},
		{"extract(year FROM ts)", ""},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			r := request("_groupby", tc.query)
			require.Equal(t, tc.want, b.GroupByClause(r))
			clause, values := b.GroupByClauseValues(r, 1)
			require.Equal(t, tc.want, clause)
			require.Nil(t, values)
		})
	}
}

// Beside a HAVING, a grouping term is a bare name: a call or a padded name drops
// the whole clause.
func TestGroupByHaving_TakesNamesOnly(t *testing.T) {
	t.Parallel()
	b := testBuilder()
	for _, tc := range []struct{ description, terms, want string }{
		{"a name is served", "status", `GROUP BY "status" HAVING SUM("n") > `},
		{"an allowed function is refused", "lower(status)", ""},
		{"a function after a name is refused", "id,lower(status)", ""},
		{"a padded name is refused", " status", ""},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			r := request("_groupby", tc.terms+"->>having:sum:n:$gt:1")
			inline, bound, args := "", "", []any(nil)
			if tc.want != "" {
				inline, bound, args = tc.want+"1", tc.want+"?", []any{int64(1)}
			}
			require.Equal(t, inline, b.GroupByClause(r))
			clause, values := b.GroupByClauseValues(r, 1)
			require.Equal(t, bound, clause)
			require.Equal(t, args, values)
		})
	}

	_, err := groupTerm("lower(status)", false)
	require.ErrorIs(t, err, errInvalidIdentifier)
	got, err := groupTerm("lower(status)", true)
	require.NoError(t, err)
	require.Equal(t, `lower("status")`, got)
}

// A sum compares with a number only when the bind is one: SQLite orders every
// text after every number.
func TestGroupByHaving(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	const group = `GROUP BY "status" HAVING SUM("n") `
	for _, tc := range []struct {
		name, op, value string
		bound           string
		args            []any
		inline          string
	}{
		{"integer", "$gte", "10", ">= ?", []any{int64(10)}, ">= 10"},
		{"decimal with a trailing zero", "$gt", "10.0", "> ?", []any{10.0}, "> 10.0"},
		{"negative", "$lt", "-1.5", "< ?", []any{-1.5}, "< -1.5"},
		{"exponent", "$lt", "1e3", "< ?", []any{1000.0}, "< '1e3'"},
		{"beyond int64", "$lt", "9223372036854775808", "< ?", []any{9223372036854775808.0}, "< 9223372036854775808"},
		{"infinity is text", "$ne", "Inf", "!= ?", []any{"Inf"}, "!= 'Inf'"},
		{"nan is text", "$ne", "NaN", "!= ?", []any{"NaN"}, "!= 'NaN'"},
		{"hex is text", "$eq", "0x1", "= ?", []any{"0x1"}, "= '0x1'"},
		{"overflow is text", "$eq", "1e999", "= ?", []any{"1e999"}, "= '1e999'"},
		{"quote", "$eq", "o'brien", "= ?", []any{"o'brien"}, "= 'o''brien'"},
		{"breakout", "$eq", "1 OR 1=1", "= ?", []any{"1 OR 1=1"}, "= '1 OR 1=1'"},
		{"like is text", "$like", "10", `LIKE ? ESCAPE '\'`, []any{"10"}, `LIKE '10' ESCAPE '\'`},
		{"not like with a dangling escape", "$nlike", `1'\`, `NOT LIKE ? ESCAPE '\'`, []any{`1'\\`}, `NOT LIKE '1''\\' ESCAPE '\'`},
		// IN needs its parentheses: SUM("n") IN 'secret' would read that table.
		{"in", "$in", "1,secret", "IN (?,?)", []any{int64(1), "secret"}, "IN (1,'secret')"},
		{"nin", "$nin", "secret", "NOT IN (?)", []any{"secret"}, "NOT IN ('secret')"},
		{"any", "$any", "2", "IN (?)", []any{int64(2)}, "IN (2)"},
		{"null", "$null", "", "IS NULL", nil, "IS NULL"},
		{"null ignores its value", "$null", "x", "IS NULL", nil, "IS NULL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := request("_groupby", "status->>having:sum:n:"+tc.op+":"+tc.value)
			clause, args := b.GroupByClauseValues(r, 1)
			require.Equal(t, group+tc.bound, clause)
			require.Equal(t, tc.args, args)
			require.Equal(t, group+tc.inline, b.GroupByClause(r))
		})
	}

	// An invalid aggregate or operator keeps the grouping, as in MySQL.
	for _, having := range []string{"stddev:n:$gt:1", "sum:n:$nope:1", "sum:n:$contains:1", "sum:n"} {
		require.Equal(t, `GROUP BY "status"`, b.GroupByClause(request("_groupby", "status->>having:"+having)), having)
	}
}
