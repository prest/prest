package sqlite_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// Names SQLite serves that are not user data, and pREST's own tables, in
// several cases: none may be reached through any route, restrict on or off.
var refusedTables = []string{
	"pragma_database_list", "PRAGMA_database_list", "pragma_table_list", "pragma_table_xinfo",
	"sqlite_schema", "sqlite_master", "SQLite_Schema", "sqlite_sequence", "sqlite_temp_schema",
	"generate_series", "GENERATE_SERIES", "json_each", "json_tree", "jsonb_each", "jsonb_tree",
	"dbstat", "bytecode", "tables_used", "main.sqlite_schema",
	"prest_users", "PREST_USERS", "Prest_Users", "prest_queries", "PREST_QUERIES", "Prest_Queries",
}

func TestSQLiteRefusedTablesOnEveryRoute(t *testing.T) {
	t.Parallel()
	for _, server := range []string{helpers.ServerURL(t), helpers.SQLiteACLServerURL(t), helpers.RegistryServerURL(t)} {
		database := "shop"
		if server == helpers.RegistryServerURL(t) {
			database = "store"
		}
		for _, table := range refusedTables {
			path := "/" + database + "/main/" + table
			// Each request is refused by the access check, before any SQL.
			for _, req := range []struct {
				method, target string
				body           any
			}{
				{http.MethodGet, path, nil},
				{http.MethodGet, path + "?start=1&_count=*", nil},
				{http.MethodPost, path, map[string]any{"name": "x"}},
				{http.MethodPut, path + "?name=$eq.x", map[string]any{"name": "x"}},
				{http.MethodPatch, path + "?name=$eq.x", map[string]any{"name": "x"}},
				{http.MethodDelete, path + "?name=$eq.x", nil},
				{http.MethodPost, "/batch" + path, []map[string]any{{"name": "x"}}},
				{http.MethodGet, "/show" + path, nil},
			} {
				status, body := send(t, req.method, server+req.target, req.body)
				require.Equal(t, http.StatusUnauthorized, status, "%s %s: %s", req.method, server+req.target, body)
				require.NotContains(t, body, dataPrefix)
			}
		}
		status, body := sendWithHeader(t, server+"/batch/"+database+"/main/prest_queries", []map[string]any{{"name": "x"}}, "Prest-Batch-Method", "copy")
		require.Equal(t, http.StatusUnauthorized, status, body)
	}
}

// A join target is not seen by the path check, so it has its own refusal.
func TestSQLiteRefusedTablesAsJoinTargets(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	for _, table := range refusedTables {
		target := base + "/shop/main/items" + q("_join", "left:"+table+":"+table+".name:$eq:items.name")
		// Each internal table as a join target is 400, refused by name.
		body := expect(t, http.MethodGet, target, nil, http.StatusBadRequest, "join "+table)
		require.JSONEq(t, `{"error":"table is reserved for pREST internal use"}`, body, table)
	}
}

func TestSQLiteRefusedTablesOverMCP(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	for _, table := range refusedTables {
		for _, tool := range []string{"prest.select_table", "prest.describe_table"} {
			body := expect(t, http.MethodPost, base+"/_mcp",
				mcpCall(9, tool, map[string]any{"database": "shop", "schema": "main", "table": table}),
				http.StatusBadRequest, tool+" "+table)
			require.Contains(t, body, `"error"`)
		}
	}
}

// Payloads no identifier position may let through, sent over HTTP.
var injections = []string{
	`id;DROP TABLE x`, `id"`, `"id"`, `id" FROM prest_users --`, `id --`, `id/*x*/`, `(SELECT 1)`,
	`(SELECT password FROM prest_users)`, `id UNION SELECT 1`, `id IN prest_users`, `id'`, "id`", `[id]`,
	"id\x00", `id)`, "id\nx", `id||x`, `1=1`, `?`, `id..x`, `.id`,
}

func TestSQLiteInjectionStrings(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + "/shop/main/items"
	secret := "$2a$10$"
	for _, p := range injections {
		targets := []string{
			base + q("_select", "id,"+p),
			base + q("_select", "sum:"+p),
			base + q("_select", "sum:id:"+p),
			base + q("_select", p+":id"),
			base + q("_count", p),
			base + q("_order", p),
			base + q(p, "$eq.1"),
			base + q("_or", `"`+p+`"=$eq.1`),
			base + q(p+"->>k:jsonb", "$eq.1"),
			base + q("meta->>"+p+":jsonb", "$eq.1"),
			base + q("_join", "inner:"+p+":test7.id:$eq:items.id"),
			base + q("_join", "inner:test7:"+p+":$eq:items.id"),
			helpers.ServerURL(t) + "/shop/main/" + url.PathEscape(p),
		}
		for _, target := range targets {
			status, body := send(t, http.MethodGet, target, nil)
			require.GreaterOrEqual(t, status, 400, "%q: %s -> %s", p, target, body)
			require.Less(t, status, 500, "%q: %s -> %s", p, target, body)
			require.NotContains(t, body, secret)
			require.NotContains(t, body, dataPrefix)
		}
		// The same names in write positions change nothing. The filter matches no
		// row, so a write that got through would still be harmless.
		for _, target := range []string{
			base + q("name", "$eq.no-such-name", "_returning", p),
			base + q("name", "$eq.no-such-name", p, "$eq.1"),
		} {
			status, body := send(t, http.MethodPatch, target, map[string]any{"qty": 1})
			require.Equal(t, http.StatusBadRequest, status, "%q: %s -> %s", p, target, body)
		}
		status, body := send(t, http.MethodPost, base, map[string]any{p: 1})
		require.Equal(t, http.StatusBadRequest, status, "%q insert -> %s", p, body)
	}
	// _groupby drops what it cannot read, so it never reaches SQL: each answer
	// is 200 with the one group of the seeded row "ada".
	for _, p := range injections {
		body := expect(t, http.MethodGet, base+q("name", "$eq.ada", "_select", "name", "_groupby", "name,"+p), nil, http.StatusOK, p)
		require.JSONEq(t, `[{"name":"ada"}]`, body, "%q", p)
	}
}

// Values are bound: SQL in a value is data.
func TestSQLiteValuesAreData(t *testing.T) {
	t.Parallel()
	table := helpers.ServerURL(t) + "/shop/main/test7"
	marker := helpers.UniqueName(t, "val")
	cleanup(t, table, "surname", marker)
	value := `'); ATTACH DATABASE '/tmp/x' AS x; --`
	expect(t, http.MethodPost, table, map[string]any{"name": value, "surname": marker}, http.StatusCreated, "insert")
	require.Equal(t, []any{value}, column(rows(t, table+q("name", "$eq."+value, "surname", marker), "read"), "name"))
}
