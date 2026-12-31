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

type headerCacher interface {
	BuntSetHeaders(key, value string, header http.Header)
}

type readCut struct {
	truncation *rowbudget.Truncation
	fullAt     int
}

type pageCut struct {
	readCut
	capped bool
}

func pagedReadCut(ctx context.Context, values url.Values, maxRows int) (context.Context, pageCut) {
	page, err := template.ParsePage(values, config.EffectiveMaxRows(maxRows))
	if err != nil {
		return ctx, pageCut{}
	}
	return newPageCut(ctx, page)
}

func exactReadCut(ctx context.Context, values url.Values, maxRows int) (context.Context, pageCut) {
	page, _ := template.ParsePage(values, config.EffectiveMaxRows(maxRows))
	if page.Capped {
		return newPageCut(ctx, page)
	}
	return ctx, pageCut{readCut: readCut{fullAt: page.Limit}}
}

func newPageCut(ctx context.Context, page template.Page) (context.Context, pageCut) {
	if page.Limit <= 0 {
		return ctx, pageCut{}
	}
	t := rowbudget.NewTruncation(page.Limit, page.Clause())
	return rowbudget.WithTruncation(ctx, t), pageCut{readCut: readCut{truncation: t, fullAt: page.Limit}, capped: page.Capped}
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

func (c readCut) more(body []byte) bool {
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

func cacheResponse(cacher ResponseCacher, r *http.Request, body []byte, header http.Header) {
	if r.Method != http.MethodGet || cacher == nil {
		return
	}
	if header.Get(rowbudget.TruncatedHeader) == "" && header.Get(linkHeader) == "" {
		cacher.BuntSet(middlewares.CacheKey(r), string(body))
		return
	}
	if keeper, ok := cacher.(headerCacher); ok {
		keeper.BuntSetHeaders(middlewares.CacheKey(r), string(body), header)
	}
}
