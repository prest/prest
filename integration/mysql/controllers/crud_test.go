package mysql_test

import (
	"io"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

func TestMySQLSchemasAndTables(t *testing.T) {
	t.Parallel()
	// List user databases. shop and other are visible; server schemas stay hidden.
	base := helpers.ServerURL(t)
	testutils.DoRequest(t, base+"/databases", nil, http.MethodGet, http.StatusOK, "databases", "shop", "other")
	testutils.DoRequest(t, base+"/schemas", nil, http.MethodGet, http.StatusOK, "schemas", "shop")
	testutils.DoRequest(t, base+"/shop/shop", nil, http.MethodGet, http.StatusOK, "tables", "items")
}

func TestMySQLFiltersAndPagination(t *testing.T) {
	t.Parallel()
	// Filter the seeded row with $eq, $in, $like, and $ilike, then paginate.
	base := helpers.ServerURL(t)
	testutils.DoRequest(t, base+"/shop/shop/items?name=$eq.ada", nil, http.MethodGet, http.StatusOK, "eq", `"name":"ada"`)
	testutils.DoRequest(t, base+"/shop/shop/items?qty=$in.2,9", nil, http.MethodGet, http.StatusOK, "in", "ada")
	testutils.DoRequest(t, base+"/shop/shop/items?name=$like.ad%25", nil, http.MethodGet, http.StatusOK, "like", "ada")
	testutils.DoRequest(t, base+"/shop/shop/items?name=$ilike.AD%25", nil, http.MethodGet, http.StatusOK, "ilike", "ada")
	testutils.DoRequest(t, base+"/shop/shop/items?_page=1&_page_size=1", nil, http.MethodGet, http.StatusOK, "page", "ada")
}

func TestMySQLInsertUpdateDelete(t *testing.T) {
	t.Parallel()
	// Insert a row, read it back, update with rows_affected, then delete.
	base := helpers.ServerURL(t)
	// Unique name so parallel tests and other runs never share this row.
	name := helpers.UniqueName(t, "bea")
	// Removes the row even when a step below fails; the DELETE step stays the check.
	cleanupItems(t, base, name)
	testutils.DoRequest(t, base+"/shop/shop/items", map[string]any{"name": name, "qty": 4}, http.MethodPost, http.StatusCreated, "insert", name)
	testutils.DoRequest(t, base+"/shop/shop/items?name=$eq."+name, nil, http.MethodGet, http.StatusOK, "read inserted", name)
	testutils.DoRequest(t, base+"/shop/shop/items?name=$eq."+name, map[string]any{"qty": 9}, http.MethodPatch, http.StatusOK, "update", "rows_affected")
	testutils.DoRequest(t, base+"/shop/shop/items?name=$eq."+name+"&_returning=name&_returning=qty", map[string]any{"qty": 8}, http.MethodPatch, http.StatusOK, "returning", name)
	testutils.DoRequest(t, base+"/shop/shop/items?name=$eq."+name, nil, http.MethodDelete, http.StatusOK, "delete", "rows_affected")
}

func TestMySQLUnscopedWritesRejected(t *testing.T) {
	t.Parallel()
	// GHSA-r867-ghgv-mrp9: DELETE/PATCH without a filter must return 400 on
	// MySQL too, instead of touching every row in shop.items.
	base := helpers.ServerURL(t)
	testutils.DoRequest(t, base+"/shop/shop/items", nil, http.MethodDelete, http.StatusBadRequest, "unscoped delete", "without a WHERE condition")
	testutils.DoRequest(t, base+"/shop/shop/items", map[string]any{"qty": 0}, http.MethodPatch, http.StatusBadRequest, "unscoped patch", "without a WHERE condition")
	// Seed rows are still readable, so nothing was deleted.
	testutils.DoRequest(t, base+"/shop/shop/items?name=$eq.ada", nil, http.MethodGet, http.StatusOK, "rows intact", "ada")
}

func TestMySQLJSONObjectInsertAndPatch(t *testing.T) {
	t.Parallel()
	// JSON objects in the body bind as utf8mb4 strings, so the default
	// interpolateParams mode writes them into a JSON column (no error 3144).
	base := helpers.ServerURL(t)
	// Unique name so parallel tests and other runs never share this row.
	name := helpers.UniqueName(t, "socks")
	// Removes the row even when a step below fails; the DELETE step stays the check.
	cleanupItems(t, base, name)
	testutils.DoRequest(t, base+"/shop/shop/items", map[string]any{"name": name, "qty": 5, "meta": map[string]any{"kind": "apparel"}}, http.MethodPost, http.StatusCreated, "insert json", "apparel")
	testutils.DoRequest(t, base+"/shop/shop/items?meta->>kind:jsonb=apparel", nil, http.MethodGet, http.StatusOK, "filter json", name)
	testutils.DoRequest(t, base+"/shop/shop/items?name=$eq."+name, map[string]any{"meta": map[string]any{"kind": "shoes"}}, http.MethodPatch, http.StatusOK, "patch json", "rows_affected")
	testutils.DoRequest(t, base+"/shop/shop/items?name=$eq."+name, nil, http.MethodGet, http.StatusOK, "read patched", "shoes")
	testutils.DoRequest(t, base+"/shop/shop/items?name=$eq."+name, nil, http.MethodDelete, http.StatusOK, "cleanup", "rows_affected")
}

func TestMySQLBatchInsertCopy(t *testing.T) {
	t.Parallel()
	// Batch insert with Prest-Batch-Method copy writes multiple rows, one with a JSON object.
	base := helpers.ServerURL(t)
	// Unique names so parallel tests and other runs never share these rows.
	a, b := helpers.UniqueName(t, "copy_a"), helpers.UniqueName(t, "copy_b")
	t.Cleanup(func() {
		testutils.DoRequest(t, base+"/shop/shop/items?name=$in."+a+","+b, nil, http.MethodDelete, http.StatusOK, "cleanup")
	})
	testutils.DoRequestWithHeaders(
		t,
		base+"/batch/shop/shop/items",
		[]map[string]any{{"name": a, "qty": 1}, {"name": b, "qty": 1, "meta": map[string]any{"kind": "batch"}}},
		http.MethodPost,
		http.StatusCreated,
		"batch copy",
		map[string]string{"Prest-Batch-Method": "copy"},
		a,
		b,
	)
}

func TestMySQLShowColumnsAndMissingTable(t *testing.T) {
	t.Parallel()
	// Show columns uses Postgres-shaped keys. An unknown table is 404.
	base := helpers.ServerURL(t)
	testutils.DoRequest(t, base+"/show/shop/shop/items", nil, http.MethodGet, http.StatusOK, "show", "column_name", "is_generated")
	testutils.DoRequest(t, base+"/shop/shop/no_such_table", nil, http.MethodGet, http.StatusNotFound, "missing")
}

func TestMySQLHealthReportsAdapter(t *testing.T) {
	t.Parallel()
	// Probe liveness on the MySQL server.
	// Expected to succeed with HTTP 200 and name the mysql adapter.
	base := helpers.ServerURL(t)
	testutils.DoRequest(t, base+"/_health", nil, http.MethodGet, http.StatusOK, "health adapter", `"adapter":"mysql"`)
}

func TestMySQLRejectsUnsupportedOperators(t *testing.T) {
	t.Parallel()
	// $tsquery and FULL JOIN are rejected on MySQL.
	base := helpers.ServerURL(t)
	testutils.DoRequest(t, base+"/shop/shop/items?body=$tsquery.hello", nil, http.MethodGet, http.StatusBadRequest, "tsquery")
	testutils.DoRequest(t, base+"/shop/shop/items?_join=FULL:tags:tags.id:$eq:items.id", nil, http.MethodGet, http.StatusBadRequest, "full join")
}

func TestMySQLCountKey(t *testing.T) {
	t.Parallel()
	// _count returns the key "count", the same as Postgres, not "COUNT(*)".
	base := helpers.ServerURL(t)
	testutils.DoRequest(t, base+"/shop/shop/items?_count=*", nil, http.MethodGet, http.StatusOK, "count", `"count":`)
}

func TestMySQLNullAndBoolOperatorsWithoutDot(t *testing.T) {
	t.Parallel()
	// Value-less operators work with and without a trailing dot. The seeded
	// NULL-name row has qty 3 and flag FALSE; ada has flag TRUE.
	base := helpers.ServerURL(t)
	testutils.DoRequest(t, base+"/shop/shop/items?name=$null&_select=qty", nil, http.MethodGet, http.StatusOK, "null no dot", `"qty":3`)
	testutils.DoRequest(t, base+"/shop/shop/items?name=$null.&_select=qty", nil, http.MethodGet, http.StatusOK, "null with dot", `"qty":3`)
	testutils.DoRequest(t, base+"/shop/shop/items?name=$notnull&_select=name", nil, http.MethodGet, http.StatusOK, "notnull no dot", `"name":"ada"`)
	// Before the fix ?flag=$true returned the false rows; now it returns ada.
	testutils.DoRequest(t, base+"/shop/shop/items?flag=$true&_select=name", nil, http.MethodGet, http.StatusOK, "true no dot", `"name":"ada"`)
	testutils.DoRequest(t, base+"/shop/shop/items?flag=$false&_select=qty", nil, http.MethodGet, http.StatusOK, "false no dot", `"qty":3`)

	// $true must not match the false row: decode and check every returned flag.
	var rows []map[string]any
	testutils.DoRequestJSON(t, base+"/shop/shop/items?flag=$true&_select=flag", nil, http.MethodGet, http.StatusOK, "true rows", &rows)
	require.NotEmpty(t, rows)
	for _, r := range rows {
		require.EqualValues(t, 1, r["flag"], "flag=$true returned a non-true row: %v", r)
	}
}

func TestMySQLBinaryAsHex(t *testing.T) {
	t.Parallel()
	// VARBINARY is returned like Postgres bytea: "\x" plus lowercase hex.
	// The JSON body escapes the backslash, so the raw bytes read "\\xdeadbeef".
	base := helpers.ServerURL(t)
	testutils.DoRequest(t, base+"/shop/shop/items?name=ada&_select=raw", nil, http.MethodGet, http.StatusOK, "binary hex", `"raw":"\\xdeadbeef"`)

	var rows []map[string]any
	testutils.DoRequestJSON(t, base+"/shop/shop/items?name=ada&_select=raw", nil, http.MethodGet, http.StatusOK, "binary hex decoded", &rows)
	require.Len(t, rows, 1)
	require.Equal(t, `\xdeadbeef`, rows[0]["raw"])
}

func TestMySQLDateTimeRoundTrip(t *testing.T) {
	t.Parallel()
	// DATETIME is rendered without a zone and DATE without a time part, and the
	// DATETIME string is accepted back unchanged by a PATCH.
	base := helpers.ServerURL(t)
	// The test writes its own row, so the shared seed row ada is never patched.
	name := helpers.UniqueName(t, "datetime")
	cleanupItems(t, base, name)
	testutils.DoRequest(t, base+"/shop/shop/items", map[string]any{"name": name, "created_at": "2026-10-07 13:45:01.123", "day": "2026-10-07"}, http.MethodPost, http.StatusCreated, "insert datetime", name)

	var rows []map[string]any
	testutils.DoRequestJSON(t, base+"/shop/shop/items?name=$eq."+name+"&_select=created_at,day", nil, http.MethodGet, http.StatusOK, "read datetime", &rows)
	require.Len(t, rows, 1)
	require.Equal(t, "2026-10-07T13:45:01.123", rows[0]["created_at"])
	require.Equal(t, "2026-10-07", rows[0]["day"])

	// Writing the returned value back must succeed (no 'Z' suffix MySQL rejects).
	testutils.DoRequest(t, base+"/shop/shop/items?name=$eq."+name, map[string]any{"created_at": rows[0]["created_at"]}, http.MethodPatch, http.StatusOK, "patch datetime", "rows_affected")
}

func TestMySQLNoAccessSchemaIs404(t *testing.T) {
	t.Parallel()
	// An unknown schema makes MySQL answer 1142/1044/1049 ("denied to user
	// 'prest'@'host'"). pREST returns 404 and must not echo the server text.
	base := helpers.ServerURL(t)
	resp, err := http.Get(base + "/shop/no_such_schema/items")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode, "body: %s", body)
	require.NotContains(t, string(body), "@")
}

