package sqlgen

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWhereOperators(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for _, tc := range []struct {
		name, key, value, want string
		args                   []any
	}{
		{"plain value", "c", "abc", `"c" = ?`, []any{"abc"}},
		{"plain number", "c", "10", `"c" = ?`, []any{int64(10)}},
		{"qualified", "items.c", "$eq.x", `"items"."c" = ?`, []any{"x"}},
		{"eq", "c", "$eq.1", `"c" = ?`, []any{int64(1)}},
		{"ne", "c", "$ne.1.5", `"c" != ?`, []any{1.5}},
		{"gt", "c", "$gt.1", `"c" > ?`, []any{int64(1)}},
		{"gte", "c", "$gte.1", `"c" >= ?`, []any{int64(1)}},
		{"lt", "c", "$lt.1", `"c" < ?`, []any{int64(1)}},
		{"lte", "c", "$lte.01", `"c" <= ?`, []any{"01"}},
		{"in", "c", "$in.1,b,1.50", `"c" IN (?,?,?)`, []any{int64(1), "b", "1.50"}},
		{"nin", "c", "$nin.1", `"c" NOT IN (?)`, []any{int64(1)}},
		{"any", "c", "$any.x,2", `"c" IN (?,?)`, []any{"x", int64(2)}},
		{"some", "c", "$some.2", `"c" IN (?)`, []any{int64(2)}},
		{"like", "c", "$like.10", `"c" LIKE ? ESCAPE '\'`, []any{"10"}},
		{"ilike", "c", "$ilike.%a", `"c" LIKE ? ESCAPE '\'`, []any{"%a"}},
		{"nlike", "c", "$nlike.10", `"c" NOT LIKE ? ESCAPE '\'`, []any{"10"}},
		{"nilike", "c", "$nilike.a", `"c" NOT LIKE ? ESCAPE '\'`, []any{"a"}},
		// Backslash escapes, as in MySQL and Postgres. One left dangling would match
		// nothing, and every row under NOT LIKE; it stands for itself, as in MySQL.
		{"like escape", "c", `$like.a\_b`, `"c" LIKE ? ESCAPE '\'`, []any{`a\_b`}},
		{"like dangling escape", "c", `$nlike.a\`, `"c" NOT LIKE ? ESCAPE '\'`, []any{`a\\`}},
		{"like escaped backslash", "c", `$nlike.a\\`, `"c" NOT LIKE ? ESCAPE '\'`, []any{`a\\`}},
		{"null", "c", "$null", `"c" IS NULL`, nil},
		{"null dot", "c", "$null.", `"c" IS NULL`, nil},
		{"notnull", "c", "$notnull", `"c" IS NOT NULL`, nil},
		{"true", "c", "$true", `"c" IS TRUE`, nil},
		{"nottrue", "c", "$nottrue", `"c" IS NOT TRUE`, nil},
		{"false", "c", "$false.", `"c" IS FALSE`, nil},
		{"notfalse", "c", "$notfalse", `"c" IS NOT FALSE`, nil},
		{"dollar amount stays a value", "c", "$100", `"c" = ?`, []any{"$100"}},
		{"operator only matched at the start", "c", "x$eq.y", `"c" = ?`, []any{"x$eq.y"}},
		{"value is never SQL", "c", "$eq.' OR 1=1 --", `"c" = ?`, []any{"' OR 1=1 --"}},

		// JSON text compares as text, so a number stays text here. SQLite extracts
		// booleans as 1 and 0; the CASE gives them the text Postgres compares.
		{"json boolean", "meta->>k:jsonb", "$ne.true", `CASE json_type("meta", '$.k') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST("meta"->>'$.k' AS TEXT) END != ?`, []any{"true"}},
		{"json eq", "meta->>k:jsonb", "$eq.10", `CASE json_type("meta", '$.k') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST("meta"->>'$.k' AS TEXT) END = ?`, []any{"10"}},
		{"json plain", "meta->>k:jsonb", "hat", `CASE json_type("meta", '$.k') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST("meta"->>'$.k' AS TEXT) END = ?`, []any{"hat"}},
		{"json in", "meta->>k:jsonb", "$in.1,a", `CASE json_type("meta", '$.k') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST("meta"->>'$.k' AS TEXT) END IN (?,?)`, []any{"1", "a"}},
		{"json like", "meta->>k:jsonb", "$like.a%", `CASE json_type("meta", '$.k') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST("meta"->>'$.k' AS TEXT) END LIKE ? ESCAPE '\'`, []any{"a%"}},
		{"json qualified column and path", "items.meta->>a.b:jsonb", "$gt.1", `CASE json_type("items"."meta", '$.a.b') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST("items"."meta"->>'$.a.b' AS TEXT) END > ?`, []any{"1"}},
		{"json null", "meta->>k:jsonb", "$null", `"meta"->>'$.k' IS NULL`, nil},
		{"json notnull", "meta->>k:jsonb", "$notnull", `"meta"->>'$.k' IS NOT NULL`, nil},
		// SQLite's IS FALSE holds for "x", "", arrays and objects too, so a DELETE
		// with $false would remove them: these compare the text "=" compares.
		{"json true", "meta->>k:jsonb", "$true", `CASE json_type("meta", '$.k') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST("meta"->>'$.k' AS TEXT) END = 'true'`, nil},
		{"json false", "meta->>k:jsonb", "$false", `CASE json_type("meta", '$.k') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST("meta"->>'$.k' AS TEXT) END = 'false'`, nil},
		{"json nottrue", "meta->>k:jsonb", "$nottrue.", `CASE json_type("meta", '$.k') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST("meta"->>'$.k' AS TEXT) END IS NOT 'true'`, nil},
		{"json notfalse ignores its value", "items.meta->>a.b:jsonb", "$notfalse.' OR 1=1", `CASE json_type("items"."meta", '$.a.b') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST("items"."meta"->>'$.a.b' AS TEXT) END IS NOT 'false'`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			where, args, err := b.WhereByRequest(request(tc.key, tc.value), 9)
			require.NoError(t, err)
			require.Equal(t, tc.want, where)
			require.Equal(t, tc.args, args)
		})
	}
}

