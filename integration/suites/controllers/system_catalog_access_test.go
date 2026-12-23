package controllers_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// catalogDo sends one request with the X-Application header and an optional
// bearer token, and returns the status and raw body.
func catalogDo(t *testing.T, method, url, token string, payload any) (int, string) {
	t.Helper()
	var rdr io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rdr)
	require.NoError(t, err)
	req.Header.Set("X-Application", "prest")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// requireNoCatalogLeak fails when a body carries any forbidden name,
// compared case-insensitively.
func requireNoCatalogLeak(t *testing.T, label, body string, forbidden ...string) {
	t.Helper()
	lower := strings.ToLower(body)
	for _, name := range forbidden {
		require.NotContains(t, lower, strings.ToLower(name), "%s: body leaks %q: %s", label, name, body)
	}
}

// catalogMCPSelect calls prest.select_table over MCP.
func catalogMCPSelect(t *testing.T, base, token string, args map[string]any) (int, string) {
	t.Helper()
	return catalogDo(t, http.MethodPost, base+"/_mcp", token, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "prest.select_table",
			"arguments": args,
		},
	})
}

// requireMCPError asserts the MCP call failed: an HTTP error status or a
// JSON-RPC error object, and never a result.
func requireMCPError(t *testing.T, label string, status int, body string) {
	t.Helper()
	var env map[string]any
	if err := json.Unmarshal([]byte(body), &env); err == nil {
		_, hasErr := env["error"]
		_, hasResult := env["result"]
		require.False(t, hasResult, "%s: want no result, got %s", label, body)
		require.True(t, hasErr || status >= 400, "%s: want an error, got %d %s", label, status, body)
		return
	}
	require.GreaterOrEqual(t, status, 400, "%s: body %s", label, body)
}

// TestSystemCatalogSchemasDeniedThroughDataPath: with the default
// access.restrict=false, the data routes must not read the database catalog
// (information_schema, pg_catalog), which exposes column names, constraints
// and the control-plane tables. Expected: 401 for direct reads in any case
// spelling, 403 through _join, an error over MCP, and no catalog names in any
// denied body. Controls: ordinary tables and /schemas keep working.
func TestSystemCatalogSchemasDeniedThroughDataPath(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	forbidden := []string{"prest_users", "password", "relname"}

	cases := []struct {
		description string
		path        string
		want        int
	}{
		{"information_schema.columns for prest_users is denied with 401", "/prest-test/information_schema/columns?table_name=prest_users", http.StatusUnauthorized},
		{"information_schema.tables is denied with 401", "/prest-test/information_schema/tables", http.StatusUnauthorized},
		{"information_schema.table_constraints is denied with 401", "/prest-test/information_schema/table_constraints?table_name=prest_users", http.StatusUnauthorized},
		{"pg_catalog.pg_tables is denied with 401", "/prest-test/pg_catalog/pg_tables", http.StatusUnauthorized},
		{"pg_catalog.pg_class is denied with 401", "/prest-test/pg_catalog/pg_class", http.StatusUnauthorized},
		{"upper-case INFORMATION_SCHEMA is denied with 401 (case-insensitive)", "/prest-test/INFORMATION_SCHEMA/columns", http.StatusUnauthorized},
		{"/show on pg_catalog.pg_class is denied with 401", "/show/prest-test/pg_catalog/pg_class", http.StatusUnauthorized},
		{"_join to pg_catalog.pg_class is denied with 403 and no rows", "/prest-test/public/test?_join=inner:pg_catalog.pg_class:test.id:$eq:pg_class.oid", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// Expected: the access decision path rejects the catalog schema
			// before any SQL runs, and the body names nothing from the catalog.
			status, body := catalogDo(t, http.MethodGet, base+tc.path, "", nil)
			require.Equal(t, tc.want, status, "body: %s", body)
			requireNoCatalogLeak(t, tc.description, body, forbidden...)
		})
	}

	t.Run("MCP select_table on information_schema.columns is an error", func(t *testing.T) {
		// Expected: MCP follows the same gate as REST, so an error and no
		// credential column names.
		status, body := catalogMCPSelect(t, base, "", map[string]any{
			"database": "prest-test",
			"schema":   "information_schema",
			"table":    "columns",
			"filters":  map[string]any{"table_name": "prest_users"},
		})
		requireMCPError(t, "MCP information_schema.columns", status, body)
		requireNoCatalogLeak(t, "MCP information_schema.columns", body, "password", "username")
	})

	t.Run("control: an ordinary table is still readable", func(t *testing.T) {
		// Expected 200: the guard targets catalog schemas only.
		status, body := catalogDo(t, http.MethodGet, base+"/prest-test/public/test", "", nil)
		require.Equal(t, http.StatusOK, status, "body: %s", body)
	})

	t.Run("control: /schemas still lists pg_catalog", func(t *testing.T) {
		// Expected 200 and pg_catalog listed: schema listing is unchanged.
		status, body := catalogDo(t, http.MethodGet, base+"/schemas", "", nil)
		require.Equal(t, http.StatusOK, status, "body: %s", body)
		require.Contains(t, body, "pg_catalog")
	})
}

// TestSystemCatalogExplicitSchemaRule: on the access.restrict=true server, an
// access.tables rule naming a catalog schema explicitly opens exactly that
// view, while a schema-less rule with the same shape as a catalog table name
// does not open pg_catalog. Expected: information_schema.schemata 200 with
// public; pg_catalog.pg_tables 401.
func TestSystemCatalogExplicitSchemaRule(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// Rule {name=schemata, schema=information_schema, read}.
	// Expected 200: an explicit-schema rule keeps working and lists public.
	status, body := catalogDo(t, http.MethodGet, base+"/prest-test/information_schema/schemata", token, nil)
	require.Equal(t, http.StatusOK, status, "body: %s", body)
	require.Contains(t, body, `"schema_name"`)
	require.Contains(t, body, `"public"`)

	// Rule {name=pg_tables, read} has no schema field.
	// Expected 401: a schema-less rule must not open pg_catalog.pg_tables.
	status, body = catalogDo(t, http.MethodGet, base+"/prest-test/pg_catalog/pg_tables", token, nil)
	require.Equal(t, http.StatusUnauthorized, status, "body: %s", body)
	requireNoCatalogLeak(t, "pg_catalog.pg_tables", body, "schemaname", "tablename")
}
