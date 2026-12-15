package timescaledb_test

import (
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
)

// serial: fixed registry name itest/lifecycle and row "registry-lifecycle" in test7 (helpers/query_registry.go)
func TestTimescaleQueryRegistryLifecycle(t *testing.T) {
	// The TimescaleDB wrapper must expose the postgres registry and script
	// permissions; without them the queries server would not even start.
	helpers.RunQueryRegistryLifecycle(t, helpers.QueryRegistryTarget{
		BaseURL:   helpers.QueriesServerURL(t),
		Database:  "prest-test",
		AdminUser: "test@postgres.rest",
		AdminPass: "123456",
		JWTKey:    "integration-test-secret-key-32b!!",
	})
}
