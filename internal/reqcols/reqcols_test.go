package reqcols

import (
	"net/url"
	"testing"

	"github.com/prest/prest/v2/requestcolumns"
	"github.com/stretchr/testify/require"
)

// TestExtract lists the columns each request position names, exactly where
// the SQL builders read them, so the controller can check each one against
// the field ACL (GHSA-48r9-g6f9-x3gm).
func TestExtract(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{"plain filter", "ssn=$eq.1", []string{"ssn"}},
		{"qualified filter", "employee_secret.ssn=$like.1%25", []string{"employee_secret.ssn"}},
		{"jsonb filter", "meta->>k:jsonb=$eq.v", []string{"meta"}},
		{"jsonb filter with an extra suffix", "meta->>k:jsonb:1=$like.1%25", []string{"meta"}},
		{"jsonb _or group with an extra suffix", "_or=t.meta->>k:jsonb:x=$eq.v", []string{"t.meta"}},
		{"tsquery filter", "doc:tsquery=x", []string{"doc"}},
		{"tsquery filter with a config", "doc$english:tsquery=x", []string{"doc"}},
		{"tsquery filter with a config and an extra suffix", "doc$english:tsquery:1=x", []string{"doc"}},
		{"vecdist filter", "emb:vecdist=l2:lt:[1]:0.5", []string{"emb"}},
		{"or groups", "_or=a=$eq.1 OR b.c=$eq.'x OR y'", []string{"a", "b.c"}},
		{"or legacy separator", "_or=a=$eq.1||b=$eq.2", []string{"a", "b"}},
		{"or group with a leading separator", "_or=OR ssn=$eq.1", []string{"ssn"}},
		{"count star", "_count=*", nil},
		{"count columns", "_count=ssn,id", []string{"ssn", "id"}},
		{"groupby columns", "_groupby=dept,ssn", []string{"dept", "ssn"}},
		{"groupby having", "_groupby=dept->>having:sum:salary:$gt:1", []string{"dept", "salary"}},
		{"groupby having star", "_groupby=dept->>having:count:*:$gt:1", []string{"dept"}},
		{"groupby function", "_groupby=lower(ssn)", []string{"ssn"}},
		{"groupby function literal", "_groupby=upper('x' || ssn)", []string{"ssn"}},
		// groupByParts splits on "," before it sees a function, so a
		// multi-argument call never reaches SQL and names no column.
		{"groupby multi-arg function dropped", "_groupby=date_trunc('day', created_at)", nil},
		{"groupby function with a signed column", "_groupby=abs(-salary)", []string{"salary"}},
		{"groupby function with an expression", "_groupby=abs(id-salary)", []string{"id", "salary"}},
		{"groupby function with spaces around the dot", "_groupby=lower(t . ssn)", []string{"t.ssn"}},
		{"groupby function over numbers", "_groupby=round(1.5)", nil},
		{"groupby function over a column that reads as a number", "_groupby=lower(nan)", []string{"nan"}},
		// What the parser cannot read is returned as written, so it is refused.
		{"groupby function over a name starting with a digit", "_groupby=lower(2fa_secret)", []string{"lower(2fa_secret)"}},
		{"groupby function with an unbalanced quote", "_groupby=abs('-ssn)", []string{"abs('-ssn)"}},
		// GHSA-p3g9-5vc2-f2f9: numeric literals, signs and doubled quotes must not hide a column.
		{"groupby function minus an integer", "_groupby=abs(salary-1)", []string{"salary"}},
		{"groupby function minus a decimal", "_groupby=abs(salary - 1.5)", []string{"salary"}},
		{"groupby function minus a leading-dot decimal", "_groupby=round(t.salary-.5)", []string{"t.salary"}},
		{"groupby function with a doubled quote literal", "_groupby=upper('it''s' || ssn)", []string{"ssn"}},
		{"groupby function with chained integers", "_groupby=abs(salary-2147483647-100000)", []string{"salary"}},
		// Variant 1 of the advisory: odd quotes across two comma-split parts. Each
		// part is returned as written, so the controller refuses it.
		{"groupby odd-quote parts kept as written", "_groupby=coalesce('a),coalesce(' IS NOT NULL AND id BETWEEN 1 AND 2 AND ssn BETWEEN '123' AND '124')",
			[]string{"coalesce('a)", "coalesce(' IS NOT NULL AND id BETWEEN 1 AND 2 AND ssn BETWEEN '123' AND '124')"}},
		{"groupby extract", "_groupby=extract(year FROM ts)", []string{"ts"}},
		{"order", "_order=-ssn,dept", []string{"ssn", "dept"}},
		{"reserved params ignored", "_page=1&_select=x&_distinct=true", nil},
		{"join operands", "_join=inner:t:a.b:$like:t.c", []string{"a.b", "t.c"}},
		{"every repeated join", "_join=inner:t:a.b:$eq:t.c&_join=left:s.u:u.d:$gt:a.e", []string{"a.b", "t.c", "u.d", "a.e"}},
		{"join operand shared with a filter", "a.b=$eq.1&_join=inner:t:a.b:$eq:t.c", []string{"a.b", "t.c"}},
		// joinClauseSQL rejects the whole request for these with its own 400, so
		// the clause names no column, not even through its valid operand.
		{"join with the wrong number of arguments", "_join=inner:t:a.b&_join=inner:t:a.b:$eq:t.c:x&_join=", nil},
		{"join operand that is not table.column", "_join=inner:t:b:$eq:t.c&_join=inner:t:s.a.b:$eq:t.c", nil},
		{"join operand that is not an identifier", `_join=inner:t:a.b":$eq:t.c`, nil},
		{"join target that is not an identifier", "_join=inner:0bad:a.b:$eq:t.c", nil},
		{"unparseable filter key kept as written", "bad-col=$eq.1", []string{"bad-col"}},
		{"unparseable _or key kept as written", "_or=a b=$eq.1", []string{"a b"}},
		{"invalid identifier outside filters skipped", "_order=bad-col&_count=bad-col&_groupby=bad-col", nil},
		{"duplicates removed", "a=$eq.1&_order=a", []string{"a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := url.ParseQuery(tc.query)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, Extract(q))
		})
	}
}

