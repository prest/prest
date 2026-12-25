package mysql_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

const (
	mysqlMaxRowsSeed  = "/shop/shop/max_rows_seed"
	mysqlMaxRowsWrite = "/shop/shop/max_rows_write_seed"
)

// TestMySQLSelectNoPageMaxRows: a read with no _page returns at most the cap on MySQL.
func TestMySQLSelectNoPageMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test a table read with no pagination parameters over a 10001-row seed.
	// Expected to succeed with exactly 10000 objects.
	var rows []map[string]any
	helpers.DoAuthRequestJSON(t, base+mysqlMaxRowsSeed, nil, http.MethodGet, "", http.StatusOK, "MySQLMaxRowsNoPage", &rows)
	require.Len(t, rows, 10000)
}

// TestMySQLOversizePageRefused: a page size above the cap is refused on MySQL.
func TestMySQLOversizePageRefused(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _page=1&_page_size=10001.
	// Expected to fail with 400, because the size is above http.max_rows.
	testutils.DoRequest(t, base+mysqlMaxRowsSeed+"?_page=1&_page_size=10001", nil, http.MethodGet, http.StatusBadRequest, "MySQLMaxRowsOversize")
}

// TestMySQLDeleteReturningMaxRows: a DELETE with _returning over the cap is refused and removes nothing.
// serial: a failed run deletes rows of the shared max_rows_write_seed table, so it must not overlap other tests that count them.
func TestMySQLDeleteReturningMaxRows(t *testing.T) {
	base := helpers.ServerURL(t)

	// Test DELETE matching all 10001 rows with _returning=id.
	// Expected to fail with 400, since the RETURNING set would exceed the cap.
	testutils.DoRequest(t, base+mysqlMaxRowsWrite+"?id=$gt.0&_returning=id", nil, http.MethodDelete, http.StatusBadRequest, "MySQLMaxRowsDeleteReturning")

	// Test the row count afterwards.
	// Expected 10001 rows remain, because the refused statement changed nothing.
	var rows []map[string]any
	helpers.DoAuthRequestJSON(t, base+mysqlMaxRowsWrite+"?_count=*", nil, http.MethodGet, "", http.StatusOK, "MySQLMaxRowsDeleteCount", &rows)
	require.Len(t, rows, 1)
	raw, err := json.Marshal(rows[0]["count"])
	require.NoError(t, err)
	var n int
	require.NoError(t, json.Unmarshal(raw, &n))
	require.Equal(t, 10001, n)
}
