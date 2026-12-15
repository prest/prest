package middlewares

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/middlewares/statements"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type stubScriptPerms struct {
	allow bool
}

func (s stubScriptPerms) ScriptPermissions(_ context.Context, _, _, _, _, _ string) bool {
	return s.allow
}

type capturingScriptPerms struct {
	allow                                    bool
	db, location, name, permission, userName string
}

func (s *capturingScriptPerms) ScriptPermissions(_ context.Context, db, location, name, permission, userName string) bool {
	s.db, s.location, s.name, s.permission, s.userName = db, location, name, permission, userName
	return s.allow
}

func TestScriptAccessControl_Allowed(t *testing.T) {
	t.Parallel()

	called := false
	handler := ScriptAccessControl(stubScriptPerms{allow: true})
	req := httptest.NewRequest(http.MethodGet, "/_QUERIES/fulltable/get_all", nil)
	req = mux.SetURLVars(req, map[string]string{"queriesLocation": "fulltable", "script": "get_all"})
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req, func(rw http.ResponseWriter, r *http.Request) { called = true })
	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestScriptAccessControl_UsesContextAdapter(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	selected := &adapterWithScriptPerms{
		MockAdapter:     mockgen.NewMockAdapter(ctrl),
		stubScriptPerms: stubScriptPerms{allow: true},
	}
	handler := ScriptAccessControl(stubScriptPerms{allow: false})
	req := httptest.NewRequest(http.MethodGet, "/_QUERIES/shop/fulltable/get_all", nil)
	req = mux.SetURLVars(req, map[string]string{
		"database":        "shop",
		"queriesLocation": "fulltable",
		"script":          "get_all",
	})
	req = req.WithContext(context.WithValue(req.Context(), pctx.AdapterKey, selected))
	rec := httptest.NewRecorder()

	called := false
	handler.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) { called = true })
	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)

	plain := httptest.NewRequest(http.MethodGet, "/_QUERIES/shop/fulltable/get_all", nil)
	plain = mux.SetURLVars(plain, map[string]string{
		"database":        "shop",
		"queriesLocation": "fulltable",
		"script":          "get_all",
	})
	rec = httptest.NewRecorder()
	ScriptAccessControl(stubScriptPerms{allow: false}).ServeHTTP(rec, plain, func(http.ResponseWriter, *http.Request) {
		t.Fatal("should not call next")
	})
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestScriptAccessControl_Denied(t *testing.T) {
	t.Parallel()

	handler := ScriptAccessControl(stubScriptPerms{allow: false})
	req := httptest.NewRequest(http.MethodGet, "/_QUERIES/fulltable/get_all", nil)
	req = mux.SetURLVars(req, map[string]string{"queriesLocation": "fulltable", "script": "get_all"})
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) { t.Fatal("should not call next") })
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestRegisterAdminGuard_Allowed(t *testing.T) {
	t.Parallel()

	called := false
	handler := RegisterAdminGuard([]string{"admin"})
	req := httptest.NewRequest(http.MethodPost, "/_QUERIES/registry", nil)
	ctx := context.WithValue(req.Context(), pctx.UserInfoKey, auth.User{Username: "admin"})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req, func(rw http.ResponseWriter, r *http.Request) { called = true })
	require.True(t, called)
}

func TestRegisterAdminGuard_Forbidden(t *testing.T) {
	t.Parallel()

	handler := RegisterAdminGuard([]string{"admin"})
	req := httptest.NewRequest(http.MethodPost, "/_QUERIES/registry", nil)
	ctx := context.WithValue(req.Context(), pctx.UserInfoKey, auth.User{Username: "other"})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) { t.Fatal("should not call next") })
	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestScriptPermsFromAdapter_DenyAllWhenAbsent(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := ScriptPermsFromAdapter(mockgen.NewMockAdapter(ctrl))
	require.False(t, perms.ScriptPermissions(context.Background(), "db", "loc", "script", "read", "user"))
}

type adapterWithScriptPerms struct {
	*mockgen.MockAdapter
	stubScriptPerms
}

func TestScriptPermsFromAdapter_UsesAdapterChecker(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := ScriptPermsFromAdapter(&adapterWithScriptPerms{
		MockAdapter:     mockgen.NewMockAdapter(ctrl),
		stubScriptPerms: stubScriptPerms{allow: true},
	})
	require.True(t, perms.ScriptPermissions(context.Background(), "db", "loc", "script", "read", "user"))
}

func TestNewQueryStack_RestrictRequiresAuthMiddleware(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{
		AuthEnabled: true,
		JWTKey:      "test-jwt-hmac-secret-key-32bytes",
		QueriesConf: config.QueriesConf{Restrict: true},
	}
	stack := NewQueryStack(cfg, stubScriptPerms{allow: true})
	require.Len(t, stack.Handlers(), 2)
}

func TestNewQueryStack_AuthOnly(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{
		AuthEnabled: true,
		JWTKey:      "test-jwt-hmac-secret-key-32bytes",
		QueriesConf: config.QueriesConf{Restrict: false},
	}
	stack := NewQueryStack(cfg, stubScriptPerms{allow: true})
	require.Len(t, stack.Handlers(), 1)
}

