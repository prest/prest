package controllers

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/internal/logsafe"
	"github.com/prest/prest/v2/keyset"
	"github.com/prest/prest/v2/queryguard"
	"github.com/prest/prest/v2/template"

	"github.com/structy/log"
)

type tableRead struct {
	request    *http.Request
	query      url.Values
	ref        keyset.Ref
	userName   string
	fields     []string
	where      string
	sql        string
	values     []any
	countFirst bool
}

type tableAnswer struct {
	body      []byte
	truncated bool
	next      string
}

type statementChecker interface {
	CheckCtx(ctx context.Context, SQL string, params ...interface{}) error
}

func (h *CRUDHandler) readTable(ctx context.Context, read tableRead) (tableAnswer, error) {
	cursor, resumed, err := template.CursorParam(read.query)
	if err != nil {
		return tableAnswer{}, errCursorRefused
	}
	executor := guardedExecutor(h.queryGuard, h.executor)
	keyed, err := h.prepareKeyed(ctx, read, cursor)
	if err != nil {
		if resumed || errors.Is(err, dberr.ErrUnavailable) {
			return tableAnswer{}, err
		}
		return h.numberedRead(ctx, read, executor)
	}
	if err := h.checkTodaysStatement(ctx, read, executor); err != nil {
		if !resumed && errors.Is(err, errCursorRefused) {
			return h.numberedRead(ctx, read, executor)
		}
		return tableAnswer{}, err
	}
	answer, err := keyed.run(ctx, executor)
	switch {
	case err == nil:
		return answer, nil
	case resumed:
		return answer, keyed.refusal(err)
	case keyed.refused(err):
		return h.numberedRead(ctx, read, executor)
	case !keyed.stale(err) && finalError(ctx, err, read.ref):
		return answer, err
	}
	page, err := h.pageOf(read, executor).exact(ctx)
	return h.answerPage(read, page), err
}

func (h *CRUDHandler) checkTodaysStatement(ctx context.Context, read tableRead, executor adapters.QueryExecutor) error {
	if h.queryGuard == nil {
		return nil
	}
	checker, ok := executor.(statementChecker)
	if !ok {
		return errCursorRefused
	}
	return checker.CheckCtx(ctx, read.sql, read.values...)
}

func (h *CRUDHandler) numberedRead(ctx context.Context, read tableRead, executor adapters.QueryExecutor) (tableAnswer, error) {
	page, err := h.pageOf(read, executor).probed(ctx)
	return h.answerPage(read, page), err
}

func (h *CRUDHandler) pageOf(read tableRead, executor adapters.QueryExecutor) pageRead {
	runQuery := executor.QueryCtx
	if read.countFirst {
		runQuery = executor.QueryCountCtx
	}
	return pageRead{query: read.query, maxRows: h.maxRows, ref: read.ref, run: func(ctx context.Context) adapters.Scanner {
		return runQuery(ctx, read.sql, read.values...)
	}}
}

func (h *CRUDHandler) answerPage(read tableRead, page pageAnswer) tableAnswer {
	answer := tableAnswer{body: page.body}
	if page.cut.more(page.body) {
		answer.truncated = page.cut.capped
		answer.next = pageNumberLink(read.query, h.maxRows)
	}
	return answer
}

func writeReadError(w http.ResponseWriter, err error, schema, table string) {
	if rejection, ok := queryguard.Rejection(err); ok {
		jsonGuardError(w, rejection)
		return
	}
	if errors.Is(err, errCursorRefused) {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	log.Errorln(logsafe.Error(err))
	writeStatementError(w, err, schema, table, "", "")
}
