package cache

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prest/prest/v2/rowbudget"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/buntdb"
)

// boundedConfig is buntCacheConfig with explicit limits.
func boundedConfig(t *testing.T, maxEntries int, maxBytes int64) *Config {
	t.Helper()
	cfg := buntCacheConfig(t)
	cfg.MaxEntries = maxEntries
	cfg.MaxBytes = maxBytes
	return cfg
}

// storeFiles lists the regular files in dir, sorted.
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
	slices.Sort(names)
	return names
}

// requireSingleStoreFile asserts that the only regular file under the storage
// path is the fixed-name store.
func requireSingleStoreFile(t *testing.T, cfg *Config) {
	t.Helper()
	require.Equal(t, []string{"prestd" + cfg.SufixFile}, storeFiles(t, cfg.StoragePath))
}

// liveStats counts the unexpired entries of the shared store and sums
// len(key)+len(value) over them.
func liveStats(t *testing.T, cfg *Config) (int, int64) {
	t.Helper()
	db, err := cfg.BuntConnect("")
	require.NoError(t, err)
	var n int
	var size int64
	require.NoError(t, db.View(func(tx *buntdb.Tx) error {
		return tx.Ascend("", func(k, v string) bool {
			n++
			size += int64(len(k) + len(v))
			return true
		})
	}))
	return n, size
}

// storeFileSize is the size of the fixed-name store file right now.
func storeFileSize(t *testing.T, cfg *Config) int64 {
	t.Helper()
	info, err := os.Stat(filepath.Join(cfg.StoragePath, "prestd"+cfg.SufixFile))
	require.NoError(t, err)
	return info.Size()
}

// value10K is a distinct 10 KiB value for index i.
func value10K(i int) string {
	p := fmt.Sprintf("value-%04d-", i)
	return p + strings.Repeat("x", 10*1024-len(p))
}

// txLen is buntdb's own item count, expired items included.
func txLen(t *testing.T, cfg *Config) int {
	t.Helper()
	db, err := cfg.BuntConnect("")
	require.NoError(t, err)
	var n int
	require.NoError(t, db.View(func(tx *buntdb.Tx) error {
		var err error
		n, err = tx.Len()
		return err
	}))
	return n
}

// sweepsOf reads the sweep counter of cfg's open store.
func sweepsOf(t *testing.T, cfg *Config) int {
	t.Helper()
	registry.mu.Lock()
	sl := registry.slots[cfg.storePath()]
	registry.mu.Unlock()
	require.NotNil(t, sl)
	require.NotNil(t, sl.st)
	sl.st.mu.Lock()
	defer sl.st.mu.Unlock()
	return sl.st.sweeps
}

// setNow swaps the package clock until the test ends. Callers must not use
// t.Parallel.
func setNow(t *testing.T, fn func() time.Time) {
	t.Helper()
	prev := now
	now = fn
	t.Cleanup(func() { now = prev })
}

// setTTLUnit swaps the unit of cache.time until the test ends. Callers must
// not use t.Parallel.
func setTTLUnit(t *testing.T, d time.Duration) {
	t.Helper()
	prev := ttlUnit
	ttlUnit = d
	t.Cleanup(func() { ttlUnit = prev })
}

// errorCounter is a slog handler that counts Error records.
type errorCounter struct{ n atomic.Int64 }

func (h *errorCounter) Enabled(context.Context, slog.Level) bool { return true }
func (h *errorCounter) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelError {
		h.n.Add(1)
	}
	return nil
}
func (h *errorCounter) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *errorCounter) WithGroup(string) slog.Handler      { return h }

// captureErrors swaps the process-wide slog default. Callers must not use
// t.Parallel.
func captureErrors(t *testing.T) *errorCounter {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	h := &errorCounter{}
	slog.SetDefault(slog.New(h))
	return h
}

// blockedConfig points StoragePath at a regular file, so the store cannot open.
func blockedConfig(t *testing.T) (*Config, string) {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))
	cfg := &Config{
		Enabled:     true,
		Time:        10,
		StoragePath: blocker,
		SufixFile:   ".cache.prestd.db",
		Endpoints:   []Endpoint{},
	}
	t.Cleanup(func() { _ = cfg.Close() })
	return cfg, blocker
}

func TestBuntConnectOpensWithTempDir(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)

	db, err := cfg.BuntConnect("")
	require.NoError(t, err)
	require.NotNil(t, db)
	require.True(t, cfg.Enabled)

	_, err = os.Stat(filepath.Join(cfg.StoragePath, "prestd"+cfg.SufixFile))
	require.NoError(t, err)
}

