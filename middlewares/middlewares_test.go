package middlewares

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/requestbudget"

	"github.com/clbanning/mxj/j2x"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/gorilla/mux"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"
	"github.com/vmihailenco/msgpack/v5"
	"go.uber.org/mock/gomock"
)

// testJWTHS256Key meets go-jose/v4's RFC 7518 minimum (32 bytes) for HS256.
const testJWTHS256Key = "test-jwt-hmac-secret-key-32bytes"

// testJWTHS512Key meets go-jose/v4's RFC 7518 minimum (64 bytes) for HS512.
const testJWTHS512Key = "test-jwt-hmac-secret-key-64bytes-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"

func validClaims() auth.Claims {
	return auth.Claims{
		UserInfo:  auth.User{ID: 1, Username: "alice"},
		NotBefore: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
		Expiry:    jwt.NewNumericDate(time.Now().Add(time.Minute)),
	}
}

func signTestJWT(t *testing.T, key string, claims auth.Claims) string {
	t.Helper()
	sig, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.HS256, Key: []byte(key)},
		(&jose.SignerOptions{}).WithType("JWT"),
	)
	require.NoError(t, err)
	token, err := jwt.Signed(sig).Claims(claims).Serialize()
	require.NoError(t, err)
	return token
}

func serveMiddleware(h negroni.Handler, req *http.Request) (*httptest.ResponseRecorder, bool) {
	rec := httptest.NewRecorder()
	called := false
	h.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) {
		called = true
	})
	return rec, called
}

func mustJWTMiddleware(t *testing.T, key, jwkSet, algo string, whitelist []string) negroni.Handler {
	t.Helper()
	h, err := JwtMiddleware(key, jwkSet, algo, whitelist)
	require.NoError(t, err)
	return h
}

func TestHandlerSet_JSONResponse(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	HandlerSet().ServeHTTP(rec, req, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	})

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Contains(t, rec.Body.String(), `"ok":true`)
}

func TestHandlerSet_StudioPreservesHTML(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/_studio/", nil)
	rec := httptest.NewRecorder()

	HandlerSet().ServeHTTP(rec, req, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`<!doctype html><html></html>`))
	})

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "text/html")
	require.Contains(t, rec.Body.String(), "<!doctype html>")
}

func TestHandlerSet_ErrorJSON(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	HandlerSet().ServeHTTP(rec, req, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad request", http.StatusBadRequest)
	})

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"error": "bad request"`)
}

func TestHandlerSet_ErrorAlreadyJSONPassthrough(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	payload := `{"jsonrpc":"2.0","error":{"code":400,"message":"unsupported method"}}`
	HandlerSet().ServeHTTP(rec, req, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(payload))
	})

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.JSONEq(t, payload, rec.Body.String())
	require.NotContains(t, rec.Body.String(), `"error": "{`)
}

func TestHandlerSet_XMLRenderer(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/?_renderer=xml", nil)
	rec := httptest.NewRecorder()

	HandlerSet().ServeHTTP(rec, req, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"name":"prest"}`))
	})

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/xml", rec.Header().Get("Content-Type"))
	require.Contains(t, rec.Body.String(), "<objects>")
	require.Contains(t, rec.Body.String(), "prest")
}

func TestHandlerSet_RowsAndColumnsRenderers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		renderer string
		want     string
	}{
		{"rows", `{"metadata":["name","age"],"rows":[["joao",20],["maria",19]]}`},
		{"columns", `{"metadata":["name","age"],"columns":[["joao","maria"],[20,19]]}`},
	} {
		t.Run(tc.renderer, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequest(http.MethodGet, "/?_renderer="+tc.renderer, nil)
			rec := httptest.NewRecorder()

			HandlerSet().ServeHTTP(rec, req, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(`[{"name":"joao","age":20},{"name":"maria","age":19}]`))
			})

			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			require.Equal(t, tc.want, rec.Body.String())
		})
	}
}

func TestHandlerSet_RowsRendererKeepsErrorBody(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/?_renderer=rows", nil)
	rec := httptest.NewRecorder()

	HandlerSet().ServeHTTP(rec, req, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid column"}`))
	})

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.JSONEq(t, `{"error":"invalid column"}`, rec.Body.String())
}

func TestHandlerSet_MsgpackRenderer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		desc   string
		status int
		body   string
		want   string // the msgpack body, decoded and written as JSON
	}{
		{"rows", http.StatusOK, `[{"name":"joao","age":20}]`, `[{"name":"joao","age":20}]`},
		{"error already JSON", http.StatusBadRequest, `{"error":"invalid column"}`, `{"error":"invalid column"}`},
		{"plain-text error", http.StatusNotFound, "table not found\n", `{"error":"table not found"}`},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequest(http.MethodGet, "/?_renderer=msgpack", nil)
			rec := httptest.NewRecorder()

			HandlerSet().ServeHTTP(rec, req, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			})

			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, "application/vnd.msgpack", rec.Header().Get("Content-Type"))
			var got any
			require.NoError(t, msgpack.Unmarshal(rec.Body.Bytes(), &got))
			gotJSON, err := json.Marshal(got)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(gotJSON))
		})
	}
}

func TestHandlerSet_MsgpackRendererKeepsNonJSONBody(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/?_renderer=msgpack", nil)
	rec := httptest.NewRecorder()

	HandlerSet().ServeHTTP(rec, req, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not json"))
	})

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Equal(t, "not json", rec.Body.String())
}

func TestHandlerSet_CSVRenderer(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/?_renderer=csv", nil)
	rec := httptest.NewRecorder()

	HandlerSet().ServeHTTP(rec, req, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`[{"name":"joao","age":20},{"name":"maria, jr","age":null}]`))
	})

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "text/csv; charset=utf-8", rec.Header().Get("Content-Type"))
	require.Equal(t, "name,age\njoao,20\n\"maria, jr\",\n", rec.Body.String())
}

