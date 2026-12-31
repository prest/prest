package controllers

import (
	"math"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// predicateView is a listingPredicate with its compiled LIKE pattern as text,
// so expected and parsed queries compare with require.Equal.
type predicateView struct {
	column  string
	op      string
	value   string
	values  []string
	pattern string
}

type queryView struct {
	and      []predicateView
	or       [][]predicateView
	order    []listingOrder
	distinct bool
}

func viewPredicate(p listingPredicate) predicateView {
	return predicateView{column: p.column, op: p.op, value: p.value, values: p.values, pattern: likeText(p.pattern)}
}

// likeText renders a compiled LIKE pattern back as canonical LIKE text:
// wildcards as % and _, literal %, _ and \ escaped with a backslash.
func likeText(pattern []rune) string {
	var b strings.Builder
	for _, r := range pattern {
		switch r {
		case likeAnyRun:
			b.WriteByte('%')
		case likeAnyOne:
			b.WriteByte('_')
		case '%', '_', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func viewQuery(q listingQuery) queryView {
	v := queryView{order: q.order, distinct: q.distinct}
	for _, p := range q.and {
		v.and = append(v.and, viewPredicate(p))
	}
	for _, group := range q.or {
		var g []predicateView
		for _, p := range group {
			g = append(g, viewPredicate(p))
		}
		v.or = append(v.or, g)
	}
	return v
}

func mustParseQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	values, err := url.ParseQuery(raw)
	require.NoError(t, err)
	return values
}

func pv(column, op, value string) predicateView {
	return predicateView{column: column, op: op, value: value}
}

func pvLike(column, op, value, pattern string) predicateView {
	return predicateView{column: column, op: op, value: value, pattern: pattern}
}

// C1: the parser reads the request alone. Supported keys, operators, _or
// groups, _order and _distinct parse to the expected query, page and other
// "_" keys are ignored, and anything else is refused with a fixed message
// naming only the caller's key.
func TestParseListingQuery(t *testing.T) {
	t.Parallel()

	tables := columnsFor(listingTablesRoute)
	schemas := columnsFor(listingSchemasRoute)
	accepted := []struct {
		name    string
		columns map[string]string
		query   url.Values
		want    queryView
	}{
		{"plain equality", tables, url.Values{"name": {"test"}}, queryView{and: []predicateView{pv("name", "$eq", "test")}}},
		{"$eq", tables, url.Values{"name": {"$eq.a"}}, queryView{and: []predicateView{pv("name", "$eq", "a")}}},
		{"$eq with empty value", tables, url.Values{"name": {"$eq."}}, queryView{and: []predicateView{pv("name", "$eq", "")}}},
		{"$ne", tables, url.Values{"name": {"$ne.a"}}, queryView{and: []predicateView{pv("name", "$ne", "a")}}},
		{"$gt", tables, url.Values{"name": {"$gt.a"}}, queryView{and: []predicateView{pv("name", "$gt", "a")}}},
		{"$gte", tables, url.Values{"name": {"$gte.a"}}, queryView{and: []predicateView{pv("name", "$gte", "a")}}},
		{"$lt", tables, url.Values{"name": {"$lt.a"}}, queryView{and: []predicateView{pv("name", "$lt", "a")}}},
		{"$lte", tables, url.Values{"name": {"$lte.a"}}, queryView{and: []predicateView{pv("name", "$lte", "a")}}},
		{"$in", tables, url.Values{"name": {"$in.a,b"}}, queryView{and: []predicateView{{column: "name", op: "$in", values: []string{"a", "b"}}}}},
		{"$nin", tables, url.Values{"name": {"$nin.a,b"}}, queryView{and: []predicateView{{column: "name", op: "$nin", values: []string{"a", "b"}}}}},
		{"$null", tables, url.Values{"owner": {"$null"}}, queryView{and: []predicateView{pv("owner", "$null", "")}}},
		{"$notnull", tables, url.Values{"owner": {"$notnull"}}, queryView{and: []predicateView{pv("owner", "$notnull", "")}}},
		{"$like", tables, url.Values{"name": {"$like.p%"}}, queryView{and: []predicateView{pvLike("name", "$like", "p%", `p%`)}}},
		{"$like with a space", tables, url.Values{"name": {"$like p_"}}, queryView{and: []predicateView{pvLike("name", "$like", "p_", `p_`)}}},
		{"$ilike lowercases the pattern", tables, url.Values{"name": {"$ilike.P%"}}, queryView{and: []predicateView{pvLike("name", "$ilike", "P%", `p%`)}}},
		{"$nlike", tables, url.Values{"name": {"$nlike.a\\%b"}}, queryView{and: []predicateView{pvLike("name", "$nlike", `a\%b`, `a\%b`)}}},
		{"$nilike", tables, url.Values{"name": {"$nilike.A.B"}}, queryView{and: []predicateView{pvLike("name", "$nilike", "A.B", `a.b`)}}},
		{"escaped letter is that letter", tables, url.Values{"name": {`$like.\a\\`}}, queryView{and: []predicateView{pvLike("name", "$like", `\a\\`, `a\\`)}}},
		{"trailing backslash parses as a literal", tables, url.Values{"name": {`$like.prest_users%\`}}, queryView{and: []predicateView{pvLike("name", "$like", `prest_users%\`, `prest_users%\\`)}}},
		{"uppercase operator is an equality value", tables, url.Values{"name": {"$Like.x"}}, queryView{and: []predicateView{pv("name", "$eq", "$Like.x")}}},
		{"r8 _or group", tables, url.Values{"_or": {`c.relname=$eq.employee OR c.relname=$like.employee_secre%\`}}, queryView{or: [][]predicateView{{
			pv("name", "$eq", "employee"),
			pvLike("name", "$like", `employee_secre%\`, `employee_secre%\\`),
		}}}},
		{"two _or values and the legacy separator", tables, url.Values{"_or": {"name=a||schema=$ne.b", "type=$eq.c"}}, queryView{or: [][]predicateView{
			{pv("name", "$eq", "a"), pv("schema", "$ne", "b")},
			{pv("type", "$eq", "c")},
		}}},
		{"quoted OR stays inside one part", tables, url.Values{"_or": {"name='a OR b' OR schema=x"}}, queryView{or: [][]predicateView{
			{pv("name", "$eq", "'a OR b'"), pv("schema", "$eq", "x")},
		}}},
		{"doubled quote stays inside the quote", tables, url.Values{"_or": {`name='a''b OR c' OR schema="x""y OR z"`}}, queryView{or: [][]predicateView{
			{pv("name", "$eq", "'a''b OR c'"), pv("schema", "$eq", `"x""y OR z"`)},
		}}},
		{"OR inside a word is no separator", tables, url.Values{"_or": {"name=xOR schema=y"}}, queryView{or: [][]predicateView{
			{pv("name", "$eq", "xOR schema=y")},
		}}},
		{"_or parts without a field are skipped", tables, url.Values{"_or": {"foo OR =x", "  "}}, queryView{}},
		{"_order with descending", tables, url.Values{"_order": {"c.relname,-n.nspname"}}, queryView{order: []listingOrder{{column: "name"}, {column: "schema", desc: true}}}},
		{"empty _order", tables, url.Values{"_order": {""}}, queryView{}},
		{"_distinct=true", tables, url.Values{"_distinct": {"true"}}, queryView{distinct: true}},
		{"_distinct=false", tables, url.Values{"_distinct": {"false"}}, queryView{}},
		{"page, count and select are ignored", tables, mustParseQuery(t, "_page=1&_page_size=2&_count=*&_select=name&_korder="), queryView{}},
		{"schemas columns", schemas, url.Values{"schema_name": {"$eq.public"}, "nspname": {"$ne.x"}}, queryView{and: []predicateView{
			pv("schema_name", "$ne", "x"),
			pv("schema_name", "$eq", "public"),
		}}},
		{"repeated key is ANDed", tables, url.Values{"name": {"$ne.a", "$ne.b"}}, queryView{and: []predicateView{pv("name", "$ne", "a"), pv("name", "$ne", "b")}}},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseListingQuery(tc.query, tc.columns)
			require.NoError(t, err)
			require.Equal(t, tc.want, viewQuery(got))
		})
	}

	aliases := map[string]string{
		"name": "name", "c.relname": "name", "relname": "name", "t.tablename": "name", "tablename": "name", "TABLE_NAME": "name", "table_name": "name",
		"schema": "schema", "n.nspname": "schema", "nspname": "schema", "t.schemaname": "schema", "schemaname": "schema", "TABLE_SCHEMA": "schema", "table_schema": "schema",
		"type": "type", "owner": "owner",
	}
	for alias, column := range aliases {
		t.Run("alias "+alias, func(t *testing.T) {
			t.Parallel()
			got, err := parseListingQuery(url.Values{alias: {"x"}}, tables)
			require.NoError(t, err)
			require.Equal(t, queryView{and: []predicateView{pv(column, "$eq", "x")}}, viewQuery(got))
		})
	}
	schemaTables := columnsFor(listingSchemaTablesRoute)
	for _, key := range []string{"name", "c.relname", "t.tablename", "TABLE_NAME", "schema", "n.nspname", "TABLE_SCHEMA", "database"} {
		_, err := parseListingQuery(url.Values{key: {"x"}}, schemaTables)
		require.NoError(t, err, key)
	}

	rejected := []struct {
		name    string
		columns map[string]string
		query   string
		key     string
	}{
		{"unknown column", tables, "c.rolooo=$eq.test", "c.rolooo"},
		{"invalid identifier", tables, "0c.relname=$eq.test", "0c.relname"},
		{"catalog column outside the route", tables, "TABLE_ROWS=$gt.0", "TABLE_ROWS"},
		{"json path in _or", tables, "_or=" + url.QueryEscape("name->>a:jsonb=x"), "name->>a:jsonb"},
		{"json path key", tables, "name->>a:jsonb=x", "name->>a:jsonb"},
		{"tsquery suffix", tables, "name:tsquery=foo", "name:tsquery"},
		{"vector key", tables, "$vecdist=x", "$vecdist"},
		{"vector suffix", tables, "embedding:vecdist=l2:lt:[1]:0.5", "embedding:vecdist"},
		{"unknown operator", tables, "name=$foo.x", "name"},
		{"unsupported operator", tables, "name=$any.a,b", "name"},
		{"vector operator", tables, "name=$vecdist.x", "name"},
		{"empty filter value", tables, "name=", "name"},
		{"_order on an unknown column", tables, "_order=0c.relname", "_order"},
		{"_order with an empty term", tables, "_order=name,,schema", "_order"},
		{"_order outside the route", schemas, "_order=name", "_order"},
		{"_distinct=maybe", tables, "_distinct=maybe", "_distinct"},
		{"_korder", tables, "_korder=embedding:l2:[1]", "_korder"},
		{"database on tables", tables, "database=t", "database"},
		{"database operator on tables", tables, "database=$ne.zzz", "database"},
		{"_order=database on tables", tables, "_order=database", "_order"},
		{"table column on schemas", schemas, "name=$eq.x", "name"},
		{"type on schema tables", schemaTables, "type=$eq.x", "type"},
		{"first key in sorted order", tables, "zzz=1&aaa=1", "aaa"},
	}
	for _, tc := range rejected {
		t.Run("reject "+tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseListingQuery(mustParseQuery(t, tc.query), tc.columns)
			require.EqualError(t, err, "unsupported listing filter: "+tc.key)
		})
	}
}

func applyNames(t *testing.T, rows []map[string]any, raw string) []string {
	t.Helper()
	q, err := parseListingQuery(mustParseQuery(t, raw), columnsFor(listingTablesRoute))
	require.NoError(t, err, raw)
	out := []string{}
	for _, row := range q.apply(rows) {
		out = append(out, row["name"].(string))
	}
	return out
}

// C2: the evaluator over fixed rows. Values compare as strings in byte order,
// nil only matches $null, LIKE is anchored and spans newlines, _or parts form
// one disjunction ANDed with the plain keys (as the SQL builder joined them),
// ordering is stable with nil last ascending, and distinct keeps first rows.
func TestListingQueryApply(t *testing.T) {
	t.Parallel()

	rows := []map[string]any{
		{"schema": "public", "name": "prest_users", "owner": "postgres"},
		{"schema": "public", "name": "Test", "owner": nil},
		{"schema": "other", "name": "test", "owner": "alice"},
		{"schema": "public", "name": `back\`, "owner": "bob"},
		{"schema": "public", "name": "line\nbreak", "owner": "bob"},
		{"schema": "public", "name": "a%b", "owner": "bob"},
	}
	cases := []struct {
		query string
		want  []string
	}{
		{"", []string{"prest_users", "Test", "test", `back\`, "line\nbreak", "a%b"}},
		{"name=$like.prest%25", []string{"prest_users"}},
		{`name=$like.prest\_users`, []string{"prest_users"}},
		{`name=$like.prest\_userz`, []string{}},
		{`name=$like.a\%25b`, []string{"a%b"}},
		{"name=$like.a_b", []string{"a%b"}},
		{`name=$like.%25\`, []string{`back\`}},
		{`name=$like.back\`, []string{`back\`}},
		{`name=$like.prest_users%25\`, []string{}},
		{"name=$like.TEST", []string{}},
		{"name=$ilike.TEST", []string{"Test", "test"}},
		{"name=$nilike.%25E%25", []string{`back\`, "a%b"}},
		{"name=$nlike.%25s%25", []string{`back\`, "line\nbreak", "a%b"}},
		{"name=$like.line%25", []string{"line\nbreak"}},
		{"name=$like.line_break", []string{"line\nbreak"}},
		{"name=$like.%25k", []string{"line\nbreak"}},
		{"name=$in.test,Test", []string{"Test", "test"}},
		{"name=$nin.test,Test,a%25b", []string{"prest_users", `back\`, "line\nbreak"}},
		{"name=$ne.test", []string{"prest_users", "Test", `back\`, "line\nbreak", "a%b"}},
		{"name=$eq.test", []string{"test"}},
		{"name=test", []string{"test"}},
		{"name=$gt.t", []string{"test"}},
		{"name=$gte.test", []string{"test"}},
		{"name=$lt.a", []string{"Test"}},
		{"name=$lte.Test", []string{"Test"}},
		{"owner=$null", []string{"Test"}},
		{"owner=$notnull", []string{"prest_users", "test", `back\`, "line\nbreak", "a%b"}},
		{"owner=$ne.bob", []string{"prest_users", "test"}},
		{"owner=$in.alice,bob", []string{"test", `back\`, "line\nbreak", "a%b"}},
		{"owner=$nin.bob", []string{"prest_users", "test"}},
		{"owner=$eq.", []string{}},
		{"owner=$like.%25", []string{"prest_users", "test", `back\`, "line\nbreak", "a%b"}},
		{"owner=$nlike.bob", []string{"prest_users", "test"}},
		{"owner=$gt.alice", []string{"prest_users", `back\`, "line\nbreak", "a%b"}},
		{"owner=$null", []string{"Test"}},
		{"schema=public&_or=" + url.QueryEscape("name=$eq.test OR name=$like.prest%"), []string{"prest_users"}},
		{"_or=" + url.QueryEscape("name=$eq.test OR name=$like.prest%"), []string{"prest_users", "test"}},
		{"_or=name=$eq.test&_or=name=$eq.Test", []string{"Test", "test"}},
		{"schema=public&name=$ilike.%25t%25", []string{"prest_users", "Test"}},
		{"_order=schema,-name", []string{"test", "prest_users", "line\nbreak", `back\`, "a%b", "Test"}},
		{"_order=name", []string{"Test", "a%b", `back\`, "line\nbreak", "prest_users", "test"}},
		{"_order=owner", []string{"test", `back\`, "line\nbreak", "a%b", "prest_users", "Test"}},
		{"_order=-owner", []string{"Test", "prest_users", `back\`, "line\nbreak", "a%b", "test"}},
		{"_order=-owner,name", []string{"Test", "prest_users", "a%b", `back\`, "line\nbreak", "test"}},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, applyNames(t, rows, tc.query))
		})
	}

	t.Run("distinct keeps the first of equal rows", func(t *testing.T) {
		t.Parallel()
		dup := []map[string]any{
			{"schema": "public", "name": "b"},
			{"schema": "public", "name": "a"},
			{"name": "b", "schema": "public"},
			{"schema": "other", "name": "b"},
			{"schema": "public", "name": "a"},
		}
		require.Equal(t, []string{"b", "a", "b"}, applyNames(t, dup, "_distinct=true"))
		require.Equal(t, []string{"a", "b", "b"}, applyNames(t, dup, "_distinct=true&_order=name"))
		require.Equal(t, []string{"b", "a", "b", "b", "a"}, applyNames(t, dup, "_distinct=false"))
	})

	t.Run("row keys of other adapters", func(t *testing.T) {
		t.Parallel()
		legacy := []map[string]any{
			{"schemaname": "public", "tablename": "users"},
			{"schemaname": "other", "tablename": "users"},
		}
		q, err := parseListingQuery(url.Values{"tablename": {"$eq.users"}, "schemaname": {"public"}}, columnsFor(listingTablesRoute))
		require.NoError(t, err)
		require.Equal(t, legacy[:1], q.apply(legacy))

		schemaRows := []map[string]any{{"nspname": "public"}, {"schema_name": "other"}}
		q, err = parseListingQuery(url.Values{"schema_name": {"$like.pub%"}}, columnsFor(listingSchemasRoute))
		require.NoError(t, err)
		require.Equal(t, schemaRows[:1], q.apply(schemaRows))
	})

	t.Run("non-string values compare in their text form", func(t *testing.T) {
		t.Parallel()
		typed := []map[string]any{{"name": "n1", "owner": 7}, {"name": "n2", "owner": true}}
		require.Equal(t, []string{"n1"}, applyNames(t, typed, "owner=7"))
		require.Equal(t, []string{"n2"}, applyNames(t, typed, "owner=$eq.true"))
	})

	t.Run("empty input stays empty", func(t *testing.T) {
		t.Parallel()
		require.Empty(t, listingQuery{}.apply(nil))
	})

	t.Run("an operator outside the grammar matches nothing", func(t *testing.T) {
		t.Parallel()
		q := listingQuery{and: []listingPredicate{{column: "name", op: "$any", value: "test"}}}
		require.Empty(t, q.apply(rows))
	})

	t.Run("distinct still dedupes a row JSON cannot encode", func(t *testing.T) {
		t.Parallel()
		odd := []map[string]any{
			{"name": "inf", "owner": math.Inf(1)},
			{"name": "inf", "owner": math.Inf(1)},
			{"name": "nan", "owner": math.Inf(-1)},
		}
		require.Equal(t, []string{"inf", "nan"}, applyNames(t, odd, "_distinct=true"))
	})
}

// likeRegexp is the anchored RE2 reading of a LIKE pattern the evaluator was
// first written with; likeMatch must agree with it on every input.
func likeRegexp(t *testing.T, like string, fold bool) *regexp.Regexp {
	t.Helper()
	if fold {
		like = strings.ToLower(like)
	}
	var b strings.Builder
	b.WriteString(`(?s)^`)
	runes := []rune(like)
	for i := 0; i < len(runes); i++ {
		switch r := runes[i]; {
		case r == '%':
			b.WriteString(".*")
		case r == '_':
			b.WriteString(".")
		case r == '\\' && i+1 < len(runes):
			i++
			b.WriteString(regexp.QuoteMeta(string(runes[i])))
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	require.NoError(t, err)
	return re
}

func requireLikeAgreesWithRE2(t *testing.T, like, value string) {
	t.Helper()
	for _, fold := range []bool{false, true} {
		v := value
		if fold {
			v = strings.ToLower(value)
		}
		require.Equal(t, likeRegexp(t, like, fold).MatchString(v), likeMatch(compileLike(like, fold), v),
			"pattern %q value %q fold %v", like, value, fold)
	}
}

// The LIKE matcher is a wildcard walk with no error path. Across patterns
// with backtracking, escapes, trailing backslashes, newlines, multibyte and
// invalid UTF-8, it answers exactly what the anchored RE2 expression did.
func TestLikeMatchAgreesWithRE2(t *testing.T) {
	t.Parallel()

	patterns := []string{
		"", "%", "_", "%%", "__", "a%", "%a", "%a%", "a_c", "a%c%e", "%ab%ab%", "a%%b", `a\%b`, `a\_b`, `\\`, `\`,
		`prest_users%\`, `%\`, `\a`, "line%", "%k", "é_", "%\xff%", "_\xff", "AbC%", "%b%c",
	}
	values := []string{
		"", "a", "ab", "abc", "abcde", "aXbYc", "ababab", "abab", "a%b", "a_b", "axb", `\`, `a\`, "prest_users", `prest_users\`,
		`prest_users_id\`, "line\nbreak", "éx", "é", "x\xffy", "\xff", "ABC", "abcabc", "bc",
	}
	for _, like := range patterns {
		for _, value := range values {
			requireLikeAgreesWithRE2(t, like, value)
		}
	}
}

func FuzzLikeMatchAgreesWithRE2(f *testing.F) {
	f.Add(`prest_users%\`, `prest_users\`)
	f.Add("%ab%ab%", "abxabyab")
	f.Add(`a\%b`, "a%b")
	f.Add("_\xff%", "a\xffbc")
	f.Add("%\n_", "x\ny")
	f.Fuzz(func(t *testing.T, like, value string) {
		if len(like) > 64 || len(value) > 64 {
			t.Skip()
		}
		requireLikeAgreesWithRE2(t, like, value)
	})
}
