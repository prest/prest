package queryplan

import (
	"context"
	"errors"
)

var ErrEmptyPlan = errors.New("database returned an empty query plan")

var ErrNoExplainer = errors.New("query planner requires an explainer")

type Planner interface {
	Explain(SQL string, params ...interface{}) (*Node, error)
	ExplainCtx(ctx context.Context, SQL string, params ...interface{}) (*Node, error)
}

type Explainer interface {
	ExplainRow(ctx context.Context, SQL string, params ...interface{}) ([]byte, error)
}
