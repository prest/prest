package mysql_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

// TestMySQLShowKeepsLiteralDefault is a pin, not a red test: MySQL column
// defaults cannot reference another relation, so the S55 redaction must leave
// them alone. shop.items.qty keeps its literal default "0" and id (auto
// increment) has none, both on /show and on MCP describe_table.
func TestMySQLShowKeepsLiteralDefault(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// GET /show/shop/shop/items.
	// Expected 200: qty default is the string "0", id default is null.
	// Why: a literal default must not be redacted.
	var raw json.RawMessage
	testutils.DoRequestJSON(t, base+"/show/shop/shop/items", nil, http.MethodGet,
		http.StatusOK, "MySQLShowDefault", &raw)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(raw, &rows))
	defaults := map[string]any{}
	for _, row := range rows {
		col, _ := row["column_name"].(string)
		defaults[col] = row["default_value"]
	}
	require.Equal(t, "0", defaults["qty"])
	require.Contains(t, defaults, "id")
	require.Nil(t, defaults["id"])

	// POST prest.describe_table for shop.shop.items.
	// Expected 200: the qty column carries default_value "0".
	// Why: MCP is the second sink of the same default.
	var resp struct {
		Result struct {
			Columns []map[string]any `json:"columns"`
		} `json:"result"`
	}
	args := map[string]any{"database": "shop", "schema": "shop", "table": "items"}
	testutils.DoRequestJSON(t, base+"/_mcp", mcpCall(5, "prest.describe_table", args),
		http.MethodPost, http.StatusOK, "MySQLDescribeDefault", &resp)
	found := false
	for _, c := range resp.Result.Columns {
		if c["name"] == "qty" {
			found = true
			require.Equal(t, "0", c["default_value"])
		}
	}
	require.True(t, found, "qty column missing from describe_table")
}