func TestHandlerSet_CSVRendererKeepsJSONForErrorsAndNonRows(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		desc   string
		status int
		body   string
		want   string
	}{
		{"error already JSON", http.StatusBadRequest, `{"error":"invalid column"}`, `{"error":"invalid column"}`},
		{"plain-text error", http.StatusNotFound, "table not found\n", `{"error":"table not found"}`},
		{"a body that is not rows", http.StatusOK, `["a","b"]`, `["a","b"]`},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequest(http.MethodGet, "/?_renderer=csv", nil)
			rec := httptest.NewRecorder()

			HandlerSet().ServeHTTP(rec, req, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			})

			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			require.JSONEq(t, tc.want, rec.Body.String())
		})
	}
}

func TestSetTimeoutToContext(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	var timeout int
	SetTimeoutToContext(42).ServeHTTP(httptest.NewRecorder(), req, func(_ http.ResponseWriter, r *http.Request) {
		timeout, _ = r.Context().Value(pctx.HTTPTimeoutKey).(int)
	})

	require.Equal(t, 42, timeout)
}

func TestSetTimeoutToContext_DefaultZero(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	var ctx context.Context
	SetTimeoutToContext(0).ServeHTTP(httptest.NewRecorder(), req, func(_ http.ResponseWriter, r *http.Request) {
		ctx = r.Context()
	})

	_, ok := ctx.Value(pctx.HTTPTimeoutKey).(int)
	require.True(t, ok)
}

func TestAuthMiddleware_AuthDisabled(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	rec, called := serveMiddleware(AuthMiddleware(AuthSettings{Enabled: false}), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestAuthMiddleware_WhitelistedURL(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/auth", nil)
	rec, called := serveMiddleware(AuthMiddleware(AuthSettings{
		Enabled:      true,
		JWTWhiteList: []string{`\/auth`},
	}), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestAuthMiddleware_EmptyToken(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	rec, called := serveMiddleware(AuthMiddleware(AuthSettings{Enabled: true}), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), ErrAuthIsEmpty.Error())
}

func TestAuthMiddleware_ValidToken(t *testing.T) {
	t.Parallel()

	token := signTestJWT(t, testJWTHS256Key, validClaims())
	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	var user auth.User
	rec := httptest.NewRecorder()
	AuthMiddleware(AuthSettings{Enabled: true, JWTKey: testJWTHS256Key}).ServeHTTP(rec, req, func(_ http.ResponseWriter, r *http.Request) {
		u, ok := r.Context().Value(pctx.UserInfoKey).(auth.User)
		require.True(t, ok)
		user = u
	})

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "alice", user.Username)
}

func TestAuthMiddleware_EmptyKeyRejected(t *testing.T) {
	t.Parallel()

	token := signTestJWT(t, testJWTHS256Key, validClaims())
	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	rec, called := serveMiddleware(AuthMiddleware(AuthSettings{Enabled: true, JWTKey: ""}), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), ErrJWTEmptyKey.Error())
}

func TestAuthMiddleware_ExpiredToken(t *testing.T) {
	t.Parallel()

	claims := auth.Claims{
		NotBefore: jwt.NewNumericDate(time.Now().Add(-2 * time.Hour)),
		Expiry:    jwt.NewNumericDate(time.Now().Add(-time.Hour)),
	}
	token := signTestJWT(t, testJWTHS256Key, claims)
	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	rec, called := serveMiddleware(AuthMiddleware(AuthSettings{Enabled: true, JWTKey: testJWTHS256Key}), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), ErrJWTValidate.Error())
}

func TestAuthMiddleware_InvalidToken(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer not-a-jwt")

	rec, called := serveMiddleware(AuthMiddleware(AuthSettings{Enabled: true, JWTKey: testJWTHS256Key}), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), ErrJWTParseFail.Error())
}

func TestAuthMiddleware_WrongSigningKey(t *testing.T) {
	t.Parallel()

	token := signTestJWT(t, "other-jwt-hmac-secret-key-32byte!", validClaims())
	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	rec, called := serveMiddleware(AuthMiddleware(AuthSettings{Enabled: true, JWTKey: testJWTHS256Key}), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestJwtAlgo(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		input string
		want  jose.SignatureAlgorithm
	}{
		{input: "HS256", want: jose.HS256},
		{input: "HS512", want: jose.HS512},
		{input: "RS256", want: jose.RS256},
		{input: "EdDSA", want: jose.EdDSA},
	} {
		got, err := jwtAlgo(tc.input)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}

	for _, input := range []string{"unknown", "hs512", ""} {
		_, err := jwtAlgo(input)
		require.ErrorIs(t, err, ErrJWTUnsupportedAlgorithm)
	}
}

func TestJwtMiddlewareRejectsUnsupportedAlgorithm(t *testing.T) {
	t.Parallel()

	h, err := JwtMiddleware(testJWTHS256Key, "", "hs512", nil)
	require.Nil(t, h)
	require.ErrorIs(t, err, ErrJWTUnsupportedAlgorithm)
}

func TestAccessControl_Denied(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", "test", "read", "").Return(false)

	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	})

	handler := AccessControl(perms)
	req := httptest.NewRequest(http.MethodGet, "/prest-test/public/test", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req, next.ServeHTTP)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), "authorization required")
}

