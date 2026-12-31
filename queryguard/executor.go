package queryguard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/queryplan"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/scanner"
)

var ErrPlannerUnsupported = errors.New("executor does not implement queryplan.Planner; query guard cannot be enabled")

var ErrNoQueryPlan = errors.New("planner returned no execution plan")

type Enforcer struct {
	guards   map[string]*Guard
	fallback *Guard
}

func NewEnforcer(policies Policies) *Enforcer {
	guards := make(map[string]*Guard, len(policies.Databases))
	for alias, policy := range policies.Databases {
		guards[strings.ToLower(alias)] = New(policy)
	}
	return &Enforcer{guards: guards, fallback: New(policies.Default)}
}

func (e *Enforcer) GuardFor(alias string) *Guard {
	if guard, ok := e.guards[strings.ToLower(alias)]; ok {
		return guard
	}
	return e.fallback
}

func (e *Enforcer) Enforces(alias string) bool {
	return !e.GuardFor(alias).Policy().IsZero()
}

func (e *Enforcer) Wrap(inner adapters.QueryExecutor) adapters.QueryExecutor {
	if inner == nil {
		return nil
	}
	planner, _ := inner.(queryplan.Planner)
	return &Executor{QueryExecutor: inner, planner: planner, enforcer: e}
}

type Executor struct {
	adapters.QueryExecutor

	planner  queryplan.Planner
	enforcer *Enforcer
}

func (e *Executor) Query(SQL string, params ...interface{}) adapters.Scanner {
	err := e.verify("", func(planner queryplan.Planner) (*queryplan.Node, error) {
		return planner.Explain(SQL, params...)
	})
	if err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	return e.QueryExecutor.Query(SQL, params...)
}

func (e *Executor) QueryCtx(ctx context.Context, SQL string, params ...interface{}) adapters.Scanner {
	if err := e.CheckCtx(ctx, SQL, params...); err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	return e.QueryExecutor.QueryCtx(ctx, SQL, params...)
}

func (e *Executor) QueryCount(SQL string, params ...interface{}) adapters.Scanner {
	err := e.verify("", func(planner queryplan.Planner) (*queryplan.Node, error) {
		return planner.Explain(SQL, params...)
	})
	if err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	return e.QueryExecutor.QueryCount(SQL, params...)
}

func (e *Executor) QueryCountCtx(ctx context.Context, SQL string, params ...interface{}) adapters.Scanner {
	if err := e.CheckCtx(ctx, SQL, params...); err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	return e.QueryExecutor.QueryCountCtx(ctx, SQL, params...)
}

func (e *Executor) CheckCtx(ctx context.Context, SQL string, params ...interface{}) error {
	return e.verify(databaseFromContext(ctx), func(planner queryplan.Planner) (*queryplan.Node, error) {
		return planner.ExplainCtx(ctx, SQL, params...)
	})
}

func (e *Executor) verify(database string, explain func(queryplan.Planner) (*queryplan.Node, error)) error {
	guard := e.enforcer.GuardFor(database)
	if guard.Policy().IsZero() {
		return nil
	}
	if e.planner == nil {
		return ErrPlannerUnsupported
	}
	plan, err := explain(e.planner)
	if err != nil {
		return fmt.Errorf("query guard could not plan the query: %w", err)
	}
	if plan == nil {
		return fmt.Errorf("query guard could not plan the query: %w", ErrNoQueryPlan)
	}
	if rejection := guard.violation(plan); rejection != nil {
		logRejection(database, rejection, plan)
		return rejection
	}
	return nil
}

func databaseFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	name, _ := ctx.Value(pctx.DBNameKey).(string)
	return name
}

func logRejection(database string, rejection *RejectionError, plan *queryplan.Node) {
	slog.Warn("query rejected by Query Guard",
		"database", database,
		"rule", rejection.Rule,
		"reason", rejection.Reason,
		"relation", rejection.Relation,
		"estimated_cost", plan.TotalCost,
		"estimated_rows", plan.Rows,
		"plan", summarize(plan))
}

func summarize(plan *queryplan.Node) string {
	var parts []string
	plan.Walk(func(node *queryplan.Node) bool {
		if node.Relation != "" {
			parts = append(parts, fmt.Sprintf("%s(%s)", node.NodeType, qualified(node)))
			return true
		}
		parts = append(parts, node.NodeType)
		return true
	})
	return strings.Join(parts, " -> ")
}
