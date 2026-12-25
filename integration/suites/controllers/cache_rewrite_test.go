package controllers_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// On a whitelisted URL the cache read is skipped, so every request used to
// rewrite its entry and the append-only store file grew with the request
// rate. Repeating one URL 100 times must leave the file size unchanged after
// the first write. This test must be the only client of the rewrite service.
func TestCacheRewriteFileFlat(t *testing.T) {
	base := helpers.CacheRewriteServerURL(t)
	dir := helpers.CacheRewriteStoreDir(t)
	u := tableURL(base, runMarker(t), 0)

	size := func() int64 {
		fi, err := os.Stat(filepath.Join(dir, cacheStoreFile))
		require.NoError(t, err)
		return fi.Size()
	}

	// Anonymous GET of a whitelisted, cached URL: 200, and the entry is written.
	first := cacheGet(t, u, nil)
	require.Equal(t, http.StatusOK, first.status, "body: %s", first.body)
	require.False(t, first.cached)

	// The store holds one file with content; an empty file would pass a flat
	// check without any write having happened.
	require.Equal(t, []string{cacheStoreFile}, storeFiles(t, dir))
	s1 := size()
	require.Greater(t, s1, int64(0), "the first request must have written its entry")

	// 99 identical requests: each is 200, never a hit (the read is skipped for
	// whitelisted URLs), and each rewrites the same key.
	for i := 1; i < 100; i++ {
		r := cacheGet(t, u, nil)
		require.Equal(t, http.StatusOK, r.status, "i=%d body: %s", i, r.body)
		require.NotEmpty(t, r.body)
		require.False(t, r.cached, "i=%d: a whitelisted URL must not be served from the cache", i)
	}

	// The rewrites must not append: the file is as large as after request 1.
	require.Equal(t, s1, size(), "the store file grew across repeated rewrites")
}