func TestAccessControl_Allowed(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", "test", "read", "").Return(true)

	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})

	handler := AccessControl(perms)
	req := httptest.NewRequest(http.MethodGet, "/prest-test/public/test", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req, next.ServeHTTP)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestAccessControl_SkipsNonPermissionMethods(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)

	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	})

	handler := AccessControl(perms)
	req := httptest.NewRequest(http.MethodOptions, "/prest-test/public/test", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req, next.ServeHTTP)

	require.True(t, called)
}

func TestAccessControl_PassesUsername(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", "test", "read", "bob").Return(true)

	handler := AccessControl(perms)
	req := httptest.NewRequest(http.MethodGet, "/prest-test/public/test", nil)
	req = req.WithContext(withUser(req.Context(), auth.User{Username: "bob"}))

	called := false
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) {
		called = true
	})

	require.True(t, called)
}

func withUser(ctx context.Context, user auth.User) context.Context {
	return context.WithValue(ctx, pctx.UserInfoKey, user)
}

// TestAccessControl_EnforcesBatchInsertRoute guards the getVars gap where
// /batch/{database}/{schema}/{table} (a real 5-element split once the leading
// "/" is accounted for) fell outside getVars' handled shapes and returned nil,
// which AccessControl treats as "not a table path" and lets through
// unconditionally — silently skipping TablePermissions for batch inserts.
func TestAccessControl_EnforcesBatchInsertRoute(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", "test", "write", "").Return(false)

	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	})

	handler := AccessControl(perms)
	req := httptest.NewRequest(http.MethodPost, "/batch/prest-test/public/test", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req, next.ServeHTTP)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestAccessControl_UsesContextAdapter(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	fallback := mockgen.NewMockPermissionsChecker(ctrl)
	fallback.EXPECT().TablePermissions("prest-test", "public", "test", "read", "").Return(false).AnyTimes()

	selected := mockgen.NewMockAdapter(ctrl)
	selected.EXPECT().TablePermissions("prest-test", "public", "test", "read", "").Return(true)

	handler := AccessControl(fallback)
	req := httptest.NewRequest(http.MethodGet, "/prest-test/public/test", nil)
	req = req.WithContext(context.WithValue(req.Context(), pctx.AdapterKey, selected))

	called := false
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) {
		called = true
	})

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)

	fallbackOnly := mockgen.NewMockPermissionsChecker(ctrl)
	fallbackOnly.EXPECT().TablePermissions("prest-test", "public", "test", "read", "").Return(false)
	plain := httptest.NewRequest(http.MethodGet, "/prest-test/public/test", nil)
	rec = httptest.NewRecorder()
	called = false
	AccessControl(fallbackOnly).ServeHTTP(rec, plain, func(http.ResponseWriter, *http.Request) {
		called = true
	})
	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestAccessControl_SkipsNonTablePaths(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)

	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	})

	handler := AccessControl(perms)
	req := httptest.NewRequest(http.MethodGet, "/databases", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req, next.ServeHTTP)

	require.True(t, called)
}

func TestJwtMiddleware_WhitelistedURL(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/auth", nil)
	rec, called := serveMiddleware(mustJWTMiddleware(t, testJWTHS256Key, "", "HS256", []string{`\/auth`}), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestJwtMiddleware_ValidHMACKey(t *testing.T) {
	t.Parallel()

	token := signTestJWT(t, testJWTHS256Key, validClaims())
	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	rec, called := serveMiddleware(mustJWTMiddleware(t, testJWTHS256Key, "", "HS256", nil), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestJwtMiddleware_ValidHS512Key(t *testing.T) {
	t.Parallel()

	sig, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.HS512, Key: []byte(testJWTHS512Key)},
		(&jose.SignerOptions{}).WithType("JWT"))
	require.NoError(t, err)
	token, err := jwt.Signed(sig).Claims(validClaims()).Serialize()
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec, called := serveMiddleware(
		mustJWTMiddleware(t, testJWTHS512Key, "", "HS512", nil), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestJwtMiddleware_EmptyToken(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	rec, called := serveMiddleware(mustJWTMiddleware(t, testJWTHS256Key, "", "HS256", nil), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), ErrAuthIsEmpty.Error())
}

func TestJwtMiddleware_InvalidToken(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer bad-token")

	rec, called := serveMiddleware(mustJWTMiddleware(t, testJWTHS256Key, "", "HS256", nil), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), ErrJWTParseFail.Error())
}

func TestJwtMiddleware_ExpiredClaims(t *testing.T) {
	t.Parallel()

	claims := auth.Claims{
		NotBefore: jwt.NewNumericDate(time.Now().Add(-2 * time.Hour)),
		Expiry:    jwt.NewNumericDate(time.Now().Add(-time.Hour)),
	}
	token := signTestJWT(t, testJWTHS256Key, claims)
	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	rec, called := serveMiddleware(mustJWTMiddleware(t, testJWTHS256Key, "", "HS256", nil), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), ErrJWTValidate.Error())
}

func TestJwtMiddleware_WrongKey(t *testing.T) {
	t.Parallel()

	token := signTestJWT(t, "other-jwt-hmac-secret-key-32byte!", validClaims())
	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	rec, called := serveMiddleware(mustJWTMiddleware(t, testJWTHS256Key, "", "HS256", nil), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), ErrJWTValidate.Error())
}

func TestCors_PreflightAllowed(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodOptions, "/", nil)
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Origin", "https://example.com")

	rec := httptest.NewRecorder()
	Cors([]string{"https://example.com"}, []string{"Authorization"}).ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) {
		t.Fatal("next should not be called for OPTIONS preflight")
	})

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Header().Get(headerAllowMethods), "POST")
	require.Contains(t, rec.Header().Get(headerAllowHeaders), "Authorization")
}