func TestWhereRefusals(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for _, tc := range []struct {
		name, key, value string
		want             error
	}{
		{"unknown operator", "c", "$bogus", errInvalidOperator},
		{"empty value", "c", "", errInvalidOperator},
		{"all", "c", "$all.1,2", errUnsupported},
		{"contains", "c", "$contains.x", errUnsupported},
		{"tsquery", "c", "$tsquery.x", errUnsupported},
		{"vecdist", "c", "$vecdist.x", errUnsupported},
		{"ltreelanc", "c", "$ltreelanc.a", errUnsupported},
		{"ltreerdesc", "c", "$ltreerdesc.a", errUnsupported},
		{"ltreematch", "c", "$ltreematch.a", errUnsupported},
		{"ltreematchtxt", "c", "$ltreematchtxt.a", errUnsupported},
		{"tsquery suffix", "c:tsquery", "$eq.a", errUnsupported},
		{"vecdist suffix", "c:vecdist", "$eq.a", errUnsupported},
		{"json operator", "meta->>k:jsonb", "$bogus.1", errInvalidOperator},
		{"json without attribute", "meta:jsonb", "$eq.1", errInvalidIdentifier},
		{"json two attributes", "meta->>a->>b:jsonb", "$eq.1", errInvalidIdentifier},
		{"suffix on a bad name", "1bad:nope", "$eq.1", errInvalidIdentifier},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			where, args, err := b.WhereByRequest(request(tc.key, tc.value), 1)
			require.ErrorIs(t, err, tc.want)
			require.Empty(t, where)
			require.Nil(t, args)
		})
	}

	_, _, err := b.WhereByRequest(request("c:nope", "$eq.1"), 1)
	require.ErrorContains(t, err, "unknown type suffix: nope")
	_, _, err = b.WhereByRequest(request("_or", "a=$eq.1||b=$bogus"), 1)
	require.ErrorIs(t, err, errInvalidOperator)
}

