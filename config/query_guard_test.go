package config

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// Query Guard is opt-in: without configuration nothing is enforced.
func TestParseQueryGuardDefaults(t *testing.T) {
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))

	v, configPath := viperCfg()
	cfg := &Prest{}
	require.NoError(t, Parse(v, cfg, configPath))

	require.False(t, cfg.QueryGuard.Enabled)
	require.True(t, isEmptyQueryGuardPolicy(cfg.QueryGuard.Default))
	require.Nil(t, cfg.QueryGuard.Databases)
}

// Every rule from the [query_guard] section reaches the default policy.
func TestParseQueryGuardFullPolicy(t *testing.T) {
	t.Parallel()

	v := viper.New()
	v.Set("query_guard.enabled", true)
	v.Set("query_guard.reject_seq_scan", true)
	v.Set("query_guard.reject_parallel_seq_scan", true)
	v.Set("query_guard.max_cost", 50000)
	v.Set("query_guard.max_rows", 100000)
	v.Set("query_guard.require_index_usage", true)
	v.Set("query_guard.max_joins", 3)
	v.Set("query_guard.allow_tables", []string{"lookup", "countries"})

	cfg := &Prest{}
	parseQueryGuardConfig(v, cfg)

	require.True(t, cfg.QueryGuard.Enabled)
	require.Equal(t, QueryGuardPolicy{
		RejectSeqScan:         true,
		RejectParallelSeqScan: true,
		MaxCost:               50000,
		MaxRows:               100000,
		RequireIndexUsage:     true,
		MaxJoins:              3,
		AllowTables:           []string{"lookup", "countries"},
	}, cfg.QueryGuard.Default)
}

// Env overrides use the PREST_QUERY_GUARD_* prefix.
func TestParseQueryGuardEnvOverride(t *testing.T) {
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("PREST_QUERY_GUARD_ENABLED", "true")
	t.Setenv("PREST_QUERY_GUARD_REJECT_SEQ_SCAN", "true")
	t.Setenv("PREST_QUERY_GUARD_MAX_COST", "1234.5")
	t.Setenv("PREST_QUERY_GUARD_MAX_JOINS", "2")

	v, configPath := viperCfg()
	cfg := &Prest{}
	require.NoError(t, Parse(v, cfg, configPath))

	require.True(t, cfg.QueryGuard.Enabled)
	require.True(t, cfg.QueryGuard.Default.RejectSeqScan)
	require.Equal(t, 1234.5, cfg.QueryGuard.Default.MaxCost)
	require.Equal(t, 2, cfg.QueryGuard.Default.MaxJoins)
}

// An environment list is comma-separated. Left to viper it would be split on
// whitespace, turning "lookup,public.countries" into one entry that matches no
// table and exempts nothing.
func TestParseQueryGuardAllowTablesFromEnv(t *testing.T) {
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("PREST_QUERY_GUARD_ENABLED", "true")
	t.Setenv("PREST_QUERY_GUARD_REJECT_SEQ_SCAN", "true")
	t.Setenv("PREST_QUERY_GUARD_ALLOW_TABLES", "lookup, public.countries,,")

	v, configPath := viperCfg()
	cfg := &Prest{}
	require.NoError(t, Parse(v, cfg, configPath))

	require.Equal(t, []string{"lookup", "public.countries"}, cfg.QueryGuard.Default.AllowTables)
}

// A per-database section starts from the global policy and replaces only the
// keys it sets, so operators do not have to restate every rule.
func TestParseQueryGuardPerDatabaseOverride(t *testing.T) {
	t.Parallel()

	v := viper.New()
	v.Set("query_guard.enabled", true)
	v.Set("query_guard.reject_seq_scan", true)
	v.Set("query_guard.max_cost", 50000)
	v.Set("query_guard.databases.analytics.reject_seq_scan", false)
	v.Set("query_guard.databases.analytics.max_cost", 200000)

	cfg := &Prest{}
	parseQueryGuardConfig(v, cfg)

	require.Len(t, cfg.QueryGuard.Databases, 1)
	analytics := cfg.QueryGuard.Databases["analytics"]
	require.False(t, analytics.RejectSeqScan)
	require.Equal(t, float64(200000), analytics.MaxCost)

	// The global policy is left as configured for every other database.
	require.True(t, cfg.QueryGuard.Default.RejectSeqScan)
	require.Equal(t, float64(50000), cfg.QueryGuard.Default.MaxCost)
}

