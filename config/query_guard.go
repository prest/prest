package config

import (
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"

	"github.com/spf13/viper"
)

type QueryGuardPolicy struct {
	RejectSeqScan         bool     `mapstructure:"reject_seq_scan"`
	RejectParallelSeqScan bool     `mapstructure:"reject_parallel_seq_scan"`
	MaxCost               float64  `mapstructure:"max_cost"`
	MaxRows               float64  `mapstructure:"max_rows"`
	RequireIndexUsage     bool     `mapstructure:"require_index_usage"`
	MaxJoins              int      `mapstructure:"max_joins"`
	AllowTables           []string `mapstructure:"allow_tables"`
}

type QueryGuardConf struct {
	Enabled   bool
	Default   QueryGuardPolicy
	Databases map[string]QueryGuardPolicy
}

func parseQueryGuardConfig(v *viper.Viper, cfg *Prest) {
	g := &cfg.QueryGuard
	g.Enabled = v.GetBool("query_guard.enabled")
	g.Default = readQueryGuardPolicy(v, "query_guard", QueryGuardPolicy{})
	g.Databases = parseQueryGuardDatabases(v, g.Default)

	if g.Enabled && isEmptyQueryGuardPolicy(g.Default) && len(g.Databases) == 0 {
		slog.Warn("query_guard.enabled is set but no rule is configured; no query will be rejected")
	}
}

func readQueryGuardPolicy(v *viper.Viper, prefix string, base QueryGuardPolicy) QueryGuardPolicy {
	policy := base
	if v.IsSet(prefix + ".reject_seq_scan") {
		policy.RejectSeqScan = v.GetBool(prefix + ".reject_seq_scan")
	}
	if v.IsSet(prefix + ".reject_parallel_seq_scan") {
		policy.RejectParallelSeqScan = v.GetBool(prefix + ".reject_parallel_seq_scan")
	}
	if v.IsSet(prefix + ".require_index_usage") {
		policy.RequireIndexUsage = v.GetBool(prefix + ".require_index_usage")
	}
	if v.IsSet(prefix + ".max_cost") {
		policy.MaxCost = queryGuardLimit(v, prefix+".max_cost", base.MaxCost)
	}
	if v.IsSet(prefix + ".max_rows") {
		policy.MaxRows = queryGuardLimit(v, prefix+".max_rows", base.MaxRows)
	}
	if v.IsSet(prefix + ".max_joins") {
		policy.MaxJoins = int(queryGuardLimit(v, prefix+".max_joins", float64(base.MaxJoins)))
	}
	if v.IsSet(prefix + ".allow_tables") {
		policy.AllowTables = queryGuardTables(v, prefix+".allow_tables")
	}
	return policy
}

func queryGuardLimit(v *viper.Viper, key string, inherited float64) float64 {
	value, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(v.Get(key))), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		slog.Warn("config key is not a finite number, inherited limit kept", "key", key, "inherited", inherited)
		return inherited
	}
	return nonNegativeFloat(value, key)
}

func queryGuardTables(v *viper.Viper, key string) []string {
	raw, ok := v.Get(key).(string)
	if !ok {
		return v.GetStringSlice(key)
	}
	var tables []string
	for _, entry := range strings.Split(raw, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			tables = append(tables, entry)
		}
	}
	return tables
}

func parseQueryGuardDatabases(v *viper.Viper, base QueryGuardPolicy) map[string]QueryGuardPolicy {
	raw := v.GetStringMap("query_guard.databases")
	if len(raw) == 0 {
		return nil
	}
	policies := make(map[string]QueryGuardPolicy, len(raw))
	for alias := range raw {
		alias = strings.ToLower(strings.TrimSpace(alias))
		if alias == "" {
			slog.Warn("query guard policy skipped: empty database alias")
			continue
		}
		policies[alias] = readQueryGuardPolicy(v, "query_guard.databases."+alias, base)
	}
	if len(policies) == 0 {
		return nil
	}
	return policies
}

func nonNegativeFloat(value float64, key string) float64 {
	if value < 0 {
		slog.Warn("config key negative, limit disabled", "key", key, "value", value)
		return 0
	}
	return value
}

func isEmptyQueryGuardPolicy(p QueryGuardPolicy) bool {
	return !p.RejectSeqScan &&
		!p.RejectParallelSeqScan &&
		!p.RequireIndexUsage &&
		p.MaxCost <= 0 &&
		p.MaxRows <= 0 &&
		p.MaxJoins <= 0
}
