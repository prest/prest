package mysql_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// Every MySQL read now runs inside a derived table limited by bound LIMITs,
// with the overflow counted by COUNT(*) OVER () in the database. These tests
// check that the real engine accepts that shape for the statements pREST
// builds, keeps the requested order, and keeps the original column names.

// mysqlRowID reads the numeric id of one decoded row.
func mysqlRowID(t *testing.T, row map[string]any) int {
	t.Helper()
	raw, err := json.Marshal(row["id"])
	require.NoError(t, err)
	var id int
	require.NoError(t, json.Unmarshal(raw, &id))
	return id
}

// TestMySQLJoinSharedColumnUnderBudget: items and test7 both have id and name,
// and a _join without _select emits *, so the derived-table wrap fails with
// error 1060. The adapter reads the names from "(<query>) LIMIT 0" metadata and
// rewraps with a derived-table column list; the response keeps the original
// names.
func TestMySQLJoinSharedColumnUnderBudget(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test an inner join on the shared id column, under the row budget.
	// Expected 200 with the joined rows: columns of both tables under their
	// own names (a duplicate name keeps the later table's value, as before),
	// and none of the internal prest_c<n> aliases.
	var rows []map[string]any
	helpers.DoAuthRequestJSON(t,
		base+"/shop/shop/items?_join=inner:test7:test7.id:$eq:items.id",
		nil, http.MethodGet, "", http.StatusOK, "MySQLJoinSharedColumnUnderBudget", &rows)
	require.NotEmpty(t, rows)
	seeded := false
	for _, row := range rows {
		for _, key := range []string{"id", "name", "qty", "surname"} {
			require.Contains(t, row, key, "joined row %v must keep the original column names", row)
		}
		for key := range row {
			require.False(t, strings.HasPrefix(key, "prest_"), "internal alias %q leaked into %v", key, row)
		}
		if row["surname"] == "da silva" {
			seeded = true
		}
	}
	require.True(t, seeded, "the seeded test7 row (surname 'da silva') must be in the join: %v", rows)
}

// TestMySQLOrderedPageUnderBudget: the window wrap must not reorder rows.
func TestMySQLOrderedPageUnderBudget(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _order=-id&_page=1&_page_size=5 on the 10001-row max_rows_seed table.
	// Expected exactly the five highest ids, highest first, through the
	// budgeted (derived table + COUNT(*) OVER ()) path.
	var rows []map[string]any
	helpers.DoAuthRequestJSON(t,
		base+mysqlMaxRowsSeed+"?_order=-id&_page=1&_page_size=5",
		nil, http.MethodGet, "", http.StatusOK, "MySQLOrderedPageUnderBudget", &rows)
	require.Len(t, rows, 5)
	got := make([]int, 0, len(rows))
	for _, row := range rows {
		got = append(got, mysqlRowID(t, row))
	}
	require.Equal(t, []int{10001, 10000, 9999, 9998, 9997}, got)
}

// TestMySQLPageAtCapUnderBudget: a page of exactly http.max_rows rows is the
// whole grant, so it succeeds; the database counts 10000, not 10001.
func TestMySQLPageAtCapUnderBudget(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _order=-id&_page=1&_page_size=10000 (the cap) on the 10001-row seed.
	// Expected 200 with exactly 10000 rows, ordered from id 10001 down to id 2.
	var rows []map[string]any
	helpers.DoAuthRequestJSON(t,
		base+mysqlMaxRowsSeed+"?_order=-id&_page=1&_page_size=10000",
		nil, http.MethodGet, "", http.StatusOK, "MySQLPageAtCapUnderBudget", &rows)
	require.Len(t, rows, 10000)
	require.Equal(t, 10001, mysqlRowID(t, rows[0]))
	require.Equal(t, 2, mysqlRowID(t, rows[len(rows)-1]))
}