// Keys from a seeded generator, with path separators, "..", NUL, encoded
// slashes and lengths far over a file name limit, all land in one file.
func TestBuntConnectSingleFile(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	rng := rand.New(rand.NewPCG(5, 1))
	pieces := []string{"/", "..", "\x00", "%2F", "../", "?", "a", "Z", "~"}
	keys := make([]string, 200)
	for i := range keys {
		var b strings.Builder
		target := 1 + rng.IntN(5000)
		for b.Len() < target {
			if rng.IntN(3) == 0 {
				b.WriteByte(byte(rng.IntN(256)))
				continue
			}
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}
		keys[i] = b.String()
	}

	for i, k := range keys {
		cfg.BuntSet(k, fmt.Sprintf("v%d", i))
	}
	for _, k := range keys {
		require.True(t, cfg.BuntGet(k, httptest.NewRecorder()))
	}
	requireSingleStoreFile(t, cfg)
}

// The store path comes from StoragePath and SufixFile only.
func TestBuntFileNameFixed(t *testing.T) {
	t.Parallel()

	for _, suffix := range []string{".cache.prestd.db", ".custom.db"} {
		for name, key := range map[string]string{
			"short":           "/prest/public/test",
			"over 255 bytes":  "/prest/public/" + strings.Repeat("x", 300),
			"path separators": "/prest/../../etc/passwd?x=/a/b%2F..%2Fc",
		} {
			t.Run(suffix+" "+name, func(t *testing.T) {
				t.Parallel()

				cfg := buntCacheConfig(t)
				cfg.SufixFile = suffix
				cfg.BuntSet(key, "value")
				require.True(t, cfg.BuntGet(key, httptest.NewRecorder()))

				_, err := os.Stat(filepath.Join(cfg.StoragePath, "prestd"+suffix))
				require.NoError(t, err)
				requireSingleStoreFile(t, cfg)
			})
		}
	}
}

// Misses on distinct keys create no file beyond the store.
func TestBuntGetMissNoNewFile(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	for i := range 50 {
		require.False(t, cfg.BuntGet(fmt.Sprintf("/prest/public/miss?i=%d", i), httptest.NewRecorder()))
		requireSingleStoreFile(t, cfg)
	}
}

// The store opens once per path; copies of a Config share it.
func TestBuntConnectOpenedOnce(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	first, err := cfg.BuntConnect("a")
	require.NoError(t, err)
	second, err := cfg.BuntConnect("b")
	require.NoError(t, err)
	require.Same(t, first, second)

	cp := *cfg
	third, err := cp.BuntConnect("c")
	require.NoError(t, err)
	require.Same(t, first, third)

	cp.BuntSet("/prest/public/x", "1")
	require.True(t, cfg.BuntGet("/prest/public/x", httptest.NewRecorder()))
	requireSingleStoreFile(t, cfg)
}

// The entry count stops at MaxEntries; values <= 0 mean the default.
func TestBuntSetCapAtMaxEntries(t *testing.T) {
	t.Parallel()

	t.Run("explicit cap", func(t *testing.T) {
		t.Parallel()
		cfg := boundedConfig(t, 5, 1<<20)
		for i := range 20 {
			cfg.BuntSet(fmt.Sprintf("/prest/public/test?i=%d", i), "[]")
		}
		require.Equal(t, 5, txLen(t, cfg))
		n, _ := liveStats(t, cfg)
		require.Equal(t, 5, n)
		requireSingleStoreFile(t, cfg)
	})

	t.Run("defaults", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, DefaultMaxEntries, Config{}.effectiveMaxEntries())
		require.Equal(t, DefaultMaxEntries, Config{MaxEntries: -1}.effectiveMaxEntries())
		require.Equal(t, 7, Config{MaxEntries: 7}.effectiveMaxEntries())
	})

	t.Run("zero stops at the default", func(t *testing.T) {
		t.Parallel()
		cfg := boundedConfig(t, 0, 1<<30)
		for i := range DefaultMaxEntries + 5 {
			cfg.BuntSet(fmt.Sprintf("/k?%d", i), "v")
		}
		require.Equal(t, DefaultMaxEntries, txLen(t, cfg))
	})
}

