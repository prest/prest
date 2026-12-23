package controllers_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// TestExposeTablesHidesCatalogViews: the expose service has [expose]
// tables=false and an open ACL (access.restrict=false). Hiding table listings
// is meaningless if the catalog views that list tables stay readable.
// Expected: 401 for each catalog view and no table or column names in any
// body; MCP select_table on information_schema.tables errors; ordinary
// table reads keep working.
func TestExposeTablesHidesCatalogViews(t *testing.T) {
	t.Parallel()
	base := helpers.ExposeServerURL(t)
	forbidden := []string{"employee_secret", "ssn"}

	cases := []struct {
		description string
		path        string
	}{
		{"information_schema.tables is denied with 401", "/prest-test/information_schema/tables?table_schema=public"},
		{"pg_catalog.pg_tables is denied with 401", "/prest-test/pg_catalog/pg_tables?schemaname=public"},
		{"information_schema.columns for employee_secret is denied with 401", "/prest-test/information_schema/columns?table_name=employee_secret"},
		{"pg_catalog.pg_class is denied with 401", "/prest-test/pg_catalog/pg_class"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// Expected: 401 before any SQL runs, with no hidden table or
			// column names in the body.
			status, body := catalogDo(t, http.MethodGet, base+tc.path, "", nil)
			require.Equal(t, http.StatusUnauthorized, status, "body: %s", body)
			requireNoCatalogLeak(t, tc.description, body, forbidden...)
		})
	}

	t.Run("MCP select_table on information_schema.tables is an error", func(t *testing.T) {
		// Expected: an MCP error, not rows listing hidden tables.
		status, body := catalogMCPSelect(t, base, "", map[string]any{
			"database": "prest-test",
			"schema":   "information_schema",
			"table":    "tables",
		})
		requireMCPError(t, "MCP information_schema.tables", status, body)
		requireNoCatalogLeak(t, "MCP information_schema.tables", body, forbidden...)
	})

	t.Run("control: an ordinary table is still readable", func(t *testing.T) {
		// Expected 200: only catalog schemas are blocked.
		status, body := catalogDo(t, http.MethodGet, base+"/prest-test/public/test_empty_table", "", nil)
		require.Equal(t, http.StatusOK, status, "body: %s", body)
	})
}
