package controllers_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
)

// TestListingsHideTablesWithNoReadableField: a table is listed only when the
// caller can read it AND at least one of its fields. In the registry fixture
// (testdata/prest_registry_restrict.toml) test2 has a read rule with no
// fields, so a direct read is refused and no listing may show it; test3 is
// readable with fields id and name and acts as the control. The join-api
// schema holds only join_customers, a read rule without fields, so /schemas
// must not list it.
func TestListingsHideTablesWithNoReadableField(t *testing.T) {
	t.Parallel()
	base := helpers.RegistryRestrictServerURL(t)

	// Premise: GET the table whose read rule has no fields.
	// Expected 400 naming the permitted fields: nothing of test2 is readable.
	testutils.DoRequest(t, base+"/main/public/test2", nil, http.MethodGet,
		http.StatusBadRequest, "ListingFieldsDirectReadNoFields", "permitted fields")

	// Premise: GET the control table, readable with fields.
	// Expected 200.
	testutils.DoRequest(t, base+"/main/public/test3", nil, http.MethodGet,
		http.StatusOK, "ListingFieldsDirectReadControl")

	// GET /tables.
	// Expected: no public.test2 and no join-api.join_customers (red on HEAD),
	// and public.test3 still listed.
	tables := getAliasRows(t, base+"/tables", "GET /tables hides tables without a readable field").pairs()
	require.NotContains(t, tables, "public.test2", "/tables lists a table with no readable field")
	require.NotContains(t, tables, "join-api.join_customers", "/tables lists a table with no readable field")
	require.Contains(t, tables, "public.test3", "/tables must keep the readable test3")

	// GET /schemas.
	// Expected: join-api absent because its only table has no readable field
	// (red on HEAD); public kept because test3 is readable there.
	schemas := getAliasRows(t, base+"/schemas", "GET /schemas hides schemas without a readable field").
		values("schema_name")
	require.NotContains(t, schemas, "join-api", "/schemas lists a schema with no readable field")
	require.Contains(t, schemas, "public", "/schemas must keep public, where test3 is readable")

	// GET /main/public, the schema listing under the alias.
	// Expected: no test2 row. Asserted as absence only: this route filters on
	// the URL alias, so the list is empty in registry mode (a known limit).
	inSchema := getAliasRows(t, base+"/main/public", "GET /main/public hides tables without a readable field")
	require.NotContains(t, inSchema.values("name"), "test2")

	// GET /tables with a one-row page.
	// Expected: the single row is neither test2 nor join_customers, because
	// paging counts only the rows kept.
	paged := getAliasRows(t, base+"/tables?_page=1&_page_size=1", "GET /tables paged")
	require.NotContains(t, paged.pairs(), "public.test2")
	require.NotContains(t, paged.pairs(), "join-api.join_customers")
}
