package timescaledb

import (
	"context"
	"errors"

	"github.com/prest/prest/v2/adapters/queryplan"
)

var ErrNoQueryPlanner = errors.New("wrapped adapter does not support query plans")

func (a *Adapter) Explain(SQL string, params ...interface{}) (*queryplan.Node, error) {
	planner, ok := a.Adapter.(queryplan.Planner)
	if !ok {
		return nil, ErrNoQueryPlanner
	}
	return planner.Explain(SQL, params...)
}

func (a *Adapter) ExplainCtx(ctx context.Context, SQL string, params ...interface{}) (*queryplan.Node, error) {
	planner, ok := a.Adapter.(queryplan.Planner)
	if !ok {
		return nil, ErrNoQueryPlanner
	}
	return planner.ExplainCtx(ctx, SQL, params...)
}
