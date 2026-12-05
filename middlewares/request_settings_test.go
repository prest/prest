package middlewares

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/cache"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/plugins"
)

// serveRequestSettings runs req through handlers and returns the request
// settings the handler after them saw; ok is false when there were none or the
// request did not get that far.
func serveRequestSettings(t *testing.T, req *http.Request, handlers ...negroni.Handler) (settings adapters.RequestSettings, ok bool) {
	t.Helper()
	n := negroni.New(handlers...)
	n.UseHandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		settings, ok = adapters.RequestSettingsFromContext(r.Context())
	})
	n.ServeHTTP(httptest.NewRecorder(), req)
	return settings, ok
}

// signTestJWTWithClaims signs the pREST claims plus extra claims an identity
// provider would add, such as role or tenant.
func signTestJWTWithClaims(t *testing.T, key string, extra map[string]any) string {
	t.Helper()
	sig, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.HS256, Key: []byte(key)},
		(&jose.SignerOptions{}).WithType("JWT"),
	)
	require.NoError(t, err)
	token, err := jwt.Signed(sig).Claims(validClaims()).Claims(extra).Serialize()
	require.NoError(t, err)
	return token
}

func TestRequestSettingsMiddleware(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodPost, "http://api.example.com/prest/public/orders?_returning=*", nil)
	req.Header.Set("X-Tenant", "acme")
	req.Header.Add("Accept", "application/json")
	req.Header.Add("Accept", "text/csv")
	req.Header.Set("X-Note", "a<b&c")
	// Credentials never reach SQL; the verified claims stand in for the token.
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("Proxy-Authorization", "Basic c2VjcmV0")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("X-Api-Key", "secret-key")

	settings, ok := serveRequestSettings(t, req, RequestSettingsMiddleware())
	require.True(t, ok)
	require.Len(t, settings, 4)
	require.Equal(t, "POST", settings[adapters.RequestMethodSetting])
	require.Equal(t, "/prest/public/orders", settings[adapters.RequestPathSetting])
	require.JSONEq(t, `{
		"host": "api.example.com",
		"x-tenant": "acme",
		"accept": "application/json, text/csv",
		"x-note": "a<b&c"
	}`, settings[adapters.RequestHeadersSetting])
	require.Contains(t, settings[adapters.RequestHeadersSetting], `"x-note":"a<b&c"`, "values are not HTML-escaped")
	require.NotContains(t, settings[adapters.RequestHeadersSetting], "secret")
	// Without a verified token the claims are an empty object, so SQL can
	// always cast them to json.
	require.Equal(t, "{}", settings[adapters.RequestJWTClaimsSetting])
}

// The claims keep the token's key order and number digits; only whitespace
// is dropped.
func TestRequestSettingsMiddleware_Claims(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/prest/public/orders", nil)
	raw := json.RawMessage(`{ "sub": "42",
		"tenant_id": 12345678901234567890, "UserInfo": {"username": "alice"} }`)
	req = req.WithContext(context.WithValue(req.Context(), pctx.JWTClaimsKey, raw))

	settings, ok := serveRequestSettings(t, req, RequestSettingsMiddleware())
	require.True(t, ok)
	require.Equal(t, `{"sub":"42","tenant_id":12345678901234567890,"UserInfo":{"username":"alice"}}`,
		settings[adapters.RequestJWTClaimsSetting])
}

func TestJWTClaimsJSON_Unusable(t *testing.T) {
	t.Parallel()

	for name, value := range map[string]any{
		"absent":         nil,
		"wrong type":     `{"sub":"42"}`,
		"empty":          json.RawMessage(``),
		"not an object":  json.RawMessage(`["sub"]`),
		"invalid JSON":   json.RawMessage(`{"sub":`),
		"invalid UTF-8":  json.RawMessage("{\"sub\":\"\xff\"}"),
		"literal null":   json.RawMessage(`null`),
		"string payload": json.RawMessage(`"sub"`),
	} {
		ctx := context.WithValue(context.Background(), pctx.JWTClaimsKey, value)
		require.Equal(t, "{}", jwtClaimsJSON(ctx), name)
	}
}

