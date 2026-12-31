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
	// Expected 200 with exactly 10000 objects and the truncation header.
	require.Len(t, helpers.GetRows(t, base+mysqlMaxRowsSeed, "", true, "MySQLMaxRowsNoPage"), 10000)
}

// TestMySQLOversizePageCapped: a page size above the cap is capped on MySQL.
func TestMySQLOversizePageCapped(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _page=1&_page_size=12000.
	// Expected ids 1..10000 and the truncation header.
	rows := helpers.GetRows(t, base+mysqlMaxRowsSeed+"?_order=id&_page=1&_page_size=12000", "", true, "MySQLMaxRowsPage1")
	require.Equal(t, helpers.Sequence(1, 10000), helpers.Ints(t, rows, "id"))

	// Test page 2 of the same size.
	// Expected only row 10001 and no header, because nothing is left.
	rows = helpers.GetRows(t, base+mysqlMaxRowsSeed+"?_order=id&_page=2&_page_size=12000", "", false, "MySQLMaxRowsPage2")
	require.Equal(t, []int{10001}, helpers.Ints(t, rows, "id"))

	// Test a non-numeric page size.
	// Expected 400, as before.
	testutils.DoRequest(t, base+mysqlMaxRowsSeed+"?_page_size=abc", nil, http.MethodGet, http.StatusBadRequest, "MySQLMaxRowsInvalid")
}

// TestMySQLScriptMaxRows: GET scripts over the cap are capped and marked on MySQL.
func TestMySQLScriptMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.QueriesServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// Test a GET script that selects all 10001 rows.
	// Expected ids 1..10000 and the truncation header.
	rows := helpers.GetRows(t, base+"/_QUERIES/max_rows/seed_all", token, true, "MySQLScriptAll")
	require.Equal(t, helpers.Sequence(1, 10000), helpers.Ints(t, rows, "id"))

	// Test a GET script whose limitOffset asks for 12000 rows.
	// Expected the size capped to 10000 and the header.
	rows = helpers.GetRows(t, base+"/_QUERIES/max_rows/limit_seed?page=1&size=12000", token, true, "MySQLScriptPage1")
	require.Equal(t, helpers.Sequence(1, 10000), helpers.Ints(t, rows, "id"))

	// Test page 2 of the same script.
	// Expected to continue at row 10001, with no header.
	rows = helpers.GetRows(t, base+"/_QUERIES/max_rows/limit_seed?page=2&size=12000", token, false, "MySQLScriptPage2")
	require.Equal(t, []int{10001}, helpers.Ints(t, rows, "id"))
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
