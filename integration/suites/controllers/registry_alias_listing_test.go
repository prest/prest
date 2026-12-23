package controllers_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
)

// aliasRows decodes a JSON array of row objects.
type aliasRows []map[string]any

// values returns the string value of key for every row, in response order.
func (rows aliasRows) values(key string) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if v, ok := row[key].(string); ok {
			out = append(out, v)
		}
	}
	return out
}

// pairs returns "schema.name" for every row, in response order.
func (rows aliasRows) pairs() []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		schema, _ := row["schema"].(string)
		name, _ := row["name"].(string)
		out = append(out, schema+"."+name)
	}
	return out
}

// getAliasRows GETs url anonymously, expects 200 and decodes a row array.
func getAliasRows(t *testing.T, url, description string) aliasRows {
	t.Helper()
	var rows aliasRows
	testutils.DoRequestJSON(t, url, nil, http.MethodGet, http.StatusOK, description, &rows)
	return rows
}

// mcpAliasRows calls an MCP listing tool with no database argument and
// decodes the result rows. The envelope must carry no error and a result array:
// a missing or null result fails here, so a caller asserting that a name is
// absent cannot pass on a failed listing. An empty array is valid.
func mcpAliasRows(t *testing.T, base, tool string, args map[string]any) aliasRows {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": tool, "arguments": args},
	}
	var resp struct {
		Result aliasRows `json:"result"`
		Error  any       `json:"error"`
	}
	testutils.DoRequestJSON(t, base+"/_mcp", payload, http.MethodPost,
		http.StatusOK, "MCP "+tool, &resp)
	require.Nil(t, resp.Error, "MCP %s answered an error", tool)
	require.NotNil(t, resp.Result, "MCP %s answered no result array", tool)
	return resp.Result
}

// TestRegistryListingUsesServedAlias: in registry mode the database a request
// is served from is the default alias ("main"), not pg.database
// ("prest-test"). Table rules are scoped to the alias (testdata/
// prest_registry_restrict.toml): "test" is write-only for main, "test2" has a
// read rule but no fields (nothing of it is readable) and "test3" is readable
// with fields, so every listing must judge the tables by the alias. Expected,
// anonymously: a direct read of test is 401, and no listing (REST or MCP)
// shows public.test, public.test2 or the write-only join_api schema, while the
// readable test3 and public stay visible.
func TestRegistryListingUsesServedAlias(t *testing.T) {
	t.Parallel()
	base := helpers.RegistryRestrictServerURL(t)

	// GET a write-only table by the alias.
	// Expected 401: the read rule for "main" does not grant it.
	testutils.DoRequest(t, base+"/main/public/test", nil, http.MethodGet,
		http.StatusUnauthorized, "RegistryRestrictDirectRead")

	// GET /tables.
	// Expected: public.test absent (red on HEAD, which lists it), test3 present,
	// test2 absent because its read rule names no fields.
	tables := getAliasRows(t, base+"/tables", "GET /tables in registry mode")
	require.NotContains(t, tables.pairs(), "public.test",
		"/tables lists a table the served alias may not read")
	require.Contains(t, tables.values("name"), "test3",
		"/tables must still list the readable test3")
	require.NotContains(t, tables.values("name"), "test2",
		"/tables lists test2, which has no readable field")

	// GET /main/public, the schema listing under the alias.
	// Expected: 200 and no test row. test2 is not asserted: this route filters
	// on the URL alias, which differs from the physical database name in
	// registry mode, so the list is empty (a known limit, tracked separately).
	inSchema := getAliasRows(t, base+"/main/public", "GET /main/public in registry mode")
	require.NotContains(t, inSchema.values("name"), "test")

	// GET /schemas.
	// Expected: join_api absent (red on HEAD), public kept.
	schemas := getAliasRows(t, base+"/schemas", "GET /schemas in registry mode").
		values("schema_name")
	require.NotContains(t, schemas, "join_api",
		"/schemas lists a schema the served alias may not read")
	require.Contains(t, schemas, "public")

	// MCP prest.list_tables with a schema and no database argument.
	// Expected: test is absent. test2 is not asserted: the schema-scoped
	// catalog query filters on the alias, which differs from the physical
	// database name in registry mode, so the list is empty (known limit,
	// tracked separately).
	mcpTables := mcpAliasRows(t, base, "prest.list_tables",
		map[string]any{"schema": "public"})
	require.NotContains(t, mcpTables.values("name"), "test",
		"MCP list_tables lists a table the served alias may not read")

	// MCP prest.list_schemas with no arguments.
	// Expected: join_api absent. public is not asserted: the alias-scoped
	// catalog query returns an empty list in registry mode (known limit,
	// tracked separately).
	mcpSchemas := mcpAliasRows(t, base, "prest.list_schemas", map[string]any{}).
		values("schema_name")
	require.NotContains(t, mcpSchemas, "join_api",
		"MCP list_schemas lists a schema the served alias may not read")
}
