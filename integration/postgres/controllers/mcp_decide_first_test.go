package controllers_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// mcpAnswer posts a JSON-RPC payload and returns the status and decoded body.
func mcpAnswer(t *testing.T, base, token string, payload map[string]any) (int, any, string) {
	t.Helper()
	b, err := json.Marshal(payload)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, base+"/_mcp", bytes.NewReader(b))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var decoded any
	require.NoError(t, json.Unmarshal(body, &decoded), string(body))
	return resp.StatusCode, decoded, string(body)
}

// TestMCPDeniedTableAnswersLikeMissingName is a pin: it asserts body parity
// only, namely that an MCP call on a table the caller may not read gets the
// same status and decoded JSON-RPC body as a call on a name that does not
// exist, and that the body names neither table. The controllers unit tests
// with strict mocks prove the work parity (no column lookup for a denied
// table); no timing is measured here.
func TestMCPDeniedTableAnswersLikeMissingName(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	for _, pair := range []struct {
		description string
		denied      string
		missing     string
	}{
		{"test7 (denied by access.tables) answers like test7x (missing)", "test7", "test7x"},
		{"batch_defaults (denied under restrict) answers like batch_defaultz (missing)", "batch_defaults", "batch_defaultz"},
	} {
		for _, tool := range []string{"prest.describe_table", "prest.select_table", "per-table"} {
			t.Run(pair.description+" via "+tool, func(t *testing.T) {
				t.Parallel()
				build := func(name string) map[string]any {
					toolName := tool
					args := map[string]any{"database": "prest-test", "schema": "public", "table": name}
					if tool == "per-table" {
						toolName = "prest.select.prest-test.public." + name
						args = map[string]any{}
					}
					return map[string]any{
						"jsonrpc": "2.0", "id": 1, "method": "tools/call",
						"params": map[string]any{"name": toolName, "arguments": args},
					}
				}
				// POST the tool call for the denied table and for the missing name.
				// Expected: equal status and equal decoded body, naming neither table.
				// Why: a different answer would tell the caller which tables exist.
				deniedStatus, deniedBody, deniedRaw := mcpAnswer(t, base, token, build(pair.denied))
				missingStatus, missingBody, missingRaw := mcpAnswer(t, base, token, build(pair.missing))
				require.Equal(t, missingStatus, deniedStatus)
				require.Equal(t, missingBody, deniedBody)
				require.NotContains(t, deniedRaw, pair.denied)
				require.NotContains(t, deniedRaw, pair.missing)
				require.NotContains(t, missingRaw, pair.missing)
			})
		}
	}
}
