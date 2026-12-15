package helpers

import (
	"os"
	"sync"
	"testing"
)

// Serial: uses t.Setenv.
func TestLoadTestConfigSetsConfEnvBeforeSkip(t *testing.T) {
	t.Setenv("PREST_TEST_URL", "")
	t.Setenv("PREST_CONF", "")
	// Re-arm the once so the test is repeatable (-count>1); it is spent after the first run.
	envOnce = sync.Once{}
	t.Cleanup(func() { envOnce = sync.Once{} })
	t.Run("skips without a stack", func(t *testing.T) {
		LoadTestConfig(t)
		t.Fatal("expected LoadTestConfig to skip without PREST_TEST_URL")
	})
	if got, want := os.Getenv("PREST_CONF"), TestConfigPath(); got != want {
		t.Fatalf("PREST_CONF = %q, want %q", got, want)
	}
}
