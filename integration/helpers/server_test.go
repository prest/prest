package helpers

import "testing"

// The cache-settings and expose helpers read their service URL from the
// environment the compose tests service sets, trimming a trailing slash.
func TestServiceURLHelpers(t *testing.T) {
	cases := []struct {
		name string
		env  string
		get  func(*testing.T) string
	}{
		{"cache request settings", "PREST_CACHE_SETTINGS_TEST_URL", CacheRequestSettingsServerURL},
		{"expose", "PREST_EXPOSE_TEST_URL", ExposeServerURL},
		{"registry restrict", "PREST_REGISTRY_RESTRICT_TEST_URL", RegistryRestrictServerURL},
		{"mysql listing acl", "PREST_MYSQL_LISTING_ACL_TEST_URL", MySQLListingACLServerURL},
		{"row budget", "PREST_IT_BUDGET_URL", BudgetServerURL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.env, " http://svc:3007/ ")
			if got := tc.get(t); got != "http://svc:3007" {
				t.Fatalf("%s: got %q, want %q", tc.env, got, "http://svc:3007")
			}
		})
	}
}

func runDetached(f func(*testing.T)) *testing.T {
	st := &testing.T{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f(st)
	}()
	<-done
	return st
}

func TestCacheBoundedServerURL(t *testing.T) {
	t.Setenv("PREST_CACHE_BOUNDED_TEST_URL", "http://bounded:3016/")
	if got := CacheBoundedServerURL(t); got != "http://bounded:3016" {
		t.Fatalf("got %q", got)
	}
}

func TestCacheRewriteServerURL(t *testing.T) {
	t.Setenv("PREST_CACHE_REWRITE_TEST_URL", "http://rewrite:3017/")
	if got := CacheRewriteServerURL(t); got != "http://rewrite:3017" {
		t.Fatalf("got %q", got)
	}
}

func TestCacheStoreDirs(t *testing.T) {
	cases := []struct {
		name           string
		urlKey, dirKey string
		get            func(*testing.T) string
	}{
		{"cache", "PREST_CACHE_TEST_URL", "PREST_CACHE_STORE_DIR", CacheStoreDir},
		{"settings", "PREST_CACHE_SETTINGS_TEST_URL", "PREST_CACHE_SETTINGS_STORE_DIR", CacheSettingsStoreDir},
		{"rewrite", "PREST_CACHE_REWRITE_TEST_URL", "PREST_CACHE_REWRITE_STORE_DIR", CacheRewriteStoreDir},
	}
	for _, tc := range cases {
		t.Run(tc.name+" configured", func(t *testing.T) {
			t.Setenv(tc.urlKey, "http://svc:1")
			t.Setenv(tc.dirKey, " /store ")
			if got := tc.get(t); got != "/store" {
				t.Fatalf("got %q", got)
			}
		})
		t.Run(tc.name+" unset skips", func(t *testing.T) {
			t.Setenv(tc.urlKey, "")
			t.Setenv(tc.dirKey, "")
			if st := runDetached(func(x *testing.T) { tc.get(x) }); !st.Skipped() {
				t.Fatal("expected skip")
			}
		})
		t.Run(tc.name+" missing dir fails", func(t *testing.T) {
			t.Setenv(tc.urlKey, "http://svc:1")
			t.Setenv(tc.dirKey, "")
			if st := runDetached(func(x *testing.T) { tc.get(x) }); !st.Failed() {
				t.Fatal("expected failure")
			}
		})
	}
}

// The SQLite stack's helpers read the URL the compose tests service sets for
// each prestd service, and skip when the stack is not deployed.
func TestSQLiteServiceURLHelpers(t *testing.T) {
	cases := []struct {
		name string
		env  string
		get  func(*testing.T) string
	}{
		{"wal", "PREST_SQLITE_WAL_TEST_URL", SQLiteWALServerURL},
		{"acl", "PREST_SQLITE_ACL_TEST_URL", SQLiteACLServerURL},
		{"read only", "PREST_SQLITE_READONLY_TEST_URL", SQLiteReadOnlyServerURL},
	}
	for _, tc := range cases {
		t.Run(tc.name+" configured", func(t *testing.T) {
			t.Setenv(tc.env, " http://svc:3001/ ")
			if got := tc.get(t); got != "http://svc:3001" {
				t.Fatalf("%s: got %q", tc.env, got)
			}
		})
		t.Run(tc.name+" unset skips", func(t *testing.T) {
			t.Setenv(tc.env, "")
			if st := runDetached(func(x *testing.T) { tc.get(x) }); !st.Skipped() {
				t.Fatal("expected skip")
			}
		})
	}
}

// SQLiteDataDir is the data volume mounted in the tests container: it skips
// without a deployed stack and fails when the stack is up without the mount.
func TestSQLiteDataDir(t *testing.T) {
	t.Run("configured", func(t *testing.T) {
		t.Setenv("PREST_TEST_URL", "http://svc:3000")
		t.Setenv("PREST_SQLITE_DATA_DIR", " /data ")
		if got := SQLiteDataDir(t); got != "/data" {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("stack not deployed skips", func(t *testing.T) {
		t.Setenv("PREST_TEST_URL", "")
		t.Setenv("PREST_SQLITE_DATA_DIR", "")
		if st := runDetached(func(x *testing.T) { SQLiteDataDir(x) }); !st.Skipped() {
			t.Fatal("expected skip")
		}
	})
	t.Run("missing mount fails", func(t *testing.T) {
		t.Setenv("PREST_TEST_URL", "http://svc:3000")
		t.Setenv("PREST_SQLITE_DATA_DIR", "")
		if st := runDetached(func(x *testing.T) { SQLiteDataDir(x) }); !st.Failed() {
			t.Fatal("expected failure")
		}
	})
}
