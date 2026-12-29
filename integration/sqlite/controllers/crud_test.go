package sqlite_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

func TestSQLiteSchemasAndTables(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// The one database is named after the file, never after its path.
	require.Equal(t, []any{"shop"}, column(rows(t, base+"/databases", "databases"), "datname"))
	// main is the only schema.
	require.Equal(t, []any{"main"}, column(rows(t, base+"/schemas", "schemas"), "schema_name"))
	// Tables and views are listed, internal tables never.
	names := column(rows(t, base+"/shop/main", "tables"), "name")
	require.Contains(t, names, "items")
	require.Contains(t, names, "item_totals")
	for _, name := range names {
		require.False(t, strings.HasPrefix(name.(string), "sqlite_"), name)
		require.False(t, strings.HasPrefix(name.(string), "pragma_"), name)
		require.NotEqual(t, "prest_users", name)
	}
}

func TestSQLiteFiltersOrderPagination(t *testing.T) {
	t.Parallel()
	items := helpers.ServerURL(t) + "/shop/main/items"

	// $eq, $in, $like and $ilike find the seeded row.
	for _, filter := range []string{q("name", "$eq.ada"), q("qty", "$in.2,9"), q("name", "$like.ad%"), q("name", "$ilike.AD%")} {
		require.Contains(t, column(rows(t, items+filter, filter), "name"), "ada")
	}
	// LIKE ignores ASCII case on SQLite, unlike Postgres.
	require.Contains(t, column(rows(t, items+q("name", "$like.AD%"), "like upper"), "name"), "ada")
	// A page of one row returns exactly one.
	require.Len(t, rows(t, items+"?_page=1&_page_size=1&_order=id", "page"), 1)
	// _order=-id puts the higher seeded id first.
	got := rows(t, items+q("id", "$in.1,2", "_order", "-id", "_select", "id"), "order")
	require.Equal(t, []any{float64(2), float64(1)}, column(got, "id"))
	// _select returns only the named columns.
	require.Equal(t, []map[string]any{{"name": "ada", "qty": float64(2)}},
		rows(t, items+q("id", "1", "_select", "name,qty"), "select"))
}

func TestSQLiteInsertUpdateDelete(t *testing.T) {
	t.Parallel()
	items := helpers.ServerURL(t) + "/shop/main/items"
	name := helpers.UniqueName(t, "bea")
	cleanup(t, items, "name", name)
	one := items + q("name", "$eq."+name)

	// Insert answers 201 with the stored row, defaults included.
	expect(t, http.MethodPost, items, map[string]any{"name": name, "meta": map[string]any{"kind": "apparel"}}, http.StatusCreated, "insert")
	require.Equal(t, []any{float64(0)}, column(rows(t, one, "read inserted"), "qty"))
	// A JSON attribute filter finds it.
	require.Contains(t, column(rows(t, items+q("meta->>kind:jsonb", "apparel"), "json filter"), "name"), name)
	// PATCH without _returning answers the affected count.
	require.JSONEq(t, `{"rows_affected":1}`, expect(t, http.MethodPatch, one, map[string]any{"qty": 9}, http.StatusOK, "patch"))
	// PUT with _returning answers the changed rows.
	require.JSONEq(t, `[{"name":"`+name+`","qty":8}]`,
		expect(t, http.MethodPut, one+"&_returning=name&_returning=qty", map[string]any{"qty": 8}, http.StatusOK, "put returning"))
	// DELETE with _returning answers the deleted rows.
	require.JSONEq(t, `[{"name":"`+name+`"}]`,
		expect(t, http.MethodDelete, one+"&_returning=name", nil, http.StatusOK, "delete returning"))
	require.Empty(t, rows(t, one, "gone"))
}

func TestSQLiteUnscopedWritesRejected(t *testing.T) {
	t.Parallel()
	items := helpers.ServerURL(t) + "/shop/main/items"

	// DELETE and PATCH without a filter are refused and change nothing.
	require.Contains(t, expect(t, http.MethodDelete, items, nil, http.StatusBadRequest, "unscoped delete"), "without a WHERE condition")
	require.Contains(t, expect(t, http.MethodPatch, items, map[string]any{"qty": 0}, http.StatusBadRequest, "unscoped patch"), "without a WHERE condition")
	require.Equal(t, []any{float64(2)}, column(rows(t, items+"?id=1", "seed intact"), "qty"))
}

