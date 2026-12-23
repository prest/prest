package controllers_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// deniedListingTables are tables the restrict=true server (testdata/prest.toml)
// must never list for test@postgres.rest: absent from [access] tables, granted
// without read, or reserved.
var deniedListingTables = []string{
	"test7",
	"test_write_and_delete_access",
	"employee_secret",
	"prest_users",
}

// catalogRows decodes a JSON array of row objects.
type catalogRows []map[string]any

// names returns the string value of key for every row, in response order.
func (rows catalogRows) names(key string) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if v, ok := row[key].(string); ok {
			out = append(out, v)
		}
	}
	return out
}

// pairs returns "schema.name" for every row, in response order.
func (rows catalogRows) pairs() []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		schema, _ := row["schema"].(string)
		name, _ := row["name"].(string)
		out = append(out, schema+"."+name)
	}
	return out
}

// getCatalogRows GETs url (with token when not empty), expects 200 and decodes
// the body as a JSON array of objects.
func getCatalogRows(t *testing.T, url, token, description string) catalogRows {
	t.Helper()
	var rows catalogRows
	helpers.DoAuthRequestJSON(t, url, nil, http.MethodGet, token, http.StatusOK, description, &rows)
	return rows
}

// mcpListTables calls prest.list_tables and decodes result rows.
func mcpListTables(t *testing.T, base, token string, args map[string]any) catalogRows {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "prest.list_tables",
			"arguments": args,
		},
	}
	var resp struct {
		Result catalogRows `json:"result"`
	}
	helpers.DoAuthRequestJSON(t, base+"/_mcp", payload, http.MethodPost, token,
		http.StatusOK, "MCP prest.list_tables", &resp)
	return resp.Result
}

// TestCatalogListingHidesDeniedTables: with access.restrict=true a listing
// shows only the tables the user may read. Expected: 200, decoded names include
// the granted tables and none of the denied ones, on REST and MCP alike; and
// /schemas drops unreadable schemas.
func TestCatalogListingHidesDeniedTables(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// GET /tables and GET /{db}/{schema} on the auth server.
	// Expected: granted read tables listed, denied ones absent.
	for _, tc := range []struct {
		description string
		path        string
	}{
		{"GET /tables lists readable tables and hides denied ones", "/tables"},
		{"GET /prest-test/public lists readable tables and hides denied ones", "/prest-test/public"},
	} {
		rows := getCatalogRows(t, base+tc.path, token, tc.description)
		names := rows.names("name")
		require.Contains(t, names, "test", tc.description)
		require.Contains(t, names, "test_readonly_access", tc.description)
		for _, denied := range deniedListingTables {
			require.NotContains(t, names, denied, tc.description)
		}
		for _, row := range rows {
			require.Contains(t, row, "schema", tc.description)
			require.Contains(t, row, "name", tc.description)
		}
	}

	// /tables spans schemas, so join_orders is judged per schema.
	// Expected: join_api.join_orders listed, public.join_orders (not granted) not.
	pairs := getCatalogRows(t, base+"/tables", token, "GET /tables per-schema grants").pairs()
	require.Contains(t, pairs, "join_api.join_orders")
	require.NotContains(t, pairs, "public.join_orders")

	// MCP prest.list_tables on the same database and schema.
	// Expected: same visible set as REST.
	mcp := mcpListTables(t, base, token,
		map[string]any{"database": "prest-test", "schema": "public"}).names("name")
	require.Contains(t, mcp, "test")
	require.Contains(t, mcp, "test_readonly_access")
	for _, denied := range deniedListingTables {
		require.NotContains(t, mcp, denied, "MCP prest.list_tables")
	}

	// GET /schemas with restrict=true.
	// Expected: readable schemas only; join-api and system schemas hidden.
	schemas := getCatalogRows(t, base+"/schemas", token, "GET /schemas hides unreadable schemas").
		names("schema_name")
	require.Contains(t, schemas, "public")
	require.Contains(t, schemas, "join_api")
	require.NotContains(t, schemas, "join-api")
	require.NotContains(t, schemas, "pg_catalog")
}

// TestCatalogListingHidesReservedTablesWithoutRestrict: with restrict=false
// everything but the reserved credentials table is listed. Expected: test7
// listed, prest_users never, and /schemas unchanged (pg_catalog still there).
func TestCatalogListingHidesReservedTablesWithoutRestrict(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	for _, tc := range []struct {
		description string
		path        string
	}{
		{"GET /tables without restrict lists test7 but not prest_users", "/tables"},
		{"GET /prest-test/public without restrict lists test7 but not prest_users", "/prest-test/public"},
	} {
		// Expected: 200, test7 present, reserved prest_users absent.
		names := getCatalogRows(t, base+tc.path, "", tc.description).names("name")
		require.Contains(t, names, "test7", tc.description)
		require.NotContains(t, names, "prest_users", tc.description)
	}

	// /schemas is not filtered when restrict=false.
	// Expected: pg_catalog still listed.
	schemas := getCatalogRows(t, base+"/schemas", "", "GET /schemas without restrict is unchanged").
		names("schema_name")
	require.Contains(t, schemas, "pg_catalog")
}

// TestCatalogListingPagingIsNoOracle: paging and filtering must be applied
// after the read filter, so a probe cannot learn denied names from page
// contents. Expectations come from the decoded unpaged listings, never from
// hard-coded positions.
func TestCatalogListingPagingIsNoOracle(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	table := base + "/prest-test/public"

	// Full ordered listing R.
	// Expected: readable names only, so denied test7 is not in R.
	full := getCatalogRows(t, table+"?_order=name", token, "unpaged ordered listing").names("name")
	require.NotEmpty(t, full)
	for _, denied := range deniedListingTables {
		require.NotContains(t, full, denied, "unpaged listing must not contain denied names")
	}

	// First page of size 1.
	// Expected: exactly the first readable name, R[0].
	first := getCatalogRows(t, table+"?_order=name&_page=1&_page_size=1", token, "first page of one row").
		names("name")
	require.Equal(t, full[:1], first)

	// The route's WHERE applies to the pg_tables column tablename (the "name"
	// alias is not filterable). Probes that start inside the windows of denied names (test7 sorts before
	// test_write_and_delete_access in byte order). The unpaged probe gives the
	// database's own ordering of what is at or after X, so no collation is
	// assumed. Expected: the page is the head of that readable listing, or []
	// only when the listing is empty; a denied name is never returned.
	for _, probe := range []string{"test7", "test_write"} {
		query := "?tablename=$gte." + probe + "&_order=name"
		window := getCatalogRows(t, table+query, token, "unpaged window at or after "+probe).names("name")
		for _, denied := range deniedListingTables {
			require.NotContains(t, window, denied, "window after %s must not contain denied names", probe)
		}
		page := getCatalogRows(t, table+query+"&_page=1&_page_size=1", token, "one-row page at or after "+probe).
			names("name")
		if len(window) == 0 {
			require.Empty(t, page, "no readable name at or after %s, so the page is empty", probe)
			continue
		}
		require.Equal(t, window[:1], page, "page after %s must be the first readable name", probe)
		require.Subset(t, full, page)
	}

	// Same property on /schemas.
	// Expected: first page of size 1 equals the first readable schema.
	allSchemas := getCatalogRows(t, base+"/schemas?_order=schema_name", token, "unpaged schemas").
		names("schema_name")
	require.NotEmpty(t, allSchemas)
	firstSchema := getCatalogRows(t, base+"/schemas?_order=schema_name&_page=1&_page_size=1", token,
		"first schema page of one row").names("schema_name")
	require.Equal(t, allSchemas[:1], firstSchema)
}