// At the cap a new key is refused, existing keys still hit and a write of an
// existing live key keeps the first value without touching the file.
func TestBuntSetAtCap(t *testing.T) {
	t.Parallel()

	cfg := boundedConfig(t, 3, 1<<20)
	for i := range 3 {
		cfg.BuntSet(fmt.Sprintf("/k?%d", i), fmt.Sprintf("v%d", i))
	}
	require.NotPanics(t, func() { cfg.BuntSet("/k?new", "refused") })
	require.False(t, cfg.BuntGet("/k?new", httptest.NewRecorder()))

	for i := range 3 {
		w := httptest.NewRecorder()
		require.True(t, cfg.BuntGet(fmt.Sprintf("/k?%d", i), w))
		require.Equal(t, fmt.Sprintf("v%d", i), w.Body.String())
	}

	s0 := storeFileSize(t, cfg)
	cfg.BuntSet("/k?1", "replaced")
	w := httptest.NewRecorder()
	require.True(t, cfg.BuntGet("/k?1", w))
	require.Equal(t, "v1", w.Body.String())
	require.Equal(t, 3, txLen(t, cfg))
	require.Equal(t, s0, storeFileSize(t, cfg))
}

// Expired entries free room at either limit, and the sweep runs at most once
// per second however many Sets are refused.
func TestBuntSetSweepsExpired(t *testing.T) {
	t.Run("expiry frees the count cap", func(t *testing.T) {
		cfg := boundedConfig(t, 3, 1<<20)
		setTTLUnit(t, time.Nanosecond)
		for i := range 3 {
			cfg.BuntSet(fmt.Sprintf("/k?%d", i), "short-lived")
		}
		ttlUnit = time.Minute

		const key, value = "/k?fresh", "fresh"
		cfg.BuntSet(key, value)
		require.True(t, cfg.BuntGet(key, httptest.NewRecorder()))
		n, size := liveStats(t, cfg)
		require.Equal(t, 1, n)
		require.Equal(t, int64(len(key)+len(value)), size)
	})

	t.Run("expiry frees the byte budget", func(t *testing.T) {
		cfg := boundedConfig(t, 1000, 100)
		setTTLUnit(t, time.Nanosecond)
		for i := range 3 {
			cfg.BuntSet(fmt.Sprintf("/k?%d", i), strings.Repeat("e", 26))
		}
		ttlUnit = time.Minute

		key, value := "/k?fresh", strings.Repeat("f", 52)
		cfg.BuntSet(key, value)
		require.True(t, cfg.BuntGet(key, httptest.NewRecorder()))
		n, size := liveStats(t, cfg)
		require.Equal(t, 1, n)
		require.Equal(t, int64(len(key)+len(value)), size)
	})

	t.Run("at most one sweep per second", func(t *testing.T) {
		cfg := boundedConfig(t, 2, 1<<20)
		cfg.BuntSet("/k?a", "live")
		cfg.BuntSet("/k?b", "live")

		t0 := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
		clock := t0
		setNow(t, func() time.Time { return clock })

		for i := range 10 {
			cfg.BuntSet(fmt.Sprintf("/k?refused-%d", i), "x")
		}
		require.Equal(t, 1, sweepsOf(t, cfg))

		clock = t0.Add(time.Second)
		cfg.BuntSet("/k?refused-again", "x")
		require.Equal(t, 2, sweepsOf(t, cfg))
		require.Equal(t, 2, txLen(t, cfg))
	})
}

// The byte budget refuses a single oversized entry and any entry over the
// remaining budget; a second write of a live key keeps the original value.
func TestBuntSetSkipsOversizedBody(t *testing.T) {
	t.Parallel()

	entry := func(key string, size int) (string, string) {
		return key, strings.Repeat("v", size-len(key))
	}
	cfg := boundedConfig(t, 1000, 100)

	k, v := entry("/k?big", 101)
	cfg.BuntSet(k, v)
	require.False(t, cfg.BuntGet(k, httptest.NewRecorder()), "101 bytes is over a 100-byte budget")

	k60, v60 := entry("/k?a", 60)
	cfg.BuntSet(k60, v60)
	require.True(t, cfg.BuntGet(k60, httptest.NewRecorder()))

	k70, v70 := entry("/k?a", 70)
	cfg.BuntSet(k70, v70)
	w := httptest.NewRecorder()
	require.True(t, cfg.BuntGet(k70, w))
	require.Equal(t, v60, w.Body.String(), "a live key keeps its first value")

	k50, v50 := entry("/k?b", 50)
	cfg.BuntSet(k50, v50)
	require.False(t, cfg.BuntGet(k50, httptest.NewRecorder()), "50 bytes is over the remaining 40")

	k40, v40 := entry("/k?c", 40)
	cfg.BuntSet(k40, v40)
	require.True(t, cfg.BuntGet(k40, httptest.NewRecorder()), "40 bytes fills the budget exactly")

	_, size := liveStats(t, cfg)
	require.Equal(t, int64(100), size)

	require.Equal(t, int64(DefaultMaxBytes), Config{}.effectiveMaxBytes())
	require.Equal(t, int64(DefaultMaxBytes), Config{MaxBytes: -1}.effectiveMaxBytes())
	require.Equal(t, int64(9), Config{MaxBytes: 9}.effectiveMaxBytes())
}

