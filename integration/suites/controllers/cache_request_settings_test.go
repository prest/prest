package controllers_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// The cache-settings service has cache, JWT auth and pg.request_settings on,
// so SQL (and so RLS) sees each request's claims and headers. A cached
// response must therefore never be served to a request whose claims or
// headers differ. Every test sends a unique X-Test-Run header on all of its
// requests (headers are part of the cache key) so reruns against a live
// container never meet stale entries.

const (
	cacheTenantView    = "/prest-test/public/request_settings_tenant_view"
	cacheSettingsView  = "/prest-test/public/request_settings_view"
	cacheTenantScript  = "/_QUERIES/request/tenant"
	cacheSettingsQuery = "/_QUERIES/request/settings"
)

type cacheResponse struct {
	status int
	cached bool // Cache-Server: prestd marks a cache hit
	body   []byte
}

// cacheGet sends a GET and reports status, body and whether the cache served it.
func cacheGet(t *testing.T, url string, headers map[string]string) cacheResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("X-Application", "prest")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return cacheResponse{
		status: resp.StatusCode,
		cached: resp.Header.Get("Cache-Server") == "prestd",
		body:   body,
	}
}

// cacheHeaders builds the request headers: bearer token (optional), the
// per-test nonce, and any extras.
func cacheHeaders(t *testing.T, token string, extra map[string]string) map[string]string {
	t.Helper()
	h := map[string]string{"X-Test-Run": t.Name() + time.Now().Format(time.RFC3339Nano)}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

func cacheRows(t *testing.T, r cacheResponse) []map[string]any {
	t.Helper()
	require.Equal(t, http.StatusOK, r.status, "body: %s", r.body)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(r.body, &rows), "body: %s", r.body)
	return rows
}

// onlyTenant asserts every row carries tenant_id want, and there is at least one.
func onlyTenant(t *testing.T, r cacheResponse, want string) {
	t.Helper()
	rows := cacheRows(t, r)
	require.NotEmpty(t, rows)
	for _, row := range rows {
		require.Equal(t, want, row["tenant_id"], "body: %s", r.body)
	}
}

func claimsIsolation(t *testing.T, path string, claims1, claims2 map[string]any) {
	base := helpers.CacheRequestSettingsServerURL(t)
	tok1 := helpers.SignToken(t, claims1)
	tok2 := helpers.SignToken(t, claims2)
	nonce := cacheHeaders(t, "", nil)["X-Test-Run"]
	h := func(tok string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + tok, "X-Test-Run": nonce}
	}

	// t1 first request: only t1 rows, computed by the database (miss).
	first := cacheGet(t, base+path, h(tok1))
	onlyTenant(t, first, "t1")
	require.False(t, first.cached, "first request must be a miss")

	// t1 again: same token, same body, served from the cache (hit).
	again := cacheGet(t, base+path, h(tok1))
	require.True(t, again.cached, "repeat for the same claims must be a hit")
	require.JSONEq(t, string(first.body), string(again.body))

	// t2 on the same URL: must not get t1's cached rows (miss, t2 rows).
	other := cacheGet(t, base+path, h(tok2))
	onlyTenant(t, other, "t2")
	require.False(t, other.cached, "different claims must not hit t1's entry")
}

// Claims differ only in tenant_id, with the same sub: tenant t2 must never
// receive tenant t1's cached rows.
func TestCacheRequestSettings_ClaimsIsolateTenantsCRUD(t *testing.T) {
	t.Parallel()
	claimsIsolation(t, cacheTenantView,
		map[string]any{"sub": "shared", "tenant_id": "t1"},
		map[string]any{"sub": "shared", "tenant_id": "t2"})
}

// Same as above for tokens with no sub or username (empty identity): the key
// must still tell the claim sets apart.
func TestCacheRequestSettings_ClaimsIsolateTenantsNoIdentity(t *testing.T) {
	t.Parallel()
	claimsIsolation(t, cacheTenantView,
		map[string]any{"tenant_id": "t1"},
		map[string]any{"tenant_id": "t2"})
}

// A request header the view reads (X-Tenant) is part of the key: acme and
// globex are separate entries, a repeat of acme is a hit.
func TestCacheRequestSettings_HeadersIsolateTenants(t *testing.T) {
	t.Parallel()
	base := helpers.CacheRequestSettingsServerURL(t)
	token := helpers.SignToken(t, map[string]any{"sub": "shared"})
	nonce := cacheHeaders(t, "", nil)["X-Test-Run"]
	h := func(tenant string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + token, "X-Test-Run": nonce, "X-Tenant": tenant}
	}
	tenantOf := func(r cacheResponse) string {
		rows := cacheRows(t, r)
		require.Len(t, rows, 1, "body: %s", r.body)
		return rows[0]["tenant"].(string)
	}

	// acme first: miss, tenant acme.
	acme := cacheGet(t, base+cacheSettingsView, h("acme"))
	require.Equal(t, "acme", tenantOf(acme))
	require.False(t, acme.cached)

	// globex on the same URL and token: must not reuse acme's entry.
	globex := cacheGet(t, base+cacheSettingsView, h("globex"))
	require.Equal(t, "globex", tenantOf(globex))
	require.False(t, globex.cached)

	// acme again: hit, still acme.
	acme2 := cacheGet(t, base+cacheSettingsView, h("acme"))
	require.True(t, acme2.cached)
	require.Equal(t, "acme", tenantOf(acme2))
}

