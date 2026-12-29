package queryplan

import (
	"context"
	"encoding/json"
	"fmt"
)

const explainPrefix = "EXPLAIN (FORMAT JSON, VERBOSE) "

type Postgres struct {
	explainer Explainer
}

func NewPostgres(explainer Explainer) *Postgres {
	return &Postgres{explainer: explainer}
}

func (p *Postgres) Explain(SQL string, params ...interface{}) (*Node, error) {
	return p.ExplainCtx(context.Background(), SQL, params...)
}

func (p *Postgres) ExplainCtx(ctx context.Context, SQL string, params ...interface{}) (*Node, error) {
	if p == nil || p.explainer == nil {
		return nil, ErrNoExplainer
	}
	raw, err := p.explainer.ExplainRow(ctx, explainPrefix+SQL, params...)
	if err != nil {
		return nil, err
	}
	return parsePostgresPlan(raw)
}

type explainNode struct {
	NodeType      string        `json:"Node Type"`
	ParallelAware bool          `json:"Parallel Aware"`
	RelationName  string        `json:"Relation Name"`
	Schema        string        `json:"Schema"`
	TotalCost     float64       `json:"Total Cost"`
	PlanRows      float64       `json:"Plan Rows"`
	Plans         []explainNode `json:"Plans"`
}

type explainResult struct {
	Plan explainNode `json:"Plan"`
}

func parsePostgresPlan(raw []byte) (*Node, error) {
	if len(raw) == 0 {
		return nil, ErrEmptyPlan
	}
	var results []explainResult
	if err := json.Unmarshal(raw, &results); err != nil {
		return nil, fmt.Errorf("decode query plan: %w", err)
	}
	if len(results) == 0 {
		return nil, ErrEmptyPlan
	}
	node := normalizeNode(results[0].Plan)
	return &node, nil
}

func normalizeNode(n explainNode) Node {
	node := Node{
		Operation: classifyNodeType(n.NodeType, n.ParallelAware),
		NodeType:  n.NodeType,
		Relation:  n.RelationName,
		Schema:    n.Schema,
		TotalCost: n.TotalCost,
		Rows:      n.PlanRows,
	}
	if len(n.Plans) == 0 {
		return node
	}

	node.Children = make([]Node, 0, len(n.Plans))
	for _, child := range n.Plans {
		node.Children = append(node.Children, normalizeNode(child))
	}
	return node
}

func classifyNodeType(nodeType string, parallelAware bool) Operation {
	switch nodeType {
	case "Seq Scan":
		if parallelAware {
			return OpParallelSeqScan
		}
		return OpSeqScan
	case "Index Scan", "Index Only Scan", "Bitmap Index Scan", "Bitmap Heap Scan":
		return OpIndexScan
	case "Nested Loop", "Hash Join", "Merge Join":
		return OpJoin
	default:
		return OpOther
	}
}
