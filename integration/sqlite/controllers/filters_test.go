package sqlite_test

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// The seeded untyped rows are 1 (integer), '1' (text), 'a' and 2.5.
func TestSQLiteUntypedAndViewColumns(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + "/shop/main/"
	for _, tc := range []struct {
		description, filter string
		ids                 []any
	}{
		{"a canonical number matches the stored number, not the text", "1", []any{float64(1)}},
		{"a canonical decimal matches the stored real", "$eq.2.5", []any{float64(4)}},
		{"text matches text", "a", []any{float64(3)}},
		{"a number list and text mix", "$in.1,a", []any{float64(1), float64(3)}},
	} {
		got := rows(t, base+"untyped"+q("v", tc.filter, "_order", "id"), tc.description)
		require.Equal(t, tc.ids, column(got, "id"), tc.description)
	}
	// A view's expression column has no type and still matches numbers.
	require.Equal(t, []any{"ada"}, column(rows(t, base+"item_totals"+q("double_qty", "4", "id", "1"), "view"), "name"))
	require.Contains(t, column(rows(t, base+"item_totals"+q("double_qty", "$gt.5"), "view range"), "double_qty"), float64(6))
}

// A declared TEXT column matches its text exactly, whether or not the filter
// value looks like a number (13 significant digits at most bind as numbers).
func TestSQLiteNumberLikeTextMatchesExactly(t *testing.T) {
	t.Parallel()
	table := helpers.ServerURL(t) + "/shop/main/test7"
	marker := helpers.UniqueName(t, "num")
	cleanup(t, table, "surname", marker)
	values := []string{"7", "007", "1.5", "1.50", "-0", "0.001", "0.0001", "123456789.012", "1234567890123.5", "12345678901234.5", "1e3", "9223372036854775808"}
	for _, v := range values {
		expect(t, http.MethodPost, table, map[string]any{"name": v, "surname": marker}, http.StatusCreated, "insert "+v)
	}
	for _, v := range values {
		got := rows(t, table+q("name", "$eq."+v, "surname", "$eq."+marker), "filter "+v)
		require.Equal(t, []any{v}, column(got, "name"), "filter %s", v)
	}
}

// LIKE patterns carry ESCAPE '\', so \_ and \% are literal.
func TestSQLiteLikeEscape(t *testing.T) {
	t.Parallel()
	table := helpers.ServerURL(t) + "/shop/main/test7"
	marker := helpers.UniqueName(t, "like")
	cleanup(t, table, "surname", marker)
	for _, name := range []string{"a_b", "axb", "100%", "1000"} {
		expect(t, http.MethodPost, table, map[string]any{"name": name, "surname": marker}, http.StatusCreated, "insert")
	}
	for _, tc := range []struct {
		description, filter string
		names               []any
	}{
		{"bare _ is a wildcard", "$like.a_b", []any{"a_b", "axb"}},
		{"escaped _ is literal", `$like.a\_b`, []any{"a_b"}},
		{"escaped % is literal", `$like.100\%`, []any{"100%"}},
		{"NOT LIKE with an escaped _ keeps axb", `$nlike.a\_b`, []any{"axb", "100%", "1000"}},
	} {
		got := rows(t, table+q("surname", "$eq."+marker, "name", tc.filter, "_order", "id"), tc.description)
		require.Equal(t, tc.names, column(got, "name"), tc.description)
	}
}

// JSON true and false compare as the texts "true" and "false", and the
// value-less operators test that same text.
func TestSQLiteJSONBooleanAttribute(t *testing.T) {
	t.Parallel()
	items := helpers.ServerURL(t) + "/shop/main/items"
	name := helpers.UniqueName(t, "jsonbool")
	cleanup(t, items, "name", name)
	metas := []string{`{"b":true}`, `{"b":false}`, `{"b":"true"}`, `{"b":"false"}`, `{"b":0}`, `{"b":""}`, `{"b":[]}`, `{"b":null}`, `{}`}
	for i, meta := range metas {
		expect(t, http.MethodPost, items, `{"name":"`+name+`","qty":`+strconv.Itoa(i)+`,"meta":`+meta+`}`, http.StatusCreated, meta)
	}
	for _, tc := range []struct {
		filter string
		qty    []int
	}{
		{"true", []int{0, 2}},
		{"$eq.false", []int{1, 3}},
		{"$ne.true", []int{1, 3, 4, 5, 6}},
		{"$true", []int{0, 2}},
		{"$false", []int{1, 3}},
		{"$nottrue", []int{1, 3, 4, 5, 6, 7, 8}},
		{"$notfalse", []int{0, 2, 4, 5, 6, 7, 8}},
	} {
		want := make([]any, len(tc.qty))
		for i, n := range tc.qty {
			want[i] = float64(n)
		}
		got := rows(t, items+q("name", "$eq."+name, "meta->>b:jsonb", tc.filter, "_order", "qty"), tc.filter)
		require.Equal(t, want, column(got, "qty"), tc.filter)
	}
}