func TestCors_PreflightForbiddenOrigin(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodOptions, "/", nil)
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Origin", "https://evil.com")

	rec := httptest.NewRecorder()
	Cors([]string{"https://example.com"}, nil).ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) {
		t.Fatal("next should not be called when origin is forbidden")
	})

	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestCors_RegularRequestPassesThrough(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec, called := serveMiddleware(Cors([]string{"*"}, nil), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "*", rec.Header().Get(headerAllowOrigin))
}

func TestExposureMiddleware_DatabasesDenied(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/databases", nil)
	rec, called := serveMiddleware(ExposureMiddleware(config.ExposeConf{Enabled: true, DatabaseListing: false}), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), "unauthorized listing")
}

func TestExposureMiddleware_SchemasDenied(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/schemas", nil)
	rec, called := serveMiddleware(ExposureMiddleware(config.ExposeConf{Enabled: true, SchemaListing: false}), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestExposureMiddleware_TablesDenied(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/tables", nil)
	rec, called := serveMiddleware(ExposureMiddleware(config.ExposeConf{Enabled: true, TableListing: false}), req)

	require.False(t, called)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestExposureMiddleware_Allowed(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/databases", nil)
	rec, called := serveMiddleware(ExposureMiddleware(config.ExposeConf{
		DatabaseListing: true,
		SchemaListing:   true,
		TableListing:    true,
	}), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestExposureMiddleware_NonListingPath(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	rec, called := serveMiddleware(ExposureMiddleware(config.ExposeConf{}), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestNewForTest_CustomMiddleware(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{}
	n := NewForTest(cfg, negroni.Handler(negroni.HandlerFunc(CustomMiddlewareForTest)))

	r := mux.NewRouter()
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {})
	n.UseHandler(r)

	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	require.Contains(t, rec.Body.String(), "Calling custom middleware")
}

func appTestWithJwt(t *testing.T) (*negroni.Negroni, *config.Prest) {
	cfg, err := config.Load()
	require.NoError(t, err)
	n := New(cfg)
	r := mux.NewRouter()
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("test app"))
	}).Methods("GET")
	n.UseHandler(r)
	return n, cfg
}

func TestJWTClaimsOk(t *testing.T) {
	t.Setenv("PREST_JWT_DEFAULT", "true")
	t.Setenv("PREST_DEBUG", "false")
	t.Setenv("PREST_JWT_KEY", testJWTHS256Key)
	t.Setenv("PREST_JWT_ALGO", "HS256")
	config.Load()
	nd, cfg := appTestWithJwt(t)
	serverd := httptest.NewServer(nd)
	defer serverd.Close()

	req, err := http.NewRequest("GET", serverd.URL, nil)
	require.NoError(t, err)

	getToken := time.Now()
	expireToken := time.Now().Add(time.Minute * 2)

	// TODO: JWT any Algorithm support
	sig, err := jose.NewSigner(
		jose.SigningKey{
			Algorithm: jose.HS256,
			Key:       []byte(cfg.JWTKey)},
		(&jose.SignerOptions{}).WithType("JWT"))
	require.NoError(t, err)

	cl := auth.Claims{
		NotBefore: jwt.NewNumericDate(getToken),
		Expiry:    jwt.NewNumericDate(expireToken),
	}
	bearer, err := jwt.Signed(sig).Claims(cl).Serialize()
	require.NoError(t, err)
	req.Header.Add("authorization", bearer)

	client := http.Client{}
	respd, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, respd.StatusCode)
}

func TestJWTClaimsNotOk(t *testing.T) {
	t.Setenv("PREST_JWT_DEFAULT", "true")
	t.Setenv("PREST_DEBUG", "false")
	t.Setenv("PREST_JWT_KEY", testJWTHS256Key)
	t.Setenv("PREST_JWT_ALGO", "HS256")
	config.Load()
	nd, cfg := appTestWithJwt(t)
	serverd := httptest.NewServer(nd)
	defer serverd.Close()

	req, err := http.NewRequest("GET", serverd.URL, nil)
	require.NoError(t, err)

	getToken := time.Now()
	expireToken := time.Now().Add(-1 * time.Minute)

	// TODO: JWT any Algorithm support
	sig, err := jose.NewSigner(
		jose.SigningKey{
			Algorithm: jose.HS256,
			Key:       []byte(cfg.JWTKey)},
		(&jose.SignerOptions{}).WithType("JWT"))
	require.NoError(t, err)

	cl := auth.Claims{
		NotBefore: jwt.NewNumericDate(getToken),
		Expiry:    jwt.NewNumericDate(expireToken),
	}
	bearer, err := jwt.Signed(sig).Claims(cl).Serialize()
	require.NoError(t, err)

	req.Header.Add("authorization", bearer)

	client := http.Client{}
	respd, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, respd.StatusCode)
}

// todo: Add unit test for other types of keys
func TestJWKSetRSAOk(t *testing.T) {
	t.Setenv("PREST_JWT_DEFAULT", "true")
	t.Setenv("PREST_DEBUG", "false")

	//generate a private key and a JWKS
	raw, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	key, err := jwk.Import(raw)
	require.NoError(t, err)

	jwks_private := jwk.NewSet()
	jwks_private.AddKey(key)

	jwks, err := jwk.PublicSetOf(jwks_private)
	require.NoError(t, err)

	jwkSetJSON, err := json.Marshal(jwks)
	require.NoError(t, err)

	t.Setenv("PREST_JWT_JWKS", string(jwkSetJSON))
	t.Setenv("PREST_JWT_ALGO", "RS256")

	config.Load()
	nd, _ := appTestWithJwt(t)
	serverd := httptest.NewServer(nd)
	defer serverd.Close()

	req, err := http.NewRequest("GET", serverd.URL, nil)
	require.NoError(t, err)

	//generate token with valid signature
	getToken := time.Now()
	expireToken := time.Now().Add(time.Minute * 2)

	sig, err := jose.NewSigner(
		jose.SigningKey{
			Algorithm: jose.RS256,
			Key:       raw},
		(&jose.SignerOptions{}).WithType("JWT"))
	require.NoError(t, err)

	cl := auth.Claims{
		NotBefore: jwt.NewNumericDate(getToken),
		Expiry:    jwt.NewNumericDate(expireToken),
	}
	bearer, err := jwt.Signed(sig).Claims(cl).Serialize()
	require.NoError(t, err)
	req.Header.Add("authorization", bearer)

	//validate signature with JWKS
	client := http.Client{}
	respd, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, respd.StatusCode)
}

