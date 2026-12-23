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
