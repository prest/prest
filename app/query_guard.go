package app

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/queryplan"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/controllers"
	"github.com/prest/prest/v2/queryguard"
)

func applyQueryGuard(cfg *config.Prest, deps *controllers.Deps, registry adapters.Registry) error {
	if cfg == nil || !cfg.QueryGuard.Enabled {
		return nil
	}
	policies := queryGuardPolicies(cfg.QueryGuard)
	if policies.IsZero() {
		return nil
	}
	enforcer := queryguard.NewEnforcer(policies)
	if err := requireQueryPlanners(enforcer, deps.Executor, registry); err != nil {
		return fmt.Errorf("query guard: %w", err)
	}
	deps.QueryGuard = enforcer
	slog.Info("query guard enabled", "databases_with_override", len(policies.Databases))
	return nil
}

func requireQueryPlanners(enforcer *queryguard.Enforcer, fallback adapters.QueryExecutor, registry adapters.Registry) error {
	var aliases []string
	if registry != nil {
		aliases = registry.GetAll()
	}
	if len(aliases) == 0 {
		return requireQueryPlanner(enforcer, "", fallback)
	}
	seen := make(map[string]string, len(aliases))
	for _, alias := range aliases {
		folded := strings.ToLower(alias)
		if other, ok := seen[folded]; ok {
			return fmt.Errorf("database aliases %q and %q differ only by case, and policies match aliases case-insensitively", other, alias)
		}
		seen[folded] = alias
		adapter, err := registry.Get(alias)
		if err != nil {
			return fmt.Errorf("database %q: %w", alias, err)
		}
		if err := requireQueryPlanner(enforcer, alias, adapter); err != nil {
			return err
		}
	}
	return nil
}

func requireQueryPlanner(enforcer *queryguard.Enforcer, alias string, executor adapters.QueryExecutor) error {
	if !enforcer.Enforces(alias) {
		return nil
	}
	if _, ok := executor.(queryplan.Planner); ok {
		return nil
	}
	return fmt.Errorf("database %q: %w", alias, queryguard.ErrPlannerUnsupported)
}

func queryGuardPolicies(conf config.QueryGuardConf) queryguard.Policies {
	policies := queryguard.Policies{Default: toQueryGuardPolicy(conf.Default)}
	if len(conf.Databases) == 0 {
		return policies
	}
	policies.Databases = make(map[string]queryguard.Policy, len(conf.Databases))
	for alias, policy := range conf.Databases {
		policies.Databases[alias] = toQueryGuardPolicy(policy)
	}
	return policies
}

func toQueryGuardPolicy(p config.QueryGuardPolicy) queryguard.Policy {
	return queryguard.Policy{
		RejectSeqScan:         p.RejectSeqScan,
		RejectParallelSeqScan: p.RejectParallelSeqScan,
		MaxCost:               p.MaxCost,
		MaxRows:               p.MaxRows,
		RequireIndexUsage:     p.RequireIndexUsage,
		MaxJoins:              p.MaxJoins,
		AllowTables:           p.AllowTables,
	}
}
