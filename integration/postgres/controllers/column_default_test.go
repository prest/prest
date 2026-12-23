package controllers_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

type defaultsByColumn map[string]any

// showDefaults decodes a /show body into column_name -> default_value and
// returns the raw body for substring checks.
func showDefaults(t *testing.T, url, token, name string) (defaultsByColumn, string) {
	t.Helper()
	var raw json.RawMessage
	helpers.DoAuthRequestJSON(t, url, nil, http.MethodGet, token, http.StatusOK, name, &raw)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(raw, &rows), name)
	out := defaultsByColumn{}
	for _, row := range rows {
		col, _ := row["column_name"].(string)
		out[col] = row["default_value"]
	}
	return out, string(raw)
}

// TestShowAndDescribeRedactDefaultNamingRelation guards S55: a column default
// such as nextval('test_id_seq'::regclass) names a sequence the caller may not
// be allowed to see, so /show and MCP describe_table must print the marker
// "redacted" for it. Literal defaults that cannot name a relation are kept.
func TestShowAndDescribeRedactDefaultNamingRelation(t *testing.T) {
	t.Parallel()
	auth := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, auth, "test@postgres.rest", "123456")
	plain := helpers.ServerURL(t)
	registry := helpers.RegistryRestrictServerURL(t)

	for _, tc := range []struct {
		description string
		base        string
		token       string
		path        string
		want        map[string]any
		absent      []string
	}{
		{
			"(a) /show on the auth server: id default naming test_id_seq is redacted and the sequence never appears",
			auth, token, "/show/prest-test/public/test",
			map[string]any{"id": "redacted"},
			[]string{"nextval", "test_id_seq"},
		},
		{
			"(b) /show on the registry-restrict server: test3 id default is redacted and test3_id_seq never appears",
			registry, "", "/show/main/public/test3",
			map[string]any{"id": "redacted"},
			[]string{"nextval", "test3_id_seq"},
		},
		{
			"(c) /show on batch_defaults: id redacted, literal defaults b and c kept, a (no default) is null",
			plain, "", "/show/prest-test/public/batch_defaults",
			map[string]any{"id": "redacted", "b": "'dflt'::text", "c": "'req'::text", "a": nil},
			[]string{"nextval", "batch_defaults_id_seq"},
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			// GET the table description.
			// Expected 200 with default_value per column as listed in want.
			// Why: S55, a default must not reveal a relation name.
			defaults, raw := showDefaults(t, tc.base+tc.path, tc.token, "ShowDefault")
			for col, want := range tc.want {
				require.Contains(t, defaults, col, tc.description)
				require.Equal(t, want, defaults[col], "column %s: %s", col, tc.description)
			}
			for _, s := range tc.absent {
				require.NotContains(t, raw, s, tc.description)
			}
		})
	}

	t.Run("(a) MCP describe_table on the auth server redacts the id default", func(t *testing.T) {
		t.Parallel()
		payload := map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{
				"name": "prest.describe_table",
				"arguments": map[string]any{
					"schema": "public", "table": "test",
				},
			},
		}
		// POST prest.describe_table for public.test.
		// Expected 200, id default is "redacted", test_id_seq nowhere in the body.
		// Why: MCP is the second sink of the same default_value.
		var raw json.RawMessage
		helpers.DoAuthRequestJSON(t, auth+"/_mcp", payload, http.MethodPost, token,
			http.StatusOK, "MCPDescribeDefault", &raw)
		var resp struct {
			Result struct {
				Columns []map[string]any `json:"columns"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(raw, &resp))
		found := false
		for _, c := range resp.Result.Columns {
			if c["name"] == "id" {
				found = true
				require.Equal(t, "redacted", c["default_value"])
			}
		}
		require.True(t, found, "id column missing from describe_table")
		require.NotContains(t, string(raw), "test_id_seq")
	})
}
