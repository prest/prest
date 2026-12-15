package middlewares

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"
	"go.uber.org/mock/gomock"

	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/cache"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/plugins"
)

// cachedAuthConfig requires a token and caches endpoint in a directory of the
// test's own.
func cachedAuthConfig(t *testing.T, endpoint string) *config.Prest {
	t.Helper()
	return &config.Prest{
		AuthEnabled: true,
		JWTKey:      testJWTHS256Key,
		JWTAlgo:     "HS256",
		QueriesConf: config.QueriesConf{Restrict: true},
		Cache: cache.Config{
			Enabled:     true,
			Time:        5,
			StoragePath: t.TempDir(),
			Endpoints:   []cache.Endpoint{{Enabled: true, Endpoint: endpoint, Time: 5}},
		},
	}
}

// cachingRoute ends handlers with a stub that counts its calls in calls and
// caches its response the way the table and script handlers do.
func cachingRoute(cfg *config.Prest, calls *int, handlers []negroni.Handler) http.Handler {
	n := negroni.New(handlers...)
	n.UseHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		body := `[{"secret":true}]`
		cfg.Cache.BuntSet(CacheKey(r), body)
		w.Write([]byte(body))
	})
	return n
}

// getWithToken sends a GET to h, without an Authorization header when token
// is empty.
func getWithToken(h http.Handler, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// getWithHeaders sends a GET to h with header, and with a bearer token unless
// token is empty.
func getWithHeaders(h http.Handler, path, token string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for name, values := range header {
		req.Header[name] = values
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// assertCacheKeyedOnRequestSettings drives route, a cachingRoute whose stack
// runs with pg.request_settings on and requires a token, through requests
// that must and must not share a cache entry. calls is the route's counter.
// The SQL sees the claims and headers, so a response cached for one of them
// must never be served for another.
func assertCacheKeyedOnRequestSettings(t *testing.T, route http.Handler, path string, calls *int) {
	t.Helper()
	token := func(extra map[string]any) string {
		extra["UserInfo"] = map[string]any{} // no username: sub, if any, stands in
		return signTestJWTWithClaims(t, testJWTHS256Key, extra)
	}
	tenant := func(v string) http.Header { return http.Header{"X-Tenant": {v}} }
	step := func(desc, token string, header http.Header, hit bool, wantCalls int) {
		t.Helper()
		rec := getWithHeaders(route, path, token, header)
		require.Equal(t, http.StatusOK, rec.Code, desc)
		if hit {
			require.Equal(t, "prestd", rec.Header().Get("Cache-Server"), desc)
		} else {
			require.Empty(t, rec.Header().Get("Cache-Server"), desc)
		}
		require.Equal(t, wantCalls, *calls, desc)
	}

	t1 := token(map[string]any{"sub": "s", "tenant_id": "t1"})
	t2 := token(map[string]any{"sub": "s", "tenant_id": "t2"})
	step("tenant t1 with X-Tenant a: miss", t1, tenant("a"), false, 1)
	step("the same request: hit, so the reader and the writer share the key", t1, tenant("a"), true, 1)
	step("same sub, tenant_id t2: miss", t2, tenant("a"), false, 2)
	step("same token, X-Tenant b: miss", t1, tenant("b"), false, 3)

	// Credential headers never reach the settings, so they do not split the key.
	withCookie := tenant("a")
	withCookie.Set("Cookie", "session=other")
	step("same claims, different Cookie: hit", t1, withCookie, true, 3)

	// Tokens with neither username nor sub share the user digest.
	step("no sub or username, tenant_id t1: miss",
		token(map[string]any{"tenant_id": "t1"}), tenant("a"), false, 4)
	step("no sub or username, tenant_id t2: miss",
		token(map[string]any{"tenant_id": "t2"}), tenant("a"), false, 5)
}

// A token without a username and a request without a token share a cache key,
// so only the order of the layers keeps the cached response from the latter.
func TestNew_CacheRunsAfterAuth(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		path     string
		handlers func(t *testing.T, cfg *config.Prest) []negroni.Handler
	}{
		{
			name: "table route",
			path: "/prest-test/public/test",
			handlers: func(t *testing.T, cfg *config.Prest) []negroni.Handler {
				perms := mockgen.NewMockPermissionsChecker(gomock.NewController(t))
				perms.EXPECT().TablePermissions("prest-test", "public", "test", "read", "").Return(true).AnyTimes()
				return NewCRUDStackWithPerms(cfg, plugins.New(cfg), perms).Handlers()
			},
		},
		{
			name: "script route",
			path: "/_QUERIES/fulltable/get_all",
			handlers: func(_ *testing.T, cfg *config.Prest) []negroni.Handler {
				return NewQueryStack(cfg, stubScriptPerms{allow: true}).Handlers()
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := cachedAuthConfig(t, tt.path)
			calls := 0
			app := New(cfg)
			app.UseHandler(cachingRoute(cfg, &calls, tt.handlers(t, cfg)))
			token := signTestJWTWithClaims(t, testJWTHS256Key, map[string]any{"UserInfo": map[string]any{}})

			rec := getWithToken(app, tt.path, token)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Empty(t, rec.Header().Get("Cache-Server"))

			rec = getWithToken(app, tt.path, token)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, "prestd", rec.Header().Get("Cache-Server"))
			require.Equal(t, 1, calls)

			rec = getWithToken(app, tt.path, "")
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
			assert.Empty(t, rec.Header().Get("Cache-Server"))
			assert.NotContains(t, rec.Body.String(), "secret")
		})
	}
}
