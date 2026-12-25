package controllers_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
)

// The budget server runs with http.max_rows=20 against the prest-budget
// database (testdata/budget/seed.sql): 12 tables with one column each, so
// listing every table costs 12 table rows plus 12 column rows (24 > 20), while
// the "small" schema costs 2 table rows + 12 column rows = 14 (the column
// lookup is not schema-scoped).

const budgetRefusal = "result exceeds the maximum number of rows"

type budgetRPCResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func budgetToolCall(t *testing.T, base string, status int, name string, tool string, args map[string]any) budgetRPCResponse {
	t.Helper()
	params := map[string]any{"name": tool}
	if args != nil {
		params["arguments"] = args
	}
	var resp budgetRPCResponse
	testutils.DoRequestJSON(t, base+"/_mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  params,
	}, http.MethodPost, status, name, &resp)
	return resp
}

func requireBudgetRefusal(t *testing.T, resp budgetRPCResponse) {
	t.Helper()
	require.NotNil(t, resp.Error, "expected a JSON-RPC error")
	require.Equal(t, budgetRefusal, resp.Error.Message)
}

// TestRequestBudgetMultiStatementUnderBudget: a request whose statements together stay within the budget succeeds.
func TestRequestBudgetMultiStatementUnderBudget(t *testing.T) {
	t.Parallel()
	base := helpers.BudgetServerURL(t)

	// Test GET /tables, a single statement over the 12 seeded tables.
	// Expected to succeed with 12 rows; this also pins the seed shape the other tests rely on.
	var tables []map[string]any
	testutils.DoRequestJSON(t, base+"/tables", nil, http.MethodGet, http.StatusOK, "BudgetTables", &tables)
	require.Len(t, tables, 12)

	// Test MCP list_tables for schema "small": 2 table rows + 12 column rows = 14 <= 20 across its two statements.
	// Expected to succeed with the 2 tables of that schema.
	resp := budgetToolCall(t, base, http.StatusOK, "BudgetListTablesSmall", "prest.list_tables",
		map[string]any{"schema": "small"})
	require.Nil(t, resp.Error)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(resp.Result, &rows))
	require.Len(t, rows, 2)
}

// TestRequestBudgetMultiStatementRefused: statements that fit one by one but not together are refused for the request.
func TestRequestBudgetMultiStatementRefused(t *testing.T) {
	t.Parallel()
	base := helpers.BudgetServerURL(t)

	// Test MCP list_tables with no schema: 12 table rows + 12 column rows = 24 > 20.
	// Expected to fail with a JSON-RPC error and HTTP 400, because each statement alone is under the cap
	// but the request as a whole is not. A per-statement cap would have returned 200.
	resp := budgetToolCall(t, base, http.StatusBadRequest, "BudgetListTablesAll", "prest.list_tables", nil)
	requireBudgetRefusal(t, resp)

	// Test MCP list_tables with an explicit empty argument object.
	// Expected to be refused the same way.
	resp = budgetToolCall(t, base, http.StatusBadRequest, "BudgetListTablesEmptyArgs", "prest.list_tables",
		map[string]any{})
	requireBudgetRefusal(t, resp)

	// Test MCP list_schemas, which also reads the catalog of every table.
	// Expected to be refused with the same message, not an empty or partial list.
	resp = budgetToolCall(t, base, http.StatusBadRequest, "BudgetListSchemas", "prest.list_schemas", nil)
	requireBudgetRefusal(t, resp)

	// Test GET /_mcp discovery, which builds a tool per table.
	// Expected to fail with 400 and the same message, not a catalog with tools silently dropped.
	testutils.DoRequest(t, base+"/_mcp", nil, http.MethodGet, http.StatusBadRequest, "BudgetMCPDiscovery",
		budgetRefusal)
}

// TestRequestBudgetMCPSelectClamped: MCP select_table is clamped to what the column lookup left of the budget.
func TestRequestBudgetMCPSelectClamped(t *testing.T) {
	t.Parallel()
	base := helpers.BudgetServerURL(t)

	// Test select_table on small.s1 (30 rows) with limit 1000.
	// Expected to succeed with 19 rows and no error: the cap is 20 and the column lookup spent 1 row.
	resp := budgetToolCall(t, base, http.StatusOK, "BudgetSelectClamped", "prest.select_table", map[string]any{
		"schema": "small",
		"table":  "s1",
		"limit":  1000,
	})
	require.Nil(t, resp.Error)
	var result struct {
		Count int              `json:"count"`
		Rows  []map[string]any `json:"rows"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &result))
	require.Len(t, result.Rows, 19)
	require.Equal(t, 19, result.Count)
}