func TestSQLiteConstraintViolations(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + "/shop/main/"

	// Foreign keys are on: a pet without an owner is refused.
	require.Contains(t, expect(t, http.MethodPost, base+"pets", map[string]any{"owner_id": 999}, http.StatusBadRequest, "orphan"), "foreign key")
	// An owner that still has a pet cannot be deleted.
	require.Contains(t, expect(t, http.MethodDelete, base+"owners?id=1", nil, http.StatusBadRequest, "parent delete"), "foreign key")
	require.Len(t, rows(t, base+"owners?id=1", "owner kept"), 1)
}

func TestSQLiteShowColumnsAndMissingTable(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// /show uses the Postgres keys; a literal default stays, the key has none.
	defaults := map[any]any{}
	for _, row := range rows(t, base+"/show/shop/main/items", "show") {
		require.Equal(t, "NEVER", row["is_generated"])
		require.Equal(t, "YES", row["is_updatable"])
		defaults[row["column_name"]] = row["default_value"]
	}
	require.Equal(t, "0", defaults["qty"])
	require.Contains(t, defaults, "id")
	require.Nil(t, defaults["id"])
	// SQLite refuses writes to a view, so none of its columns is updatable.
	viewColumns := rows(t, base+"/show/shop/main/item_totals", "show view")
	require.Equal(t, []any{"id", "name", "double_qty"}, column(viewColumns, "column_name"))
	require.Equal(t, []any{"NO", "NO", "NO"}, column(viewColumns, "is_updatable"))
	// An unknown table is 404 on the data route.
	expect(t, http.MethodGet, base+"/shop/main/no_such_table", nil, http.StatusNotFound, "missing table")
}

func TestSQLiteHealthAndReady(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	// Liveness names the adapter and readiness succeeds.
	require.JSONEq(t, `{"adapter":"sqlite"}`, expect(t, http.MethodGet, base+"/_health", nil, http.StatusOK, "health"))
	expect(t, http.MethodGet, base+"/_ready", nil, http.StatusOK, "ready")
}

func TestSQLiteOtherSchemasAndDatabases(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Only {schema} main is served; SQLite's temp is not reachable either.
	for _, schema := range []string{"public", "temp", "shop", "no_such_schema"} {
		for _, path := range []string{"/shop/" + schema + "/items", "/show/shop/" + schema + "/items"} {
			expect(t, http.MethodGet, base+path, nil, http.StatusNotFound, path)
		}
		expect(t, http.MethodPost, base+"/shop/"+schema+"/items", map[string]any{"name": "x"}, http.StatusNotFound, "insert "+schema)
		expect(t, http.MethodDelete, base+"/shop/"+schema+"/items?id=1", nil, http.StatusNotFound, "delete "+schema)
	}
	// An unknown database is refused by name.
	require.Contains(t, expect(t, http.MethodGet, base+"/nodb/main/items", nil, http.StatusBadRequest, "unknown database"), "database not registered")
}

func TestSQLiteUnsupportedOperators(t *testing.T) {
	t.Parallel()
	items := helpers.ServerURL(t) + "/shop/main/items"
	// Postgres-only operators are refused rather than ignored.
	for _, filter := range []string{q("name", "$tsquery.hello"), q("name", "$contains.{ada}")} {
		expect(t, http.MethodGet, items+filter, nil, http.StatusBadRequest, filter)
	}
	// $any and $some read a comma list, like $in; there are no arrays.
	for _, filter := range []string{q("name", "$any.ada,zz"), q("name", "$some.ada,zz")} {
		require.Equal(t, []any{"ada"}, column(rows(t, items+filter+"&id=1", filter), "name"))
	}
}

func TestSQLiteCountAndAggregates(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + "/shop/main/max_rows_seed"
	// _count answers under the key "count".
	require.JSONEq(t, `[{"count":10001}]`, expect(t, http.MethodGet, base+"?_count=*", nil, http.StatusOK, "count"))
	// An aggregate without an alias gets the Postgres key.
	require.JSONEq(t, `[{"max":10001}]`, expect(t, http.MethodGet, base+"?_select=max:id", nil, http.StatusOK, "max"))
}

