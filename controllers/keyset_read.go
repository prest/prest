package controllers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"slices"
	"strings"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/internal/logsafe"
	"github.com/prest/prest/v2/keyset"
	"github.com/prest/prest/v2/queryguard"
	"github.com/prest/prest/v2/rowbudget"
	"github.com/prest/prest/v2/template"
)

const longestSkip = min(keyset.MaxSkip, math.MaxInt)

var errCursorRefused = errors.New("invalid cursor: start again without _cursor")

var unkeyedParams = []string{"_join", "_groupby", "_count", "_count_first", "_distinct", "_korder", "_time_bucket"}

var typeStates = []string{"42804", "42846", "42883", "42P18", "42P21", "42P22"}

type keyedRead struct {
	reader      adapters.KeysetReader
	ref         keyset.Ref
	query       url.Values
	table       keyset.Table
	order       []keyset.Term
	fingerprint string
	after       keyset.Position
	page        template.Page
	statement   keyset.Statement
}

func (h *CRUDHandler) prepareKeyed(ctx context.Context, read tableRead, cursor string) (keyedRead, error) {
	reader, supported := h.builder.(adapters.KeysetReader)
	_, budgeted := rowbudget.FromContext(ctx)
	page, err := template.ParsePage(read.query, config.EffectiveMaxRows(h.maxRows))
	if !supported || !budgeted || err != nil || page.Limit <= 0 || !read.keyable() {
		return keyedRead{}, errCursorRefused
	}
	table, err := reader.KeysetTable(ctx, read.ref)
	if err != nil {
		return keyedRead{}, lookupError(ctx, read.ref, err)
	}
	order, ok := table.Order(read.query.Get("_order"), read.ref.Table)
	if !ok || !h.orderReadable(read, order) {
		return keyedRead{}, errCursorRefused
	}
	keyed := keyedRead{
		reader: reader, ref: read.ref, query: read.query, table: table, order: order, page: page,
		fingerprint: keyset.Fingerprint(read.ref, order, template.ReadFilters(read.query)),
	}
	if cursor != "" && !keyed.resume(cursor) {
		return keyedRead{}, errCursorRefused
	}
	if keyed.statement, err = keyed.build(read); err != nil {
		return keyedRead{}, errCursorRefused
	}
	return keyed, nil
}

func lookupError(ctx context.Context, ref keyset.Ref, err error) error {
	if unreachable(ctx, err) {
		return fmt.Errorf("%w: %w", dberr.ErrUnavailable, err)
	}
	slog.Warn("primary key lookup failed",
		"schema", ref.Schema, "table", ref.Table, "err", logsafe.Error(err))
	return err
}

func (t tableRead) keyable() bool {
	if slices.ContainsFunc(unkeyedParams, t.query.Has) {
		return false
	}
	if len(t.fields) == 1 && t.fields[0] == "*" {
		return true
	}
	return !slices.ContainsFunc(t.fields, func(field string) bool { return !plainColumn(field) })
}

func plainColumn(name string) bool {
	return ident.IsValid(name) && !strings.Contains(name, ".")
}

func (h *CRUDHandler) orderReadable(read tableRead, order []keyset.Term) bool {
	return !slices.ContainsFunc(order, func(term keyset.Term) bool {
		if !plainColumn(term.Column) {
			return true
		}
		readable, err := h.columnReadable(read.request, read.ref.Database, read.ref.Schema, read.ref.Table, read.userName, term.Column)
		return err != nil || !readable
	})
}

func (k *keyedRead) resume(raw string) bool {
	cursor, err := keyset.Decode(raw, k.fingerprint, len(k.order))
	if err != nil || (len(cursor.Position) > 0 && !k.usable(cursor.Position)) {
		return false
	}
	k.after, k.page.Offset = cursor.Position, cursor.Skip
	return true
}

func (k keyedRead) usable(position keyset.Position) bool {
	if !k.table.Positions(k.order, position) {
		return false
	}
	_, fits := keyset.Cursor{Position: position, Skip: longestSkip}.Encode(k.fingerprint)
	return fits
}

func (k keyedRead) build(read tableRead) (keyset.Statement, error) {
	columns := make([]keyset.Column, len(k.order))
	for i, term := range k.order {
		columns[i] = k.table.Columns[term.Column]
	}
	return k.reader.KeysetSelect(keyset.Read{
		Ref:     read.ref,
		Fields:  read.fields,
		Where:   read.where,
		Values:  read.values,
		Order:   k.order,
		Columns: columns,
		After:   k.after,
		Page:    k.page.Clause(),
	})
}

func (k keyedRead) run(ctx context.Context, executor adapters.QueryExecutor) (tableAnswer, error) {
	ctx, cut := newPageCut(ctx, k.page)
	cut.truncation.Expect(k.statement)
	sc := executor.QueryCtx(ctx, k.statement.SQL, k.statement.Values...)
	if err := sc.Err(); err != nil {
		return tableAnswer{}, err
	}
	answer := tableAnswer{body: sc.Bytes()}
	if cut.more(answer.body) {
		answer.truncated = cut.capped
		answer.next = k.next(cut.truncation.Last())
	}
	return answer, nil
}

func (k keyedRead) next(last keyset.Position) string {
	cursor := keyset.Cursor{Position: last}
	if !k.usable(last) {
		cursor = keyset.Cursor{Position: k.after, Skip: k.page.Offset + k.page.Limit}
	}
	raw, ok := cursor.Encode(k.fingerprint)
	if !ok {
		return ""
	}
	return linkTo(template.NextCursor(k.query, raw))
}

func (k keyedRead) refused(err error) bool {
	_, rejected := queryguard.Rejection(err)
	return rejected
}

func (k keyedRead) stale(err error) bool {
	return k.reader.KeysetStale(k.ref, err)
}

func (k keyedRead) refusal(err error) error {
	state := sqlState(err)
	misfit := errors.Is(err, keyset.ErrInvalid) || errors.Is(err, dberr.ErrValue) || valueState(state)
	if errors.Is(err, dberr.ErrUnavailable) || !k.stale(err) && !misfit {
		return err
	}
	slog.Warn("cursor refused by the database",
		"schema", k.ref.Schema, "table", k.ref.Table, "type", fmt.Sprintf("%T", err), "sqlstate", state)
	return errCursorRefused
}

func sqlState(err error) string {
	var coded interface{ SQLState() string }
	if !errors.As(err, &coded) {
		return ""
	}
	return coded.SQLState()
}

func valueState(state string) bool {
	return strings.HasPrefix(state, "22") || slices.Contains(typeStates, state)
}