// A listed endpoint caps its query strings; an unlisted path writes nothing.
func TestBuntSetEndpointCapped(t *testing.T) {
	t.Parallel()

	const path = "/prest/public/test"
	cfg := boundedConfig(t, 5, 1<<20)
	cfg.Endpoints = []Endpoint{{Enabled: true, Endpoint: path, Time: 5}}

	for i := range 20 {
		cfg.BuntSet(fmt.Sprintf("%s?i=%d", path, i), "[]")
		cfg.BuntSet(fmt.Sprintf("/other?i=%d", i), "[]")
	}
	n, _ := liveStats(t, cfg)
	require.Equal(t, 5, n)
	require.False(t, cfg.BuntGet("/other?i=0", httptest.NewRecorder()))
	requireSingleStoreFile(t, cfg)
}

// An open failure serves uncached, logs once per retry interval, never
// touches Enabled, and is retried after the interval.
func TestBuntGetOpenErrorUncached(t *testing.T) {
	errs := captureErrors(t)
	t0 := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := t0
	setNow(t, func() time.Time { return clock })

	cfg, blocker := blockedConfig(t)
	for i := range 5 {
		w := httptest.NewRecorder()
		require.False(t, cfg.BuntGet(fmt.Sprintf("/k?%d", i), w))
		require.Empty(t, w.Header())
		require.Empty(t, w.Body.String())
		cfg.BuntSet(fmt.Sprintf("/k?%d", i), "v")
	}
	require.Equal(t, int64(1), errs.n.Load())
	require.True(t, cfg.Enabled)

	_, err := cfg.BuntConnect("")
	require.Error(t, err)
	require.True(t, cfg.Enabled)
	require.Equal(t, int64(1), errs.n.Load())

	require.NoError(t, os.Remove(blocker))
	require.NoError(t, os.Mkdir(blocker, 0o700))
	clock = t0.Add(61 * time.Second)

	cfg.BuntSet("/k?after", "v")
	require.True(t, cfg.BuntGet("/k?after", httptest.NewRecorder()))
	require.Equal(t, int64(1), errs.n.Load())
	requireSingleStoreFile(t, cfg)
}

// A handle closed by a caller is replaced on the next call.
func TestBuntConnectClosedHandleReopens(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	db, err := cfg.BuntConnect("")
	require.NoError(t, err)
	require.NoError(t, db.Close())

	cfg.BuntSet("/k?1", "one")
	cfg.BuntSet("/k?2", "two")
	require.True(t, cfg.BuntGet("/k?1", httptest.NewRecorder()))
	require.True(t, cfg.BuntGet("/k?2", httptest.NewRecorder()))
	requireSingleStoreFile(t, cfg)

	again, err := cfg.BuntConnect("")
	require.NoError(t, err)
	require.NotSame(t, db, again)
}

// Concurrent Sets and Gets keep both limits and the single file.
func TestBuntConcurrentSetGet(t *testing.T) {
	t.Parallel()

	cfg := boundedConfig(t, 20, 2000)
	var wg sync.WaitGroup
	for g := range 50 {
		wg.Go(func() {
			cp := *cfg
			key := fmt.Sprintf("/k?g=%02d", g)
			cp.BuntSet(key, strings.Repeat("v", 60))
			cp.BuntGet(key, httptest.NewRecorder())
		})
	}
	wg.Wait()

	n, size := liveStats(t, cfg)
	require.LessOrEqual(t, n, 20)
	require.LessOrEqual(t, size, int64(2000))
	require.LessOrEqual(t, txLen(t, cfg), 20)
	requireSingleStoreFile(t, cfg)
}

