package sqlite_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// scriptRefused is the answer of a script that loaded and was then refused; a
// script that does not load answers "could not load script".
const scriptRefused = "could not execute sql"

const (
	adminUser = "test@postgres.rest"
	adminPass = "123456"
	jwtKey    = "integration-test-secret-key-32b!!"
)

// The scripts of integration/sqlite/queries/refused are refused for reading and
// writing: a first keyword that changes the connection or its transaction, or
// no statement at all.
func TestSQLiteFilesystemScriptsRefused(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	for _, name := range []string{
		"pragma", "begin", "commit", "end", "rollback", "savepoint", "release", "attach",
		"detach", "vacuum", "lowercase", "commented", "explain", "empty",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			body := expect(t, method, base+"/_QUERIES/refused/"+name, nil, http.StatusBadRequest, method+" "+name)
			require.Contains(t, body, scriptRefused, "%s %s", method, name)
		}
	}
	// Every write on the same pool afterwards is 201: it stays writable.
	probe := base + "/shop/main/lock_probe"
	marker := helpers.UniqueName(t, "after_refused")
	cleanup(t, probe, "v", marker)
	for range 12 {
		expect(t, http.MethodPost, probe, map[string]any{"v": marker}, http.StatusCreated, "write after refused scripts")
	}
}

// Two statements in one script run neither, and a GET script cannot write.
func TestSQLiteScriptsRunOneStatementAndGetIsReadOnly(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	// Two writes in one POST script are refused and neither runs.
	require.Contains(t, expect(t, http.MethodPost, base+"/_QUERIES/refused/two", nil, http.StatusBadRequest, "two writes"), scriptRefused)
	// No row was written.
	require.Empty(t, rows(t, base+"/shop/main/lock_probe?v=two-statements", "nothing written"))
	// Two reads in one GET script are refused too.
	require.Contains(t, expect(t, http.MethodGet, base+"/_QUERIES/refused/two", nil, http.StatusBadRequest, "two reads"), scriptRefused)
	// A GET script that writes is refused by the read-only transaction.
	require.Contains(t, expect(t, http.MethodGet, base+"/_QUERIES/refused/getwrite", nil, http.StatusBadRequest, "GET write"), scriptRefused)
	// The row it would delete is still there.
	require.NotEmpty(t, rows(t, base+"/shop/main/test7?name=gopher", "row kept"))
}

// GHSA-xj6f-2f2c-c73g: a missing script names no directory.
func TestSQLiteMissingScriptHidesPath(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	for _, path := range []string{"/_QUERIES/fulltable/nope", "/_QUERIES/shop/fulltable/nope"} {
		body := expect(t, http.MethodGet, base+path, nil, http.StatusBadRequest, path)
		require.Contains(t, body, "could not load script fulltable/nope")
		require.NotContains(t, body, "no such file")
		require.NotContains(t, strings.ReplaceAll(body, "fulltable/nope", ""), "/")
	}
}

// serial: fixed registry name itest/lifecycle and row "registry-lifecycle" in test7 (helpers/query_registry.go)
func TestSQLiteQueryRegistryLifecycle(t *testing.T) {
	helpers.RunQueryRegistryLifecycle(t, helpers.QueryRegistryTarget{
		BaseURL:   helpers.QueriesServerURL(t),
		Database:  "shop",
		AdminUser: adminUser,
		AdminPass: adminPass,
		JWTKey:    jwtKey,
	})
}

// serial: owns the registry name itest/lifecycle, which the lifecycle test uses too.
func TestSQLiteRegistryScriptsRefused(t *testing.T) {
	base := helpers.QueriesServerURL(t)
	token := helpers.LoginToken(t, base, adminUser, adminPass)
	entry := base + "/_QUERIES/registry/itest/lifecycle"
	remove := func() { sendAuth(t, http.MethodDelete, entry, token) }
	remove()
	t.Cleanup(remove)

	for _, statement := range []string{
		"PRAGMA journal_mode=WAL", "BEGIN", "; COMMIT", "\ufeffSAVEPOINT a", "ATTACH DATABASE ':memory:' AS x",
		"EXPLAIN PRAGMA query_only=on", "VACUUM", "-- nothing",
	} {
		// Registered at run time, the statement is refused on every verb.
		helpers.DoAuthRequest(t, base+"/_QUERIES/registry", map[string]string{
			"location": "itest", "name": "lifecycle", "read_sql": statement, "write_sql": statement, "delete_sql": statement,
		}, http.MethodPost, token, http.StatusCreated, "register "+statement)
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			helpers.DoAuthRequest(t, base+"/_QUERIES/itest/lifecycle", nil, method, token, http.StatusBadRequest, method+" "+statement, scriptRefused)
		}
		helpers.DoAuthRequest(t, entry, nil, http.MethodDelete, token, http.StatusNoContent, "unregister")
	}
}

