package mysql_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// mysqlListedNames GETs url, expects 200 and returns the decoded table names.
func mysqlListedNames(t *testing.T, url, description string) []string {
	t.Helper()
	var rows []map[string]any
	helpers.DoAuthRequestJSON(t, url, nil, http.MethodGet, "", http.StatusOK, description, &rows)
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		name, _ := row["name"].(string)
		names = append(names, name)
	}
	return names
}

// TestMySQLListingHidesDeniedTables: table listings on MySQL use the same read
// filter as Postgres. Expected: 200, the seeded table items is listed and the
// reserved credentials table prest_users never is.
func TestMySQLListingHidesDeniedTables(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	for _, tc := range []struct {
		description string
		path        string
	}{
		{"GET /shop/shop lists items and hides prest_users", "/shop/shop"},
		{"GET /tables lists items and hides prest_users", "/tables"},
	} {
		names := mysqlListedNames(t, base+tc.path, tc.description)
		require.Contains(t, names, "items", tc.description)
		require.NotContains(t, names, "prest_users", tc.description)
	}
}

// TestMySQLRegistryListingHidesDeniedTables: the same holds when the request
// database is a registry alias. Expected: GET /store/shop lists items and
// hides prest_users.
func TestMySQLRegistryListingHidesDeniedTables(t *testing.T) {
	t.Parallel()
	base := helpers.RegistryServerURL(t)

	names := mysqlListedNames(t, base+"/store/shop", "GET /store/shop lists items and hides prest_users")
	require.Contains(t, names, "items")
	require.NotContains(t, names, "prest_users")
}