// The byte budget alone stops the store: 100 entries of 50 bytes under a
// 1000-byte budget leave exactly the first 20.
func TestBuntSetStopsAtByteBudget(t *testing.T) {
	t.Parallel()

	cfg := boundedConfig(t, 10000, 1000)
	keys := make([]string, 100)
	for i := range keys {
		keys[i] = fmt.Sprintf("/k?%03d", i)
		cfg.BuntSet(keys[i], strings.Repeat("v", 50-len(keys[i])))
	}
	n, size := liveStats(t, cfg)
	require.Equal(t, 20, n)
	require.LessOrEqual(t, size, int64(1000))
	for _, k := range keys[:20] {
		require.True(t, cfg.BuntGet(k, httptest.NewRecorder()))
	}
	requireSingleStoreFile(t, cfg)
}

// A live key is never written again: rewrites with distinct values, alone, at
// the count cap, at the byte budget or racing on an empty store, append
// nothing to the file and keep the first value (S45).
func TestBuntSetKeepsLiveEntry(t *testing.T) {
	t.Parallel()

	const key = "/prest/public/test?x=1"
	rewrite := func(t *testing.T, cfg *Config) {
		t.Helper()
		s0 := storeFileSize(t, cfg)
		n0 := txLen(t, cfg)
		for i := 1; i <= 100; i++ {
			cfg.BuntSet(key, value10K(i))
		}
		require.Equal(t, s0, storeFileSize(t, cfg), "rewrites of a live key must not grow the file")
		w := httptest.NewRecorder()
		require.True(t, cfg.BuntGet(key, w))
		require.Equal(t, value10K(0), w.Body.String())
		require.Equal(t, n0, txLen(t, cfg))
	}

	t.Run("alone", func(t *testing.T) {
		t.Parallel()
		cfg := buntCacheConfig(t)
		cfg.BuntSet(key, value10K(0))
		rewrite(t, cfg)
		require.Equal(t, 1, txLen(t, cfg))
	})

	t.Run("at the count cap", func(t *testing.T) {
		t.Parallel()
		cfg := boundedConfig(t, 3, 1<<20)
		cfg.BuntSet(key, value10K(0))
		cfg.BuntSet("/k?a", "a")
		cfg.BuntSet("/k?b", "b")
		require.Equal(t, 3, txLen(t, cfg))
		rewrite(t, cfg)
	})

	t.Run("at the byte budget", func(t *testing.T) {
		t.Parallel()
		size := int64(len(key) + len(value10K(0)))
		cfg := boundedConfig(t, 1000, size+10)
		cfg.BuntSet(key, value10K(0))
		cfg.BuntSet("/k?a", "123456")
		_, live := liveStats(t, cfg)
		require.Equal(t, size+10, live)
		rewrite(t, cfg)
	})

	t.Run("racing writers on an empty store", func(t *testing.T) {
		t.Parallel()
		ref := buntCacheConfig(t)
		ref.BuntSet(key, value10K(99))
		want := storeFileSize(t, ref)

		cfg := buntCacheConfig(t)
		var wg sync.WaitGroup
		for g := range 20 {
			wg.Go(func() {
				cp := *cfg
				cp.BuntSet(key, value10K(g))
			})
		}
		wg.Wait()

		require.Equal(t, 1, txLen(t, cfg))
		require.Equal(t, want, storeFileSize(t, cfg), "exactly one write reached the file")
		w := httptest.NewRecorder()
		require.True(t, cfg.BuntGet(key, w))
		require.Regexp(t, `^value-00(0\d|1\d)-x+$`, w.Body.String())
	})
}

