package sqlite_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

var catalogRoutes = []string{"/databases", "/schemas", "/tables", "/shop/main", "/show/shop/main/items"}

// Listings name only the served database and its user tables.
func TestSQLiteListingsNameOnlyServedTables(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	for _, path := range []string{"/tables", "/shop/main"} {
		list := rows(t, base+path, path)
		names := column(list, "name")
		require.Contains(t, names, "items", path)
		require.Contains(t, names, "item_totals", path)
		// The stale view of a dropped table does not break the listing.
		require.Contains(t, names, "stale_view", path)
		for _, row := range list {
			name := strings.ToLower(row["name"].(string))
			require.NotContains(t, []string{"prest_users", "prest_queries", "dropped"}, name, path)
			require.False(t, strings.HasPrefix(name, "sqlite_") || strings.HasPrefix(name, "pragma_"), "%s lists %s", path, name)
			require.Equal(t, "shop", row["database"], path)
			require.Equal(t, "main", row["schema"], path)
		}
	}
	// physical_name is a plain name, not a file path.
	for _, row := range rows(t, helpers.RegistryServerURL(t)+"/databases", "registry databases") {
		require.NotContains(t, row["physical_name"], "/")
		require.NotContains(t, row["physical_name"], ".db")
	}
}

// A view whose table is gone is listed, and reading it is 404.
func TestSQLiteStaleView(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	expect(t, http.MethodGet, base+"/shop/main/stale_view", nil, http.StatusNotFound, "stale view read")
	// MCP list_tables reads every table's columns, so it leaves the stale view
	// out and still answers for the others.
	listed := expect(t, http.MethodPost, base+"/_mcp",
		mcpCall(1, "prest.list_tables", map[string]any{"database": "shop"}), http.StatusOK, "mcp list_tables")
	require.Contains(t, listed, `"items"`)
	require.NotContains(t, listed, "stale_view")
	require.NotEmpty(t, rows(t, base+"/tables", "tables with a stale view"))
}

// A filter on a listing gives a hidden table the same answer as a missing one.
func TestSQLiteListingFilterIsNoOracle(t *testing.T) {
	t.Parallel()
	open, acl := helpers.ServerURL(t), helpers.SQLiteACLServerURL(t)
	for server, hiddenTables := range map[string][]string{
		open: {"prest_users", "sqlite_sequence"},
		// owners exists and no rule of the restricted service grants it.
		acl: {"prest_users", "sqlite_sequence", "owners"},
	} {
		for _, path := range []string{"/tables", "/shop/main"} {
			// The same filter finds a visible table, so it does filter.
			require.Equal(t, []any{"items"}, column(rows(t, server+path+q("name", "$eq.items"), path), "name"), path)
			for _, hidden := range hiddenTables {
				// A hidden table and a missing one both answer an empty list.
				hit := expect(t, http.MethodGet, server+path+q("name", "$eq."+hidden), nil, http.StatusOK, path+" "+hidden)
				miss := expect(t, http.MethodGet, server+path+q("name", "$eq.zqzq"), nil, http.StatusOK, path+" missing")
				require.JSONEq(t, `[]`, miss, path)
				require.Equal(t, miss, hit, "%s %s", path, hidden)
			}
			// A filter the listing cannot evaluate is refused before SQL.
			for _, filter := range []string{q("name->>a:jsonb", "prest_users"), q("bogus", "x")} {
				require.Contains(t, expect(t, http.MethodGet, server+path+filter, nil, http.StatusBadRequest, path+filter), "unsupported listing filter")
			}
		}
	}
}

