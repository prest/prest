package rowbudget

import (
	"context"
	"fmt"
	"strings"
)

const TruncatedHeader = "Prest-Rows-Truncated"

type truncationKey struct{}

type Truncation struct {
	limit   int
	clauses []string
	probed  bool
	hit     bool
}

func NewTruncation(limit int, clauses ...string) *Truncation {
	return &Truncation{limit: limit, clauses: clauses}
}

func WithTruncation(ctx context.Context, t *Truncation) context.Context {
	return context.WithValue(ctx, truncationKey{}, t)
}

func TruncationFrom(ctx context.Context) *Truncation {
	t, _ := ctx.Value(truncationKey{}).(*Truncation)
	return t
}

func (t *Truncation) Probe(sql string) string {
	if t == nil {
		return sql
	}
	statement := strings.TrimRight(sql, " \t\r\n;")
	tail := sql[len(statement):]
	narrow, wide := fmt.Sprintf("LIMIT %d ", t.limit), fmt.Sprintf("LIMIT %d ", t.limit+1)
	for _, clause := range t.clauses {
		window, limited := strings.CutPrefix(clause, narrow)
		head, last := strings.CutSuffix(statement, clause)
		if limited && last {
			t.probed = len(t.clauses) == 1 && strings.Count(statement, clause) == 1
			return head + wide + window + tail
		}
	}
	return sql
}

func (t *Truncation) Cut(granted int) bool {
	if t == nil || t.limit <= 0 || granted != t.limit {
		return false
	}
	t.hit = true
	return true
}

func (t *Truncation) Hit() bool {
	return t != nil && t.hit
}

func (t *Truncation) Probed() bool {
	return t != nil && t.probed
}
