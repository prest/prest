package controllers_test

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

const (
	maxRowsCap       = 10000
	maxRowsSeedCount = 10001
	maxRowsSeedPath  = "/prest-test/public/max_rows_seed"
	maxRowsWritePath = "/prest-test/public/max_rows_write_seed"
	budgetCap        = 20
	budgetRowsPath   = "/prest-budget/small/s1"
	smallTablePath   = "/prest-test/public/test"
)

func maxRowsCount(t *testing.T, url, name string) int {
	t.Helper()
	rows := helpers.GetRows(t, url, "", false, name)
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
	// Expected to succeed with exactly 10000 objects (the default cap) and the
	// truncation header, because one row was left out.
	rows := helpers.GetRows(t, base+maxRowsSeedPath, "", true, "MaxRowsNoPage")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectAnonymousMaxRows: the cap holds for an unauthenticated caller.
func TestCRUDSelectAnonymousMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test the same read with no Authorization header (auth.enabled=false).
	// Expected to succeed with exactly 10000 objects and the truncation header.
	rows := helpers.GetRows(t, base+maxRowsSeedPath, "", true, "MaxRowsAnonymous")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectAuthMaxRows: the cap holds for an authenticated caller.
func TestCRUDSelectAuthMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// Test the seed read on the auth-enabled server with a login token.
	// Expected to succeed with exactly 10000 objects and the truncation header.
	// The seed is readable there through the max_rows_seed access entry.
	rows := helpers.GetRows(t, base+maxRowsSeedPath, token, true, "MaxRowsAuth")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectJoinMaxRows: _join cannot return more than the cap.
func TestCRUDSelectJoinMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test a _join of the seed with its twin table on id (10001 matching rows).
	// Expected to succeed with exactly 10000 objects and the truncation header.
	// A table cannot be joined to itself without an alias, so the write seed
	// (same ids 1..10001) stands in as the second side.
	rows := helpers.GetRows(t,
		base+maxRowsSeedPath+"?_join=inner:max_rows_write_seed:max_rows_write_seed.id:$eq:max_rows_seed.id",
		"", true, "MaxRowsJoin")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectGroupByMaxRows: _groupby cannot return more than the cap.
func TestCRUDSelectGroupByMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _groupby=id, which yields one group per row (10001 groups).
	// Expected to succeed with exactly 10000 objects and the truncation header.
	rows := helpers.GetRows(t, base+maxRowsSeedPath+"?_select=id&_groupby=id", "", true, "MaxRowsGroupBy")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectDistinctMaxRows: _distinct cannot return more than the cap.
func TestCRUDSelectDistinctMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _distinct=true over the seed (10001 distinct rows).
	// Expected to succeed with exactly 10000 objects and the truncation header.
	rows := helpers.GetRows(t, base+maxRowsSeedPath+"?_distinct=true", "", true, "MaxRowsDistinct")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectCountMaxRows: _count combined with _groupby cannot return more than the cap.
func TestCRUDSelectCountMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _count=* with _groupby=id (one count row per id, 10001 groups).
	// Expected to succeed with exactly 10000 objects.
	rows := helpers.GetRows(t, base+maxRowsSeedPath+"?_count=*&_groupby=id", "", true, "MaxRowsCountGroupBy")
	require.Len(t, rows, maxRowsCap)
}

// TestCRUDSelectOversizePageCapped: a page size above the cap is capped, not refused.
func TestCRUDSelectOversizePageCapped(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	testCases := []struct {
		description string
		query       string
		first, last int
		truncated   bool
	}{
		{"page 1 of size 10001 is capped to 10000 rows and marked, one row was left out",
			"?_order=id&_page=1&_page_size=10001", 1, maxRowsCap, true},
		{"size 10001 without _page is capped to 10000 rows and marked",
			"?_order=id&_page_size=10001", 1, maxRowsCap, true},
		{"size beyond int64 is oversized, not invalid: capped and marked",
			"?_order=id&_page_size=99999999999999999999", 1, maxRowsCap, true},
		{"page 2 of size 12000 starts at row 10001 (offset uses the capped size), nothing left out",
			"?_order=id&_page=2&_page_size=12000", maxRowsSeedCount, maxRowsSeedCount, false},
		{"last page of size 10000 holds the one remaining row, not marked",
			"?_order=id&_page=2&_page_size=10000", maxRowsSeedCount, maxRowsSeedCount, false},
		{"a page of exactly the cap that the caller asked for is not marked",
			"?_order=id&_page=1&_page_size=10000", 1, maxRowsCap, false},
		{"a page within the limit is not marked",
			"?_order=id&_page_size=10", 1, 10, false},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Log(tc.description)
			rows := helpers.GetRows(t, base+maxRowsSeedPath+tc.query, "", tc.truncated, tc.description)
			require.Equal(t, helpers.Sequence(tc.first, tc.last), helpers.Ints(t, rows, "id"))
		})
	}
}

