package controllers_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters/postgres"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/controllers"
	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/middlewares"
	"github.com/prest/prest/v2/plugins"
	"github.com/prest/prest/v2/queryguard"
	"github.com/prest/prest/v2/router"
)

const keysetBase = "/prest-test/public/"

func keysetGet(t testing.TB, target string) helpers.Answer {
	t.Helper()
	a := helpers.Fetch(t, http.MethodGet, target, "", nil, nil)
	require.Equal(t, http.StatusOK, a.Status, "%s: %.300s", target, a.Body)
	return a
}

func keysetRows(t testing.TB, a helpers.Answer) []string {
	t.Helper()
	var rows []json.RawMessage
	require.NoError(t, json.Unmarshal(a.Body, &rows), "%.300s", a.Body)
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = string(row)
	}
	return out
}

// keysetWalk follows the next links from first. No page may be empty.
func keysetWalk(t testing.TB, first string) ([]string, []helpers.Answer) {
	t.Helper()
	answers := helpers.WalkLinks(t, first, "", 200)
	var rows []string
	for i, a := range answers {
		page := keysetRows(t, a)
		require.NotEmpty(t, page, "page %d of %s is empty", i+1, first)
		rows = append(rows, page...)
	}
	return rows, answers
}

func keysetLink(t testing.TB, a helpers.Answer) string {
	t.Helper()
	next := helpers.NextLink(a)
	require.NotEmpty(t, next, "Link %q, body %.300s", a.Header.Values("Link"), a.Body)
	return next
}

// requireLinkKind checks every link of a walk: by cursor or by page number.
func requireLinkKind(t testing.TB, answers []helpers.Answer, cursor bool) {
	t.Helper()
	require.Greater(t, len(answers), 1, "the read needs more than one page")
	for _, a := range answers[:len(answers)-1] {
		next := keysetLink(t, a)
		if cursor {
			require.Contains(t, next, "_cursor=")
			require.NotContains(t, next, "_page=")
		} else {
			require.Contains(t, next, "_page=")
			require.NotContains(t, next, "_cursor=")
		}
	}
}

// keysetDB is a direct connection for the DDL and version checks the API cannot do.
func keysetDB(t testing.TB) *sql.DB {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set: run inside the postgres integration stack")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// keysetServer serves the test database in process, for settings no compose
// service has.
func keysetServer(t *testing.T, change func(*config.Prest)) string {
	t.Helper()
	cfg := helpers.LoadTestConfig(t)
	cfg.AccessConf.Restrict = false
	change(cfg)
	pg := postgres.New(cfg)
	require.NoError(t, postgres.Connect(pg))
	t.Cleanup(func() { postgres.Close(pg) })
	cfg.Adapter = pg
	server := httptest.NewServer(helpers.IntegrationHandler(t, cfg))
	t.Cleanup(server.Close)
	return server.URL
}

// keysetCostGuardServer serves the test database in process and refuses every
// statement whose estimated cost is above maxCost. No compose service has a
// cost limit.
func keysetCostGuardServer(t *testing.T, maxCost float64) string {
	t.Helper()
	cfg := helpers.LoadTestConfig(t)
	cfg.AccessConf.Restrict = false
	pg := postgres.New(cfg)
	require.NoError(t, postgres.Connect(pg))
	t.Cleanup(func() { postgres.Close(pg) })
	cfg.Adapter = pg
	deps := controllers.NewDepsFromConfig(cfg)
	deps.QueryGuard = queryguard.NewEnforcer(queryguard.Policies{Default: queryguard.Policy{MaxCost: maxCost}})
	routes, plg := mux.NewRouter().StrictSlash(true), plugins.New(cfg)
	router.RegisterRoutes(routes, cfg, controllers.NewHandlers(deps, cfg), middlewares.NewCRUDStack(cfg, plg),
		middlewares.NewQueryStack(cfg, middlewares.ScriptPermsFromAdapter(cfg.Adapter)), nil, plg)
	stack := helpers.MiddlewareStack(cfg)
	stack.UseHandler(routes)
	server := httptest.NewServer(stack)
	t.Cleanup(server.Close)
	return server.URL
}

func splitCursor(t testing.TB, link string) (*url.URL, string) {
	t.Helper()
	ref, err := url.Parse(link)
	require.NoError(t, err)
	raw := ref.Query().Get("_cursor")
	require.NotEmpty(t, raw, "no cursor in %s", link)
	return ref, raw
}
