package config

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prest/prest/v2/cache"
	"github.com/stretchr/testify/require"
)

func TestEnsureDir(t *testing.T) {
	t.Run("creates missing directory", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "nested", "queries")
		require.NoError(t, ensureDir(path))
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.True(t, info.IsDir())
	})

	t.Run("existing writable directory", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, ensureDir(t.TempDir()))
	})

	t.Run("path is not a directory", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(path, []byte("x"), 0600))
		err := ensureDir(path)
		require.Error(t, err)
		require.Contains(t, err.Error(), "not a directory")
	})

	t.Run("cannot create directory in read-only parent", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		parent := filepath.Join(base, "readonly-parent")
		require.NoError(t, os.Mkdir(parent, 0500))
		err := ensureDir(filepath.Join(parent, "child"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "create directory")
	})

	t.Run("directory not writable", func(t *testing.T) {
		path := t.TempDir()
		require.NoError(t, os.Chmod(path, 0000))
		t.Cleanup(func() { _ = os.Chmod(path, 0700) })
		err := ensureDir(path)
		require.Error(t, err)
		require.Contains(t, err.Error(), "not writable")
	})
}

func TestEnsureCacheStorage(t *testing.T) {
	t.Run("ok configured path", func(t *testing.T) {
		t.Parallel()
		storagePath := t.TempDir()
		cfg := &Prest{Cache: cache.Config{Enabled: true, StoragePath: storagePath}}
		ensureCacheStorage(cfg)
		require.True(t, cfg.Cache.Enabled)
		require.Equal(t, storagePath, cfg.Cache.StoragePath)
	})

	t.Run("falls back to default path", func(t *testing.T) {
		t.Chdir(t.TempDir())
		cfg := &Prest{Cache: cache.Config{Enabled: true, StoragePath: inaccessiblePath(t)}}
		ensureCacheStorage(cfg)
		require.True(t, cfg.Cache.Enabled)
		require.Equal(t, defaultCacheStoragePath, cfg.Cache.StoragePath)
	})

	t.Run("disables cache when default storage path unavailable", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Chdir(tempDir)
		require.NoError(t, os.Chmod(tempDir, 0000))
		t.Cleanup(func() { _ = os.Chmod(tempDir, 0700) })

		cfg := &Prest{Cache: cache.Config{Enabled: true, StoragePath: defaultCacheStoragePath}}
		ensureCacheStorage(cfg)
		require.False(t, cfg.Cache.Enabled)
	})

	t.Run("disables cache when configured and fallback paths fail", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Chdir(tempDir)
		require.NoError(t, os.Chmod(tempDir, 0000))
		t.Cleanup(func() { _ = os.Chmod(tempDir, 0700) })

		cfg := &Prest{Cache: cache.Config{Enabled: true, StoragePath: inaccessiblePath(t)}}
		ensureCacheStorage(cfg)
		require.False(t, cfg.Cache.Enabled)
	})
}

// The cache bounds come from cache.maxentries and cache.maxbytes (or their
// PREST_ env vars). A value <= 0 or one that does not parse warns once, naming
// the key, and falls back to the default: the bound is never switched off.
func TestLoadCacheBounds(t *testing.T) {
	const warn = "config key invalid, using default"
	tests := []struct {
		name        string
		entries     string
		bytes       string
		wantEntries int
		wantBytes   int64
		warnKeys    []string
	}{
		{name: "defaults", wantEntries: 10000, wantBytes: 67108864},
		{name: "env values", entries: "50", bytes: "2048", wantEntries: 50, wantBytes: 2048},
		{name: "maxentries zero", entries: "0", wantEntries: 10000, wantBytes: 67108864, warnKeys: []string{"cache.maxentries"}},
		{name: "maxentries negative", entries: "-3", wantEntries: 10000, wantBytes: 67108864, warnKeys: []string{"cache.maxentries"}},
		{name: "maxentries not a number", entries: "abc", wantEntries: 10000, wantBytes: 67108864, warnKeys: []string{"cache.maxentries"}},
		{name: "maxbytes zero", bytes: "0", wantEntries: 10000, wantBytes: 67108864, warnKeys: []string{"cache.maxbytes"}},
		{name: "maxbytes negative", bytes: "-3", wantEntries: 10000, wantBytes: 67108864, warnKeys: []string{"cache.maxbytes"}},
		{name: "maxbytes not a number", bytes: "abc", wantEntries: 10000, wantBytes: 67108864, warnKeys: []string{"cache.maxbytes"}},
		{name: "both invalid", entries: "abc", bytes: "-1", wantEntries: 10000, wantBytes: 67108864, warnKeys: []string{"cache.maxentries", "cache.maxbytes"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
			if tc.entries != "" {
				t.Setenv("PREST_CACHE_MAXENTRIES", tc.entries)
			}
			if tc.bytes != "" {
				t.Setenv("PREST_CACHE_MAXBYTES", tc.bytes)
			}
			buf := captureSlog(t)

			v, _ := viperCfg()
			cfg := &Prest{}
			loadCacheConfig(v, cfg)

			require.Equal(t, tc.wantEntries, cfg.Cache.MaxEntries)
			require.Equal(t, tc.wantBytes, cfg.Cache.MaxBytes)
			require.Equal(t, len(tc.warnKeys), strings.Count(buf.String(), warn), buf.String())
			for _, k := range tc.warnKeys {
				require.Equal(t, 1, strings.Count(buf.String(), "key="+k+" "), buf.String())
			}
		})
	}
}

