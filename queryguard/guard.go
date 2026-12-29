package queryguard

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/prest/prest/v2/adapters/queryplan"
)

var ErrRejected = errors.New("query rejected by Query Guard")

const (
	RuleSeqScan           = "reject_seq_scan"
	RuleParallelSeqScan   = "reject_parallel_seq_scan"
	RuleMaxCost           = "max_cost"
	RuleMaxRows           = "max_rows"
	RuleMaxJoins          = "max_joins"
	RuleRequireIndexUsage = "require_index_usage"
)

type RejectionError struct {
	Rule     string
	Reason   string
	Relation string
}

func (e *RejectionError) Error() string {
	return fmt.Sprintf("%s: %s", ErrRejected.Error(), e.Reason)
}

func (e *RejectionError) Unwrap() error { return ErrRejected }

func Rejection(err error) (*RejectionError, bool) {
	var rejection *RejectionError
	if errors.As(err, &rejection) {
		return rejection, true
	}
	return nil, false
}

type Guard struct {
	policy Policy
	allow  map[string]struct{}
}

func New(policy Policy) *Guard {
	return &Guard{policy: policy, allow: policy.allowSet()}
}

func (g *Guard) Policy() Policy { return g.policy }

func (g *Guard) Check(plan *queryplan.Node) error {
	if rejection := g.violation(plan); rejection != nil {
		return rejection
	}
	return nil
}

func (g *Guard) violation(plan *queryplan.Node) *RejectionError {
	if g == nil || plan == nil {
		return nil
	}
	if rejection := g.checkScans(plan); rejection != nil {
		return rejection
	}
	if rejection := g.checkEstimates(plan); rejection != nil {
		return rejection
	}
	if rejection := g.checkJoins(plan); rejection != nil {
		return rejection
	}
	return g.checkIndexUsage(plan)
}

func (g *Guard) checkScans(plan *queryplan.Node) *RejectionError {
	if !g.policy.RejectSeqScan && !g.policy.RejectParallelSeqScan {
		return nil
	}
	var violation *RejectionError
	plan.Walk(func(node *queryplan.Node) bool {
		if g.allowed(node) {
			return true
		}
		switch node.Operation {
		case queryplan.OpSeqScan:
			if g.policy.RejectSeqScan {
				violation = &RejectionError{
					Rule:     RuleSeqScan,
					Reason:   "Sequential Scan detected.",
					Relation: qualified(node),
				}
				return false
			}
		case queryplan.OpParallelSeqScan:
			if g.policy.RejectParallelSeqScan {
				violation = &RejectionError{
					Rule:     RuleParallelSeqScan,
					Reason:   "Parallel Sequential Scan detected.",
					Relation: qualified(node),
				}
				return false
			}
			if g.policy.RejectSeqScan {
				violation = &RejectionError{
					Rule:     RuleSeqScan,
					Reason:   "Sequential Scan detected.",
					Relation: qualified(node),
				}
				return false
			}
		}
		return true
	})
	return violation
}

func (g *Guard) checkEstimates(plan *queryplan.Node) *RejectionError {
	if g.policy.MaxCost > 0 && plan.TotalCost > g.policy.MaxCost {
		return &RejectionError{
			Rule: RuleMaxCost,
			Reason: fmt.Sprintf("Estimated cost %s exceeds the maximum allowed cost of %s.",
				formatFloat(plan.TotalCost), formatFloat(g.policy.MaxCost)),
		}
	}
	if g.policy.MaxRows > 0 && plan.Rows > g.policy.MaxRows {
		return &RejectionError{
			Rule: RuleMaxRows,
			Reason: fmt.Sprintf("Estimated row count %s exceeds the maximum allowed of %s.",
				formatFloat(plan.Rows), formatFloat(g.policy.MaxRows)),
		}
	}
	return nil
}

func (g *Guard) checkJoins(plan *queryplan.Node) *RejectionError {
	if g.policy.MaxJoins <= 0 {
		return nil
	}
	joins := 0
	plan.Walk(func(node *queryplan.Node) bool {
		if node.Operation == queryplan.OpJoin {
			joins++
		}
		return true
	})
	if joins > g.policy.MaxJoins {
		return &RejectionError{
			Rule: RuleMaxJoins,
			Reason: fmt.Sprintf("Query performs %d joins, the maximum allowed is %d.",
				joins, g.policy.MaxJoins),
		}
	}
	return nil
}

func (g *Guard) checkIndexUsage(plan *queryplan.Node) *RejectionError {
	if !g.policy.RequireIndexUsage {
		return nil
	}
	usesIndex := false
	guarded := false
	plan.Walk(func(node *queryplan.Node) bool {
		if node.Operation == queryplan.OpIndexScan {
			usesIndex = true
			return false
		}
		if isScan(node.Operation) && !g.allowed(node) {
			guarded = true
		}
		return true
	})
	if usesIndex || !guarded {
		return nil
	}
	return &RejectionError{
		Rule:   RuleRequireIndexUsage,
		Reason: "Query plan uses no index; at least one indexed predicate is required.",
	}
}

func (g *Guard) allowed(node *queryplan.Node) bool {
	if node.Relation == "" || len(g.allow) == 0 {
		return false
	}
	if _, ok := g.allow[strings.ToLower(node.Relation)]; ok {
		return true
	}
	if node.Schema == "" {
		return false
	}
	_, ok := g.allow[strings.ToLower(qualified(node))]
	return ok
}

func isScan(op queryplan.Operation) bool {
	return op == queryplan.OpSeqScan || op == queryplan.OpParallelSeqScan
}

func qualified(node *queryplan.Node) string {
	if node.Schema == "" {
		return node.Relation
	}
	return node.Schema + "." + node.Relation
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', 2, 64)
}