// A section whose alias is blank names no database, so it configures nothing.
func TestParseQueryGuardSkipsBlankAlias(t *testing.T) {
	t.Parallel()

	v := viper.New()
	v.Set("query_guard.enabled", true)
	v.Set("query_guard.databases", map[string]any{" ": map[string]any{"max_cost": 1}})

	cfg := &Prest{}
	parseQueryGuardConfig(v, cfg)

	require.Nil(t, cfg.QueryGuard.Databases)
}

// A negative limit would reject every query; it is treated as "no limit".
func TestParseQueryGuardRejectsNegativeLimits(t *testing.T) {
	t.Parallel()

	v := viper.New()
	v.Set("query_guard.enabled", true)
	v.Set("query_guard.max_cost", -1)
	v.Set("query_guard.max_rows", -20)
	v.Set("query_guard.max_joins", -3)

	cfg := &Prest{}
	parseQueryGuardConfig(v, cfg)

	require.Zero(t, cfg.QueryGuard.Default.MaxCost)
	require.Zero(t, cfg.QueryGuard.Default.MaxRows)
	require.Zero(t, cfg.QueryGuard.Default.MaxJoins)
}

// Enabling the guard without any rule is accepted but leaves nothing enforced.
func TestParseQueryGuardEnabledWithoutRules(t *testing.T) {
	t.Parallel()

	v := viper.New()
	v.Set("query_guard.enabled", true)

	cfg := &Prest{}
	parseQueryGuardConfig(v, cfg)

	require.True(t, cfg.QueryGuard.Enabled)
	require.True(t, isEmptyQueryGuardPolicy(cfg.QueryGuard.Default))
}

// A limit that is not a number must not silently remove the cap a database
// inherits: the bad value is ignored and the inherited limit stays in force.
func TestParseQueryGuardInvalidLimitKeepsInherited(t *testing.T) {
	t.Parallel()

	v := viper.New()
	v.Set("query_guard.enabled", true)
	v.Set("query_guard.max_cost", 100)
	v.Set("query_guard.max_rows", 50)
	v.Set("query_guard.max_joins", 2)
	v.Set("query_guard.databases.analytics.max_cost", "typo")
	v.Set("query_guard.databases.analytics.max_rows", "many")
	v.Set("query_guard.databases.analytics.max_joins", "few")
	v.Set("query_guard.databases.archive.max_cost", math.NaN())

	cfg := &Prest{}
	parseQueryGuardConfig(v, cfg)

	analytics := cfg.QueryGuard.Databases["analytics"]
	require.Equal(t, float64(100), analytics.MaxCost)
	require.Equal(t, float64(50), analytics.MaxRows)
	require.Equal(t, 2, analytics.MaxJoins)
	require.Equal(t, float64(100), cfg.QueryGuard.Databases["archive"].MaxCost)
}

// An explicit zero is still the supported way to lift an inherited limit.
func TestParseQueryGuardZeroOverrideLiftsLimit(t *testing.T) {
	t.Parallel()

	v := viper.New()
	v.Set("query_guard.enabled", true)
	v.Set("query_guard.max_cost", 100)
	v.Set("query_guard.max_joins", 2)
	v.Set("query_guard.databases.analytics.max_cost", 0)
	v.Set("query_guard.databases.analytics.max_joins", "0")

	cfg := &Prest{}
	parseQueryGuardConfig(v, cfg)

	require.Zero(t, cfg.QueryGuard.Databases["analytics"].MaxCost)
	require.Zero(t, cfg.QueryGuard.Databases["analytics"].MaxJoins)
}

// NaN compares false against every estimate, so it would switch planning on for
// a limit that can never reject. It is dropped like any other invalid number.
func TestParseQueryGuardNaNLimitIsIgnored(t *testing.T) {
	t.Parallel()

	v := viper.New()
	v.Set("query_guard.enabled", true)
	v.Set("query_guard.max_cost", math.NaN())
	v.Set("query_guard.max_rows", "NaN")

	cfg := &Prest{}
	parseQueryGuardConfig(v, cfg)

	require.Zero(t, cfg.QueryGuard.Default.MaxCost)
	require.Zero(t, cfg.QueryGuard.Default.MaxRows)
	require.True(t, isEmptyQueryGuardPolicy(cfg.QueryGuard.Default))
}