// "?" binds by position, so the values must follow the order of the clauses:
// _or is written last whatever the order of the query map.
func TestWhereValuesFollowPlaceholders(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	r := request("_or", `x=$eq.1||y=$in.2,b OR z=$null OR w="a OR b"`, "zz", "last", "a", "first", "a", "$gt.3", "_page", "1")
	for range 50 {
		where, args, err := b.WhereByRequest(r, 1)
		require.NoError(t, err)
		require.Equal(t, `"a" = ? AND "a" > ? AND "zz" = ? AND ("x" = ? OR "y" IN (?,?) OR "z" IS NULL OR "w" = ?)`, where)
		require.Equal(t, []any{"first", int64(3), "last", int64(1), int64(2), "b", `"a OR b"`}, args)
	}

	where, args, err := b.WhereByRequest(request("_page", "1"), 1)
	require.NoError(t, err)
	require.Empty(t, where)
	require.Empty(t, args)
}

// Several _or groups form one list of alternatives, in query order, after the
// plain filters; each value must stay with its own clause.
func TestWhereSeveralOrGroups(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	r := request(
		"_or", "p=$eq.1||q=$in.2,3",
		"z", "$lt.4",
		"_or", "meta->>k:jsonb=$eq.5 OR s=$null",
		"b", "$nin.6,x",
		"_or", "t=$like.7%",
		"_zz", "ignored",
	)
	for range 50 {
		where, args, err := b.WhereByRequest(r, 1)
		require.NoError(t, err)
		require.Equal(t, `"b" NOT IN (?,?) AND "z" < ? AND ("p" = ? OR "q" IN (?,?) OR CASE json_type("meta", '$.k') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST("meta"->>'$.k' AS TEXT) END = ? OR "s" IS NULL OR "t" LIKE ? ESCAPE '\')`, where)
		require.Equal(t, []any{int64(6), "x", int64(4), int64(1), int64(2), int64(3), "5", "7%"}, args)
	}
}

// The same clause guards UPDATE and DELETE, so a filter that cannot be read must
// fail: dropping it would widen the write to more rows.
func TestWhereNeverDropsAFilter(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for name, query := range map[string]string{
		"or part without =":              "_or=x",
		"or part without = beside valid": "_or=a%3D1%7C%7Cx",
		"or part without a key":          "_or=%3D1",
		"empty or":                       "_or=",
		"blank or":                       "_or=%20",
		"or of separators only":          "_or=%7C%7C",
		"empty group beside a valid one": "_or=a%3D1&_or=",
		"valid filter beside a bad or":   "id=1&_or=x",
		"empty key":                      "=1",
		"empty value":                    "id=",
		"key without a value":            "id",
		"empty type suffix":              "id:=1",
		// net/url drops these pairs and URL.Query hides its error.
		"semicolon in a value":  "id=$eq.1;x",
		"semicolon beside or":   "_or=a%3D1;b%3D2",
		"bad escape in a value": "id=%zz",
		"bad escape in a key":   "%zz=1",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := request()
			r.URL.RawQuery = query
			where, args, err := b.WhereByRequest(r, 1)
			require.Error(t, err)
			require.Empty(t, where)
			require.Nil(t, args)
		})
	}
}

// A number binds as one only when SQLite prints it back exactly as written:
// a TEXT column turns the bind into text before it compares.
func TestFilterNumbers(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for _, tc := range []struct {
		value string
		want  any
	}{
		{"10", int64(10)},
		{"0", int64(0)},
		{"-3", int64(-3)},
		{"9223372036854775807", int64(9223372036854775807)},
		{"-9223372036854775808", int64(-9223372036854775808)},
		{"1.5", 1.5},
		{"-0.5", -0.5},
		{"0.001", 0.001},
		{"99999999999.99", 99999999999.99},
		{"0.0012345678901", 0.0012345678901},

		{"010", "010"},
		{"-0", "-0"},
		{"-0.0", "-0.0"},
		{"+1", "+1"},
		{"1.50", "1.50"},
		{"1.", "1."},
		{".5", ".5"},
		{"1e3", "1e3"},
		{"9223372036854775808", "9223372036854775808"},
		{"0.00001", "0.00001"},
		{"Inf", "Inf"},
		{"0x10", "0x10"},
		{" 1", " 1"},
		{"1_000", "1_000"},
		// SQLite 3.55 prints 17 digits: these come back as 0.0009998400000000001
		// and 79373.618231165005.
		{"0.00099984", "0.00099984"},
		{"79373.618231165", "79373.618231165"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Parallel()
			_, args, err := b.WhereByRequest(request("c", "$eq."+tc.value), 1)
			require.NoError(t, err)
			require.Equal(t, []any{tc.want}, args)
		})
	}
}
