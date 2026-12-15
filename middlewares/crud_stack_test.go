package middlewares

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/cache"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/plugins"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"
	"go.uber.org/mock/gomock"
)

func serveCRUDStack(t *testing.T, stack *CRUDStack, req *http.Request) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	called := false
	n := negroni.New()
	for _, h := range stack.Handlers() {
		n.Use(h)
	}
	n.UseHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})
	n.ServeHTTP(rec, req)
	return rec, called
}

func TestNewCRUDStack(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	adapter := mockgen.NewMockAdapter(ctrl)
	adapter.EXPECT().TablePermissions("prest-test", "public", "test", "read", "").Return(true)

	cfg := &config.Prest{
		Adapter:     adapter,
		AuthEnabled: false,
		JWTAlgo:     "HS256",
		Cache:       cache.Config{Enabled: false},
	}
	stack := NewCRUDStack(cfg, plugins.New(cfg))
	require.Len(t, stack.Handlers(), 5)

	req := httptest.NewRequest(http.MethodGet, "/prest-test/public/test", nil)
	rec, called := serveCRUDStack(t, stack, req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

// With pg.request_settings on, the cache of a table route keys on the settings
// the SQL sees, and its reader (the cache middleware) and writer (the handler)
// compute the same key.
func TestNewCRUDStack_CacheKeyedOnRequestSettings(t *testing.T) {
	t.Parallel()

	const path = "/prest-test/public/test"
	stacks := map[string]func(t *testing.T, cfg *config.Prest) []negroni.Handler{
		"NewCRUDStack": func(t *testing.T, cfg *config.Prest) []negroni.Handler {
			adapter := mockgen.NewMockAdapter(gomock.NewController(t))
			adapter.EXPECT().TablePermissions("prest-test", "public", "test", "read", gomock.Any()).Return(true).AnyTimes()
			cfg.Adapter = adapter
			return NewCRUDStack(cfg, plugins.New(cfg)).Handlers()
		},
		"NewCRUDStackWithPerms": func(t *testing.T, cfg *config.Prest) []negroni.Handler {
			perms := mockgen.NewMockPermissionsChecker(gomock.NewController(t))
			perms.EXPECT().TablePermissions("prest-test", "public", "test", "read", gomock.Any()).Return(true).AnyTimes()
			return NewCRUDStackWithPerms(cfg, plugins.New(cfg), perms).Handlers()
		},
	}
	for name, stack := range stacks {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := cachedAuthConfig(t, path)
			cfg.PGRequestSettings = true
			calls := 0
			route := cachingRoute(cfg, &calls, stack(t, cfg))
			assertCacheKeyedOnRequestSettings(t, route, path, &calls)
		})
	}

	// jwt.default verifies the token in the base stack, ahead of the route
	// stack, which then runs without auth; the claims still split the key.
	t.Run("claims verified by jwt.default", func(t *testing.T) {
		t.Parallel()

		cfg := cachedAuthConfig(t, path)
		cfg.AuthEnabled = false
		cfg.PGRequestSettings = true
		perms := mockgen.NewMockPermissionsChecker(gomock.NewController(t))
		perms.EXPECT().TablePermissions("prest-test", "public", "test", "read", "s").Return(true).AnyTimes()

		claims := `{"sub":"s","tenant_id":"t1"}`
		jwtDefault := negroni.HandlerFunc(func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
			ctx := context.WithValue(r.Context(), pctx.UserInfoKey, auth.User{Username: "s"})
			ctx = context.WithValue(ctx, pctx.JWTClaimsKey, json.RawMessage(claims))
			next(w, r.WithContext(ctx))
		})
		calls := 0
		route := cachingRoute(cfg, &calls, append([]negroni.Handler{jwtDefault},
			NewCRUDStackWithPerms(cfg, plugins.New(cfg), perms).Handlers()...))

		require.Empty(t, getWithToken(route, path, "").Header().Get("Cache-Server"), "tenant t1: miss")
		require.Equal(t, "prestd", getWithToken(route, path, "").Header().Get("Cache-Server"), "tenant t1 again: hit")
		require.Equal(t, 1, calls)
		claims = `{"sub":"s","tenant_id":"t2"}`
		require.Empty(t, getWithToken(route, path, "").Header().Get("Cache-Server"), "tenant t2: miss")
		require.Equal(t, 2, calls)
	})
}

// The request-ID header differs on every request, so keying on it would make
// every request a miss: it reaches the SQL but not the cache key.
func TestNewCRUDStack_RequestIDHeaderNotKeyed(t *testing.T) {
	t.Parallel()

	const path = "/prest-test/public/test"
	cfg := cachedAuthConfig(t, path)
	cfg.PGRequestSettings = true
	cfg.HTTPRequestIDHeader = "X-Request-Id"
	perms := mockgen.NewMockPermissionsChecker(gomock.NewController(t))
	perms.EXPECT().TablePermissions("prest-test", "public", "test", "read", "alice").Return(true).AnyTimes()
	calls := 0
	// baseStack runs RequestIDMiddleware ahead of every route stack.
	route := cachingRoute(cfg, &calls, append([]negroni.Handler{RequestIDMiddleware(cfg.HTTPRequestIDHeader)},
		NewCRUDStackWithPerms(cfg, plugins.New(cfg), perms).Handlers()...))
	token := signTestJWT(t, testJWTHS256Key, validClaims())

	first := getWithToken(route, path, token)
	require.Equal(t, http.StatusOK, first.Code)
	require.Empty(t, first.Header().Get("Cache-Server"))

	second := getWithToken(route, path, token)
	require.Equal(t, http.StatusOK, second.Code)
	require.NotEqual(t, first.Header().Get("X-Request-Id"), second.Header().Get("X-Request-Id"),
		"each request gets a fresh generated ID")
	require.Equal(t, "prestd", second.Header().Get("Cache-Server"))
	require.Equal(t, 1, calls)
}

func TestNewCRUDStackWithPerms(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", "test", "read", "").Return(true)

	cfg := &config.Prest{
		AuthEnabled: false,
		JWTAlgo:     "HS256",
		Cache:       cache.Config{Enabled: false},
	}
	stack := NewCRUDStackWithPerms(cfg, plugins.New(cfg), perms)
	require.Len(t, stack.Handlers(), 5)

	req := httptest.NewRequest(http.MethodGet, "/prest-test/public/test", nil)
	rec, called := serveCRUDStack(t, stack, req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}
