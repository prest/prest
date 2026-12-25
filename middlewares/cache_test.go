package middlewares

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/buntdb"
	"github.com/urfave/negroni/v3"

	"github.com/prest/prest/v2/cache"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/controllers/auth"
)

func TestCacheMiddleware_Disabled(t *testing.T) {
	t.Parallel()

	cfg := &cache.Config{Enabled: false}
	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	rec, called := serveMiddleware(CacheMiddleware(cfg, nil), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestCacheMiddleware_NonGETPassesThrough(t *testing.T) {
	t.Parallel()

	cfg := &cache.Config{Enabled: true}
	req := httptest.NewRequest(http.MethodPost, "/prest/public/test", nil)
	rec, called := serveMiddleware(CacheMiddleware(cfg, nil), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestCacheMiddleware_WhitelistedURL(t *testing.T) {
	t.Parallel()

	cfg := &cache.Config{Enabled: true}
	req := httptest.NewRequest(http.MethodGet, "/auth", nil)
	rec, called := serveMiddleware(CacheMiddleware(cfg, []string{`\/auth`}), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestCacheMiddleware_NoEndpointRule(t *testing.T) {
	t.Parallel()

	cfg := &cache.Config{
		Enabled: true,
		Endpoints: []cache.Endpoint{
			{Enabled: true, Endpoint: "/other", Time: 5},
		},
	}
	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	rec, called := serveMiddleware(CacheMiddleware(cfg, nil), req)

	require.True(t, called)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestCacheMiddleware_MatchURLError(t *testing.T) {
	t.Parallel()

	cfg := &cache.Config{Enabled: true}
	req := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	rec, called := serveMiddleware(CacheMiddleware(cfg, []string{"[invalid"}), req)

	require.False(t, called)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestCacheMiddleware_CacheLookup(t *testing.T) {
	t.Parallel()

	const path = "/prest/public/test"
	newCfg := func(t *testing.T) *cache.Config {
		t.Helper()
		return &cache.Config{
			Enabled:     true,
			Time:        5,
			StoragePath: t.TempDir(),
			Endpoints: []cache.Endpoint{
				{Enabled: true, Endpoint: path, Time: 5},
			},
		}
	}

	t.Run("hit", func(t *testing.T) {
		cfg := newCfg(t)
		req := httptest.NewRequest(http.MethodGet, path, nil)
		cfg.BuntSet(CacheKey(req), `[{"cached":true}]`)

		rec, called := serveMiddleware(CacheMiddleware(cfg, nil), req)

		require.False(t, called)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "prestd", rec.Header().Get("Cache-Server"))
		require.JSONEq(t, `[{"cached":true}]`, rec.Body.String())
	})

	t.Run("miss", func(t *testing.T) {
		cfg := newCfg(t)

		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec, called := serveMiddleware(CacheMiddleware(cfg, nil), req)

		require.True(t, called)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("Cache-Server"))
	})

	// A cache entry populated under one user's identity must not be served to
	// a different user hitting the identical URL: FieldsPermissions can differ
	// per user, and the handler that would recompute it never runs on a hit.
	t.Run("does not leak across users on the same URL", func(t *testing.T) {
		cfg := newCfg(t)
		userAReq := httptest.NewRequest(http.MethodGet, path, nil)
		userAReq = userAReq.WithContext(withUser(userAReq.Context(), auth.User{Username: "alice"}))
		cfg.BuntSet(CacheKey(userAReq), `[{"ssn":"redacted-for-alice-only"}]`)

		userBReq := httptest.NewRequest(http.MethodGet, path, nil)
		userBReq = userBReq.WithContext(withUser(userBReq.Context(), auth.User{Username: "bob"}))
		rec, called := serveMiddleware(CacheMiddleware(cfg, nil), userBReq)

		require.True(t, called, "bob must recompute the response, not receive alice's cached one")
		require.Empty(t, rec.Header().Get("Cache-Server"))
	})
}

// boundedCache is an enabled cache on a temp dir that holds at most five
// entries; its store is closed when the test ends.
func boundedCache(t *testing.T) *cache.Config {
	t.Helper()
	cfg := &cache.Config{
		Enabled:     true,
		Time:        5,
		StoragePath: t.TempDir(),
		SufixFile:   ".cache.prestd.db",
		MaxEntries:  5,
	}
	t.Cleanup(func() { _ = cfg.Close() })
	return cfg
}

// requireBoundedStore asserts that the storage dir holds only the fixed-name
// store file and the store holds at most five entries.
func requireBoundedStore(t *testing.T, cfg *cache.Config) {
	t.Helper()
	entries, err := os.ReadDir(cfg.StoragePath)
	require.NoError(t, err)
	var files []string
	for _, e := range entries {
		files = append(files, e.Name())
	}
	require.Equal(t, []string{"prestd" + cfg.SufixFile}, files)

	db, err := cfg.BuntConnect("")
	require.NoError(t, err)
	n := 0
	require.NoError(t, db.View(func(tx *buntdb.Tx) error {
		return tx.Ascend("", func(string, string) bool { n++; return true })
	}))
	require.Positive(t, n)
	require.LessOrEqual(t, n, 5)
}

// Every distinct URL is a distinct key, but the keys share one file and the
// entry cap.
func TestCacheKeyBoundedStore(t *testing.T) {
	t.Parallel()

	cfg := boundedCache(t)
	for i := range 20 {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/prest/public/test?_page_size=%d", i), nil)
		cfg.BuntSet(CacheKey(req), `[]`)
	}
	requireBoundedStore(t, cfg)
}

// Anonymous GETs (no user in the context) go through the middleware read and
// the handler's write; they stay inside the bound too.
func TestCacheAnonymousBounded(t *testing.T) {
	t.Parallel()

	cfg := boundedCache(t)
	h := CacheMiddleware(cfg, nil)
	for i := range 20 {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/prest/public/test?anon=%d", i), nil)
		called := false
		h.ServeHTTP(httptest.NewRecorder(), req, func(w http.ResponseWriter, r *http.Request) {
			called = true
			cfg.BuntSet(CacheKey(r), `[{"anon":true}]`)
		})
		require.True(t, called, "a distinct URL is a miss")
	}
	requireBoundedStore(t, cfg)
}

// Whitelisted URLs skip the cache read, but the handler still writes; those
// writes are bounded as well.
func TestCacheWhitelistWriteBounded(t *testing.T) {
	t.Parallel()

	cfg := boundedCache(t)
	h := CacheMiddleware(cfg, []string{`^/prest/public/test`})
	for i := range 20 {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/prest/public/test?w=%d", i), nil)
		called := false
		h.ServeHTTP(httptest.NewRecorder(), req, func(w http.ResponseWriter, r *http.Request) {
			called = true
			cfg.BuntSet(CacheKey(r), `[]`)
		})
		require.True(t, called)
	}
	requireBoundedStore(t, cfg)
}

// A whitelisted URL skips the cache read, so its handler writes the same key
// on every request. With distinct 10 KiB bodies, 50 requests leave the store
// file the size it had after the first (S45).
func TestCacheWhitelistRewriteFileFlat(t *testing.T) {
	t.Parallel()

	cfg := boundedCache(t)
	h := CacheMiddleware(cfg, []string{`^/prest/public/test`})
	file := filepath.Join(cfg.StoragePath, "prestd"+cfg.SufixFile)
	var first int64
	for i := range 50 {
		body := fmt.Sprintf(`[{"i":%d,"pad":"%s"}]`, i, strings.Repeat("x", 10*1024))
		req := httptest.NewRequest(http.MethodGet, "/prest/public/test?same=1", nil)
		h.ServeHTTP(httptest.NewRecorder(), req, func(_ http.ResponseWriter, r *http.Request) {
			cfg.BuntSet(CacheKey(r), body)
		})
		info, err := os.Stat(file)
		require.NoError(t, err)
		if i == 0 {
			first = info.Size()
		}
		require.Equal(t, first, info.Size(), "request %d grew the store file", i)
	}
}

// settingsInput is what a request carries into its settings: the verified
// claims and the headers, in the order they are added.
type settingsInput struct {
	claims  string
	headers [][2]string
}

// cacheKeyBuilders build the cache key of a GET by user "s" carrying in, once
// with the settings put in the context directly (no digest there, so CacheKey
// digests the settings itself) and once through the settings middleware,
// which stores the digest.
func cacheKeyBuilders() map[string]func(t *testing.T, in settingsInput) string {
	const path = "/prest/public/test"
	return map[string]func(t *testing.T, in settingsInput) string{
		"fallback: settings in the context, no digest": func(t *testing.T, in settingsInput) string {
			t.Helper()
			headers := map[string]string{}
			for _, h := range in.headers {
				headers[strings.ToLower(h[0])] = h[1]
			}
			headersJSON, err := json.Marshal(headers)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, path, nil)
			ctx := withUser(req.Context(), auth.User{Username: "s"})
			ctx = pctx.WithRequestSettings(ctx, pctx.RequestSettings{
				pctx.RequestMethodSetting:    http.MethodGet,
				pctx.RequestPathSetting:      path,
				pctx.RequestHeadersSetting:   string(headersJSON),
				pctx.RequestJWTClaimsSetting: in.claims,
			})
			return CacheKey(req.WithContext(ctx))
		},
		"digest in the context: through requestSettings": func(t *testing.T, in settingsInput) string {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			for _, h := range in.headers {
				req.Header.Add(h[0], h[1])
			}
			ctx := withUser(req.Context(), auth.User{Username: "s"})
			ctx = context.WithValue(ctx, pctx.JWTClaimsKey, json.RawMessage(in.claims))
			key := ""
			n := negroni.New(requestSettings(""))
			n.UseHandlerFunc(func(_ http.ResponseWriter, r *http.Request) { key = CacheKey(r) })
			n.ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx))
			require.NotEmpty(t, key)
			return key
		},
	}
}

// The SQL of a request sees its settings, so two requests by one user on one
// URL whose settings differ must not share a cached response.
func TestCacheKey_RequestSettings(t *testing.T) {
	t.Parallel()

	tenantA := [][2]string{{"X-Tenant", "a"}}
	for name, key := range cacheKeyBuilders() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			base := key(t, settingsInput{claims: `{"sub":"s","tenant_id":"t1"}`, headers: tenantA})
			require.Equal(t, base, key(t, settingsInput{claims: `{"sub":"s","tenant_id":"t1"}`, headers: tenantA}),
				"equal settings built separately share the key")
			require.NotEqual(t, base, key(t, settingsInput{claims: `{"sub":"s","tenant_id":"t2"}`, headers: tenantA}),
				"claims differing only in tenant_id")
			require.NotEqual(t,
				key(t, settingsInput{claims: `{"tenant_id":"t1"}`, headers: tenantA}),
				key(t, settingsInput{claims: `{"tenant_id":"t2"}`, headers: tenantA}),
				"claims with neither username nor sub")
			require.NotEqual(t, base, key(t, settingsInput{claims: `{"sub":"s","tenant_id":"t1"}`, headers: [][2]string{{"X-Tenant", "b"}}}),
				"headers differing only in X-Tenant")
		})
	}

	t.Run("digest in the context: header order and credential headers", func(t *testing.T) {
		t.Parallel()

		key := cacheKeyBuilders()["digest in the context: through requestSettings"]
		const claims = `{"sub":"s","tenant_id":"t1"}`
		base := key(t, settingsInput{claims: claims, headers: [][2]string{{"X-Tenant", "a"}, {"Accept", "text/csv"}}})
		require.Equal(t, base, key(t, settingsInput{claims: claims, headers: [][2]string{{"Accept", "text/csv"}, {"X-Tenant", "a"}}}),
			"the order headers arrive in does not matter")
		require.Equal(t, base, key(t, settingsInput{claims: claims, headers: [][2]string{
			{"X-Tenant", "a"}, {"Accept", "text/csv"}, {"Authorization", "Bearer other"},
		}}), "credential headers never reach the settings, so equal claims share the key")
	})
}

