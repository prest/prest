package controllers_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

const (
	maxRowsCap       = 10000
	maxRowsSeedCount = 10001
	maxRowsSeedPath  = "/prest-test/public/max_rows_seed"
	maxRowsWritePath = "/prest-test/public/max_rows_write_seed"
)

func maxRowsGet(t *testing.T, url, token string, status int, name string) []map[string]any {
	t.Helper()
	var rows []map[string]any
	helpers.DoAuthRequestJSON(t, url, nil, http.MethodGet, token, status, name, &rows)
	return rows
}

func maxRowsCount(t *testing.T, url, name string) int {
	t.Helper()
	rows := maxRowsGet(t, url, "", http.StatusOK, name)
	require.Len(t, rows, 1, name)
	raw, err := json.Marshal(rows[0]["count"])
	require.NoError(t, err)
	var n int
	require.NoError(t, json.Unmarshal(raw, &n), name)
	return n
}

// TestCRUDSelectNoPageMaxRows: a read with no _page returns at most http.max_rows.
func TestCRUDSelectNoPageMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test a table read with no pagination parameters over a 10001-row seed.
	// Expected to succeed with exactly 10000 objects (the default cap), not 10001.
	rows := maxRowsGet(t, base+maxRowsSeedPath, "", http.StatusOK, "MaxRowsNoPage")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectAnonymousMaxRows: the cap holds for an unauthenticated caller.
func TestCRUDSelectAnonymousMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test the same read with no Authorization header (auth.enabled=false).
	// Expected to succeed with exactly 10000 objects.
	rows := maxRowsGet(t, base+maxRowsSeedPath, "", http.StatusOK, "MaxRowsAnonymous")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectAuthMaxRows: the cap holds for an authenticated caller.
func TestCRUDSelectAuthMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// Test the seed read on the auth-enabled server with a login token.
	// Expected to succeed with exactly 10000 objects.
	// The seed is readable there through the max_rows_seed access entry.
	rows := maxRowsGet(t, base+maxRowsSeedPath, token, http.StatusOK, "MaxRowsAuth")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectJoinMaxRows: _join cannot return more than the cap.
func TestCRUDSelectJoinMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test a _join of the seed with its twin table on id (10001 matching rows).
	// Expected to succeed with exactly 10000 objects.
	// A table cannot be joined to itself without an alias, so the write seed
	// (same ids 1..10001) stands in as the second side.
	rows := maxRowsGet(t,
		base+maxRowsSeedPath+"?_join=inner:max_rows_write_seed:max_rows_write_seed.id:$eq:max_rows_seed.id",
		"", http.StatusOK, "MaxRowsJoin")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectGroupByMaxRows: _groupby cannot return more than the cap.
func TestCRUDSelectGroupByMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _groupby=id, which yields one group per row (10001 groups).
	// Expected to succeed with exactly 10000 objects.
	rows := maxRowsGet(t, base+maxRowsSeedPath+"?_select=id&_groupby=id", "", http.StatusOK, "MaxRowsGroupBy")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectDistinctMaxRows: _distinct cannot return more than the cap.
func TestCRUDSelectDistinctMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _distinct=true over the seed (10001 distinct rows).
	// Expected to succeed with exactly 10000 objects.
	rows := maxRowsGet(t, base+maxRowsSeedPath+"?_distinct=true", "", http.StatusOK, "MaxRowsDistinct")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectCountMaxRows: _count combined with _groupby cannot return more than the cap.
func TestCRUDSelectCountMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _count=* with _groupby=id (one count row per id, 10001 groups).
	// Expected to succeed with exactly 10000 objects.
	rows := maxRowsGet(t, base+maxRowsSeedPath+"?_count=*&_groupby=id", "", http.StatusOK, "MaxRowsCountGroupBy")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectOversizePageRefused: a page window above the cap is refused with 400.