// Scripts (/_QUERIES) are cached too: claims and headers must key them.
func TestCacheRequestSettings_ClaimsIsolateTenantsScript(t *testing.T) {
	t.Parallel()
	base := helpers.CacheRequestSettingsServerURL(t)
	tok1 := helpers.SignToken(t, map[string]any{"sub": "shared", "tenant_id": "t1"})
	tok2 := helpers.SignToken(t, map[string]any{"sub": "shared", "tenant_id": "t2"})
	nonce := cacheHeaders(t, "", nil)["X-Test-Run"]
	h := func(tok string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + tok, "X-Test-Run": nonce}
	}
	tenantID := func(r cacheResponse) string {
		rows := cacheRows(t, r)
		require.Len(t, rows, 1, "body: %s", r.body)
		return rows[0]["tenant_id"].(string)
	}

	// t1: miss, its own tenant_id.
	first := cacheGet(t, base+cacheTenantScript, h(tok1))
	require.Equal(t, "t1", tenantID(first))
	require.False(t, first.cached)

	// t2: must not receive t1's cached result.
	second := cacheGet(t, base+cacheTenantScript, h(tok2))
	require.Equal(t, "t2", tenantID(second))
	require.False(t, second.cached)

	// t1 again: hit.
	third := cacheGet(t, base+cacheTenantScript, h(tok1))
	require.True(t, third.cached)
	require.Equal(t, "t1", tenantID(third))
}

// The settings script echoes the X-Tenant header; acme and globex must not
// share a cache entry.
func TestCacheRequestSettings_HeadersIsolateTenantsScript(t *testing.T) {
	t.Parallel()
	base := helpers.CacheRequestSettingsServerURL(t)
	token := helpers.SignToken(t, map[string]any{"sub": "shared"})
	nonce := cacheHeaders(t, "", nil)["X-Test-Run"]
	h := func(tenant string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + token, "X-Test-Run": nonce, "X-Tenant": tenant}
	}
	tenantOf := func(r cacheResponse) string {
		rows := cacheRows(t, r)
		require.Len(t, rows, 1, "body: %s", r.body)
		return rows[0]["tenant"].(string)
	}

	// acme: miss.
	acme := cacheGet(t, base+cacheSettingsQuery, h("acme"))
	require.Equal(t, "acme", tenantOf(acme))
	require.False(t, acme.cached)

	// globex: miss with its own value, not acme's.
	globex := cacheGet(t, base+cacheSettingsQuery, h("globex"))
	require.Equal(t, "globex", tenantOf(globex))
	require.False(t, globex.cached)
}

// Every distinct header value used to add a key, and so a file. 100 distinct
// non-credential header values still leave one store file.
func TestCacheStorageFlatHeaders(t *testing.T) {
	t.Parallel()
	base := helpers.CacheRequestSettingsServerURL(t)
	dir := helpers.CacheSettingsStoreDir(t)
	token := helpers.SignToken(t, map[string]any{"sub": "shared"})
	nonce := cacheHeaders(t, "", nil)["X-Test-Run"]

	for i := 0; i < 100; i++ {
		// Same URL, a distinct X-Tenant value each time: a new key, 200.
		r := cacheGet(t, base+cacheSettingsView, map[string]string{
			"Authorization": "Bearer " + token,
			"X-Test-Run":    nonce,
			"X-Tenant":      fmt.Sprintf("tenant-%d", i),
		})
		require.Equal(t, http.StatusOK, r.status, "i=%d body: %s", i, r.body)
	}

	// All of them share the one store file.
	require.Equal(t, []string{cacheStoreFile}, storeFiles(t, dir))
}

// The service sets PREST_HTTP_REQUEST_ID_HEADER=X-Request-Id. That header is
// unique per request (and server-generated when absent), so it must be
// excluded from the key, or the cache would never hit.
func TestCacheRequestSettings_RequestIDHeaderNotKeyed(t *testing.T) {
	t.Parallel()
	base := helpers.CacheRequestSettingsServerURL(t)
	token := helpers.SignToken(t, map[string]any{"sub": "shared"})
	nonce := cacheHeaders(t, "", nil)["X-Test-Run"]
	h := func(extra map[string]string) map[string]string {
		m := map[string]string{"Authorization": "Bearer " + token, "X-Test-Run": nonce}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	// X-Request-Id: id-1 on a cold key: miss.
	first := cacheGet(t, base+cacheSettingsView, h(map[string]string{"X-Request-Id": "id-1"}))
	require.Equal(t, http.StatusOK, first.status, "body: %s", first.body)
	require.False(t, first.cached)

	// A different request ID is not part of the key: hit with the same body.
	second := cacheGet(t, base+cacheSettingsView, h(map[string]string{"X-Request-Id": "id-2"}))
	require.True(t, second.cached, "a different X-Request-Id must still hit")
	require.JSONEq(t, string(first.body), string(second.body))

	// No client ID (the server generates one): still a hit.
	third := cacheGet(t, base+cacheSettingsView, h(nil))
	require.True(t, third.cached, "a server-generated request ID must not key the entry")

	// A real settings header (X-Tenant) does key: miss.
	other := cacheGet(t, base+cacheSettingsView, h(map[string]string{"X-Tenant": "other"}))
	require.False(t, other.cached, "X-Tenant is a setting and must key the entry")
}