// With no settings the key is exactly what it was before settings were keyed;
// with settings it gains a fixed-length digest suffix.
func TestCacheKey_WithoutSettingsUnchanged(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/prest/public/test?_page=2", nil)
	req = req.WithContext(withUser(req.Context(), auth.User{Username: "alice"}))
	sum := sha256.Sum256([]byte("alice"))
	want := "/prest/public/test?_page=2" + "?__prest_user=" + hex.EncodeToString(sum[:])
	require.Equal(t, want, CacheKey(req))

	withSettings := req.WithContext(pctx.WithRequestSettings(req.Context(),
		pctx.RequestSettings{pctx.RequestMethodSetting: http.MethodGet}))
	key := CacheKey(withSettings)
	require.True(t, strings.HasPrefix(key, want+"&__prest_settings="), key)
	require.Regexp(t, `^[0-9a-f]{64}$`, strings.TrimPrefix(key, want+"&__prest_settings="))
}

// TestCacheKey_rawQueryCannotForgeSettings: Go keeps an unescaped "?" in
// RawQuery, so an attacker can echo a victim's whole key suffix in the URL.
// The digests are fixed-length and appended after the URL, so the forged key
// is always longer than the victim's.
func TestCacheKey_rawQueryCannotForgeSettings(t *testing.T) {
	t.Parallel()

	const path = "/prest/public/test"
	keyFor := func(target, tenant string) string {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		ctx := withUser(req.Context(), auth.User{Username: "s"})
		ctx = pctx.WithRequestSettings(ctx, pctx.RequestSettings{
			pctx.RequestJWTClaimsSetting: `{"sub":"s","tenant_id":"` + tenant + `"}`,
		})
		return CacheKey(req.WithContext(ctx))
	}
	victimKey := keyFor(path, "victim")
	attackerKey := keyFor(victimKey, "attacker")

	require.True(t, strings.HasPrefix(attackerKey, victimKey))
	require.NotEqual(t, victimKey, attackerKey)
}