// A non-positive TTL stores nothing: no store opens for it, and an open store
// gets no record (S46).
func TestBuntSetNonPositiveTTLSkipped(t *testing.T) {
	t.Parallel()

	const path = "/prest/public/test"
	cases := map[string]func(*Config){
		"time 0":               func(c *Config) { c.Time = 0 },
		"time -5":              func(c *Config) { c.Time = -5 },
		"endpoint time unset":  func(c *Config) { c.Endpoints = []Endpoint{{Enabled: true, Endpoint: path}} },
		"endpoint time -1":     func(c *Config) { c.Endpoints = []Endpoint{{Enabled: true, Endpoint: path, Time: -1}} },
		"endpoint over time 0": func(c *Config) { c.Time = 10; c.Endpoints = []Endpoint{{Enabled: true, Endpoint: path, Time: 0}} },
	}
	writes := func(cfg *Config) []string {
		var keys []string
		for i := range 50 {
			cfg.BuntSet(path+"?same=1", value10K(i))
			k := fmt.Sprintf("%s?i=%d", path, i)
			cfg.BuntSet(k, value10K(i))
			keys = append(keys, k)
		}
		return append(keys, path+"?same=1")
	}

	for name, apply := range cases {
		t.Run(name+": no store opens", func(t *testing.T) {
			t.Parallel()
			cfg := buntCacheConfig(t)
			apply(cfg)
			keys := writes(cfg)
			require.Empty(t, storeFiles(t, cfg.StoragePath), "BuntSet must not open the store")
			for _, k := range keys {
				require.False(t, cfg.BuntGet(k, httptest.NewRecorder()))
			}
		})

		t.Run(name+": open store unchanged", func(t *testing.T) {
			t.Parallel()
			other := buntCacheConfig(t)
			other.BuntSet("/prest/public/other", "kept")
			s0, n0 := storeFileSize(t, other), txLen(t, other)

			cfg := *other
			apply(&cfg)
			keys := writes(&cfg)
			require.Equal(t, s0, storeFileSize(t, other))
			require.Equal(t, n0, txLen(t, other))
			for _, k := range keys {
				require.False(t, cfg.BuntGet(k, httptest.NewRecorder()))
			}
		})
	}
}

// An expired key is written again; a live one still is not.
func TestBuntSetExpiredKeyRewritten(t *testing.T) {
	cfg := buntCacheConfig(t)
	setTTLUnit(t, time.Nanosecond)
	cfg.BuntSet("/k?1", "first")
	ttlUnit = time.Minute

	cfg.BuntSet("/k?1", "second")
	w := httptest.NewRecorder()
	require.True(t, cfg.BuntGet("/k?1", w))
	require.Equal(t, "second", w.Body.String())

	cfg.BuntSet("/k?1", "third")
	w = httptest.NewRecorder()
	require.True(t, cfg.BuntGet("/k?1", w))
	require.Equal(t, "second", w.Body.String())
}

// A cache time whose duration would overflow is clamped to the longest TTL,
// not wrapped to a short or negative one.
func TestBuntSetHugeTTLClamped(t *testing.T) {
	t.Parallel()

	const path = "/prest/public/test"
	for name, apply := range map[string]func(*Config){
		"cache.time":    func(c *Config) { c.Time = math.MaxInt },
		"endpoint time": func(c *Config) { c.Endpoints = []Endpoint{{Enabled: true, Endpoint: path, Time: math.MaxInt}} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := buntCacheConfig(t)
			apply(cfg)
			key := path + "?huge=1"
			cfg.BuntSet(key, "v")
			require.True(t, cfg.BuntGet(key, httptest.NewRecorder()))

			db, err := cfg.BuntConnect("")
			require.NoError(t, err)
			var ttl time.Duration
			require.NoError(t, db.View(func(tx *buntdb.Tx) error {
				var err error
				ttl, err = tx.TTL(key)
				return err
			}))
			require.Greater(t, ttl, 100*365*24*time.Hour)
		})
	}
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

// Close is idempotent and safe on a store that never opened.
func TestConfigCloseIdempotent(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	require.NoError(t, cfg.Close())
	_, err := cfg.BuntConnect("")
	require.NoError(t, err)
	require.NoError(t, cfg.Close())
	require.NoError(t, cfg.Close())

	blocked, _ := blockedConfig(t)
	_, err = blocked.BuntConnect("")
	require.Error(t, err)
	require.NoError(t, blocked.Close())
}

// A handle closed behind the registry's back drops it, so a Close after that
// still reports success.
func TestConfigCloseAfterCallerClose(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	db, err := cfg.BuntConnect("")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, cfg.Close())
}

// A read on a handle a caller closed reopens the store, which loads the
// entries already written to the file.
func TestBuntGetAfterCallerCloseReloads(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	cfg.BuntSet("/k?1", "one")
	db, err := cfg.BuntConnect("")
	require.NoError(t, err)
	require.NoError(t, db.Close())

	w := httptest.NewRecorder()
	require.True(t, cfg.BuntGet("/k?1", w))
	require.Equal(t, "one", w.Body.String())
}

// Entries written before a reopen count toward the limits after it.
func TestBuntStoreReopenResumsTotal(t *testing.T) {
	t.Parallel()

	cfg := boundedConfig(t, 2, 1<<20)
	cfg.BuntSet("/k?1", "one")
	cfg.BuntSet("/k?2", "two")
	require.NoError(t, cfg.Close())

	cfg.BuntSet("/k?3", "three")
	require.False(t, cfg.BuntGet("/k?3", httptest.NewRecorder()))
	require.True(t, cfg.BuntGet("/k?1", httptest.NewRecorder()))
	n, _ := liveStats(t, cfg)
	require.Equal(t, 2, n)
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

	cfg, _ := blockedConfig(t)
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

	cfg, _ := blockedConfig(t)

	require.NotPanics(t, func() {
		cfg.BuntSet("/prest/public/test", "value")
	})
}