func TestNewQueryStack_RestrictOnly(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{
		AuthEnabled: false,
		QueriesConf: config.QueriesConf{Restrict: true},
	}
	stack := NewQueryStack(cfg, stubScriptPerms{allow: true})
	require.Len(t, stack.Handlers(), 2)
}

func TestNewQueryStack_Neither(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{
		AuthEnabled: false,
		QueriesConf: config.QueriesConf{Restrict: false},
	}
	stack := NewQueryStack(cfg, stubScriptPerms{allow: true})
	require.Len(t, stack.Handlers(), 0)
}

func TestQueryStack_Handlers(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{
		AuthEnabled: true,
		JWTKey:      "test-jwt-hmac-secret-key-32bytes",
		QueriesConf: config.QueriesConf{Restrict: true},
	}
	stack := NewQueryStack(cfg, stubScriptPerms{allow: true})
	handlers := stack.Handlers()
	require.Len(t, handlers, 2)
	require.Equal(t, handlers, stack.Handlers())
}

func TestNewAdminQueryStack(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{
		AuthEnabled: true,
		JWTKey:      "test-jwt-hmac-secret-key-32bytes",
		QueriesConf: config.QueriesConf{RegisterAdmins: []string{"admin"}},
	}
	stack := NewAdminQueryStack(cfg)
	require.Len(t, stack.Handlers(), 2)
}

func TestAdminQueryStack_Handlers(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{
		AuthEnabled: true,
		JWTKey:      "test-jwt-hmac-secret-key-32bytes",
		QueriesConf: config.QueriesConf{RegisterAdmins: []string{"admin"}},
	}
	stack := NewAdminQueryStack(cfg)
	handlers := stack.Handlers()
	require.Len(t, handlers, 2)
	require.Equal(t, handlers, stack.Handlers())
}

func TestScriptAccessControl_NoPermissionForMethod(t *testing.T) {
	t.Parallel()

	perms := &capturingScriptPerms{allow: false}
	handler := ScriptAccessControl(perms)
	req := httptest.NewRequest(http.MethodOptions, "/_QUERIES/fulltable/get_all", nil)
	req = mux.SetURLVars(req, map[string]string{"queriesLocation": "fulltable", "script": "get_all"})
	rec := httptest.NewRecorder()

	called := false
	handler.ServeHTTP(rec, req, func(rw http.ResponseWriter, r *http.Request) { called = true })
	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestScriptAccessControl_MissingUser(t *testing.T) {
	t.Parallel()

	perms := &capturingScriptPerms{allow: false}
	handler := ScriptAccessControl(perms)
	req := httptest.NewRequest(http.MethodGet, "/_QUERIES/fulltable/get_all", nil)
	req = mux.SetURLVars(req, map[string]string{"queriesLocation": "fulltable", "script": "get_all"})
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) { t.Fatal("should not call next") })
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Empty(t, perms.userName)
}

func TestScriptAccessControl_WrongUserType(t *testing.T) {
	t.Parallel()

	perms := &capturingScriptPerms{allow: true}
	handler := ScriptAccessControl(perms)
	req := httptest.NewRequest(http.MethodGet, "/_QUERIES/fulltable/get_all", nil)
	req = mux.SetURLVars(req, map[string]string{"queriesLocation": "fulltable", "script": "get_all"})
	ctx := context.WithValue(req.Context(), pctx.UserInfoKey, "not-a-user")
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()

	called := false
	handler.ServeHTTP(rec, req, func(rw http.ResponseWriter, r *http.Request) { called = true })
	require.True(t, called)
	require.Empty(t, perms.userName)
}

func TestScriptAccessControl_WithDatabaseVar(t *testing.T) {
	t.Parallel()

	perms := &capturingScriptPerms{allow: true}
	handler := ScriptAccessControl(perms)
	req := httptest.NewRequest(http.MethodPost, "/_QUERIES/mydb/fulltable/get_all", nil)
	req = mux.SetURLVars(req, map[string]string{
		"database":        "mydb",
		"queriesLocation": "fulltable",
		"script":          "get_all",
	})
	ctx := context.WithValue(req.Context(), pctx.UserInfoKey, auth.User{Username: "alice"})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()

	called := false
	handler.ServeHTTP(rec, req, func(rw http.ResponseWriter, r *http.Request) { called = true })
	require.True(t, called)
	require.Equal(t, "mydb", perms.db)
	require.Equal(t, "fulltable", perms.location)
	require.Equal(t, "get_all", perms.name)
	require.Equal(t, statements.WRITE, perms.permission)
	require.Equal(t, "alice", perms.userName)
}

