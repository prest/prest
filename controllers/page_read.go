package controllers

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/keyset"
	"github.com/prest/prest/v2/queryguard"
)

type pageRead struct {
	query   url.Values
	maxRows int
	ref     keyset.Ref
	run     func(context.Context) adapters.Scanner
}

type pageAnswer struct {
	body []byte
	cut  pageCut
}

func (p pageRead) probed(ctx context.Context) (pageAnswer, error) {
	probeCtx, cut := pagedReadCut(ctx, p.query, p.maxRows)
	answer, err := p.try(probeCtx, cut)
	if err == nil || cut.capped || !cut.truncation.Probed() || finalError(ctx, err, p.ref) {
		return answer, err
	}
	return p.exact(ctx)
}

func (p pageRead) exact(ctx context.Context) (pageAnswer, error) {
	ctx, cut := exactReadCut(ctx, p.query, p.maxRows)
	return p.try(ctx, cut)
}

func (p pageRead) try(ctx context.Context, cut pageCut) (pageAnswer, error) {
	sc := p.run(ctx)
	if err := sc.Err(); err != nil {
		return pageAnswer{}, err
	}
	return pageAnswer{body: sc.Bytes(), cut: cut}, nil
}

func finalError(ctx context.Context, err error, ref keyset.Ref) bool {
	_, rejected := queryguard.Rejection(err)
	return rejected || errors.Is(err, dberr.ErrTooManyRows) ||
		unanswered(ctx, err) || isRelationNotFound(err, ref.Schema, ref.Table)
}

func unanswered(ctx context.Context, err error) bool {
	return unreachable(ctx, err) || errors.Is(err, dberr.ErrTimeout) || interruptedState(sqlState(err))
}

func unreachable(ctx context.Context, err error) bool {
	state := sqlState(err)
	return ctx.Err() != nil || dberr.IsUnavailable(err) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		strings.HasPrefix(state, "57P") || strings.HasPrefix(state, "08")
}

func interruptedState(state string) bool {
	return slices.Contains([]string{"57014", "55P03", "25P03", "25P04"}, state)
}
