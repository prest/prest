package controllers_test

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// The cache keeps every entry in one store file, whatever the URL, query
// string, user or header. These tests read the store directory of the cache
// services (a named volume mounted read-only into the tests container) and
// count the files in it.

const (
	cacheStoreFile = "prestd.cache.prestd.db"
	cachedTable    = "/prest-test/public/test6"
	cachedScript   = "/_QUERIES/timezone/session"
)

// storeFiles lists the names of the regular files in dir, sorted.
func storeFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

// runMarker makes every URL of one test run unique, so reruns against a live
// stack never meet entries from an earlier run.
func runMarker(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
}

// tableURL builds a test6 URL whose filter matches nothing (an empty array)
// and is distinct per marker and index.
func tableURL(base, marker string, i int) string {
	return fmt.Sprintf("%s%s?name=%s", base, cachedTable, url.QueryEscape(fmt.Sprintf("%s-%d", marker, i)))
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

// Hundreds of distinct URLs, on a table endpoint and on a listed script, must
// all be served (200) and must all land in the single store file.
func TestCacheStorageFlat(t *testing.T) {
	t.Parallel()
	base := helpers.CacheServerURL(t)
	dir := helpers.CacheStoreDir(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	marker := runMarker(t)

	// 200 distinct query strings on the cached table endpoint: each is a new
	// cache key and must still return 200.
	for i := 0; i < 200; i++ {
		r := cacheGet(t, tableURL(base, marker, i), bearer(token))
		require.Equal(t, http.StatusOK, r.status, "i=%d body: %s", i, r.body)
	}

	// 50 distinct extra parameters on the cached script endpoint: each is a
	// new key; the script ignores the extra parameter, so 200 is expected.
	for i := 0; i < 50; i++ {
		u := fmt.Sprintf("%s%s?run=%s-%d", base, cachedScript, url.QueryEscape(marker), i)
		r := cacheGet(t, u, bearer(token))
		require.Equal(t, http.StatusOK, r.status, "script i=%d body: %s", i, r.body)
	}

	// The store directory holds one file only, not one file per key.
	require.Equal(t, []string{cacheStoreFile}, storeFiles(t, dir))

	// A repeat of an earlier URL is a hit: the single file still serves reads.
	rep := cacheGet(t, tableURL(base, marker, 199), bearer(token))
	require.Equal(t, http.StatusOK, rep.status)
	require.True(t, rep.cached, "a repeat must be served from the cache")
}

// The per-user digest used to multiply the keys, and so the files, per user.
// Two users with 50 URLs each still share one store file, and one user's
// cached URL is not served to the other.
func TestCacheStorageFlatUsers(t *testing.T) {
	t.Parallel()
	base := helpers.CacheServerURL(t)
	dir := helpers.CacheStoreDir(t)
	tokenA := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	tokenB := helpers.LoginToken(t, base, "cache-scope-user-b@postgres.rest", "123456")
	marker := runMarker(t)

	for _, tok := range []string{tokenA, tokenB} {
		// 50 distinct query strings per user: all 200.
		for i := 0; i < 50; i++ {
			r := cacheGet(t, tableURL(base, marker, i), bearer(tok))
			require.Equal(t, http.StatusOK, r.status, "i=%d body: %s", i, r.body)
		}
	}

	// Both users' entries share the one store file.
	require.Equal(t, []string{cacheStoreFile}, storeFiles(t, dir))

	// User A caches a fresh URL, and a repeat for A is a hit.
	fresh := tableURL(base, marker, 1000)
	first := cacheGet(t, fresh, bearer(tokenA))
	require.Equal(t, http.StatusOK, first.status)
	require.False(t, first.cached)
	require.True(t, cacheGet(t, fresh, bearer(tokenA)).cached, "A's repeat must hit")

	// User B asks for A's URL: its first call must not reuse A's entry.
	other := cacheGet(t, fresh, bearer(tokenB))
	require.Equal(t, http.StatusOK, other.status)
	require.False(t, other.cached, "B's first call must not be served from A's entry")
}

// With a count cap of 5 the service still answers every request with 200 and
// the full body: a refused entry is only not stored. This test must be the only
// client of the bounded service and runs once per stack, since a second run
// would meet a full cache.
func TestCacheBoundedAtCap(t *testing.T) {
	base := helpers.CacheBoundedServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	marker := runMarker(t)
	const total, maxEntries = 10, 5

	// 10 distinct URLs, first pass: every response is 200 with parseable rows.
	first := make([]cacheResponse, total)
	for i := 0; i < total; i++ {
		first[i] = cacheGet(t, tableURL(base, marker, i), bearer(token))
		cacheRows(t, first[i])
		require.False(t, first[i].cached, "first call %d must be a miss", i)
	}

	// Repeat all 10: the first 5 were admitted and are hits; 6-10 hit the
	// count cap, so they are recomputed (not hits) but still return 200 with
	// the same body as their first call.
	for i := 0; i < total; i++ {
		r := cacheGet(t, tableURL(base, marker, i), bearer(token))
		cacheRows(t, r)
		require.JSONEq(t, string(first[i].body), string(r.body), "i=%d", i)
		if i < maxEntries {
			require.True(t, r.cached, "URL %d is within the cap and must hit", i)
		} else {
			require.False(t, r.cached, "URL %d is past the cap and must not be stored", i)
		}
	}
}