func TestSQLiteValueLessOperators(t *testing.T) {
	t.Parallel()
	items := helpers.ServerURL(t) + "/shop/main/items"

	// $null and $notnull work with and without the trailing dot.
	for _, filter := range []string{"$null", "$null."} {
		require.Contains(t, column(rows(t, items+q("name", filter), filter), "qty"), float64(3))
	}
	require.Contains(t, column(rows(t, items+q("name", "$notnull"), "notnull"), "name"), "ada")
	// $true returns only true rows, $false only false ones.
	trues := rows(t, items+q("flag", "$true"), "true")
	require.NotEmpty(t, trues)
	for _, row := range trues {
		require.Equal(t, true, row["flag"])
	}
	falses := rows(t, items+q("flag", "$false"), "false")
	require.NotEmpty(t, falses)
	for _, row := range falses {
		require.Equal(t, false, row["flag"])
	}
}

func TestSQLiteBinaryDateTimeAndLargeIntegers(t *testing.T) {
	t.Parallel()
	items := helpers.ServerURL(t) + "/shop/main/items"
	// A BLOB reads as \x hex, like Postgres bytea.
	require.Equal(t, []any{`\xdeadbeef`}, column(rows(t, items+"?id=1&_select=raw", "blob"), "raw"))

	name := helpers.UniqueName(t, "types")
	cleanup(t, items, "name", name)
	// DATETIME and DATE text come back exactly as stored, and 2^53+1 stays exact.
	expect(t, http.MethodPost, items,
		`{"name":"`+name+`","created_at":"2026-10-07 13:45:01.123","day":"2026-10-07","big":9007199254740993}`,
		http.StatusCreated, "insert")
	body := expect(t, http.MethodGet, items+q("name", "$eq."+name), nil, http.StatusOK, "read")
	require.Contains(t, body, `"created_at":"2026-10-07 13:45:01.123"`)
	require.Contains(t, body, `"day":"2026-10-07"`)
	require.Contains(t, body, `"big":9007199254740993`)
}

// serial: owns the keys 0, 1, 5 and zz of readback_keys.
func TestSQLiteBooleanKeyInTextColumn(t *testing.T) {
	table := helpers.ServerURL(t) + "/shop/main/readback_keys"
	clean := func() {
		expect(t, http.MethodDelete, table+q("id", "$in.0,1,5,zz"), nil, http.StatusOK, "cleanup")
	}
	clean()
	t.Cleanup(clean)

	// A JSON false key is stored as "0" and the answer is that row alone.
	require.JSONEq(t, `{"id":"0","v":"m"}`,
		expect(t, http.MethodPost, table, map[string]any{"id": false, "v": "m"}, http.StatusCreated, "boolean key"))
	clean()
	// A batch answers exactly its own rows, in request order.
	batch := helpers.ServerURL(t) + "/batch/shop/main/readback_keys"
	require.JSONEq(t, `[{"id":"0","v":"m"},{"id":"zz","v":"m"},{"id":"1","v":"m"},{"id":"5","v":"m"}]`,
		expect(t, http.MethodPost, batch, []map[string]any{{"id": false, "v": "m"}, {"id": "zz", "v": "m"}, {"id": true, "v": "m"}, {"id": 5, "v": "m"}}, http.StatusCreated, "batch keys"))
}

func TestSQLiteReturningDedupAndTableStar(t *testing.T) {
	t.Parallel()
	items := helpers.ServerURL(t) + "/shop/main/items"
	name := helpers.UniqueName(t, "ret")
	cleanup(t, items, "name", name)
	expect(t, http.MethodPost, items, map[string]any{"name": name}, http.StatusCreated, "insert")
	one := items + q("name", "$eq."+name)

	// A _returning column repeated 500 times is selected once.
	require.JSONEq(t, `[{"name":"`+name+`"}]`,
		expect(t, http.MethodPatch, one+strings.Repeat("&_returning=name", 500), map[string]any{"qty": 3}, http.StatusOK, "dedup"))
	// table.* is refused on update and delete.
	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		require.Contains(t, expect(t, method, one+"&_returning=items.*", map[string]any{"qty": 4}, http.StatusBadRequest, "table star"), "_returning")
	}
}

func TestSQLiteDescribeKeepsDefault(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	// MCP describe_table is the second reader of the column default.
	var resp struct {
		Result struct {
			Columns []map[string]any `json:"columns"`
		} `json:"result"`
	}
	body := expect(t, http.MethodPost, base+"/_mcp",
		mcpCall(1, "prest.describe_table", map[string]any{"database": "shop", "schema": "main", "table": "items"}),
		http.StatusOK, "describe")
	require.NoError(t, json.Unmarshal([]byte(body), &resp))
	found := false
	for _, col := range resp.Result.Columns {
		if col["name"] == "qty" {
			found = true
			require.Equal(t, "0", col["default_value"])
		}
	}
	require.True(t, found, body)
}