func TestJWKSetRSANoKey(t *testing.T) {
	t.Setenv("PREST_JWT_DEFAULT", "true")
	t.Setenv("PREST_DEBUG", "false")

	//generate a private key and a JWKS
	raw, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	key, err := jwk.Import(raw)
	require.NoError(t, err)

	jwks_private := jwk.NewSet()
	jwks_private.AddKey(key)

	jwks, err := jwk.PublicSetOf(jwks_private)
	require.NoError(t, err)

	jwkSetJSON, err := json.Marshal(jwks)
	require.NoError(t, err)

	t.Setenv("PREST_JWT_JWKS", string(jwkSetJSON))
	t.Setenv("PREST_JWT_ALGO", "RS256")

	//Generate wrong key
	raw, err = rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	config.Load()
	nd, _ := appTestWithJwt(t)
	serverd := httptest.NewServer(nd)
	defer serverd.Close()

	req, err := http.NewRequest("GET", serverd.URL, nil)
	require.NoError(t, err)

	//generate token with valid signature
	getToken := time.Now()
	expireToken := time.Now().Add(time.Minute * 2)

	sig, err := jose.NewSigner(
		jose.SigningKey{
			Algorithm: jose.RS256,
			Key:       raw},
		(&jose.SignerOptions{}).WithType("JWT"))
	require.NoError(t, err)

	cl := auth.Claims{
		NotBefore: jwt.NewNumericDate(getToken),
		Expiry:    jwt.NewNumericDate(expireToken),
	}
	bearer, err := jwt.Signed(sig).Claims(cl).Serialize()
	require.NoError(t, err)
	req.Header.Add("authorization", bearer)

	//validate signature with JWKS
	client := http.Client{}
	respd, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, respd.StatusCode)
}

// Regression coverage for GHSA-fj7v-859r-2fm4: when JwtMiddleware is configured
// without verification material it must refuse the request instead of verifying
// against []byte(""). Token content is irrelevant — the empty-key guard runs
// before signature verification.
func TestJWTEmptyKeyRejectsForgedToken(t *testing.T) {
	t.Parallel()

	mw := mustJWTMiddleware(t, "", "", "HS256", nil)

	token := signTestJWT(t, testJWTHS256Key, validClaims())

	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()

	mw.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) {
		t.Fatal("next handler should not be called when the verification key is empty")
	})

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), ErrJWTEmptyKey.Error())
}

// When a JWKS is provided but does not contain the kid from the bearer token,
// the middleware must fail closed. Before the fix the code only flagged this
// case when the rawkey happened to be a string — for the default []byte path it
// silently fell through to verifying with []byte(""), which is the same
// auth-bypass shape as GHSA-fj7v-859r-2fm4.
func TestJWTJWKSWithoutMatchingKidRejected(t *testing.T) {
	t.Parallel()

	// Minimal JWKS containing one RSA key with kid="other".
	raw, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	key, err := jwk.Import(raw)
	require.NoError(t, err)
	require.NoError(t, key.Set(jwk.KeyIDKey, "other"))

	set := jwk.NewSet()
	set.AddKey(key)
	pub, err := jwk.PublicSetOf(set)
	require.NoError(t, err)
	jwksJSON, err := json.Marshal(pub)
	require.NoError(t, err)

	mw := mustJWTMiddleware(t, "", string(jwksJSON), "HS256", nil)

	// Token whose kid does not match anything in the JWKS.
	sig, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.HS256, Key: []byte(testJWTHS256Key)},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "missing"))
	require.NoError(t, err)
	cl := auth.Claims{
		NotBefore: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
		Expiry:    jwt.NewNumericDate(time.Now().Add(time.Minute)),
	}
	forged, err := jwt.Signed(sig).Claims(cl).Serialize()
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+forged)
	rec := httptest.NewRecorder()

	mw.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) {
		t.Fatal("next handler should not be called when the kid is not in the JWKS")
	})

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), ErrJWKSetKeyNotFound.Error())
}