func TestMySQLAggregateDefaultAlias(t *testing.T) {
	t.Parallel()
	// An aggregate without an explicit alias gets the Postgres-style key "sum".
	base := helpers.ServerURL(t)
	testutils.DoRequest(t, base+"/shop/shop/items?_select=name,sum:qty&_groupby=name", nil, http.MethodGet, http.StatusOK, "sum key", `"sum":`)
}

func TestMySQLBatchHeterogeneousKeys(t *testing.T) {
	t.Parallel()
	// Batch records with different keys keep every column; a key missing from a
	// record takes the column DEFAULT (qty DEFAULT 0) instead of being dropped.
	base := helpers.ServerURL(t)
	// Unique names so parallel tests and other runs never share these rows.
	h1, h2 := helpers.UniqueName(t, "h1"), helpers.UniqueName(t, "h2")
	t.Cleanup(func() {
		testutils.DoRequest(t, base+"/shop/shop/items?name=$in."+h1+","+h2, nil, http.MethodDelete, http.StatusOK, "cleanup")
	})
	testutils.DoRequest(t, base+"/batch/shop/shop/items",
		[]map[string]any{{"name": h1, "qty": 5}, {"name": h2, "meta": map[string]any{"k": 1}}},
		http.MethodPost, http.StatusCreated, "batch heterogeneous", h1, h2)
	testutils.DoRequest(t, base+"/shop/shop/items?name="+h2, nil, http.MethodGet, http.StatusOK, "h2 default qty", `"qty":0`, `"k":1`)
	testutils.DoRequest(t, base+"/shop/shop/items?name="+h1, nil, http.MethodGet, http.StatusOK, "h1 qty", `"qty":5`)
}

