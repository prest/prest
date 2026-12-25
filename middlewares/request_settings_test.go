package middlewares

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"
	"go.uber.org/mock/gomock"

	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/cache"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/plugins"
)

// serveRequestSettings runs req through handlers and returns the request
// settings the handler after them saw; ok is false when there were none or the
// request did not get that far.
func serveRequestSettings(t *testing.T, req *http.Request, handlers ...negroni.Handler) (settings pctx.RequestSettings, ok bool) {
	t.Helper()
	n := negroni.New(handlers...)
	n.UseHandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		settings, ok = pctx.RequestSettingsFromContext(r.Context())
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

func TestRequestSettings(t *testing.T) {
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

	settings, ok := serveRequestSettings(t, req, RequestSettings())
	require.True(t, ok)
	require.Len(t, settings, 4)
	require.Equal(t, "POST", settings[pctx.RequestMethodSetting])
	require.Equal(t, "/prest/public/orders", settings[pctx.RequestPathSetting])
	require.JSONEq(t, `{
		"host": "api.example.com",
		"x-tenant": "acme",
		"accept": "application/json, text/csv",
		"x-note": "a<b&c"
	}`, settings[pctx.RequestHeadersSetting])
	require.Contains(t, settings[pctx.RequestHeadersSetting], `"x-note":"a<b&c"`, "values are not HTML-escaped")
	require.NotContains(t, settings[pctx.RequestHeadersSetting], "secret")
	// Without a verified token the claims are an empty object, so SQL can
	// always cast them to json.
	require.Equal(t, "{}", settings[pctx.RequestJWTClaimsSetting])
}

// The claims keep the token's key order and number digits; only whitespace
// is dropped.
func TestRequestSettings_Claims(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/prest/public/orders", nil)
	raw := json.RawMessage(`{ "sub": "42",
		"tenant_id": 12345678901234567890, "UserInfo": {"username": "alice"} }`)
	req = req.WithContext(context.WithValue(req.Context(), pctx.JWTClaimsKey, raw))

	settings, ok := serveRequestSettings(t, req, RequestSettings())
	require.True(t, ok)
	require.Equal(t, `{"sub":"42","tenant_id":12345678901234567890,"UserInfo":{"username":"alice"}}`,
		settings[pctx.RequestJWTClaimsSetting])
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
	require.Equal(t, "/prest-test/public/test", settings[pctx.RequestPathSetting])
	require.Contains(t, settings[pctx.RequestJWTClaimsSetting], `"username":"alice"`)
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
	require.Equal(t, "{}", settings[pctx.RequestJWTClaimsSetting])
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
	require.Equal(t, "GET", settings[pctx.RequestMethodSetting])

	cfg = &config.Prest{AuthEnabled: true, JWTKey: testJWTHS256Key}
	stack = NewQueryStack(cfg, stubScriptPerms{allow: true})
	req = httptest.NewRequest(http.MethodGet, "/_QUERIES/reports/daily", nil)
	req.Header.Set("Authorization", "Bearer "+signTestJWT(t, testJWTHS256Key, validClaims()))
	_, ok = serveRequestSettings(t, req, stack.Handlers()...)
	require.False(t, ok)
}

// tagHandler is a pass-through handler compared by identity.
type tagHandler struct{ name string }

func (*tagHandler) ServeHTTP(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	next(w, r)
}

// The cache reads after the settings middleware when pg.request_settings is
// on, so the reader keys on the settings the SQL sees; with it off, the order
// is unchanged.
func TestCacheAndSettings_Order(t *testing.T) {
	t.Parallel()

	cacheH, mid := &tagHandler{"cache"}, &tagHandler{"mid"}
	off, on := &config.Prest{}, &config.Prest{PGRequestSettings: true}
	isSettings := func(t *testing.T, h negroni.Handler) {
		t.Helper()
		_, ok := serveRequestSettings(t, httptest.NewRequest(http.MethodGet, "/", nil), h)
		require.True(t, ok, "expected the request settings middleware")
	}

	got := cacheAndSettings(off, cacheH, mid)
	require.Len(t, got, 2)
	require.Same(t, cacheH, got[0])
	require.Same(t, mid, got[1])

	got = cacheAndSettings(on, cacheH, mid)
	require.Len(t, got, 3)
	require.Same(t, mid, got[0])
	isSettings(t, got[1])
	require.Same(t, cacheH, got[2])

	// A nil cache (the query stack with the cache disabled) is left out.
	got = cacheAndSettings(off, nil, mid)
	require.Len(t, got, 1)
	require.Same(t, mid, got[0])
	require.Empty(t, cacheAndSettings(off, nil))
	got = cacheAndSettings(on, nil)
	require.Len(t, got, 1)
	isSettings(t, got[0])

	// A plugin middleware runs before the settings, so its changes reach the
	// SQL and the cache key alike.
	t.Run("the cache reads the request as the plugins left it", func(t *testing.T) {
		t.Parallel()

		const path = "/prest/public/test"
		cfg := &config.Prest{
			PGRequestSettings: true,
			Cache: cache.Config{
				Enabled:     true,
				Time:        5,
				StoragePath: t.TempDir(),
				Endpoints:   []cache.Endpoint{{Enabled: true, Endpoint: path, Time: 5}},
			},
		}
		pluginOutput := "1"
		plugin := negroni.HandlerFunc(func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
			r.Header.Set("X-Plugin", pluginOutput)
			next(w, r)
		})
		calls, seenHeaders := 0, ""
		n := negroni.New(cacheAndSettings(cfg, CacheMiddleware(&cfg.Cache, nil), plugin)...)
		n.UseHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			settings, _ := pctx.RequestSettingsFromContext(r.Context())
			seenHeaders = settings[pctx.RequestHeadersSetting]
			cfg.Cache.BuntSet(CacheKey(r), "[]")
			_, _ = w.Write([]byte("[]"))
		})
		get := func() *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			n.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			return rec
		}

		require.Empty(t, get().Header().Get("Cache-Server"))
		require.Contains(t, seenHeaders, `"x-plugin":"1"`)
		require.Equal(t, "prestd", get().Header().Get("Cache-Server"), "same plugin output: hit")
		require.Equal(t, 1, calls)
		pluginOutput = "2"
		require.Empty(t, get().Header().Get("Cache-Server"), "different plugin output: miss")
		require.Equal(t, 2, calls)
	})
}

