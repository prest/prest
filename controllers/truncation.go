package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/middlewares"
	"github.com/prest/prest/v2/rowbudget"
	"github.com/prest/prest/v2/template"
)

type truncatedCacher interface {
	BuntSetTruncated(key, value string)
}

type readCut struct {
	truncation *rowbudget.Truncation
	fullAt     int
}

func pagedReadCut(ctx context.Context, values url.Values, maxRows int) (context.Context, readCut) {
	limit := config.EffectiveMaxRows(maxRows)
	page, err := template.ParsePage(values, limit)
	if err != nil || !page.Capped {
		return ctx, readCut{}
	}
	t := rowbudget.NewTruncation(limit, page.Clause())
	return rowbudget.WithTruncation(ctx, t), readCut{truncation: t, fullAt: limit}
}

func scriptReadCut(ctx context.Context, maxRows int, cuts *template.PageCuts) (context.Context, readCut) {
	if cuts == nil {
		return ctx, readCut{}
	}
	clauses := cuts.Clauses()
	t := rowbudget.NewTruncation(config.EffectiveMaxRows(maxRows), clauses...)
	cut := readCut{truncation: t}
	if len(clauses) > 0 {
		cut.fullAt = 1
	}
	return rowbudget.WithTruncation(ctx, t), cut
}

func (c readCut) truncated(body []byte) bool {
	if c.truncation.Hit() {
		return true
	}
	return c.fullAt > 0 && !c.truncation.Probed() && arrayHasAtLeast(body, c.fullAt)
}

func arrayHasAtLeast(body []byte, n int) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	if token, err := dec.Token(); err != nil || token != json.Delim('[') {
		return false
	}
	var element json.RawMessage
	for ; n > 0 && dec.More(); n-- {
		if err := dec.Decode(&element); err != nil {
			return false
		}
	}
	return n == 0
}

func markTruncated(w http.ResponseWriter, truncated bool) {
	if truncated {
		w.Header().Set(rowbudget.TruncatedHeader, "true")
	}
}

func cacheResponse(cacher ResponseCacher, r *http.Request, body []byte, truncated bool) {
	if r.Method != http.MethodGet || cacher == nil {
		return
	}
	if !truncated {
		cacher.BuntSet(middlewares.CacheKey(r), string(body))
		return
	}
	if marking, ok := cacher.(truncatedCacher); ok {
		marking.BuntSetTruncated(middlewares.CacheKey(r), string(body))
	}
}
