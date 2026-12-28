package mysql_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// serial: fixed registry name itest/lifecycle and row "registry-lifecycle" in test7 (helpers/query_registry.go)
func TestMySQLQueryRegistryLifecycle(t *testing.T) {
	// The MySQL prest_queries table (ON DUPLICATE KEY upsert, ? binds) runs the
	// same lifecycle as Postgres.
	helpers.RunQueryRegistryLifecycle(t, helpers.QueryRegistryTarget{
		BaseURL:   helpers.QueriesServerURL(t),
		Database:  "shop",
		AdminUser: "test@postgres.rest",
		AdminPass: "123456",
		JWTKey:    "integration-test-secret-key-32b!!",
	})
}

func TestMySQLQueryRegistryImportedBoundTemplate(t *testing.T) {
	t.Parallel()
	// A template imported from testdata/queries binds sqlVal as ? on MySQL.
	base := helpers.QueriesServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	helpers.DoAuthRequest(t, base+"/_QUERIES/registry/fulltable/get_bound", nil, http.MethodGet, token, http.StatusOK, "imported", "sqlVal")
	// Executing the imported template with field1=gopher returns da silva.
	helpers.DoAuthRequest(t, base+"/_QUERIES/fulltable/get_bound?field1=gopher", nil, http.MethodGet, token, http.StatusOK, "execute", "da silva")
}

func TestMySQLQueryRegistryLimitOffset(t *testing.T) {
	t.Parallel()
	// {{limitOffset .page .size}} emits "LIMIT n OFFSET m", which MySQL accepts
	// (it rejects the old "OFFSET(page-1)*size" form). test7 has two seeded rows,
	// so page 2 of size 1 returns exactly one row.
	base := helpers.QueriesServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	var rows []map[string]any
	helpers.DoAuthRequestJSON(t, base+"/_QUERIES/fulltable/get_limitoffset_params?page=2&size=1", nil, http.MethodGet, token, http.StatusOK, "limitOffset page 2", &rows)
	require.Len(t, rows, 1)
}

// A value outside quotes is accepted only where it cannot change the filter.
func TestMySQLQueryRegistryUnquotedValue(t *testing.T) {
	t.Parallel()
	base := helpers.QueriesServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// get_unquoted is `WHERE 1 = {{.field1}}`: 1 matches every row, 0 matches none.
	helpers.DoAuthRequest(t, base+"/_QUERIES/fulltable/get_unquoted?field1=1", nil, http.MethodGet, token, http.StatusOK, "number", "gopher")
	helpers.DoAuthRequest(t, base+"/_QUERIES/fulltable/get_unquoted?field1=0", nil, http.MethodGet, token, http.StatusOK, "number that matches nothing", "[]")

	// Each of these used to turn the filter into one that is true for every row.
	for _, value := range []string{"0 IS FALSE", "0 XOR 1", "5 IS NOT UNKNOWN"} {
		helpers.DoAuthRequest(t, base+"/_QUERIES/fulltable/get_unquoted?field1="+url.QueryEscape(value),
			nil, http.MethodGet, token, http.StatusBadRequest, "refused: "+value)
	}

	// Sorting by a column and a direction keeps working.
	helpers.DoAuthRequest(t, base+"/_QUERIES/fulltable/get_sorted?sort="+url.QueryEscape("name desc"),
		nil, http.MethodGet, token, http.StatusOK, "sort", "gopher")
	// A backslash inside quotes is data: the string ends where the script ends it.
	helpers.DoAuthRequest(t, base+"/_QUERIES/fulltable/get_all?field1="+url.QueryEscape(`a\`),
		nil, http.MethodGet, token, http.StatusOK, "backslash", "[]")
}