// With access.restrict only the tables a rule grants are listed and served, and
// field lists apply to reads and joins.
func TestSQLiteAccessRestrict(t *testing.T) {
	t.Parallel()
	acl := helpers.SQLiteACLServerURL(t)

	for _, path := range []string{"/tables", "/shop/main"} {
		require.ElementsMatch(t, []any{"items", "test7"}, column(rows(t, acl+path, path), "name"), path)
	}
	// MCP list_tables makes the same decision.
	listed := expect(t, http.MethodPost, acl+"/_mcp", mcpCall(1, "prest.list_tables", map[string]any{"database": "shop"}), http.StatusOK, "mcp list")
	require.Contains(t, listed, `"items"`)
	require.Contains(t, listed, `"test7"`)
	require.NotContains(t, listed, "owners")
	require.NotContains(t, listed, "pragma_")

	// test7 grants id and name only.
	restricted := rows(t, acl+"/shop/main/test7", "restricted fields")
	require.NotEmpty(t, restricted)
	for _, row := range restricted {
		require.Contains(t, row, "name")
		require.NotContains(t, row, "surname")
	}
	expect(t, http.MethodGet, acl+"/shop/main/test7?_select=surname", nil, http.StatusBadRequest, "denied field")
	// Without a join a field list matches bare names only, as on MySQL and
	// Postgres: any qualified name is refused, even of a granted column.
	for _, field := range []string{"test7.name", "main.test7.name", "test7.surname", "test7.*", "items.name"} {
		expect(t, http.MethodGet, acl+"/shop/main/test7"+q("_select", field), nil, http.StatusBadRequest, "denied "+field)
	}
	// The same names are refused as a filter.
	for _, field := range []string{"test7.name", "test7.surname"} {
		expect(t, http.MethodGet, acl+"/shop/main/test7"+q("_select", "id", field, "$eq.x"), nil, http.StatusForbidden, "denied filter "+field)
	}
	// A join answers rows with the granted fields of both tables only.
	joined := rows(t, acl+"/shop/main/items?_join=inner:test7:test7.id:$eq:items.id", "join")
	require.NotEmpty(t, joined)
	for _, row := range joined {
		require.Contains(t, row, "name")
		require.NotContains(t, row, "surname")
	}
	// A table without a rule, or without the permission, is 401.
	for _, req := range []struct{ method, path string }{
		{http.MethodGet, "/shop/main/owners"},
		{http.MethodGet, "/show/shop/main/owners"},
		{http.MethodGet, "/shop/main/lock_probe"},
		{http.MethodPost, "/shop/main/items"},
		{http.MethodDelete, "/shop/main/test7?id=1"},
	} {
		expect(t, req.method, acl+req.path, map[string]any{"name": "x"}, http.StatusUnauthorized, req.method+" "+req.path)
	}
	expect(t, http.MethodGet, acl+"/shop/main/items?_join=inner:owners:owners.id:$eq:items.id", nil, http.StatusForbidden, "join to a denied table")
}

// GHSA-fhf5-m388-4w4p: catalog routes need a token when auth is on.
func TestSQLiteCatalogRoutesRequireToken(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	for _, path := range catalogRoutes {
		// No Authorization header: 401, never catalog data.
		require.Contains(t, expect(t, http.MethodGet, base+path, nil, http.StatusUnauthorized, path), "authorization token is empty")
	}
	// Liveness stays public.
	expect(t, http.MethodGet, base+"/_health", nil, http.StatusOK, "health")

	// With a token the catalog answers, but never for the credentials table.
	token := helpers.LoginToken(t, base, "ada", "s3cret")
	for _, path := range catalogRoutes {
		helpers.DoAuthRequest(t, base+path, nil, http.MethodGet, token, http.StatusOK, path)
	}
	helpers.DoAuthRequest(t, base+"/show/shop/main/prest_users", nil, http.MethodGet, token, http.StatusUnauthorized, "show prest_users")
}

func TestSQLiteAuthLogin(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	// The seeded bcrypt user logs in.
	body := expect(t, http.MethodPost, base+"/auth", map[string]any{"username": "ada", "password": "s3cret"}, http.StatusOK, "login")
	var answer map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &answer))
	require.NotEmpty(t, answer["token"])
	// A wrong password and an unknown user are 401, not a SQL error.
	expect(t, http.MethodPost, base+"/auth", map[string]any{"username": "ada", "password": "nope"}, http.StatusUnauthorized, "bad password")
	require.Contains(t, expect(t, http.MethodPost, base+"/auth", map[string]any{"username": "nobody", "password": "s3cret"}, http.StatusUnauthorized, "unknown user"), "user not found")
}