// Templates imported from testdata/queries bind their values on SQLite.
func TestSQLiteImportedTemplates(t *testing.T) {
	t.Parallel()
	base := helpers.QueriesServerURL(t)
	token := helpers.LoginToken(t, base, adminUser, adminPass)
	run := base + "/_QUERIES/fulltable/"

	helpers.DoAuthRequest(t, base+"/_QUERIES/registry/fulltable/get_bound", nil, http.MethodGet, token, http.StatusOK, "imported", "sqlVal")
	helpers.DoAuthRequest(t, run+"get_bound?field1=gopher", nil, http.MethodGet, token, http.StatusOK, "execute", "da silva")
	var page []map[string]any
	helpers.DoAuthRequestJSON(t, run+"get_limitoffset_params?page=2&size=1", nil, http.MethodGet, token, http.StatusOK, "limitOffset", &page)
	require.Len(t, page, 1)
	// An unquoted value is accepted only where it cannot change the filter.
	helpers.DoAuthRequest(t, run+"get_unquoted?field1=1", nil, http.MethodGet, token, http.StatusOK, "number", "gopher")
	helpers.DoAuthRequest(t, run+"get_unquoted?field1=0", nil, http.MethodGet, token, http.StatusOK, "no match", "[]")
	for _, value := range []string{"0 IS FALSE", "0 OR 1", "5 IS NOT NULL", "1 IN prest_users"} {
		helpers.DoAuthRequest(t, run+"get_unquoted"+q("field1", value), nil, http.MethodGet, token, http.StatusBadRequest, "refused: "+value)
	}
	helpers.DoAuthRequest(t, run+"get_sorted"+q("sort", "name desc"), nil, http.MethodGet, token, http.StatusOK, "sort", "gopher")
	helpers.DoAuthRequest(t, run+"get_all"+q("field1", `a\`), nil, http.MethodGet, token, http.StatusOK, "backslash", "[]")
}

// GHSA-2x9q-r7j9-g85f: an admin cannot plant or rewrite stored SQL through the
// table routes.
func TestSQLiteStoredScriptsCannotBePlanted(t *testing.T) {
	t.Parallel()
	base := helpers.QueriesServerURL(t)
	token := helpers.LoginToken(t, base, adminUser, adminPass)
	// Inserting a stored script through the table route is 401.
	helpers.DoAuthRequest(t, base+"/shop/main/prest_queries", map[string]string{"location": "rpt", "name": "d", "write_sql": "SELECT 1"},
		http.MethodPost, token, http.StatusUnauthorized, "plant")
	// The planted script does not exist to the runner either.
	helpers.DoAuthRequest(t, base+"/_QUERIES/rpt/d", nil, http.MethodPost, token, http.StatusUnauthorized, "not executable")
	// Rewriting a script under another letter case is 401.
	helpers.DoAuthRequest(t, base+"/shop/main/Prest_Queries?name=$eq.get_bound", map[string]string{"read_sql": "SELECT 1"},
		http.MethodPatch, token, http.StatusUnauthorized, "hijack")
	// Joining the credentials table is refused.
	helpers.DoAuthRequest(t, base+"/shop/main/test7?_join=inner:prest_users:prest_users.username:$eq:test7.name",
		nil, http.MethodGet, token, http.StatusBadRequest, "join")
	// The stored script still answers as seeded.
	helpers.DoAuthRequest(t, base+"/_QUERIES/fulltable/get_bound?field1=gopher", nil, http.MethodGet, token, http.StatusOK, "intact", "da silva")
}

// A script write reports the rows it changed, and 0 when it changed none.
func TestSQLiteScriptRowsAffected(t *testing.T) {
	t.Parallel()
	base := helpers.QueriesServerURL(t)
	token := helpers.LoginToken(t, base, adminUser, adminPass)
	name := helpers.UniqueName(t, "script")
	run := base + "/_QUERIES/fulltable/"
	bound := q("field1", name, "field2", "x")
	// The script inserts one row and says so.
	helpers.DoAuthRequest(t, run+"write_bound"+bound, nil, http.MethodPost, token, http.StatusOK, "insert", `"rows_affected":1`)
	// Deleting that row reports 1.
	helpers.DoAuthRequest(t, run+"delete_bound"+q("field1", name), nil, http.MethodDelete, token, http.StatusOK, "delete", `"rows_affected":1`)
	// Deleting it again reports 0.
	helpers.DoAuthRequest(t, run+"delete_bound"+q("field1", name), nil, http.MethodDelete, token, http.StatusOK, "nothing left", `"rows_affected":0`)
}

func sendAuth(t *testing.T, method, target, token string) {
	t.Helper()
	req, err := http.NewRequest(method, target, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
}
