package app

import (
	"context"
	"errors"
	"testing"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mock"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/adapters/queryplan"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/controllers"
	"github.com/prest/prest/v2/queryguard"
	"github.com/prest/prest/v2/registry"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// plannerAdapter is a mock adapter that can also explain statements, matching
// what the postgres adapter offers in production.
type plannerAdapter struct {
	*mockgen.MockAdapter
}

func (plannerAdapter) Explain(string, ...interface{}) (*queryplan.Node, error) {
	return &queryplan.Node{}, nil
}

func (plannerAdapter) ExplainCtx(context.Context, string, ...interface{}) (*queryplan.Node, error) {
	return &queryplan.Node{}, nil
}

func guardEnabledConf() *config.Prest {
	return &config.Prest{
		QueryGuard: config.QueryGuardConf{
			Enabled: true,
			Default: config.QueryGuardPolicy{RejectSeqScan: true},
		},
	}
}

// registryOf registers each adapter under its alias, as app.New does for the
// databases it serves.
func registryOf(t *testing.T, served map[string]adapters.Adapter) adapters.Registry {
	t.Helper()
	reg := registry.NewRegistry()
	for alias, adapter := range served {
		require.NoError(t, reg.Register(alias, adapter))
	}
	return reg
}

// failingRegistry lists an alias it cannot resolve, the way a registry would if
// an entry disappeared between listing and lookup.
type failingRegistry struct {
	adapters.Registry
	err error
}

func (f failingRegistry) GetAll() []string { return []string{"gone"} }

func (f failingRegistry) Get(string) (adapters.Adapter, error) { return nil, f.err }

// With the guard disabled nothing is injected, so no request pays for an
// EXPLAIN round trip it did not ask for.
func TestApplyQueryGuardDisabled(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deps := controllers.Deps{Executor: mockgen.NewMockAdapter(ctrl)}

	require.NoError(t, applyQueryGuard(&config.Prest{}, &deps, nil))
	require.Nil(t, deps.QueryGuard)
	require.NoError(t, applyQueryGuard(nil, &deps, nil))
	require.Nil(t, deps.QueryGuard)
}

// Enabled without a single rule enforces nothing, so nothing is injected either.
func TestApplyQueryGuardWithoutRules(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deps := controllers.Deps{Executor: mockgen.NewMockAdapter(ctrl)}
	cfg := &config.Prest{QueryGuard: config.QueryGuardConf{Enabled: true}}

	require.NoError(t, applyQueryGuard(cfg, &deps, nil))
	require.Nil(t, deps.QueryGuard)
}

// Enabling the guard injects it for the handlers to apply to the executor of
// each request. The general executor is left alone: auth, catalog and script
// statements keep running undecorated.
func TestApplyQueryGuardEnabled(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	general := plannerAdapter{mockgen.NewMockAdapter(ctrl)}
	served := plannerAdapter{mockgen.NewMockAdapter(ctrl)}
	deps := controllers.Deps{Executor: general}

	reg := registryOf(t, map[string]adapters.Adapter{"prest": served})
	require.NoError(t, applyQueryGuard(guardEnabledConf(), &deps, reg))

	require.IsType(t, &queryguard.Enforcer{}, deps.QueryGuard)
	require.Same(t, general.MockAdapter, deps.Executor.(plannerAdapter).MockAdapter)

	guarded := deps.QueryGuard.Wrap(served)
	require.IsType(t, &queryguard.Executor{}, guarded)
	require.Same(t, served.MockAdapter, guarded.(*queryguard.Executor).QueryExecutor.(plannerAdapter).MockAdapter)
}

// Policies are looked up by alias without regard to case, so two served
// databases whose aliases differ only by case would share one override. Turning
// the rules off for one would silently unprotect the other; startup refuses it.
func TestApplyQueryGuardRejectsAliasesDifferingOnlyByCase(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deps := controllers.Deps{Executor: plannerAdapter{mockgen.NewMockAdapter(ctrl)}}
	reg := registryOf(t, map[string]adapters.Adapter{
		"analytics": plannerAdapter{mockgen.NewMockAdapter(ctrl)},
		"Analytics": plannerAdapter{mockgen.NewMockAdapter(ctrl)},
	})

	err := applyQueryGuard(guardEnabledConf(), &deps, reg)

	require.ErrorContains(t, err, `"Analytics"`)
	require.ErrorContains(t, err, `"analytics"`)
	require.ErrorContains(t, err, "differ only by case")
	require.Nil(t, deps.QueryGuard)
}

// Deps built without a registry are served by the general executor, so that is
// the one that has to be able to plan.
func TestApplyQueryGuardChecksExecutorWithoutRegistry(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	planning := controllers.Deps{Executor: plannerAdapter{mockgen.NewMockAdapter(ctrl)}}
	require.NoError(t, applyQueryGuard(guardEnabledConf(), &planning, nil))
	require.NotNil(t, planning.QueryGuard)

	plain := controllers.Deps{Executor: mockgen.NewMockAdapter(ctrl)}
	err := applyQueryGuard(guardEnabledConf(), &plain, registry.NewRegistry())
	require.ErrorIs(t, err, queryguard.ErrPlannerUnsupported)
	require.Nil(t, plain.QueryGuard)

	missing := controllers.Deps{}
	require.ErrorIs(t, applyQueryGuard(guardEnabledConf(), &missing, nil), queryguard.ErrPlannerUnsupported)
}

// A served database whose adapter cannot explain statements cannot enforce its
// policy: startup fails, naming the database, rather than serving an
// installation that believes it is protected.
func TestApplyQueryGuardWithoutPlannerFails(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deps := controllers.Deps{Executor: plannerAdapter{mockgen.NewMockAdapter(ctrl)}}
	reg := registryOf(t, map[string]adapters.Adapter{
		"analytics": plannerAdapter{mockgen.NewMockAdapter(ctrl)},
		"legacy":    mockgen.NewMockAdapter(ctrl),
	})

	err := applyQueryGuard(guardEnabledConf(), &deps, reg)
	require.ErrorIs(t, err, queryguard.ErrPlannerUnsupported)
	require.Contains(t, err.Error(), "query guard")
	require.Contains(t, err.Error(), `"legacy"`)
	require.Nil(t, deps.QueryGuard)
}

// An engine that cannot plan may still be served next to guarded ones, as long
// as its own policy asks for nothing.
func TestApplyQueryGuardAllowsUnenforcedDatabaseWithoutPlanner(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	cfg := guardEnabledConf()
	cfg.QueryGuard.Databases = map[string]config.QueryGuardPolicy{"legacy": {}}

	deps := controllers.Deps{Executor: plannerAdapter{mockgen.NewMockAdapter(ctrl)}}
	reg := registryOf(t, map[string]adapters.Adapter{
		"analytics": plannerAdapter{mockgen.NewMockAdapter(ctrl)},
		"legacy":    mockgen.NewMockAdapter(ctrl),
	})

	require.NoError(t, applyQueryGuard(cfg, &deps, reg))
	require.NotNil(t, deps.QueryGuard)
}

// A registry that cannot hand back a database it lists leaves that database
// unverified, which is a startup failure too.
func TestApplyQueryGuardRegistryLookupFails(t *testing.T) {
	t.Parallel()

	lookupErr := errors.New("adapter not found")
	deps := controllers.Deps{}

	err := applyQueryGuard(guardEnabledConf(), &deps, failingRegistry{err: lookupErr})
	require.ErrorIs(t, err, lookupErr)
	require.Contains(t, err.Error(), `"gone"`)
}

// app.New refuses to start when the guard is enabled over an adapter that
// cannot plan.
func TestNewFailsWhenQueryGuardCannotPlan(t *testing.T) {
	t.Parallel()

	cfg := guardEnabledConf()
	cfg.Adapter = mock.New(t)
	cfg.PGDatabase = "prest"

	got, err := New(cfg)
	require.ErrorIs(t, err, queryguard.ErrPlannerUnsupported)
	require.Nil(t, got)
}

// Every configured rule reaches the domain policy, including per-database
// overrides, so nothing is silently dropped in translation.
func TestQueryGuardPolicies(t *testing.T) {
	t.Parallel()

	conf := config.QueryGuardConf{
		Enabled: true,
		Default: config.QueryGuardPolicy{
			RejectSeqScan:         true,
			RejectParallelSeqScan: true,
			MaxCost:               50000,
			MaxRows:               100000,
			RequireIndexUsage:     true,
			MaxJoins:              3,
			AllowTables:           []string{"lookup", "public.countries"},
		},
		Databases: map[string]config.QueryGuardPolicy{
			"analytics": {MaxCost: 200000},
		},
	}

	policies := queryGuardPolicies(conf)

	require.Equal(t, queryguard.Policy{
		RejectSeqScan:         true,
		RejectParallelSeqScan: true,
		MaxCost:               50000,
		MaxRows:               100000,
		RequireIndexUsage:     true,
		MaxJoins:              3,
		AllowTables:           []string{"lookup", "public.countries"},
	}, policies.Default)
	require.Equal(t, map[string]queryguard.Policy{"analytics": {MaxCost: 200000}}, policies.Databases)
}

// Without overrides the policy set carries only the default.
func TestQueryGuardPoliciesWithoutOverrides(t *testing.T) {
	t.Parallel()

	policies := queryGuardPolicies(config.QueryGuardConf{
		Default: config.QueryGuardPolicy{MaxRows: 10},
	})

	require.Nil(t, policies.Databases)
	require.Equal(t, float64(10), policies.Default.MaxRows)
}