// TestCacheKey_rawQueryCannotForgeIdentity guards against key collisions via
// RawQuery: Go preserves an unescaped "?" in it, so URL.String() can echo the
// literal "__prest_user=<name>" suffix pREST itself appends. The identity
// suffix must be a digest of the authenticated username, not the raw value,
// so embedding another user's name in RawQuery can't reproduce their key.
func TestCacheKey_rawQueryCannotForgeIdentity(t *testing.T) {
	t.Parallel()

	victimReq := httptest.NewRequest(http.MethodGet, "/prest/public/test", nil)
	victimReq = victimReq.WithContext(withUser(victimReq.Context(), auth.User{Username: "admin"}))
	victimKey := CacheKey(victimReq)

	// Reuse the production digest mechanism to pin down what the suffix must
	// actually contain, not just that two keys differ.
	sum := sha256.Sum256([]byte("admin"))
	adminDigest := hex.EncodeToString(sum[:])
	require.Contains(t, victimKey, adminDigest)

	forgedPath := "/prest/public/test?__prest_user=admin"
	attackerReq := httptest.NewRequest(http.MethodGet, forgedPath, nil)
	attackerReq = attackerReq.WithContext(withUser(attackerReq.Context(), auth.User{Username: "eve"}))
	attackerKey := CacheKey(attackerReq)

	require.NotEqual(t, victimKey, attackerKey)
	require.NotContains(t, attackerKey, adminDigest,
		"attacker's key must not carry the victim's identity digest despite echoing their username in RawQuery")
}