// TestCRUDSelectInvalidPageRefused: values that are not a page stay a 400.
func TestCRUDSelectInvalidPageRefused(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	testCases := []struct {
		description string
		query       string
	}{
		{"non-numeric page size is refused with 400", "?_page_size=abc"},
		{"negative page size is refused with 400", "?_page_size=-1"},
		{"digits above int64 followed by letters are not a number and are refused with 400", "?_page_size=99999999999999999999abc"},
		{"repeated page size key, the second above the cap, is refused with 400", "?_page_size=10&_page_size=10001"},
		{"non-numeric page with an oversize size is refused with 400", "?_page=abc&_page_size=10001"},
		{"page whose offset overflows int64 is refused with 400", "?_page=9223372036854775807&_page_size=10000"},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Log(tc.description)
			a := helpers.Fetch(t, http.MethodGet, base+maxRowsSeedPath+tc.query, "", nil, nil)
			require.Equal(t, http.StatusBadRequest, a.Status, "%.300s", a.Body)
			helpers.RequireTruncated(t, a, false, tc.description)
		})
	}
}

// TestCRUDSelectPageWalkMaxRows: following the header returns every row once.
func TestCRUDSelectPageWalkMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test asking for 12000 rows per page, following while the header is present.
	// Expected ids 1..10001 in order, each once: no gap and no repeat.
	ids := helpers.WalkPages(t, base+maxRowsSeedPath+"?_order=id", "", "id", 12000, 5)
	require.Equal(t, helpers.Sequence(1, maxRowsSeedCount), ids)
}

// TestCRUDSelectBudgetServerMaxRows: the same behaviour with http.max_rows=20 over 30 rows.
func TestCRUDSelectBudgetServerMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.BudgetServerURL(t)

	// Test an unpaged read of 30 rows.
	// Expected the first 20 rows and the truncation header.
	rows := helpers.GetRows(t, base+budgetRowsPath+"?_order=id", "", true, "BudgetUnpaged")
	require.Equal(t, helpers.Sequence(1, budgetCap), helpers.Ints(t, rows, "id"))

	// Test walking pages of 50, above the limit of 20.
	// Expected ids 1..30 each once.
	ids := helpers.WalkPages(t, base+budgetRowsPath+"?_order=id", "", "id", 50, 5)
	require.Equal(t, helpers.Sequence(1, 30), ids)

	// Test page 2 of size 50.
	// Expected rows 21..30 and no header, because it is the last page.
	rows = helpers.GetRows(t, base+budgetRowsPath+"?_order=id&_page=2&_page_size=50", "", false, "BudgetLastPage")
	require.Equal(t, helpers.Sequence(21, 30), helpers.Ints(t, rows, "id"))
}

// TestCRUDSelectSmallTableNotTruncated: a complete answer carries no header.
func TestCRUDSelectSmallTableNotTruncated(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test an unpaged read of a table far below the cap.
	// Expected 200 without the header.
	helpers.GetRows(t, base+smallTablePath, "", false, "SmallUnpaged")

	// Test the same table with a page size above the cap.
	// Expected 200 without the header: the size was capped but no row was left out.
	helpers.GetRows(t, base+smallTablePath+"?_page_size=12000", "", false, "SmallOversize")
}

