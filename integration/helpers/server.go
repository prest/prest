package helpers

import (
	"os"
	"strings"
	"testing"
)

const deploySkipMsg = "deployed prestd not configured; run make test-integration"

// ServerURL returns the base URL for the default integration prestd service.
func ServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_TEST_URL")
}

// MultiClusterServerURL returns the base URL for the multi-cluster prestd service.
func MultiClusterServerURL(t *testing.T) string {
	t.Helper()
	if SecondaryClusterHost() == "" {
		t.Skip("secondary postgres cluster not configured")
	}
	return envURL(t, "PREST_MULTICLUSTER_TEST_URL")
}

// SameHostServerURL returns the base URL for the prestd service whose registry
// aliases (main, tenant, down) map to databases on one Postgres host.
func SameHostServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_SAMEHOST_TEST_URL")
}

// AuthServerURL returns the base URL for the auth-enabled prestd service.
func AuthServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_AUTH_TEST_URL")
}

// QueriesServerURL returns the base URL for the database-queries prestd service.
func QueriesServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_QUERIES_TEST_URL")
}

// QueryGuardServerURL returns the base URL for the prestd service running with
// Query Guard enabled (see testdata/prest_query_guard.toml).
func QueryGuardServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_QUERY_GUARD_TEST_URL")
}

// BudgetServerURL returns the base URL for the prestd service started with
// PREST_HTTP_MAX_ROWS=20 against the prest-budget database.
func BudgetServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_IT_BUDGET_URL")
}

// TimezoneServerURL returns the base URL for the prestd service started with
// PREST_PG_TIMEZONE=America/Sao_Paulo.
func TimezoneServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_TIMEZONE_TEST_URL")
}

// AllowedHostsServerURL returns the base URL for the prestd service started
// with PREST_HTTP_ALLOWED_HOSTS, which serves only its own service name and
// 127.0.0.1 (its healthcheck).
func AllowedHostsServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_ALLOWED_HOSTS_TEST_URL")
}

// RequestIDServerURL returns the base URL for the prestd service started with
// PREST_HTTP_REQUEST_ID_HEADER=X-Request-Id.
func RequestIDServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_REQUEST_ID_TEST_URL")
}

// RequestSettingsServerURL returns the base URL for the prestd service started
// with PREST_PG_REQUEST_SETTINGS=true (the auth-enabled service).
func RequestSettingsServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_REQUEST_SETTINGS_TEST_URL")
}

// RegistryServerURL returns the base URL for the prestd service configured with
// a [[databases]] registry (MySQL: testdata/prest_mysql_registry.toml).
func RegistryServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_REGISTRY_TEST_URL")
}

// CacheServerURL returns the base URL for the cache+auth+ACL-enabled prestd
// service (testdata/prest_cache.toml), used to test per-identity cache scoping.
func CacheServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_CACHE_TEST_URL")
}

// CacheRequestSettingsServerURL returns the base URL for the prestd service
// with cache, auth and pg.request_settings on (testdata/prest_cache_settings.toml),
// used to test that cached responses are keyed on the request settings.
func CacheRequestSettingsServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_CACHE_SETTINGS_TEST_URL")
}

// CacheBoundedServerURL returns the base URL for the cache prestd service run
// with PREST_CACHE_MAXENTRIES=5 and its own storage path. Only
// TestCacheBoundedAtCap may use it: the cap is shared by every client.
func CacheBoundedServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_CACHE_BOUNDED_TEST_URL")
}

// CacheStoreDir returns the directory where the cache service
// (CacheServerURL) keeps its store, mounted read-only into the tests
// container. It skips when the service is not deployed and fails when the
// service is deployed but the mount is not configured.
func CacheStoreDir(t *testing.T) string {
	t.Helper()
	return storeDir(t, "PREST_CACHE_TEST_URL", "PREST_CACHE_STORE_DIR")
}

// CacheSettingsStoreDir is CacheStoreDir for the cache and request-settings
// service (CacheRequestSettingsServerURL).
func CacheSettingsStoreDir(t *testing.T) string {
	t.Helper()
	return storeDir(t, "PREST_CACHE_SETTINGS_TEST_URL", "PREST_CACHE_SETTINGS_STORE_DIR")
}

// CacheRewriteServerURL returns the base URL for the cache prestd service
// whose test6 route is whitelisted, so every request rewrites its entry.
func CacheRewriteServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_CACHE_REWRITE_TEST_URL")
}

// CacheRewriteStoreDir is CacheStoreDir for the rewrite service
// (CacheRewriteServerURL).
func CacheRewriteStoreDir(t *testing.T) string {
	t.Helper()
	return storeDir(t, "PREST_CACHE_REWRITE_TEST_URL", "PREST_CACHE_REWRITE_STORE_DIR")
}

func storeDir(t *testing.T, urlKey, dirKey string) string {
	t.Helper()
	envURL(t, urlKey)
	dir := strings.TrimSpace(os.Getenv(dirKey))
	if dir == "" {
		t.Fatalf("%s is set but %s is not: mount the service's cache volume into the tests container", urlKey, dirKey)
	}
	return dir
}

// ExposeServerURL returns the base URL for the prestd service with [expose]
// enabled and every listing off (testdata/prest_expose.toml).
func ExposeServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_EXPOSE_TEST_URL")
}

func MySQLListingACLServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_MYSQL_LISTING_ACL_TEST_URL")
}

// RegistryRestrictServerURL returns the base URL for the prestd service in
// registry mode with access.restrict=true and alias-scoped table rules
// (testdata/prest_registry_restrict.toml).
func RegistryRestrictServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_REGISTRY_RESTRICT_TEST_URL")
}

// CacheRedisURL returns the URL of the Redis cache store backend, reached as
// a user that is denied scripting.
func CacheRedisURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_CACHE_REDIS_TEST_URL")
}

func envURL(t *testing.T, key string) string {
	t.Helper()
	u := strings.TrimSpace(os.Getenv(key))
	if u == "" {
		t.Skip(deploySkipMsg)
	}
	return strings.TrimRight(u, "/")
}

// GuardServerURL returns the base URL for the guard-enabled prestd service
// backed by the in-memory cache store.
func GuardServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_GUARD_TEST_URL")
}

// GuardRedisServerURLs returns the base URLs of the two guard-enabled prestd
// services that share one Redis cache store.
func GuardRedisServerURLs(t *testing.T) (string, string) {
	t.Helper()
	return envURL(t, "PREST_GUARD_REDIS_A_TEST_URL"), envURL(t, "PREST_GUARD_REDIS_B_TEST_URL")
}

// GuardPassiveServerURL returns the base URL for the guard-enabled prestd
// service in passive mode, which logs what it would block and blocks nothing.
func GuardPassiveServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_GUARD_PASSIVE_TEST_URL")
}

// GuardStoreDownServerURLs returns the base URLs of the enforcing and the
// passive guard services whose cache store is unreachable, with no fallback.
func GuardStoreDownServerURLs(t *testing.T) (string, string) {
	t.Helper()
	return envURL(t, "PREST_GUARD_STORE_DOWN_TEST_URL"), envURL(t, "PREST_GUARD_PASSIVE_STORE_DOWN_TEST_URL")
}

// GuardPolicyServerURL returns the base URL of the guard service tuned by the
// operator: some CRS rules excluded and AWS clients refused.
func GuardPolicyServerURL(t *testing.T) string {
	t.Helper()
	return envURL(t, "PREST_GUARD_POLICY_TEST_URL")
}
