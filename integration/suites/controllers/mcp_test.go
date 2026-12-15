package controllers_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
)

func TestMCPDiscovery(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Discover MCP server metadata and tool catalog via GET.
	// Expected to succeed with HTTP status OK and advertise core list_* tools.
	testutils.DoRequest(
		t, base+"/_mcp",
		nil, http.MethodGet, http.StatusOK, "MCPDiscovery",
		`"name":"prest"`,
		`"protocol":"0.1"`,
		`"tools"`,
		`prest.list_databases`,
		`prest.list_schemas`,
		`prest.list_tables`,
	)
}

func TestMCPInitialize(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
	}

	// JSON-RPC initialize handshake.
	// Expected to succeed with HTTP status OK and return serverInfo.
	testutils.DoRequest(
		t, base+"/_mcp",
		payload, http.MethodPost, http.StatusOK, "MCPInitialize",
		`"serverInfo"`,
		`"name":"prest"`,
		`"instructions"`,
	)
}

type mcpInitializeResponse struct {
	JSONRPC string `json:"jsonrpc"`
	Result  struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	} `json:"result"`
}

func TestMCPInitializeNegotiatesProtocolVersion(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	cases := []struct {
		description string
		requested   string
		expected    string
	}{
		// A supported older revision is echoed back.
		{"supported older version", "2025-03-26", "2025-03-26"},
		// An unknown revision is answered with the latest supported one.
		{"unsupported version", "1999-01-01", "2025-06-18"},
	}

	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			payload := map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  "initialize",
				"params": map[string]any{
					"protocolVersion": tc.requested,
					"capabilities":    map[string]any{},
					"clientInfo":      map[string]any{"name": "prest-integration", "version": "1.0"},
				},
			}

			var resp mcpInitializeResponse
			testutils.DoRequestJSON(t, base+"/_mcp", payload, http.MethodPost, http.StatusOK, "MCPInitialize "+tc.description, &resp)
			assert.Equal(t, tc.expected, resp.Result.ProtocolVersion)
		})
	}
}

func TestMCPInitializeReportsReleaseVersion(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-06-18"},
	}

	// The compose setup runs prestd with `go run` and no -ldflags, so the exact
	// release version depends on the build; it must not be the protocol constant.
	var resp mcpInitializeResponse
	testutils.DoRequestJSON(t, base+"/_mcp", payload, http.MethodPost, http.StatusOK, "MCPInitializeReleaseVersion", &resp)
	assert.Equal(t, "prest", resp.Result.ServerInfo.Name)
	assert.NotEmpty(t, resp.Result.ServerInfo.Version)
	assert.NotEqual(t, "0.1", resp.Result.ServerInfo.Version)
}

func TestMCPInitializeAcceptsMeta(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"_meta":   map[string]any{"trace": "integration"},
		"params": map[string]any{
			"protocolVersion": "2025-06-18",
			"_meta":           map[string]any{"progressToken": "integration"},
		},
	}

	// Requests carrying _meta (top level and in params) are accepted.
	var resp mcpInitializeResponse
	testutils.DoRequestJSON(t, base+"/_mcp", payload, http.MethodPost, http.StatusOK, "MCPInitializeMeta", &resp)
	assert.Equal(t, "2.0", resp.JSONRPC)
	assert.Equal(t, "2025-06-18", resp.Result.ProtocolVersion)
	assert.Equal(t, "prest", resp.Result.ServerInfo.Name)
}

func TestMCPPing(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      "ping-1",
		"method":  "ping",
	}

	// MCP clients send ping to check the connection is alive.
	// Expected to succeed with HTTP status OK and an empty result.
	testutils.DoRequest(
		t, base+"/_mcp",
		payload, http.MethodPost, http.StatusOK, "MCPPing",
		`"id":"ping-1"`,
		`"result":{}`,
	)
}

