package controllers_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// mcpExposeCall posts a tools/call to the expose service and returns the
// status and the decoded JSON-RPC envelope.
func mcpExposeCall(t *testing.T, base, tool, table string) (int, map[string]any) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": tool,
			"arguments": map[string]any{
				"database": "prest-test",
				"schema":   "public",
				"table":    table,
			},
		},
	})
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, base+"/_mcp", strings.NewReader(string(payload)))
	require.NoError(t, err)
	req.Header.Set("X-Application", "prest")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var env map[string]any
	require.NoError(t, json.Unmarshal(body, &env), "body: %s", body)
	return resp.StatusCode, env
}

// TestMCPTableToolsHideStructureWhenTablesHidden: with [expose] tables=false,
// the MCP table tools must follow the same gate as the REST routes. Expected:
// describe_table answers "unauthorized listing" for an existing and a missing
// table alike (no existence oracle), select_table returns rows without a
// columns key, and GET /show answers 401.
func TestMCPTableToolsHideStructureWhenTablesHidden(t *testing.T) {
	t.Parallel()
	base := helpers.ExposeServerURL(t)

	for _, table := range []string{"test", "nosuch_zz"} {
		// describe_table on an existing and on a missing table.
		// Expected: the same RPC error, never columns.
		status, env := mcpExposeCall(t, base, "prest.describe_table", table)
		require.GreaterOrEqual(t, status, 400, "table %s: %v", table, env)
		require.Less(t, status, 500, "table %s: %v", table, env)
		rpcErr, ok := env["error"].(map[string]any)
		require.True(t, ok, "table %s: want an RPC error, got %v", table, env)
		require.Equal(t, "unauthorized listing", rpcErr["message"], "table %s", table)
		require.NotContains(t, env, "result", "table %s", table)
	}

	// select_table on an empty table.
	// Expected 200: rows [] and no columns key (the column list is structure).
	status, env := mcpExposeCall(t, base, "prest.select_table", "test_empty_table")
	require.Equal(t, http.StatusOK, status, "body: %v", env)
	result, ok := env["result"].(map[string]any)
	require.True(t, ok, "want a result, got %v", env)
	require.NotContains(t, result, "columns")
	rows, ok := result["rows"].([]any)
	require.True(t, ok, "rows must be an array: %v", result)
	require.Empty(t, rows)

	// select_table on a table with rows (test may be emptied by other
	// suites, so only the shape is asserted).
	// Expected 200: a rows array and no columns key.
	status, env = mcpExposeCall(t, base, "prest.select_table", "test")
	require.Equal(t, http.StatusOK, status, "body: %v", env)
	result, ok = env["result"].(map[string]any)
	require.True(t, ok, "want a result, got %v", env)
	require.NotContains(t, result, "columns")
	require.Contains(t, result, "rows")

	// GET /show on the same table.
	// Expected 401 with the exposure gate's text.
	req, err := http.NewRequest(http.MethodGet, base+"/show/prest-test/public/test", nil)
	require.NoError(t, err)
	req.Header.Set("X-Application", "prest")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "body: %s", body)
	require.Contains(t, string(body), "unauthorized listing")
}

// exposeOutcome is what one request answered: success or error, and the
// error text.
type exposeOutcome struct {
	ok   bool
	text string
}

// exposeProbe is one select request, described once and sent both as a CRUD
// GET and as an MCP select_table call.
type exposeProbe struct {
	name     string
	table    string
	columns  []string
	orderBy  []string
	filters  map[string]any
	supplied []string
}

// crudOutcome sends the probe as GET /prest-test/public/{table}.
func (p exposeProbe) crudOutcome(t *testing.T, base string) exposeOutcome {
	t.Helper()
	q := url.Values{}
	if len(p.columns) > 0 {
		q.Set("_select", strings.Join(p.columns, ","))
	}
	if len(p.orderBy) > 0 {
		q.Set("_order", strings.Join(p.orderBy, ","))
	}
	for k, v := range p.filters {
		q.Set(k, "$eq."+toText(v))
	}
	req, err := http.NewRequest(http.MethodGet,
		base+"/prest-test/public/"+p.table+"?"+q.Encode(), nil)
	require.NoError(t, err)
	req.Header.Set("X-Application", "prest")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if resp.StatusCode < 300 {
		return exposeOutcome{ok: true}
	}
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	if e.Error == "" {
		e.Error = strings.TrimSpace(string(body))
	}
	return exposeOutcome{text: e.Error}
}

func toText(v any) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	if i, ok := v.(int); ok {
		return strconv.Itoa(i)
	}
	return v.(string)
}

// args are the select arguments shared by both MCP entry points.
func (p exposeProbe) args() map[string]any {
	a := map[string]any{}
	if len(p.columns) > 0 {
		a["columns"] = p.columns
	}
	if len(p.orderBy) > 0 {
		a["order_by"] = p.orderBy
	}
	if p.filters != nil {
		a["filters"] = p.filters
	}
	return a
}

// mcpOutcome sends the probe through prest.select_table (tool empty) or
// through the per-table tool name, and checks the shared MCP invariants.
func (p exposeProbe) mcpOutcome(t *testing.T, base, tool string) exposeOutcome {
	t.Helper()
	a := p.args()
	name := tool
	if tool == "" {
		name = "prest.select_table"
		a["database"], a["schema"], a["table"] = "prest-test", "public", p.table
	}
	_, env := mcpExposeRPC(t, base, name, a)
	if result, ok := env["result"].(map[string]any); ok {
		require.NotContains(t, result, "columns", "probe %s: result carries columns", p.name)
		return exposeOutcome{ok: true}
	}
	rpcErr, ok := env["error"].(map[string]any)
	require.True(t, ok, "probe %s: neither result nor error: %v", p.name, env)
	text, _ := rpcErr["message"].(string)
	p.requireNoUnsuppliedIdentifier(t, text)
	return exposeOutcome{text: text}
}