// TestSplitTopLevelOrGroup keeps quoted separators inside their group, as the
// builders' splitter does.
func TestSplitTopLevelOrGroup(t *testing.T) {
	t.Parallel()

	require.Equal(t, []string{"a=$eq.1", "b=$eq.'x OR y'"}, SplitTopLevelOrGroup("a=$eq.1 OR b=$eq.'x OR y'"))
	require.Equal(t, []string{`a=$eq."p||q"`, "b=$eq.2"}, SplitTopLevelOrGroup(`a=$eq."p||q"||b=$eq.2`))
	require.Equal(t, []string{"a=$eq.'it''s'"}, SplitTopLevelOrGroup("a=$eq.'it''s'"))
	require.Equal(t, []string{"a=$eq.1"}, SplitTopLevelOrGroup("OR a=$eq.1"))
	require.Empty(t, SplitTopLevelOrGroup("  "))
}

// TestJoinTargets names every table a _join brings in. A target with more than
// two parts keeps its whole name, which no ACL rule allows.
func TestJoinTargets(t *testing.T) {
	t.Parallel()

	q := url.Values{"_join": {
		"inner:u:t.a:$eq:u.b",
		"left:s.v:t.a:$eq:v.b",
		"inner:a.b.c:t.a:$eq:t.a",
		"inner:bad-name:t.a:$eq:t.a",
		"inner:short",
		"",
	}}
	require.Equal(t, []requestcolumns.JoinTarget{
		{Table: "u"}, {Schema: "s", Table: "v"}, {Table: "a.b.c"},
	}, JoinTargets(q))
	require.Empty(t, JoinTargets(url.Values{}))
}

// TestAggregateColumn reads the column out of every aggregate form _select
// accepts, and nothing out of a plain field.
func TestAggregateColumn(t *testing.T) {
	t.Parallel()

	for field, want := range map[string]string{
		"ssn":                      "",
		"t.ssn":                    "",
		"t.*":                      "",
		"*":                        "",
		"max:ssn":                  "ssn",
		"MaX:t.ssn:alias":          "t.ssn",
		`max:ssn:x:"name"`:         "ssn",
		"sum:*":                    "",
		`SUM(*)`:                   "",
		`MAX("ssn")`:               "ssn",
		`MAX("t"."ssn") AS "name"`: "t.ssn",
		"MAX(`t`.`ssn`) AS `max`":  "t.ssn",
		"max:":                     "max:",
		`MAX("ssn"`:                `MAX("ssn"`,
	} {
		require.Equal(t, want, AggregateColumn(field), field)
	}
}