func TestMCPToolsList(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	}

	// List MCP tools via JSON-RPC tools/list.
	// Expected to succeed with HTTP status OK and include catalog + select tools.
	testutils.DoRequest(
		t, base+"/_mcp",
		payload, http.MethodPost, http.StatusOK, "MCPToolsList",
		`"tools"`,
		`prest.list_databases`,
		`prest.list_schemas`,
		`prest.list_tables`,
		`prest.describe_table`,
		`prest.select_table`,
	)
}

func TestMCPToolCalls(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	toolCalls := []struct {
		description  string
		payload      map[string]any
		status       int
		expectedBody string
		// expectedBodies are extra substrings that must also be present.
		expectedBodies []string
		// unexpectedBody, when set, must not appear in the response.
		unexpectedBody string
	}{
		{
			description: "Call prest.list_databases; expect OK, prest-test and secondary-db, no postgres database",
			payload: map[string]any{
				"jsonrpc": "2.0",
				"id":      3,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "prest.list_databases",
				},
			},
			status:         http.StatusOK,
			expectedBody:   `"physical_name":"prest-test"`,
			expectedBodies: []string{`"physical_name":"secondary-db"`},
			unexpectedBody: `"datname":"postgres"`,
		},
		{
			description: "Call prest.list_schemas; expect OK and public schema",
			payload: map[string]any{
				"jsonrpc": "2.0",
				"id":      4,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "prest.list_schemas",
				},
			},
			status:       http.StatusOK,
			expectedBody: `"public"`,
		},
		{
			description: "Call prest.list_tables; expect OK and test table name",
			payload: map[string]any{
				"jsonrpc": "2.0",
				"id":      5,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "prest.list_tables",
				},
			},
			status:       http.StatusOK,
			expectedBody: `"name":"test"`,
		},
		{
			description: "Call prest.describe_table for public.test; expect OK and columns",
			payload: map[string]any{
				"jsonrpc": "2.0",
				"id":      6,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "prest.describe_table",
					"arguments": map[string]any{
						"database": "prest-test",
						"schema":   "public",
						"table":    "test",
					},
				},
			},
			status:       http.StatusOK,
			expectedBody: `"columns"`,
		},
		{
			// Reply carries a single stable seed row ("prest tester") and is
			// never mutated by the integration suite, so this assertion stays
			// reliable even when other packages run concurrently against the
			// shared database (unlike the "test" table, which is emptied by the
			// delete CRUD/router tests).
			description: "Call select on Reply filtered by name; expect OK and prest tester",
			payload: map[string]any{
				"jsonrpc": "2.0",
				"id":      7,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "prest.select.prest-test.public.Reply",
					"arguments": map[string]any{
						"columns":  []string{"id", "name"},
						"filters":  map[string]any{"name": "prest tester"},
						"order_by": []string{"id"},
						"limit":    5,
						"offset":   0,
					},
				},
			},
			status:       http.StatusOK,
			expectedBody: `"prest tester"`,
		},
	}

	for _, tc := range toolCalls {
		t.Run(tc.description, func(t *testing.T) {
			var raw json.RawMessage
			testutils.DoRequestJSON(t, base+"/_mcp", tc.payload, http.MethodPost, tc.status, tc.description, &raw)
			body := []byte(raw)
			for _, want := range append([]string{tc.expectedBody}, tc.expectedBodies...) {
				assert.Contains(t, string(body), want)
			}
			if tc.unexpectedBody != "" {
				assert.NotContains(t, string(body), tc.unexpectedBody)
			}
		})
	}
}

func TestMCPUnsupportedTool(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "prest.drop_table",
		},
	}

	// Call an unsupported MCP tool name.
	// Expected to fail with HTTP status BadRequest mentioning unsupported tool.
	testutils.DoRequest(
		t, base+"/_mcp",
		payload, http.MethodPost, http.StatusBadRequest, "MCPUnsupportedTool",
		`unsupported tool`,
	)
}
