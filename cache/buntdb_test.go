package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/avelino/slugify"
	"github.com/stretchr/testify/require"
)

func TestBuntConnectOpensWithTempDir(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)

	db, err := cfg.BuntConnect("")
	require.NoError(t, err)
	require.NotNil(t, db)
	require.True(t, cfg.Enabled)
	require.NoError(t, db.Close())

	_, err = os.Stat(filepath.Join(cfg.StoragePath, cfg.SufixFile))
	require.NoError(t, err)
}

func TestBuntConnectSlugifiesKey(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	key := "http://example.com/foo bar"

	db, err := cfg.BuntConnect(key)
	require.NoError(t, err)
	require.NotNil(t, db)
	require.NoError(t, db.Close())

	wantFile := slugify.Slugify(key) + cfg.SufixFile
	_, err = os.Stat(filepath.Join(cfg.StoragePath, wantFile))
	require.NoError(t, err)
}

// A key whose slug would make the file name longer than a file system allows
// (255 bytes) is stored under a fixed-length digest of the slug instead, so
// long URLs plus the identity and settings digests still get a cache file.
// The full key still names the entry inside the file.
func TestBuntConnectLongKeyUsesDigestFileName(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	key := "/prest/public/" + strings.Repeat("a", 300) + "?__prest_user=" + strings.Repeat("b", 64)

	db, err := cfg.BuntConnect(key)
	require.NoError(t, err)
	require.NotNil(t, db)
	require.NoError(t, db.Close())
	require.True(t, cfg.Enabled)

	sum := sha256.Sum256([]byte(slugify.Slugify(key)))
	_, err = os.Stat(filepath.Join(cfg.StoragePath, hex.EncodeToString(sum[:])+cfg.SufixFile))
	require.NoError(t, err)
}

// The slug is kept as the file name while slug plus suffix fits in 255
// bytes; one byte more switches to the digest.
func TestBuntFileNameLimit(t *testing.T) {
	t.Parallel()

	const suffix = ".cache.prestd.db"
	fits := strings.Repeat("a", maxFileNameBytes-len(suffix))
	require.Equal(t, fits+suffix, buntFileName(fits, suffix))

	over := fits + "a"
	sum := sha256.Sum256([]byte(over))
	require.Equal(t, hex.EncodeToString(sum[:])+suffix, buntFileName(over, suffix))
}

func TestBuntSetGetLongKey(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	key := "/prest/public/" + strings.Repeat("c", 300)
	other := "/prest/public/" + strings.Repeat("c", 299) + "d"
	cfg.BuntSet(key, `[{"long":true}]`)

	w := httptest.NewRecorder()
	require.True(t, cfg.BuntGet(key, w))
	require.JSONEq(t, `[{"long":true}]`, w.Body.String())

	// A different long key misses: entries are looked up by the full key.
	require.False(t, cfg.BuntGet(other, httptest.NewRecorder()))
}

func TestBuntConnectOpenErrorDisablesCache(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-directory")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))

	cfg := &Config{
		Enabled:     true,
		StoragePath: blocker,
		SufixFile:   ".cache.prestd.db",
	}

	db, err := cfg.BuntConnect("")
	require.Error(t, err)
	require.Nil(t, db)
	require.False(t, cfg.Enabled)
}

func TestBuntGetMiss(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	w := httptest.NewRecorder()

	found := cfg.BuntGet("missing-key", w)
	require.False(t, found)
	require.Equal(t, 200, w.Code)
	require.Empty(t, w.Header().Get("Cache-Server"))
	require.Empty(t, w.Body.String())
}

func TestBuntGetHit(t *testing.T) {
	t.Parallel()

	const key = "/prest/public/test"
	cfg := buntCacheConfig(t)
	cfg.BuntSet(key, `[{"cached":true}]`)

	w := httptest.NewRecorder()
	found := cfg.BuntGet(key, w)

	require.True(t, found)
	require.Equal(t, 200, w.Code)
	require.Equal(t, "prestd", w.Header().Get("Cache-Server"))
	require.JSONEq(t, `[{"cached":true}]`, w.Body.String())
}

func TestBuntGetConnectError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-directory")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))

	cfg := &Config{
		Enabled:     true,
		StoragePath: blocker,
		SufixFile:   ".cache.prestd.db",
	}
	w := httptest.NewRecorder()

	found := cfg.BuntGet("any-key", w)
	require.False(t, found)
	require.Empty(t, w.Header().Get("Cache-Server"))
}

func TestBuntSetDisabled(t *testing.T) {
	t.Parallel()

	const key = "/prest/public/test"
	cfg := buntCacheConfig(t)
	cfg.Enabled = false

	cfg.BuntSet(key, "should-not-cache")

	w := httptest.NewRecorder()
	require.False(t, cfg.BuntGet(key, w))
}

func TestBuntSetEndpointRulesSkip(t *testing.T) {
	t.Parallel()

	const key = "/prest/public/test"
	cfg := buntCacheConfig(t)
	cfg.Endpoints = []Endpoint{
		{Enabled: true, Endpoint: "/other", Time: 5},
	}

	cfg.BuntSet(key, "should-not-cache")

	w := httptest.NewRecorder()
	require.False(t, cfg.BuntGet(key, w))
}

func TestBuntSetSuccessWithEndpointRule(t *testing.T) {
	t.Parallel()

	const path = "/prest/public/test"
	const key = path + "?limit=10"
	cfg := buntCacheConfig(t)
	cfg.Endpoints = []Endpoint{
		{Enabled: true, Endpoint: path, Time: 5},
	}

	cfg.BuntSet(key, "cached-value")

	w := httptest.NewRecorder()
	found := cfg.BuntGet(key, w)
	require.True(t, found)
	require.Equal(t, "cached-value", w.Body.String())
}

func TestBuntSetSuccessWithDefaultEndpointRules(t *testing.T) {
	t.Parallel()

	const key = "/prest/public/default"
	cfg := buntCacheConfig(t)

	cfg.BuntSet(key, "default-rule-value")

	w := httptest.NewRecorder()
	found := cfg.BuntGet(key, w)
	require.True(t, found)
	require.Equal(t, "default-rule-value", w.Body.String())
}

func TestBuntSetConnectError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-directory")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))

	cfg := &Config{
		Enabled:     true,
		Time:        10,
		StoragePath: blocker,
		SufixFile:   ".cache.prestd.db",
		Endpoints:   []Endpoint{},
	}

	require.NotPanics(t, func() {
		cfg.BuntSet("/prest/public/test", "value")
	})
}
