package middlewares

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"
	"go.uber.org/mock/gomock"

	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/cache"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/plugins"
	"github.com/prest/prest/v2/rowbudget"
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

// bodyRoute answers 200 after reading the whole body, or 400 when the read
// fails, like a write handler.
func bodyRoute(w http.ResponseWriter, r *http.Request) {
	if _, err := io.ReadAll(r.Body); err != nil {
		http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// postBody sends a POST whose body is counted; declared < 0 makes it chunked.
func postBody(h http.Handler, size int, declared int64, token string) (*httptest.ResponseRecorder, *countingReader) {
	src := &countingReader{r: strings.NewReader(strings.Repeat("a", size))}
	req := httptest.NewRequest(http.MethodPost, "/prest-test/public/test", src)
	req.ContentLength = declared
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, src
}

// bodyLimitsAfterLogger counts the *bodyLimit layers in stack and reports
// whether the only one sits right after the access log, ahead of HandlerSet.
func bodyLimitsAfterLogger(stack []negroni.Handler) (count int, rightAfterLogger bool) {
	for i, h := range stack {
		if _, ok := h.(*bodyLimit); ok {
			count++
			if i > 0 {
				_, rightAfterLogger = stack[i-1].(*negroni.Logger)
			}
		}
	}
	return count, rightAfterLogger
}

// Every stack has exactly one body layer, between the access log and
// HandlerSet, so it wraps the real response write (S78).
func TestBaseStackOneBodyLimit(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{
		HTTPAllowedHosts: []string{"api.example.com"},
		CORSAllowOrigin:  []string{"*"},
		ExposeConf:       config.ExposeConf{Enabled: true},
	}
	stacks := map[string][]negroni.Handler{
		"New":                      New(cfg).Handlers(),
		"New with a request ID":    New(&config.Prest{HTTPRequestIDHeader: "X-Request-Id"}).Handlers(),
		"BaseStack":                BaseStack(30),
		"baseStack with a request": baseStack(30, "X-Request-Id"),
	}
	for name, stack := range stacks {
		count, placed := bodyLimitsAfterLogger(stack)
		assert.Equal(t, 1, count, name)
		assert.True(t, placed, "%s: the body layer follows the access log, ahead of HandlerSet", name)
	}

	plain := BaseStack(30)
	require.Len(t, plain, 5, "Recovery, Logger, BodyLimit, HandlerSet, SetTimeoutToContext")
	assert.IsType(t, &negroni.Recovery{}, plain[0])
	assert.IsType(t, &negroni.Logger{}, plain[1])
	assert.IsType(t, &bodyLimit{}, plain[2])
	assert.IsType(t, negroni.HandlerFunc(nil), plain[3])
	assert.IsType(t, negroni.HandlerFunc(nil), plain[4])

	bl := newBodyLimit(1, 1, time.Second)
	injected := baseStack(30, "", bl)
	assert.Same(t, bl, injected[2], "an injected body layer is used as is")
}

func TestNewMountsBodyLimit(t *testing.T) {
	t.Parallel()

	const maxBody = 64
	jwtConfig := func() *config.Prest {
		return &config.Prest{
			EnableDefaultJWT: true,
			JWTKey:           testJWTHS256Key,
			JWTAlgo:          "HS256",
			HTTPMaxBodyBytes: maxBody,
		}
	}
	// HandlerSet re-renders error bodies, trimming the trailing newline.
	limitMsg := `{"error":"request body exceeds the limit of 64 bytes"}`

	t.Run("an oversize chunked body without a token is rejected unread by JWT", func(t *testing.T) {
		t.Parallel()
		app := New(jwtConfig())
		app.UseHandlerFunc(bodyRoute)

		rec, src := postBody(app, maxBody+1, -1, "")

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Zero(t, src.calls.Load(), "auth answers before the body is read")
	})

	t.Run("an oversize chunked body with a valid token gets 413", func(t *testing.T) {
		t.Parallel()
		app := New(jwtConfig())
		app.UseHandlerFunc(bodyRoute)
		token := signTestJWTWithClaims(t, testJWTHS256Key, map[string]any{"UserInfo": map[string]any{}})

		rec, _ := postBody(app, maxBody+1, -1, token)

		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.JSONEq(t, limitMsg, rec.Body.String())
		assert.Equal(t, "close", rec.Header().Get("Connection"))
	})

	t.Run("a declared oversize body without a token gets 413 unread", func(t *testing.T) {
		t.Parallel()
		app := New(jwtConfig())
		app.UseHandlerFunc(bodyRoute)

		rec, src := postBody(app, maxBody+1, maxBody+1, "")

		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.JSONEq(t, limitMsg, rec.Body.String())
		assert.Zero(t, src.calls.Load())
	})

	t.Run("a declared oversize body to a disallowed host gets 413 unread", func(t *testing.T) {
		t.Parallel()
		cfg := jwtConfig()
		cfg.HTTPAllowedHosts = []string{"api.example.com"}
		app := New(cfg)
		app.UseHandlerFunc(bodyRoute)

		// The body layer now sits ahead of AllowedHosts, so a declared
		// length over the cap is refused first (plan v7, R1 row 8).
		rec, src := postBody(app, maxBody+1, maxBody+1, "")

		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.JSONEq(t, limitMsg, rec.Body.String())
		assert.Zero(t, src.calls.Load())
	})

	t.Run("a chunked oversize body to a disallowed host is answered by the host check unread", func(t *testing.T) {
		t.Parallel()
		cfg := jwtConfig()
		cfg.HTTPAllowedHosts = []string{"api.example.com"}
		app := New(cfg)
		app.UseHandlerFunc(bodyRoute)

		// Buffering is lazy: the host refusal still comes first.
		rec, src := postBody(app, maxBody+1, -1, "")

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Zero(t, src.calls.Load())
	})

	t.Run("guard's prefix read triggers the buffer and gets 413", func(t *testing.T) {
		t.Parallel()
		cfg := &config.Prest{HTTPMaxBodyBytes: maxBody}
		cfg.Guard.Enabled = true
		cfg.Guard.PenetrationDetection = true
		cfg.Guard.CacheFailOpen = true
		cfg.Guard.CachePrefix = "prest_guard"
		cfg.Guard.MaxBodyBytes = 8192
		app := New(cfg)
		app.UseHandlerFunc(bodyRoute)

		rec, src := postBody(app, maxBody+1, -1, "")

		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.JSONEq(t, limitMsg, rec.Body.String())
		assert.Positive(t, src.calls.Load())
	})

	t.Run("an empty config applies the 10 MiB default", func(t *testing.T) {
		t.Parallel()
		app := New(&config.Prest{})
		app.UseHandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

		rec, src := postBody(app, 0, config.DefaultHTTPMaxBodyBytes+1, "")
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.JSONEq(t, `{"error":"request body exceeds the limit of 10485760 bytes"}`, rec.Body.String())
		assert.Zero(t, src.calls.Load())

		rec, _ = postBody(app, 0, config.DefaultHTTPMaxBodyBytes, "")
		assert.Equal(t, http.StatusOK, rec.Code)
	})
}

// Browsers may read the truncation flag and the next link cross-origin, with or without a
// configured request ID header.
func TestExposedHeadersListTheTruncationFlag(t *testing.T) {
	t.Parallel()

	require.Equal(t, []string{rowbudget.TruncatedHeader, "Link"}, exposedHeaders(&config.Prest{}))
	require.Equal(t, []string{rowbudget.TruncatedHeader, "Link", "X-Request-Id"},
		exposedHeaders(&config.Prest{HTTPRequestIDHeader: "X-Request-Id"}))

	for _, requestID := range []string{"", "X-Request-Id"} {
		app := New(&config.Prest{CORSAllowOrigin: []string{"https://example.com"}, HTTPRequestIDHeader: requestID, Debug: true})
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Origin", "https://example.com")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		require.Contains(t, rec.Header().Get("Access-Control-Expose-Headers"), rowbudget.TruncatedHeader, requestID)
	}
}