func TestBuntCacheKeyScopedByMaxRows(t *testing.T) {
	t.Parallel()

	const key = "/prest/public/scoped"
	cfg := buntCacheConfig(t)
	cfg.KeyScope = "max_rows=10000"
	cfg.BuntSet(key, `[{"a":1}]`)

	same := httptest.NewRecorder()
	require.True(t, cfg.BuntGet(key, same))
	require.JSONEq(t, `[{"a":1}]`, same.Body.String())

	other := *cfg
	other.KeyScope = "max_rows=500"
	miss := httptest.NewRecorder()
	require.False(t, other.BuntGet(key, miss))
	require.Empty(t, miss.Body.String())

	unscoped := *cfg
	unscoped.KeyScope = ""
	require.False(t, unscoped.BuntGet(key, httptest.NewRecorder()))
}

func nextPageHeader() http.Header {
	h := http.Header{}
	h.Set("Link", `<?_page=2>; rel="next"`)
	h.Set(rowbudget.TruncatedHeader, "true")
	return h
}

func storeRaw(t *testing.T, cfg *Config, key, stored string) {
	t.Helper()
	db, err := cfg.BuntConnect(key)
	require.NoError(t, err)
	require.NoError(t, db.Update(func(tx *buntdb.Tx) error {
		_, _, err := tx.Set(cfg.scopedKey(key), stored, nil)
		return err
	}))
}

func loadRaw(t *testing.T, cfg *Config, key string) (stored string) {
	t.Helper()
	db, err := cfg.BuntConnect(key)
	require.NoError(t, err)
	require.NoError(t, db.View(func(tx *buntdb.Tx) error {
		stored, err = tx.Get(cfg.scopedKey(key))
		return err
	}))
	return stored
}

// Both replayed headers and the exact body survive reopening the store.
func TestBuntSetHeadersReplaysTheHeaders(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	cfg.BuntSetHeaders("/k?cut", "[1]\n\x00tail", nextPageHeader())
	cfg.BuntSet("/k?whole", `[2]`)
	require.NoError(t, cfg.Close())

	cut := httptest.NewRecorder()
	require.True(t, cfg.BuntGet("/k?cut", cut))
	require.Equal(t, "[1]\n\x00tail", cut.Body.String())
	require.Equal(t, []string{`<?_page=2>; rel="next"`}, cut.Header().Values("Link"))
	require.Equal(t, "true", cut.Header().Get(rowbudget.TruncatedHeader))
	require.Equal(t, "prestd", cut.Header().Get("Cache-Server"))

	whole := httptest.NewRecorder()
	require.True(t, cfg.BuntGet("/k?whole", whole))
	require.Equal(t, `[2]`, whole.Body.String())
	require.Empty(t, whole.Header().Values("Link"))
	require.Empty(t, whole.Header().Values(rowbudget.TruncatedHeader))
}

// Only Link and the truncation flag are stored, and only they are replayed
// even when a stored envelope names more.
func TestBuntSetHeadersDropsOtherHeaders(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	header := nextPageHeader()
	header.Set("Set-Cookie", "session=secret")
	cfg.BuntSetHeaders("/k?a", `[1]`, header)
	require.NotContains(t, loadRaw(t, cfg, "/k?a"), "secret")

	storeRaw(t, cfg, "/k?b", "\x00headers\x00"+`{"Link":["<?a>"],"Set-Cookie":["s=1"]}`+"\x00[1]")
	rec := httptest.NewRecorder()
	require.True(t, cfg.BuntGet("/k?b", rec))
	require.Equal(t, `[1]`, rec.Body.String())
	require.Equal(t, "<?a>", rec.Header().Get("Link"))
	require.Empty(t, rec.Header().Values("Set-Cookie"))
}