// An _or group and plain filters bind their values in clause order. The request
// parameters come from a map, so repeating the request catches a binding that
// follows a different iteration order.
func TestSQLiteMixedQueryBindsInOrder(t *testing.T) {
	t.Parallel()
	items := helpers.ServerURL(t) + "/shop/main/items"
	name := helpers.UniqueName(t, "mixed")
	cleanup(t, items, "name", name)
	for i, flag := range []bool{true, true, false, true} {
		expect(t, http.MethodPost, items,
			map[string]any{"name": name, "qty": i + 1, "flag": flag, "day": "2026-01-0" + strconv.Itoa(i+1), "meta": map[string]any{"k": "v" + strconv.Itoa(i+1)}},
			http.StatusCreated, "insert")
	}
	filter := q("_or", "qty=$eq.1 OR qty=$eq.2 OR qty=$eq.3", "name", "$eq."+name, "day", "$lt.2026-01-03", "flag", "$eq.1", "meta->>k:jsonb", "$ne.v1", "_select", "qty")
	for range 100 {
		require.Equal(t, []map[string]any{{"qty": float64(2)}}, rows(t, items+filter, "mixed query"))
	}
	// The same filter scopes a write to that one row.
	for range 25 {
		require.JSONEq(t, `{"rows_affected":1}`, expect(t, http.MethodPatch, items+filter, map[string]any{"big": 1}, http.StatusOK, "mixed write"))
	}
	require.Equal(t, []any{float64(2)}, column(rows(t, items+q("name", "$eq."+name, "big", "1"), "written"), "qty"))
}

// Filters the engine cannot read fail the request: silently dropping one would
// widen a read or a write.
func TestSQLiteUnreadableFiltersAreErrors(t *testing.T) {
	t.Parallel()
	table := helpers.ServerURL(t) + "/shop/main/test7"
	marker := helpers.UniqueName(t, "strict")
	cleanup(t, table, "surname", marker)
	expect(t, http.MethodPost, table, map[string]any{"name": "keep", "surname": marker}, http.StatusCreated, "insert")

	for _, tc := range []struct{ description, query string }{
		{"_or alternative without a condition", "?surname=" + marker + "&_or=name"},
		{"empty _or", "?surname=" + marker + "&_or="},
		{"pair with a semicolon", "?surname=" + marker + "&name=keep;x=1"},
		{"bad percent escape", "?surname=" + marker + "&name=%zz"},
	} {
		for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPatch} {
			expect(t, method, table+tc.query, map[string]any{"name": "changed"}, http.StatusBadRequest, tc.description+" "+method)
		}
	}
	require.Equal(t, []any{"keep"}, column(rows(t, table+q("surname", marker), "untouched"), "name"))
}

// SQLite column names ignore case, so a record that names one twice is refused.
func TestSQLiteKeysDifferingInCaseRefused(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	table := base + "/shop/main/test7"
	marker := helpers.UniqueName(t, "case")
	cleanup(t, table, "surname", marker)
	record := `{"name":"a","NAME":"b","surname":"` + marker + `"}`
	expect(t, http.MethodPost, table, record, http.StatusBadRequest, "insert")
	expect(t, http.MethodPost, base+"/batch/shop/main/test7", `[{"surname":"`+marker+`"},`+record+`]`, http.StatusBadRequest, "batch")
	expect(t, http.MethodPatch, table+q("surname", marker), `{"name":"a","Name":"b"}`, http.StatusBadRequest, "patch")
	require.Empty(t, rows(t, table+q("surname", marker), "nothing written"))
}