// TestCRUDSelectRendererKeepsTruncatedHeader: _renderer rewrites the body, not the header.
func TestCRUDSelectRendererKeepsTruncatedHeader(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _renderer=csv over the 10001-row seed with an oversize page size.
	// Expected a CSV of one header line and 10000 records, with the truncation header.
	a := helpers.Fetch(t, http.MethodGet, base+maxRowsSeedPath+"?_select=id&_order=id&_page_size=12000&_renderer=csv", "", nil, nil)
	require.Equal(t, http.StatusOK, a.Status, "%.300s", a.Body)
	helpers.RequireTruncated(t, a, true, "csv")
	records, err := csv.NewReader(strings.NewReader(string(a.Body))).ReadAll()
	require.NoError(t, err)
	require.Len(t, records, maxRowsCap+1)

	// Test _renderer=xml over the same read.
	// Expected 200 with the truncation header.
	a = helpers.Fetch(t, http.MethodGet, base+maxRowsSeedPath+"?_select=id&_renderer=xml", "", nil, nil)
	require.Equal(t, http.StatusOK, a.Status, "%.300s", a.Body)
	helpers.RequireTruncated(t, a, true, "xml")
}

// TestCRUDSelectCORSExposesTruncatedHeader: a browser can read the header cross-origin.
func TestCRUDSelectCORSExposesTruncatedHeader(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test a truncated read sent with an Origin header (cors.alloworigin defaults to "*").
	// Expected Access-Control-Expose-Headers to name the truncation header.
	a := helpers.Fetch(t, http.MethodGet, base+maxRowsSeedPath+"?_page_size=12000", "", nil,
		map[string]string{"Origin": "http://client.example"})
	require.Equal(t, http.StatusOK, a.Status)
	helpers.RequireTruncated(t, a, true, "cors")
	require.Contains(t, strings.ToLower(strings.Join(a.Header.Values("Access-Control-Expose-Headers"), ",")),
		strings.ToLower(helpers.TruncatedHeader))
}

// TestCacheHitKeepsTruncatedHeader: a cached answer has the header and body of the miss.
func TestCacheHitKeepsTruncatedHeader(t *testing.T) {
	t.Parallel()
	base := helpers.CacheServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	run := "_run=" + runMarker(t)

	testCases := []struct {
		description string
		url         string
		rows        int
		truncated   bool
	}{
		{"oversize table page: the cached answer is still marked",
			base + maxRowsSeedPath + "?_select=id&_order=id&_page_size=12000&" + run, maxRowsCap, true},
		{"unpaged table read: the cached answer is still marked",
			base + maxRowsSeedPath + "?_select=id&_order=id&" + run, maxRowsCap, true},
		{"last page: the cached answer stays unmarked",
			base + maxRowsSeedPath + "?_select=id&_order=id&_page=2&_page_size=12000&" + run, 1, false},
		{"GET script over the limit: the cached answer is still marked",
			base + "/_QUERIES/max_rows/seed_all?" + run, maxRowsCap, true},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Log(tc.description)
			// First request: a miss, served by the database.
			miss := helpers.Fetch(t, http.MethodGet, tc.url, token, nil, nil)
			require.Equal(t, http.StatusOK, miss.Status, "%.300s", miss.Body)
			require.Empty(t, miss.Header.Get("Cache-Server"), "first request is a miss")
			helpers.RequireTruncated(t, miss, tc.truncated, "miss")
			require.Len(t, miss.Rows(t), tc.rows)

			// Second request: a hit, expected to repeat the header and the body.
			hit := helpers.Fetch(t, http.MethodGet, tc.url, token, nil, nil)
			require.Equal(t, http.StatusOK, hit.Status)
			require.Equal(t, "prestd", hit.Header.Get("Cache-Server"), "second request is a hit")
			helpers.RequireTruncated(t, hit, tc.truncated, "hit")
			require.Equal(t, string(miss.Body), string(hit.Body))
		})
	}
}

// TestCatalogMaxRows: /databases and /schemas cap an oversize page instead of refusing it.
func TestCatalogMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	for _, path := range []string{"/databases", "/schemas"} {
		// Test the listing with _page_size=10001, with and without _page.
		// Expected 200 with rows and no header: the listing is far below the cap.
		require.NotEmpty(t, helpers.GetRows(t, base+path+"?_page_size=10001", "", false, path))
		require.NotEmpty(t, helpers.GetRows(t, base+path+"?_page=1&_page_size=10001", "", false, path+" paged"))

		// Test an invalid page size on the listing.
		// Expected 400, as before.
		a := helpers.Fetch(t, http.MethodGet, base+path+"?_page_size=abc", "", nil, nil)
		require.Equal(t, http.StatusBadRequest, a.Status, path)
		helpers.RequireTruncated(t, a, false, path)
	}
}

