package mysql_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// TestListingDecidesEachRowUnderItsDatabase: on a same-host MySQL setup
// (pg.database=shop, allowed_databases=[other]) the ACL grants read on
// shop.shop.items and on shop.other.tags. A listed row is decided under the
// database it lives in, so other.tags is not covered by the "shop" grant.
func TestListingDecidesEachRowUnderItsDatabase(t *testing.T) {
	t.Parallel()
	base := helpers.MySQLListingACLServerURL(t)

	// GET /tables: 200; items (shop) is listed, tags (other) is not, because
	// no rule grants read on database "other".
	status, body := rawRequest(t, http.MethodGet, base+"/tables", nil)
	require.Equal(t, http.StatusOK, status, "GET /tables")
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &rows), "GET /tables body")
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		name, _ := row["name"].(string)
		names = append(names, name)
	}
	require.Contains(t, names, "items", "GET /tables lists the granted table")
	require.NotContains(t, names, "tags", "GET /tables hides the other database's table")
	require.NotContains(t, body, "secret", "GET /tables hides unserved databases")

	// GET /shop/shop: 200; the granted table stays listed under its own database.
	status, body = rawRequest(t, http.MethodGet, base+"/shop/shop", nil)
	require.Equal(t, http.StatusOK, status, "GET /shop/shop")
	require.NoError(t, json.Unmarshal([]byte(body), &rows), "GET /shop/shop body")
	names = names[:0]
	for _, row := range rows {
		name, _ := row["name"].(string)
		names = append(names, name)
	}
	require.Contains(t, names, "items", "GET /shop/shop lists the granted table")
	require.NotContains(t, names, "tags", "GET /shop/shop never lists tags")

	// MCP list_tables without a schema: 200; same decision as REST, tags is
	// absent from the tool result.
	status, body = rawRequest(t, http.MethodPost, base+"/_mcp",
		mcpCall(40, "prest.list_tables", map[string]any{"database": "shop"}))
	require.Equal(t, http.StatusOK, status, "mcp list_tables")
	require.Contains(t, body, "items", "mcp list_tables lists the granted table")
	require.NotContains(t, body, "tags", "mcp list_tables hides the other database's table")
	require.NotContains(t, body, "secret", "mcp list_tables hides unserved databases")
}