// Both middlewares that verify a bearer token keep its claims for the request
// settings, including the ones pREST itself does not read.
func TestAuthMiddlewares_StoreVerifiedClaims(t *testing.T) {
	t.Parallel()

	jwtMiddleware, err := JwtMiddleware(testJWTHS256Key, "", "HS256", nil)
	require.NoError(t, err)
	for name, h := range map[string]negroni.Handler{
		"AuthMiddleware": AuthMiddleware(AuthSettings{Enabled: true, JWTKey: testJWTHS256Key}),
		"JwtMiddleware":  jwtMiddleware,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			token := signTestJWTWithClaims(t, testJWTHS256Key, map[string]any{"role": "editor", "tenant": "acme"})
			req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
			req.Header.Set("Authorization", "Bearer "+token)

			var raw json.RawMessage
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req, func(_ http.ResponseWriter, r *http.Request) {
				raw, _ = r.Context().Value(pctx.JWTClaimsKey).(json.RawMessage)
			})
			require.Equal(t, http.StatusOK, rec.Code)

			var claims struct {
				Role     string
				Tenant   string
				UserInfo struct{ Username string }
			}
			require.NoError(t, json.Unmarshal(raw, &claims))
			require.Equal(t, "editor", claims.Role)
			require.Equal(t, "acme", claims.Tenant)
			require.Equal(t, "alice", claims.UserInfo.Username)
		})
	}
}

// With pg.request_settings on, the CRUD stack ends with the settings
// middleware, which sees the claims the auth middleware verified.
func TestNewCRUDStack_RequestSettings(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	adapter := mockgen.NewMockAdapter(ctrl)
	adapter.EXPECT().TablePermissions("prest-test", "public", "test", "read", "alice").Return(true)

	cfg := &config.Prest{
		Adapter:           adapter,
		AuthEnabled:       true,
		JWTKey:            testJWTHS256Key,
		JWTAlgo:           "HS256",
		Cache:             cache.Config{Enabled: false},
		PGRequestSettings: true,
	}
	stack := NewCRUDStack(cfg, plugins.New(cfg))
	require.Len(t, stack.Handlers(), 6)

	req := httptest.NewRequest(http.MethodGet, "/prest-test/public/test", nil)
	req.Header.Set("Authorization", "Bearer "+signTestJWT(t, testJWTHS256Key, validClaims()))

	settings, ok := serveRequestSettings(t, req, stack.Handlers()...)
	require.True(t, ok)
	require.Equal(t, "/prest-test/public/test", settings[adapters.RequestPathSetting])
	require.Contains(t, settings[adapters.RequestJWTClaimsSetting], `"username":"alice"`)
}

func TestNewCRUDStackWithPerms_RequestSettings(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", "test", "read", "").Return(true)

	cfg := &config.Prest{
		JWTAlgo:           "HS256",
		Cache:             cache.Config{Enabled: false},
		PGRequestSettings: true,
	}
	stack := NewCRUDStackWithPerms(cfg, plugins.New(cfg), perms)
	require.Len(t, stack.Handlers(), 6)

	req := httptest.NewRequest(http.MethodGet, "/prest-test/public/test", nil)
	settings, ok := serveRequestSettings(t, req, stack.Handlers()...)
	require.True(t, ok)
	require.Equal(t, "{}", settings[adapters.RequestJWTClaimsSetting])
}

// The /_QUERIES stack gets the settings middleware even when it has no auth
// or ACL layer, and only when pg.request_settings is on.
func TestNewQueryStack_RequestSettings(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{PGRequestSettings: true}
	stack := NewQueryStack(cfg, stubScriptPerms{allow: true})
	require.Len(t, stack.Handlers(), 1)

	req := httptest.NewRequest(http.MethodGet, "/_QUERIES/reports/daily", nil)
	settings, ok := serveRequestSettings(t, req, stack.Handlers()...)
	require.True(t, ok)
	require.Equal(t, "GET", settings[adapters.RequestMethodSetting])

	cfg = &config.Prest{AuthEnabled: true, JWTKey: testJWTHS256Key}
	stack = NewQueryStack(cfg, stubScriptPerms{allow: true})
	req = httptest.NewRequest(http.MethodGet, "/_QUERIES/reports/daily", nil)
	req.Header.Set("Authorization", "Bearer "+signTestJWT(t, testJWTHS256Key, validClaims()))
	_, ok = serveRequestSettings(t, req, stack.Handlers()...)
	require.False(t, ok)
}