// requireNoUnsuppliedIdentifier fails when an MCP error names structure the
// probe did not send (a column or the table's other names).
func (p exposeProbe) requireNoUnsuppliedIdentifier(t *testing.T, text string) {
	t.Helper()
	for _, id := range []string{"id", "data", "test", "test2", "employee", "serial"} {
		supplied := false
		for _, s := range p.supplied {
			supplied = supplied || s == id
		}
		if supplied {
			continue
		}
		re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(id) + `\b`)
		require.False(t, re.MatchString(text),
			"probe %s: MCP error names %q the probe did not supply: %s", p.name, id, text)
	}
}

// normalized removes the identifiers the probe supplied from an error text,
// so two probes differing only in a name compare equal.
func (p exposeProbe) normalized(o exposeOutcome) exposeOutcome {
	text := o.text
	for _, s := range p.supplied {
		text = strings.ReplaceAll(text, s, "<x>")
	}
	return exposeOutcome{ok: o.ok, text: text}
}

// mcpExposeRPC posts a tools/call with arbitrary arguments.
func mcpExposeRPC(t *testing.T, base, tool string, args map[string]any) (int, map[string]any) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": tool, "arguments": args},
	})
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, base+"/_mcp", strings.NewReader(string(payload)))
	require.NoError(t, err)
	req.Header.Set("X-Application", "prest")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var env map[string]any
	require.NoError(t, json.Unmarshal(body, &env), "body: %s", body)
	return resp.StatusCode, env
}

// TestMCPSelectTableMatchesCRUDWhenTablesHidden: with [expose] tables=false,
// prest.select_table (and the per-table select tool) must not answer a probe
// differently from CRUD GET in a way that reveals structure CRUD hides. Each
// pair below varies one thing (table, column, order column, filter value).
// Expected: wherever CRUD answers both variants alike, MCP answers both
// alike too (same class, same text with the probe's names removed); no MCP
// error names an identifier the probe did not send; no result carries a
// columns key; the per-table tool answers like select_table. Every
// expectation comes from the CRUD responses at run time.
func TestMCPSelectTableMatchesCRUDWhenTablesHidden(t *testing.T) {
	t.Parallel()
	base := helpers.ExposeServerURL(t)
	const tool = "prest.select.prest-test.public.test_empty_table"

	pairs := []struct {
		description string
		a, b        exposeProbe
		perTable    bool
	}{
		{"existing vs missing table",
			exposeProbe{name: "table-existing", table: "test_empty_table", supplied: []string{"test_empty_table"}},
			exposeProbe{name: "table-missing", table: "nosuch_zz", supplied: []string{"nosuch_zz"}},
			false},
		{"existing vs missing column",
			exposeProbe{name: "column-existing", table: "test_empty_table", columns: []string{"id"}, supplied: []string{"test_empty_table", "id"}},
			exposeProbe{name: "column-missing", table: "test_empty_table", columns: []string{"nope_zz"}, supplied: []string{"test_empty_table", "nope_zz"}},
			true},
		{"existing vs missing order column",
			exposeProbe{name: "order-existing", table: "test_empty_table", orderBy: []string{"id"}, supplied: []string{"test_empty_table", "id"}},
			exposeProbe{name: "order-missing", table: "test_empty_table", orderBy: []string{"nope_zz"}, supplied: []string{"test_empty_table", "nope_zz"}},
			true},
		{"well-typed vs ill-typed filter value",
			exposeProbe{name: "filter-int", table: "test_empty_table", filters: map[string]any{"id": 1}, supplied: []string{"test_empty_table", "id"}},
			exposeProbe{name: "filter-abc", table: "test_empty_table", filters: map[string]any{"id": "abc"}, supplied: []string{"test_empty_table", "id", "abc"}},
			true},
	}

	for _, pr := range pairs {
		t.Run(pr.description, func(t *testing.T) {
			// Both variants over CRUD GET and over MCP select_table.
			crudA, crudB := pr.a.crudOutcome(t, base), pr.b.crudOutcome(t, base)
			mcpA, mcpB := pr.a.mcpOutcome(t, base, ""), pr.b.mcpOutcome(t, base, "")
			t.Logf("CRUD a=%+v b=%+v; MCP a=%+v b=%+v", crudA, crudB, mcpA, mcpB)

			// Expected: CRUD alike for both variants implies MCP alike.
			if pr.a.normalized(crudA) == pr.b.normalized(crudB) {
				require.Equal(t, pr.a.normalized(mcpA), pr.b.normalized(mcpB),
					"CRUD answers both variants alike but MCP tells them apart")
			}

			// Expected: the per-table tool matches select_table on the same
			// arguments (only for probes that stay on test_empty_table).
			if pr.perTable {
				require.Equal(t, mcpA, pr.a.mcpOutcome(t, base, tool),
					"per-table tool differs from select_table for %s", pr.a.name)
				require.Equal(t, mcpB, pr.b.mcpOutcome(t, base, tool),
					"per-table tool differs from select_table for %s", pr.b.name)
			}
		})
	}

	// The plain empty-table probe through the per-table tool name.
	// Expected: same outcome as select_table.
	empty := exposeProbe{name: "table-existing", table: "test_empty_table", supplied: []string{"test_empty_table"}}
	require.Equal(t, empty.mcpOutcome(t, base, ""), empty.mcpOutcome(t, base, tool))
}