func TestValidate(t *testing.T) {
	type args struct {
		c auth.Claims
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name:    "validate token expiry&not before time",
			args:    args{auth.Claims{NotBefore: jwt.NewNumericDate(time.Now().Add(-1 * time.Hour)), Expiry: jwt.NewNumericDate(time.Now().Add(1 * time.Hour))}},
			wantErr: false,
		},
		{
			name:    "validate token not before time",
			args:    args{auth.Claims{NotBefore: jwt.NewNumericDate(time.Now().Add(1 * time.Hour)), Expiry: jwt.NewNumericDate(time.Now().Add(1 * time.Hour))}},
			wantErr: true,
		},
		{
			name:    "validate token expiry time",
			args:    args{auth.Claims{NotBefore: jwt.NewNumericDate(time.Now().Add(-1 * time.Hour)), Expiry: jwt.NewNumericDate(time.Now().Add(-1 * time.Hour))}},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Validate(tt.args.c); (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// serveForContext runs a GET with token through h and returns the request the
// next handler got, or nil when h answered itself.
func serveForContext(h negroni.Handler, token string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/prest-test/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	var got *http.Request
	h.ServeHTTP(httptest.NewRecorder(), req, func(_ http.ResponseWriter, r *http.Request) { got = r })
	return got
}

// Both middlewares attach the same user: UserInfo.username, else sub.
func TestAuthMiddlewares_AttachVerifiedUser(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		claims map[string]any
		want   string
	}{
		{"username only", map[string]any{"UserInfo": map[string]any{"id": 7, "username": "alice"}}, "alice"},
		{"sub only", map[string]any{"UserInfo": map[string]any{"id": 7}, "sub": "bob"}, "bob"},
		{"username wins over sub", map[string]any{"UserInfo": map[string]any{"id": 7, "username": "alice"}, "sub": "bob"}, "alice"},
		{"neither", map[string]any{"UserInfo": map[string]any{"id": 7}}, ""},
		{"numeric sub", map[string]any{"UserInfo": map[string]any{"id": 7}, "sub": uint64(12345678901234567890)}, "12345678901234567890"},
	}
	for name, h := range map[string]negroni.Handler{
		"AuthMiddleware": AuthMiddleware(AuthSettings{Enabled: true, JWTKey: testJWTHS256Key}),
		"JwtMiddleware":  mustJWTMiddleware(t, testJWTHS256Key, "", "HS256", nil),
	} {
		for _, tt := range tests {
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()

				r := serveForContext(h, signTestJWTWithClaims(t, testJWTHS256Key, tt.claims))
				require.NotNil(t, r, "the token must be accepted")
				require.NotEmpty(t, r.Context().Value(pctx.JWTClaimsKey))
				require.Equal(t, auth.User{ID: 7, Username: tt.want}, r.Context().Value(pctx.UserInfoKey))
			})
		}
	}
}

// Tokens from an external identity provider carry sub and no UserInfo.
func TestJwtMiddleware_JWKSSubjectIsUsername(t *testing.T) {
	t.Parallel()

	raw, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	key, err := jwk.Import(raw.Public())
	require.NoError(t, err)
	jwks := jwk.NewSet()
	require.NoError(t, jwks.AddKey(key))
	jwksJSON, err := json.Marshal(jwks)
	require.NoError(t, err)

	sig, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: raw},
		(&jose.SignerOptions{}).WithType("JWT"),
	)
	require.NoError(t, err)
	token, err := jwt.Signed(sig).Claims(map[string]any{
		"sub": "idp|alice",
		"exp": time.Now().Add(time.Minute).Unix(),
	}).Serialize()
	require.NoError(t, err)

	r := serveForContext(mustJWTMiddleware(t, "", string(jwksJSON), "RS256", nil), token)
	require.NotNil(t, r, "the token must be accepted")
	require.Equal(t, auth.User{Username: "idp|alice"}, r.Context().Value(pctx.UserInfoKey))
}

// The table and script ACLs see the user of a token JwtMiddleware verified.
func TestJwtMiddleware_PerUserRules(t *testing.T) {
	t.Parallel()

	jwtHandler := mustJWTMiddleware(t, testJWTHS256Key, "", "HS256", nil)
	for name, claims := range map[string]map[string]any{
		"username": {"UserInfo": map[string]any{"username": "alice"}},
		"sub":      {"UserInfo": map[string]any{}, "sub": "alice"},
	} {
		token := signTestJWTWithClaims(t, testJWTHS256Key, claims)

		t.Run("table rule by "+name, func(t *testing.T) {
			t.Parallel()

			perms := mockgen.NewMockPermissionsChecker(gomock.NewController(t))
			perms.EXPECT().TablePermissions("prest-test", "public", "test", "read", "alice").Return(false)

			rec := getWithToken(negroni.New(jwtHandler, AccessControl(perms)), "/prest-test/public/test", token)
			require.Equal(t, http.StatusUnauthorized, rec.Code)
		})

		t.Run("script rule by "+name, func(t *testing.T) {
			t.Parallel()

			perms := &capturingScriptPerms{allow: false}
			rec := getWithToken(negroni.New(jwtHandler, ScriptAccessControl(perms)), "/_QUERIES/fulltable/get_all", token)
			require.Equal(t, "alice", perms.userName)
			require.Equal(t, http.StatusUnauthorized, rec.Code)
		})
	}
}

func TestJwtMiddleware_CacheKeyPerUser(t *testing.T) {
	t.Parallel()

	h := mustJWTMiddleware(t, testJWTHS256Key, "", "HS256", nil)
	keyFor := func(sub string) string {
		r := serveForContext(h, signTestJWTWithClaims(t, testJWTHS256Key,
			map[string]any{"UserInfo": map[string]any{}, "sub": sub}))
		require.NotNil(t, r, "the token must be accepted")
		return CacheKey(r)
	}

	require.NotEqual(t, keyFor("alice"), keyFor("bob"))
	require.Equal(t, keyFor("alice"), keyFor("alice"))
}

