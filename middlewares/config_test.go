package middlewares

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"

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