// cacheDigest runs a GET with the given request ID and X-Tenant through h and
// returns the cache digest and the settings it stored.
func cacheDigest(t *testing.T, h negroni.Handler, requestID, tenant string) (string, pctx.RequestSettings) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	req.Header.Set("X-Request-Id", requestID)
	req.Header.Set("X-Tenant", tenant)
	var (
		digest   string
		settings pctx.RequestSettings
	)
	n := negroni.New(h)
	n.UseHandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		digest, _ = r.Context().Value(cacheDigestKey{}).(string)
		settings, _ = pctx.RequestSettingsFromContext(r.Context())
	})
	n.ServeHTTP(httptest.NewRecorder(), req)
	require.Regexp(t, `^[0-9a-f]{64}$`, digest)
	return digest, settings
}

// Every distinct claims JSON gives a distinct settings digest and so a
// distinct key; the keys still share one file and the entry cap.
func TestSettingsDigestClaimsBounded(t *testing.T) {
	t.Parallel()

	cfg := boundedCache(t)
	for i := range 20 {
		req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
		claims := json.RawMessage(fmt.Sprintf(`{"sub":"s","tenant_id":"t%d"}`, i))
		req = req.WithContext(context.WithValue(req.Context(), pctx.JWTClaimsKey, claims))
		key := ""
		n := negroni.New(requestSettings(""))
		n.UseHandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			key = CacheKey(r)
			cfg.BuntSet(key, `[]`)
		})
		n.ServeHTTP(httptest.NewRecorder(), req)
		require.Contains(t, key, "&__prest_settings=")
	}
	requireBoundedStore(t, cfg)
}

// The SQL sees the request-ID header, but the cache digest leaves it out:
// it differs on every request and would make every request a miss.
func TestRequestSettings_CacheDigestExcludesRequestIDHeader(t *testing.T) {
	t.Parallel()

	// The header name is configured in any case.
	for _, name := range []string{"X-Request-Id", "x-request-id"} {
		t.Run("configured as "+name, func(t *testing.T) {
			t.Parallel()

			h := requestSettings(name)
			first, settings := cacheDigest(t, h, "id-1", "a")
			second, _ := cacheDigest(t, h, "id-2", "a")
			require.Equal(t, first, second, "only the request ID differs")
			require.Contains(t, settings[pctx.RequestHeadersSetting], `"x-request-id":"id-1"`,
				"the SQL still sees the request ID")
			other, _ := cacheDigest(t, h, "id-1", "b")
			require.NotEqual(t, first, other, "X-Tenant differs")
		})
	}

	t.Run("not configured", func(t *testing.T) {
		t.Parallel()

		h := requestSettings("")
		first, _ := cacheDigest(t, h, "id-1", "a")
		second, _ := cacheDigest(t, h, "id-2", "a")
		require.NotEqual(t, first, second, "an unconfigured header is an ordinary header")
		other, _ := cacheDigest(t, h, "id-1", "b")
		require.NotEqual(t, first, other, "X-Tenant differs")
	})
}