// TestScriptGetMaxRows: a GET script over the limit answers the first 10000 rows, marked.
func TestScriptGetMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test the max_rows/series GET script (generate_series 1..10001).
	// Expected 200 with n = 1..10000 and the truncation header.
	rows := helpers.GetRows(t, base+"/_QUERIES/max_rows/series", "", true, "MaxRowsScriptGet")
	require.Equal(t, helpers.Sequence(1, maxRowsCap), helpers.Ints(t, rows, "n"))
}

// TestScriptGetLimitOffsetCapped: limitOffset above the limit is capped in GET scripts.
func TestScriptGetLimitOffsetCapped(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	testCases := []struct {
		description string
		query       string
		first, last int
		truncated   bool
	}{
		{"page 1 of size 12000 is capped to rows 1..10000 and marked", "page=1&size=12000", 1, maxRowsCap, true},
		{"page 2 of size 12000 continues at row 10001, not marked", "page=2&size=12000",
			maxRowsSeedCount, maxRowsSeedCount, false},
		{"a size of exactly the limit is not marked", "page=1&size=10000", 1, maxRowsCap, false},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Log(tc.description)
			rows := helpers.GetRows(t, base+"/_QUERIES/max_rows/limit_seed?"+tc.query, "", tc.truncated, tc.description)
			require.Equal(t, helpers.Sequence(tc.first, tc.last), helpers.Ints(t, rows, "id"))
		})
	}
}

// TestScriptWriteLimitOffsetRefused: a write script never runs with a capped limitOffset.
func TestScriptWriteLimitOffsetRefused(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	marker := helpers.UniqueName(t, "write_limit")
	script := base + "/_QUERIES/max_rows/write_limit?marker=" + marker
	written := base + "/prest-test/public/test5?name=$eq." + marker
	t.Cleanup(func() {
		// Clean up the rows this test wrote. The marker keeps the other rows of test5.
		helpers.Fetch(t, http.MethodDelete, written, "", nil, nil)
	})

	// Test POST with size=12000, above the limit.
	// Expected 400 without the header: a capped INSERT ... SELECT would be a silent partial write.
	a := helpers.Fetch(t, http.MethodPost, script+"&size=12000", "", nil, nil)
	require.Equal(t, http.StatusBadRequest, a.Status, "%.300s", a.Body)
	helpers.RequireTruncated(t, a, false, "write script")

	// Test the table afterwards.
	// Expected no row with the marker, because nothing was written.
	require.Empty(t, helpers.GetRows(t, written, "", false, "nothing written"))

	// Test the same script with size=1.
	// Expected 200 and one row, which proves the 400 above came from the size.
	a = helpers.Fetch(t, http.MethodPost, script+"&size=1", "", nil, nil)
	require.Equal(t, http.StatusOK, a.Status, "%.300s", a.Body)

	// Test the table after the accepted write.
	// Expected exactly one row with the marker.
	require.Len(t, helpers.GetRows(t, written, "", false, "one written"), 1)
}

// TestCRUDUpdateReturningMaxRows: a PATCH with _returning over more than the cap is refused and rolled back.
// serial: updates every row of the shared max_rows_write_seed table, so it must not overlap other tests that count its rows.
func TestCRUDUpdateReturningMaxRows(t *testing.T) {
	base := helpers.ServerURL(t)

	// Test PATCH matching all 10001 rows with _returning=id.
	// Expected to fail with 400, since the RETURNING set would exceed the cap.
	refused := helpers.Fetch(t, http.MethodPatch, base+maxRowsWritePath+"?id=$gt.0&_returning=id", "",
		map[string]any{"flag": 1}, nil)
	require.Equal(t, http.StatusBadRequest, refused.Status)
	helpers.RequireTruncated(t, refused, false, "a refused PATCH")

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
	refused := helpers.Fetch(t, http.MethodDelete, base+maxRowsWritePath+"?id=$gt.0&_returning=id", "", nil, nil)
	require.Equal(t, http.StatusBadRequest, refused.Status)
	helpers.RequireTruncated(t, refused, false, "a refused DELETE")

	// Test that the refused DELETE removed nothing.
	// Expected the full 10001 rows to remain, because the statement was rolled back.
	n := maxRowsCount(t, base+maxRowsWritePath+"?_count=*", "MaxRowsDeleteRolledBack")
	require.Equal(t, maxRowsSeedCount, n)
}