// legacyRenderFormat is a copy of renderFormat as it was before plan v7, the
// reference the new render path must match byte for byte.
func legacyRenderFormat(w http.ResponseWriter, recorder *httptest.ResponseRecorder, format string) {
	for key := range recorder.Header() {
		w.Header().Set(key, recorder.Header().Get(key))
	}
	byt, _ := io.ReadAll(recorder.Body)
	if recorder.Code >= 400 {
		trimmed := strings.TrimSpace(string(byt))
		if json.Valid([]byte(trimmed)) {
			byt = []byte(trimmed)
		} else {
			m := map[string]string{"error": trimmed}
			byt, _ = json.MarshalIndent(m, "", "\t")
		}
	} else if format == rowsRenderer || format == columnsRenderer {
		byt = renderTable(byt, format == columnsRenderer)
	}
	switch format {
	case "xml":
		xmldata, err := j2x.JsonToXml(byt)
		if err != nil {
			http.Error(w, fmt.Sprintf(ErrXMLBadRequest, err.Error()), http.StatusBadRequest)
			return
		}
		xmlStr := fmt.Sprintf("<objects>%s</objects>", string(xmldata))
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(recorder.Code)
		w.Write([]byte(xmlStr))
	case csvRenderer:
		if recorder.Code < 400 {
			if out, ok := renderCSV(byt); ok {
				w.Header().Set("Content-Type", csvContentType)
				w.WriteHeader(recorder.Code)
				w.Write(out)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(recorder.Code)
		w.Write(byt)
	case msgpackRenderer:
		if packed, ok := renderMsgpack(byt); ok {
			w.Header().Set("Content-Type", msgpackContentType)
			w.WriteHeader(recorder.Code)
			w.Write(packed)
			return
		}
		fallthrough
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(recorder.Code)
		w.Write(byt)
	}
}

// legacyHandlerSet is HandlerSet as it was before plan v7.
func legacyHandlerSet(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	format := r.URL.Query().Get("_renderer")
	recorder := httptest.NewRecorder()
	next(negroni.NewResponseWriter(recorder), r)
	legacyRenderFormat(w, recorder, format)
}

// fakeReserver stands for the body layer's charger: it records the reserve
// HandlerSet takes and releases.
type fakeReserver struct {
	mu       sync.Mutex
	reserved int64
	peak     int64
	releases []int64
}

func (f *fakeReserver) Charge(int64) error { return nil }

func (f *fakeReserver) ReserveAfterBody(n int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reserved += n
	f.peak = max(f.peak, f.reserved)
}

func (f *fakeReserver) ReleaseReserve(keep int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reserved = min(f.reserved, max(keep, 0))
	f.releases = append(f.releases, keep)
}

// discardWriter is a server writer that keeps only the status and a count.
type discardWriter struct {
	header http.Header
	code   int
	n      int
}

func (d *discardWriter) Header() http.Header         { return d.header }
func (d *discardWriter) WriteHeader(code int)        { d.code = code }
func (d *discardWriter) Write(p []byte) (int, error) { d.n += len(p); return len(p), nil }

var allRenderers = []string{"", "xml", msgpackRenderer, csvRenderer, rowsRenderer, columnsRenderer}

type renderShape struct {
	body   []byte
	status int
}

// renderShapes returns the worst-case response shapes of size bytes or less.
func renderShapes(size int) map[string]renderShape {
	nested := strings.Repeat("[", 1000) + strings.Repeat("]", 1000)
	nests := []string{}
	for (len(nests)+1)*(len(nested)+1)+1 <= size {
		nests = append(nests, nested)
	}
	if len(nests) == 0 {
		depth := max((size-2)/2, 1)
		nests = append(nests, strings.Repeat("[", depth)+strings.Repeat("]", depth))
	}
	repeat := func(item string) []byte {
		n := max((size-1)/(len(item)+1), 1)
		return []byte("[" + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + "]")
	}
	return map[string]renderShape{
		"array of 0":                       {jsonArray(size), http.StatusOK},
		"array of {}":                      {repeat(`{}`), http.StatusOK},
		"objects with 1-char keys":         {repeat(`{"a":0}`), http.StatusOK},
		"nested arrays of depth 1000":      {[]byte("[" + strings.Join(nests, ",") + "]"), http.StatusOK},
		"one long string":                  {[]byte(`{"s":"` + strings.Repeat("x", size-8) + `"}`), http.StatusOK},
		"a non-JSON error body with a 500": {bytes.Repeat([]byte("e"), size), http.StatusInternalServerError},
	}
}

// renderAlloc returns the least TotalAlloc, over three runs, of HandlerSet's
// work after a body-carrying handler wrote shape.
func renderAlloc(t *testing.T, shape renderShape, format string) uint64 {
	t.Helper()
	var best uint64 = 1 << 62
	for range 3 {
		var before, after runtime.MemStats
		req := httptest.NewRequest(http.MethodPost, "/?_renderer="+format, nil)
		req = req.WithContext(requestbudget.With(req.Context(), &fakeReserver{}))
		out := &discardWriter{header: http.Header{}}
		HandlerSet().ServeHTTP(out, req, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(shape.status)
			_, _ = w.Write(shape.body)
			runtime.ReadMemStats(&before)
		})
		runtime.ReadMemStats(&after)
		best = min(best, after.TotalAlloc-before.TotalAlloc)
		require.NotZero(t, out.code, "rendered a response")
	}
	return best
}

// The post-handler work of HandlerSet for a body-carrying request allocates
// at most renderReserve for a non-JSON renderer and jsonRenderBound for JSON
// (C21). Runs alone: TotalAlloc is process-wide.
func TestHandlerSetRenderBound(t *testing.T) {
	for name, shape := range renderShapes(renderCap) {
		require.LessOrEqual(t, len(shape.body), renderCap, name)
		for _, format := range allRenderers {
			bound := uint64(renderReserve)
			if format == "" {
				bound = jsonRenderBound
			}
			got := renderAlloc(t, shape, format)
			t.Logf("%-34s %-9q post-handler alloc %9d bytes (bound %d)", name, format, got, bound)
			assert.LessOrEqual(t, got, bound, "%s with renderer %q", name, format)
		}
	}
}

// For responses up to renderCap the body-carrying path renders exactly what
// HandlerSet rendered before plan v7, for every renderer and status; a
// bodiless request takes the old path whatever its size (C21).
func TestHandlerSetSmallResponsesUnchanged(t *testing.T) {
	t.Parallel()

	bodies := map[string][]byte{
		"rows":            []byte(`[{"id":1,"name":"a"},{"id":2,"name":"b"}]`),
		"an object":       []byte(`{"id":1,"tags":["x","y"]}`),
		"a JSON error":    []byte("{\"error\":\"boom\"}\n"),
		"text":            []byte("plain failure text\n"),
		"empty":           nil,
		"near the cap":    jsonArray(renderCap),
		"not an xml root": []byte(`"just a string"`),
	}
	statuses := []int{http.StatusOK, http.StatusBadRequest, http.StatusInternalServerError}
	handler := func(body []byte, status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Handler", "1")
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(status)
			_, _ = w.Write(body)
		}
	}
	serve := func(h func(http.ResponseWriter, *http.Request, http.HandlerFunc), req *http.Request, next http.HandlerFunc) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h(negroni.NewResponseWriter(rec), req, next)
		return rec
	}
	for name, body := range bodies {
		require.LessOrEqual(t, len(body), renderCap)
		for _, status := range statuses {
			for _, format := range allRenderers {
				label := fmt.Sprintf("%s/%d/%q", name, status, format)
				want := serve(legacyHandlerSet, httptest.NewRequest(http.MethodPost, "/?_renderer="+format, nil), handler(body, status))

				charged := httptest.NewRequest(http.MethodPost, "/?_renderer="+format, nil)
				res := &fakeReserver{}
				charged = charged.WithContext(requestbudget.With(charged.Context(), res))
				got := serve(HandlerSet().ServeHTTP, charged, handler(body, status))

				assert.Equal(t, want.Code, got.Code, label)
				assert.Equal(t, want.Header(), got.Header(), label)
				assert.Equal(t, want.Body.String(), got.Body.String(), label)
				assert.Empty(t, got.Header().Get("Prest-Renderer-Fallback"), label)
				if format != "" && format != "json" {
					assert.Equal(t, int64(renderReserve), res.peak, "%s: a non-JSON renderer reserves", label)
				} else {
					assert.Zero(t, res.peak, "%s: JSON takes no reserve", label)
				}
				assert.LessOrEqual(t, res.reserved, int64(got.Body.Len()), "%s: only the output is kept", label)
			}
		}
	}

	t.Run("a bodiless request renders as before, above renderCap too", func(t *testing.T) {
		t.Parallel()
		big := []byte(`[{"a":` + string(jsonArray(4*renderCap)) + `}]`)
		for _, format := range allRenderers {
			for _, body := range [][]byte{big, bodies["rows"], bodies["text"]} {
				want := serve(legacyHandlerSet, httptest.NewRequest(http.MethodGet, "/?_renderer="+format, nil), handler(body, http.StatusOK))
				got := serve(HandlerSet().ServeHTTP, httptest.NewRequest(http.MethodGet, "/?_renderer="+format, nil), handler(body, http.StatusOK))
				assert.Equal(t, want.Code, got.Code, format)
				assert.Equal(t, want.Header(), got.Header(), format)
				assert.Equal(t, want.Body.String(), got.Body.String(), format)
			}
		}
	})

	t.Run("a body-carrying response above renderCap passes through unchanged and is flushed", func(t *testing.T) {
		t.Parallel()
		for _, format := range allRenderers {
			big := jsonArray(renderCap + 1)
			res := &fakeReserver{}
			req := httptest.NewRequest(http.MethodPost, "/?_renderer="+format, nil)
			req = req.WithContext(requestbudget.With(req.Context(), res))
			rec := serve(HandlerSet().ServeHTTP, req, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Handler", "1")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write(big[:100])
				w.(http.Flusher).Flush()
				_, _ = w.Write(big[100:])
				w.(http.Flusher).Flush()
				w.WriteHeader(http.StatusTeapot)
				w.Header().Set("X-Late", "ignored")
			})
			assert.Equal(t, http.StatusInternalServerError, rec.Code, format)
			assert.True(t, rec.Flushed, format)
			assert.Equal(t, "1", rec.Header().Get("X-Handler"), format)
			assert.Empty(t, rec.Header().Get("X-Late"), format)
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"), format)
			assert.True(t, bytes.Equal(big, rec.Body.Bytes()), format)
			if format == "" {
				assert.Empty(t, rec.Header().Get("Prest-Renderer-Fallback"))
			} else {
				assert.Equal(t, "json", rec.Header().Get("Prest-Renderer-Fallback"), format)
			}
			assert.Zero(t, res.reserved, "%s: the reserve is released at the switch", format)
		}
	})

	t.Run("a handler that writes nothing gets an empty 200 JSON response", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req = req.WithContext(requestbudget.With(req.Context(), &fakeReserver{}))
		rec := serve(HandlerSet().ServeHTTP, req, func(http.ResponseWriter, *http.Request) {})
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		assert.Zero(t, rec.Body.Len())
	})

	t.Run("a charger that cannot reserve still renders", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodPost, "/?_renderer=xml", nil)
		req = req.WithContext(requestbudget.With(req.Context(), plainCharger{}))
		rec := serve(HandlerSet().ServeHTTP, req, handler(bodies["rows"], http.StatusOK))
		assert.Equal(t, "application/xml", rec.Header().Get("Content-Type"))
		big := jsonArray(renderCap + 1)
		rec = serve(HandlerSet().ServeHTTP, req, handler(big, http.StatusOK))
		assert.Equal(t, "json", rec.Header().Get("Prest-Renderer-Fallback"))
		assert.True(t, bytes.Equal(big, rec.Body.Bytes()))
	})
}

type plainCharger struct{}

func (plainCharger) Charge(int64) error { return nil }