// An envelope that cannot be read is a miss: nothing is written.
func TestBuntGetBrokenEnvelopeIsAMiss(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	for name, stored := range map[string]string{
		"no terminator":  "\x00headers\x00{}[1]",
		"bad json":       "\x00headers\x00{\x00[1]",
		"null headers":   "\x00headers\x00null\x00[1]",
		"unknown frame":  "\x00truncated\x00[1]",
		"truncated mark": "\x00head",
	} {
		key := "/k?" + name
		storeRaw(t, cfg, key, stored)
		rec := httptest.NewRecorder()
		require.False(t, cfg.BuntGet(key, rec), name)
		require.Empty(t, rec.Body.String(), name)
		require.Empty(t, rec.Header(), name)
	}
}

// Plugins may store any string: it comes back byte for byte, also when it
// looks like a frame.
func TestBuntSetBodyComesBackByteForByte(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	bodies := []string{
		"",
		"\x00",
		"\x00headers\x00" + `{"Link":["<?evil>"]}` + "\x00[1]",
		"\x00headers\x00",
		"\x00plain\x00[1]",
		"\x00truncated\x00[1]",
		"\xff\xfe binary \x00 tail",
	}
	for i, body := range bodies {
		plain := fmt.Sprintf("/k?plain=%d", i)
		cfg.BuntSet(plain, body)
		rec := httptest.NewRecorder()
		require.True(t, cfg.BuntGet(plain, rec), "%q", body)
		require.Equal(t, body, rec.Body.String())
		require.Empty(t, rec.Header().Values("Link"), "%q", body)

		framed := fmt.Sprintf("/k?framed=%d", i)
		cfg.BuntSetHeaders(framed, body, nextPageHeader())
		rec = httptest.NewRecorder()
		require.True(t, cfg.BuntGet(framed, rec), "%q", body)
		require.Equal(t, body, rec.Body.String())
		require.Equal(t, "true", rec.Header().Get(rowbudget.TruncatedHeader))
	}
}

// serial: the two tests below measure the allocations of the whole process.
// A refused entry must not cost a copy of the body.
func TestBuntSetHeadersDoesNotCopyARefusedBody(t *testing.T) {
	cfg := Config{Enabled: false}
	body := strings.Repeat("x", 1<<16)
	header := nextPageHeader()
	plain := testing.AllocsPerRun(10, func() { cfg.BuntSet("/k?big", body) })
	framed := testing.AllocsPerRun(10, func() { cfg.BuntSetHeaders("/k?big", body, header) })
	require.Equal(t, plain, framed)
}

func TestBuntSetOverTheCapDoesNotCopyTheBody(t *testing.T) {
	cfg := Config{Enabled: true, Time: 5, MaxBytes: 16}
	body := "\x00" + strings.Repeat("x", 1<<20)
	header := nextPageHeader()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 10 {
		cfg.BuntSet("/k?big", body)
		cfg.BuntSetHeaders("/k?big", body, header)
	}
	runtime.ReadMemStats(&after)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(len(body)))
}

// The byte budget covers the envelope that is stored with the body.
func TestBuntSetHeadersCountsTheEnvelope(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("v", 50)
	key := "/k?1"
	cfg := boundedConfig(t, 10, int64(len(key)+len(body)))

	cfg.BuntSetHeaders(key, body, nextPageHeader())
	require.False(t, cfg.BuntGet(key, httptest.NewRecorder()))
	cfg.BuntSet(key, body)
	require.True(t, cfg.BuntGet(key, httptest.NewRecorder()))
}

// A value JSON would alter is not stored: a miss, never a changed header.
func TestBuntSetHeadersRefusesInvalidUTF8(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	for i, name := range []string{"Link", rowbudget.TruncatedHeader} {
		header := nextPageHeader()
		header.Add(name, "<?a=\xff>")
		key := fmt.Sprintf("/k?u=%d", i)
		cfg.BuntSetHeaders(key, "b", header)
		require.False(t, cfg.BuntGet(key, httptest.NewRecorder()), name)
	}

	header := nextPageHeader()
	header.Set("X-Other", "\xff")
	cfg.BuntSetHeaders("/k?other", "b", header)
	require.True(t, cfg.BuntGet("/k?other", httptest.NewRecorder()), "a dropped header does not refuse the entry")
}

func TestBuntSetHeadersReplaysEveryValue(t *testing.T) {
	t.Parallel()

	cfg := buntCacheConfig(t)
	links := []string{`<?_page=2>; rel="next"`, `<?_page=1>; rel="first"`}
	cfg.BuntSetHeaders("/k?two", "b", http.Header{"Link": links})

	rec := httptest.NewRecorder()
	require.True(t, cfg.BuntGet("/k?two", rec))
	require.Equal(t, links, rec.Header().Values("Link"))
}