func TestRegisterAdminGuard_NoUser(t *testing.T) {
	t.Parallel()

	handler := RegisterAdminGuard([]string{"admin"})
	req := httptest.NewRequest(http.MethodPost, "/_QUERIES/registry", nil)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) { t.Fatal("should not call next") })
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestRegisterAdminGuard_WrongUserType(t *testing.T) {
	t.Parallel()

	handler := RegisterAdminGuard([]string{"admin"})
	req := httptest.NewRequest(http.MethodPost, "/_QUERIES/registry", nil)
	ctx := context.WithValue(req.Context(), pctx.UserInfoKey, 42)
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) { t.Fatal("should not call next") })
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestRegisterAdminGuard_TrimsAdminNames(t *testing.T) {
	t.Parallel()

	called := false
	handler := RegisterAdminGuard([]string{" admin "})
	req := httptest.NewRequest(http.MethodPost, "/_QUERIES/registry", nil)
	ctx := context.WithValue(req.Context(), pctx.UserInfoKey, auth.User{Username: "admin"})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req, func(rw http.ResponseWriter, r *http.Request) { called = true })
	require.True(t, called)
}

func TestAdminUsernameFromContext(t *testing.T) {
	t.Parallel()

	t.Run("nil context value", func(t *testing.T) {
		t.Parallel()
		require.Empty(t, AdminUsernameFromContext(context.Background()))
	})

	t.Run("wrong type", func(t *testing.T) {
		t.Parallel()
		ctx := context.WithValue(context.Background(), pctx.UserInfoKey, "not-a-user")
		require.Empty(t, AdminUsernameFromContext(ctx))
	})

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		ctx := context.WithValue(context.Background(), pctx.UserInfoKey, auth.User{Username: "admin"})
		require.Equal(t, "admin", AdminUsernameFromContext(ctx))
	})
}

func TestNewQueryStack_CacheAfterACL(t *testing.T) {
	t.Parallel()

	const path = "/_QUERIES/fulltable/get_all"

	t.Run("second authenticated GET is a hit", func(t *testing.T) {
		t.Parallel()

		cfg := cachedAuthConfig(t, path)
		calls := 0
		route := cachingRoute(cfg, &calls, NewQueryStack(cfg, stubScriptPerms{allow: true}).Handlers())
		token := signTestJWT(t, testJWTHS256Key, validClaims())

		rec := getWithToken(route, path, token)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("Cache-Server"))

		rec = getWithToken(route, path, token)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, 1, calls)
		require.Equal(t, "prestd", rec.Header().Get("Cache-Server"))
	})

	// Both stacks share one cache, and tokens without a username share one
	// key, so the denied request would hit if the cache ran before the ACL.
	t.Run("denied user is refused with the entry cached", func(t *testing.T) {
		t.Parallel()

		cfg := cachedAuthConfig(t, path)
		calls := 0
		allowed := cachingRoute(cfg, &calls, NewQueryStack(cfg, stubScriptPerms{allow: true}).Handlers())
		denied := cachingRoute(cfg, &calls, NewQueryStack(cfg, stubScriptPerms{allow: false}).Handlers())
		token := signTestJWTWithClaims(t, testJWTHS256Key, map[string]any{"UserInfo": map[string]any{}})

		require.Equal(t, http.StatusOK, getWithToken(allowed, path, token).Code)
		require.Equal(t, "prestd", getWithToken(allowed, path, token).Header().Get("Cache-Server"))

		rec := getWithToken(denied, path, token)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Empty(t, rec.Header().Get("Cache-Server"))
		require.Equal(t, 1, calls)
	})

	// The cache reader keys on the settings the SQL sees, so it runs after
	// the settings middleware.
	t.Run("cache reads after request settings", func(t *testing.T) {
		t.Parallel()

		cfg := cachedAuthConfig(t, path)
		cfg.PGRequestSettings = true
		handlers := NewQueryStack(cfg, stubScriptPerms{allow: true}).Handlers()
		require.Len(t, handlers, 4)

		req := httptest.NewRequest(http.MethodGet, path, nil)
		_, ok := serveRequestSettings(t, req, handlers[len(handlers)-2])
		require.True(t, ok, "the settings middleware comes just before the cache")
		_, ok = serveRequestSettings(t, req, handlers[len(handlers)-1])
		require.False(t, ok, "the cache is last and stores no settings")
	})
}

// With pg.request_settings on, the cache of a script route keys on the
// settings the SQL sees, and its reader and writer compute the same key.
func TestNewQueryStack_CacheKeyedOnRequestSettings(t *testing.T) {
	t.Parallel()

	const path = "/_QUERIES/fulltable/get_all"
	cfg := cachedAuthConfig(t, path)
	cfg.PGRequestSettings = true
	calls := 0
	route := cachingRoute(cfg, &calls, NewQueryStack(cfg, stubScriptPerms{allow: true}).Handlers())
	assertCacheKeyedOnRequestSettings(t, route, path, &calls)
}

// A blank register_admins entry must not match a token without a username.
func TestRegisterAdminGuard_EmptyUsername(t *testing.T) {
	t.Parallel()

	handler := RegisterAdminGuard([]string{"", "  ", "admin"})

	req := httptest.NewRequest(http.MethodPost, "/_QUERIES/registry", nil)
	rec, called := serveMiddleware(handler, req.WithContext(withUser(req.Context(), auth.User{})))
	require.False(t, called)
	require.Equal(t, http.StatusForbidden, rec.Code)

	rec, called = serveMiddleware(handler, req.WithContext(withUser(req.Context(), auth.User{Username: "admin"})))
	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}
