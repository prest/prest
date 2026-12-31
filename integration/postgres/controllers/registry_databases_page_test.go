package controllers_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

// TestRegistryDatabasesPaging: in registry mode /databases honours _page and
// _page_size over the configured aliases (sorted: prest-test, secondary-db)
// and refuses invalid sizes instead of ignoring them.
func TestRegistryDatabasesPaging(t *testing.T) {
	t.Parallel()
	url := helpers.MultiClusterServerURL(t) + "/databases"

	// First page of size 1: exactly one row, the first alias.
	var first []map[string]interface{}
	testutils.DoRequestJSON(t, url+"?_page_size=1", nil, "GET", http.StatusOK, "RegistryDatabasesPageSize1", &first)
	require.Len(t, first, 1, "_page_size=1 caps the alias list to one row")
	require.Equal(t, "prest-test", first[0]["datname"])

	// Second page of size 1: the second alias, with its physical cluster name.
	var second []map[string]interface{}
	testutils.DoRequestJSON(t, url+"?_page=2&_page_size=1", nil, "GET", http.StatusOK, "RegistryDatabasesPage2", &second)
	require.Len(t, second, 1, "page 2 of size 1 holds one row")
	require.Equal(t, "secondary-db", second[0]["datname"])
	require.Equal(t, "secondary-cluster", second[0]["physical_name"])

	// Non-numeric page size: rejected with 400, not silently ignored.
	testutils.DoRequest(t, url+"?_page_size=abc", nil, "GET", http.StatusBadRequest,
		"RegistryDatabasesPageSizeInvalid", "invalid page size")

	// Page size above the default max_rows (10000): capped, so both aliases are
	// listed and no truncation header is set, because no alias was left out.
	require.Len(t, helpers.GetRows(t, url+"?_page_size=10001", "", false, "RegistryDatabasesPageSizeAboveMax"), 2)

	// No query: regression guard, both aliases still listed.
	testutils.DoRequest(t, url, nil, "GET", http.StatusOK, "RegistryDatabasesNoQuery",
		`"datname":"prest-test"`, `"datname":"secondary-db"`)
}