func TestCRUDSelectOversizePageRefused(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	testCases := []struct {
		description string
		query       string
	}{
		{"page 1 with page size 10001 is above the cap and refused with 400", "?_page=1&_page_size=10001"},
		{"page size 10001 without _page is still validated and refused with 400", "?_page_size=10001"},
		{"non-numeric page size is refused with 400", "?_page_size=abc"},
		{"repeated page size key, the second above the cap, is refused with 400", "?_page_size=10&_page_size=10001"},
		{"page whose offset overflows int64 is refused with 400", "?_page=9223372036854775807&_page_size=10000"},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Log(tc.description)
			testutils.DoRequest(t, base+maxRowsSeedPath+tc.query, nil, http.MethodGet, http.StatusBadRequest, "MaxRowsOversizePage")
		})
	}

	// Test the boundary: page 2 of size 10000 over 10001 rows.
	// Expected to succeed with exactly the one remaining object.
	rows := maxRowsGet(t, base+maxRowsSeedPath+"?_page=2&_page_size=10000", "", http.StatusOK, "MaxRowsLastPage")
	require.Len(t, rows, 1)
}

// TestCatalogDatabasesMaxRows: the /databases listing refuses a page size above the cap.
func TestCatalogDatabasesMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test /databases with _page_size=10001.
	// Expected to fail with 400, because the catalog uses the same page window as tables.
	testutils.DoRequest(t, base+"/databases?_page_size=10001", nil, http.MethodGet, http.StatusBadRequest, "MaxRowsDatabases")
}

// TestCatalogSchemasMaxRows: the /schemas listing refuses a page size above the cap.
func TestCatalogSchemasMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test /schemas with _page_size=10001.
	// Expected to fail with 400, because the catalog uses the same page window as tables.
	testutils.DoRequest(t, base+"/schemas?_page_size=10001", nil, http.MethodGet, http.StatusBadRequest, "MaxRowsSchemas")
}

// TestScriptGetMaxRows: a GET script that selects more than the cap is refused, not truncated.
func TestScriptGetMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test the max_rows/series GET script (generate_series 1..10001).
	// Expected to fail with 400 and the neutral row-limit text, because the request budget refuses
	// an over-budget script instead of returning a silently truncated 10000 rows.
	testutils.DoRequest(t, base+"/_QUERIES/max_rows/series", nil, http.MethodGet,
		http.StatusBadRequest, "MaxRowsScriptGet", "result exceeds the maximum number of rows")
}

// TestCRUDUpdateReturningMaxRows: a PATCH with _returning over more than the cap is refused and rolled back.
// serial: updates every row of the shared max_rows_write_seed table, so it must not overlap other tests that count its rows.
func TestCRUDUpdateReturningMaxRows(t *testing.T) {
	base := helpers.ServerURL(t)

	// Test PATCH matching all 10001 rows with _returning=id.
	// Expected to fail with 400, since the RETURNING set would exceed the cap.
	testutils.DoRequest(t, base+maxRowsWritePath+"?id=$gt.0&_returning=id",
		map[string]any{"flag": 1}, http.MethodPatch, http.StatusBadRequest, "MaxRowsUpdateReturning")

	// Test that the refused PATCH changed nothing.
	// Expected a count of 0 rows with flag=1, because the statement was rolled back.
	n := maxRowsCount(t, base+maxRowsWritePath+"?flag=$eq.1&_count=*", "MaxRowsUpdateRolledBack")
	require.Equal(t, 0, n)
}

// TestCRUDDeleteReturningMaxRows: a DELETE with _returning over more than the cap is refused and rolled back.
// serial: deletes every row of the shared max_rows_write_seed table on failure, so it must not overlap other tests that count its rows.
func TestCRUDDeleteReturningMaxRows(t *testing.T) {
	base := helpers.ServerURL(t)

	// Test DELETE matching all 10001 rows with _returning=id.
	// Expected to fail with 400, since the RETURNING set would exceed the cap.
	testutils.DoRequest(t, base+maxRowsWritePath+"?id=$gt.0&_returning=id",
		nil, http.MethodDelete, http.StatusBadRequest, "MaxRowsDeleteReturning")

	// Test that the refused DELETE removed nothing.
	// Expected the full 10001 rows to remain, because the statement was rolled back.
	n := maxRowsCount(t, base+maxRowsWritePath+"?_count=*", "MaxRowsDeleteRolledBack")
	require.Equal(t, maxRowsSeedCount, n)
}
