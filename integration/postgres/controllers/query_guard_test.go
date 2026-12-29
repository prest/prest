package controllers_test

import (
	"io"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"

	"github.com/stretchr/testify/require"
)

// These tests run against the prestd instance configured by
// testdata/prest_query_guard.toml: Query Guard enabled with reject_seq_scan and
// allow_tables = ["test2", "public.test3", "join_api.test4"]. A read without a
// filter is planned as a sequential scan; only allow-listed tables get through.

func TestQueryGuard_RejectsSeqScan(t *testing.T) {
	t.Parallel()
	base := helpers.QueryGuardServerURL(t)

	// Read a table that is not allow-listed.
	// Expected: 422 with the rule and the reason, since the plan is a Seq Scan.
	// Why: this is the whole point of the feature — refuse the query before the
	// database runs it, and tell the client which rule refused it.
	testutils.DoRequest(t,
		base+"/prest-test/public/test",
		nil, http.MethodGet,
		http.StatusUnprocessableEntity,
		"TestQueryGuard_RejectsSeqScan",
		`"error":"query rejected by Query Guard"`,
		`"rule":"reject_seq_scan"`,
		`"reason":"Sequential Scan detected."`,
	)
}

func TestQueryGuard_RejectionDoesNotNameTheTableBehindAView(t *testing.T) {
	t.Parallel()
	base := helpers.QueryGuardServerURL(t)

	// Read view_test, a view over table_to_view; the plan scans the base table.
	// Expected: 422 whose body does not name table_to_view.
	// Why: views are exposed to hide base tables, and the plan reports the
	// relation actually scanned; that name belongs in the server log only.
	resp, err := http.Get(base + "/prest-test/public/view_test")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, string(body))
	require.Contains(t, string(body), `"rule":"reject_seq_scan"`)
	require.NotContains(t, string(body), "table_to_view")
}

func TestQueryGuard_AllowTablesExemption(t *testing.T) {
	t.Parallel()
	base := helpers.QueryGuardServerURL(t)

	// Read a table listed in allow_tables, planned as the same Seq Scan.
	// Expected: 200, because the table opted out of the scan rules.
	// Why: small lookup tables must stay usable when a full scan is cheaper than
	// an index; without the exemption the guard would be unusable in practice.
	testutils.DoRequest(t,
		base+"/prest-test/public/test2",
		nil, http.MethodGet,
		http.StatusOK,
		"TestQueryGuard_AllowTablesExemption",
	)
}

func TestQueryGuard_AllowTablesSchemaQualified(t *testing.T) {
	t.Parallel()
	base := helpers.QueryGuardServerURL(t)

	// Read public.test3, exempted by the schema-qualified entry "public.test3".
	// Expected: 200, the entry names this table in this schema.
	testutils.DoRequest(t,
		base+"/prest-test/public/test3",
		nil, http.MethodGet,
		http.StatusOK,
		"TestQueryGuard_AllowTablesSchemaQualified",
	)

	// Read public.test4, while the allow list only names join_api.test4.
	// Expected: 422 — an entry for another schema must not exempt this table.
	// Why: a bare name exempts the table in every schema; qualifying it is how
	// an operator limits the exemption to one.
	testutils.DoRequest(t,
		base+"/prest-test/public/test4",
		nil, http.MethodGet,
		http.StatusUnprocessableEntity,
		"TestQueryGuard_AllowTablesOtherSchema",
		`"rule":"reject_seq_scan"`,
	)
}

func TestQueryGuard_CountIsGuardedToo(t *testing.T) {
	t.Parallel()
	base := helpers.QueryGuardServerURL(t)

	// Count rows of a non allow-listed table (_count runs a separate statement).
	// Expected: 422 — counting scans the same table as reading it.
	// Why: a client must not be able to bypass the policy by asking for a count.
	testutils.DoRequest(t,
		base+"/prest-test/public/test?_count=*",
		nil, http.MethodGet,
		http.StatusUnprocessableEntity,
		"TestQueryGuard_CountIsGuardedToo",
		`"rule":"reject_seq_scan"`,
	)
}

func TestQueryGuard_MCPSelectTableIsGuarded(t *testing.T) {
	t.Parallel()
	base := helpers.QueryGuardServerURL(t)

	// Call the MCP select_table tool on a table that is not allow-listed.
	// Expected: 422 with the rule and reason in the JSON-RPC error data.
	// Why: agents read tables through this tool, on the adapter picked for the
	// database, so it has to pass through the same policy as the REST read.
	testutils.DoRequest(t,
		base+"/_mcp",
		map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "prest.select_table",
				"arguments": map[string]any{"database": "prest-test", "schema": "public", "table": "test", "limit": 5},
			},
		},
		http.MethodPost,
		http.StatusUnprocessableEntity,
		"TestQueryGuard_MCPSelectTableIsGuarded",
		`"rule":"reject_seq_scan"`,
		`"reason":"Sequential Scan detected."`,
	)

	// Same tool on a table listed in allow_tables.
	// Expected: 200 with the rows, the exemption applies to MCP reads too.
	testutils.DoRequest(t,
		base+"/_mcp",
		map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "prest.select_table",
				"arguments": map[string]any{"database": "prest-test", "schema": "public", "table": "test2", "limit": 5},
			},
		},
		http.MethodPost,
		http.StatusOK,
		"TestQueryGuard_MCPSelectTableAllowed",
		`"result"`,
	)
}

func TestQueryGuard_WritesAreNotGuarded(t *testing.T) {
	t.Parallel()
	base := helpers.QueryGuardServerURL(t)

	// The row this test inserts is removed afterwards, also through the guarded
	// server: deletes are not planned either, so the cleanup is not refused.
	name := helpers.UniqueName(t, "query_guard")
	t.Cleanup(func() {
		testutils.DoRequest(t, base+"/prest-test/public/test?name="+name, nil,
			http.MethodDelete, http.StatusOK, "TestQueryGuard_WritesAreNotGuardedCleanup")
	})

	// Insert into a table whose reads are refused by the policy.
	// Expected: 201 — writes are never planned, so the policy does not apply.
	// Why: the guard protects read load; blocking writes would be a regression
	// for every deployment that enables it.
	testutils.DoRequest(t,
		base+"/prest-test/public/test",
		map[string]any{"name": name},
		http.MethodPost,
		http.StatusCreated,
		"TestQueryGuard_WritesAreNotGuarded",
	)
}

func TestQueryGuard_DisabledServerIsUnaffected(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Same read on the default prestd instance, which has no Query Guard.
	// Expected: 200 — the feature is opt-in and must not change existing setups.
	testutils.DoRequest(t,
		base+"/prest-test/public/test",
		nil, http.MethodGet,
		http.StatusOK,
		"TestQueryGuard_DisabledServerIsUnaffected",
	)
}