func TestMySQLLargeIntegers(t *testing.T) {
	t.Parallel()
	// 2^53+1 cannot be represented as float64; the body is decoded with
	// UseNumber, so the value is stored and returned exactly.
	base := helpers.ServerURL(t)
	// Unique name so parallel tests and other runs never share this row.
	name := helpers.UniqueName(t, "bigint")
	t.Cleanup(func() {
		testutils.DoRequest(t, base+"/shop/shop/items?name="+name, nil, http.MethodDelete, http.StatusOK, "cleanup")
	})
	testutils.DoRequest(t, base+"/shop/shop/items", map[string]any{"name": name, "big": int64(9007199254740993)}, http.MethodPost, http.StatusCreated, "insert big", "9007199254740993")
	testutils.DoRequest(t, base+"/shop/shop/items?name="+name, nil, http.MethodGet, http.StatusOK, "read big", `"big":9007199254740993`)
}

// cleanupItems deletes, when the test ends, the shop.items rows named name (the
// caller's own unique name). It runs even when the test failed half way.
func cleanupItems(t *testing.T, base, name string) {
	t.Helper()
	t.Cleanup(func() {
		status, body := rawRequest(t, http.MethodDelete, base+"/shop/shop/items?name=$eq."+name, nil)
		if status != http.StatusOK {
			t.Errorf("cleanup of items row %q: status %d: %s", name, status, body)
		}
	})
}