// A cache time <= 0, globally or for an endpoint, stores nothing for that
// scope. Load keeps the value (raising it would start caching) and warns once
// per setting, naming it. Positive times, however large, load unchanged and
// do not warn (the TTL clamp lives in cache.BuntSet).
func TestLoadCacheTimeNonPositiveWarns(t *testing.T) {
	const warn = "cache time not positive, nothing is stored"
	tests := []struct {
		name      string
		env       string
		toml      string
		wantTime  int
		wantWarns []string
	}{
		{name: "time 0", env: "0", wantTime: 0, wantWarns: []string{"key=cache.time "}},
		{name: "time -1", env: "-1", wantTime: -1, wantWarns: []string{"key=cache.time "}},
		{
			name:      "endpoint without time",
			toml:      "[cache]\ntime = 10\n[[cache.endpoints]]\nendpoint = \"/prest/public/test\"\nenabled = true\n[[cache.endpoints]]\nendpoint = \"/prest/public/ok\"\ntime = 5\n",
			wantTime:  10,
			wantWarns: []string{"endpoint=/prest/public/test "},
		},
		{
			name:     "positive times",
			toml:     "[cache]\ntime = 10\n[[cache.endpoints]]\nendpoint = \"/prest/public/ok\"\ntime = 5\n",
			wantTime: 10,
		},
		{name: "huge time", env: "9223372036854775807", wantTime: math.MaxInt},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conf := filepath.Join(t.TempDir(), "prest.toml")
			require.NoError(t, os.WriteFile(conf, []byte(tc.toml), 0o600))
			t.Setenv("PREST_CONF", conf)
			if tc.env != "" {
				t.Setenv("PREST_CACHE_TIME", tc.env)
			}
			buf := captureSlog(t)

			v, _ := viperCfg()
			require.NoError(t, v.ReadInConfig())
			cfg := &Prest{}
			loadCacheConfig(v, cfg)

			require.Equal(t, tc.wantTime, cfg.Cache.Time)
			require.Equal(t, len(tc.wantWarns), strings.Count(buf.String(), warn), buf.String())
			for _, w := range tc.wantWarns {
				require.Equal(t, 1, strings.Count(buf.String(), w), buf.String())
			}
		})
	}
}

func inaccessiblePath(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	restricted := filepath.Join(base, "restricted")
	require.NoError(t, os.Mkdir(restricted, 0700))
	target := filepath.Join(restricted, "target")
	require.NoError(t, os.Chmod(restricted, 0000))
	t.Cleanup(func() { _ = os.Chmod(restricted, 0700) })
	return target
}

func TestCacheKeyScopeFollowsMaxRows(t *testing.T) {
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("PREST_HTTP_MAX_ROWS", "500")
	v, configPath := viperCfg()
	cfg := &Prest{}
	require.NoError(t, Parse(v, cfg, configPath))
	require.Equal(t, "response-headers;max_rows=500", cfg.Cache.KeyScope)
}