func TestSQLiteRegistry(t *testing.T) {
	t.Parallel()
	base := helpers.RegistryServerURL(t)
	// /databases lists the aliases with their database names.
	require.ElementsMatch(t, []any{"archive", "store"}, column(rows(t, base+"/databases", "databases"), "datname"))
	require.ElementsMatch(t, []any{"other", "shop"}, column(rows(t, base+"/databases", "databases"), "physical_name"))
	require.Equal(t, []any{"main"}, column(rows(t, base+"/schemas", "schemas"), "schema_name"))
	// Each alias (path entry and URL entry) serves its own file only.
	require.Contains(t, column(rows(t, base+"/store/main/items", "store"), "name"), "ada")
	rows(t, base+"/archive/main/tags", "archive")
	for _, path := range []string{"/archive/main/items", "/store/main/tags"} {
		expect(t, http.MethodGet, base+path, nil, http.StatusNotFound, path)
	}
	for _, method := range []string{http.MethodPatch, http.MethodPut, http.MethodDelete} {
		expect(t, method, base+"/archive/main/items?name=$eq.nope", map[string]any{"name": "x"}, http.StatusNotFound, "archive "+method)
	}
	expect(t, http.MethodPost, base+"/archive/main/items", map[string]any{"name": "x"}, http.StatusNotFound, "archive insert")
	expect(t, http.MethodPost, base+"/batch/archive/main/items", []map[string]any{{"name": "x"}}, http.StatusNotFound, "archive batch")
	require.NotContains(t, column(rows(t, base+"/archive/main", "archive tables"), "name"), "items")
	// /tables lists the default (first) alias only.
	require.Equal(t, []any{"tags"}, column(rows(t, base+"/tables", "tables"), "name"))
	// MCP serves the default alias, and main only, like REST.
	for _, tool := range []string{"prest.select_table", "prest.list_tables"} {
		require.Contains(t, expect(t, http.MethodPost, base+"/_mcp",
			mcpCall(1, tool, map[string]any{"database": "archive", "schema": "shop", "table": "tags"}), http.StatusBadRequest, tool), "schema not served")
	}
	require.Contains(t, expect(t, http.MethodPost, base+"/_mcp",
		mcpCall(2, "prest.list_tables", map[string]any{"database": "archive", "schema": "main"}), http.StatusOK, "mcp archive"), "tags")
}

func TestSQLiteReadOnly(t *testing.T) {
	t.Parallel()
	base := helpers.SQLiteReadOnlyServerURL(t)
	// mode=ro serves reads.
	require.Contains(t, column(rows(t, base+"/shop/main/items", "read"), "name"), "ada")
	rows(t, base+"/shop/main", "tables")
	// Every kind of write is 400 with the fixed reason.
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/shop/main/items", map[string]any{"name": "x"}},
		{http.MethodPost, "/batch/shop/main/items", []map[string]any{{"name": "x"}}},
		{http.MethodPatch, "/shop/main/items?id=1", map[string]any{"qty": 5}},
		{http.MethodPut, "/shop/main/items?id=1", map[string]any{"qty": 5}},
		{http.MethodDelete, "/shop/main/items?id=1", nil},
	} {
		require.Contains(t, expect(t, req.method, base+req.path, req.body, http.StatusBadRequest, req.method+" "+req.path),
			"the database denied the operation")
	}
	require.Equal(t, []any{float64(2)}, column(rows(t, base+"/shop/main/items?id=1", "unchanged"), "qty"))
}

func TestSQLiteMCP(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	// tools/list advertises the generic and the per-table tools.
	list := expect(t, http.MethodPost, base+"/_mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, http.StatusOK, "tools/list")
	require.Contains(t, list, "prest.select_table")
	require.Contains(t, list, "prest.select.shop.main.items")
	require.NotContains(t, list, "prest.select.shop.main.prest_users")
	// select_table binds filters and returns the seeded row.
	got := expect(t, http.MethodPost, base+"/_mcp", mcpCall(2, "prest.select_table", map[string]any{
		"database": "shop", "schema": "main", "table": "items",
		"filters": map[string]any{"name": "ada"}, "order_by": []string{"-id"}, "limit": 1,
	}), http.StatusOK, "select_table")
	require.Contains(t, got, `"name":"ada"`)
	require.Contains(t, got, `"count":1`)
	// A BLOB renders as hex, as over REST.
	require.Contains(t, expect(t, http.MethodPost, base+"/_mcp", mcpCall(3, "prest.select_table", map[string]any{
		"database": "shop", "schema": "main", "table": "items", "filters": map[string]any{"name": "ada"}, "columns": []string{"raw"},
	}), http.StatusOK, "select_table blob"), "xdeadbeef")
	require.Contains(t, expect(t, http.MethodPost, base+"/_mcp", mcpCall(4, "prest.describe_table",
		map[string]any{"database": "shop", "schema": "main", "table": "items"}), http.StatusOK, "describe_table"), "meta")
}
