package controllers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/keyset"
	"github.com/prest/prest/v2/queryguard"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/prest/prest/v2/rowbudget"
)

var errExtraRow = stateError{"22P02", `pq: invalid input syntax for type integer: "oops"`}

// budgetedEngine reserves and settles rows the way an engine does, so a second
// statement finds the budget the first one took only if it was given back.
type budgetedEngine struct {
	*keysetEngine
	reserved []int
}

func (e *budgetedEngine) Wrap(inner adapters.QueryExecutor) adapters.QueryExecutor {
	return budgetedExecutor{inner, e}
}

type budgetedExecutor struct {
	adapters.QueryExecutor
	engine *budgetedEngine
}

func (e budgetedExecutor) CheckCtx(context.Context, string, ...interface{}) error { return nil }

func (e budgetedExecutor) QueryCtx(ctx context.Context, sql string, params ...interface{}) adapters.Scanner {
	budget, _ := rowbudget.FromContext(ctx)
	granted, _ := budget.Reserve(rowbudget.TruncationFrom(ctx).Want(cutMax))
	e.engine.reserved = append(e.engine.reserved, granted)
	sc := e.QueryExecutor.QueryCtx(ctx, sql, params...)
	_ = budget.Settle(granted, 0)
	return sc
}

// A page that answered before this change still does when only the row after it,
// or the added order, raises an error.
func TestErrorBeyondThePage(t *testing.T) {
	t.Parallel()

	const (
		keyed  = "KEYSET LIMIT 2 OFFSET 0"
		todays = "SELECT list FROM items LIMIT 2 OFFSET 0"
		probed = "SELECT list FROM items LIMIT 3 OFFSET 0"
	)
	pageTwo := pageLink("2", "2")

	t.Run("a probed read runs today's statement", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{answers: []engineAnswer{{err: errExtraRow}, {body: twoRows}}}
		rec := engine.get(t, keysetCase{query: "?_page_size=2"})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, twoRows, rec.Body.String())
		require.Equal(t, []string{probed, todays}, engine.ran)
		require.Equal(t, pageTwo, nextQuery(t, rec), "a full page counts as more")
		require.Empty(t, rec.Header().Values(rowbudget.TruncatedHeader))
	})
	t.Run("a short page has no link", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{answers: []engineAnswer{{err: errExtraRow}, {body: `[{"n":1}]`}}}
		rec := engine.get(t, keysetCase{query: "?_page_size=2"})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Nil(t, nextQuery(t, rec))
	})
	t.Run("a key-ordered read goes straight to today's statement", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{err: errExtraRow}, {body: twoRows}}}
		rec := engine.get(t, keysetCase{query: "?_page_size=2"})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, []string{keyed, todays}, engine.sent)
		require.Equal(t, todays, engine.ran[1])
		require.Equal(t, pageTwo, nextQuery(t, rec))
	})
	t.Run("a page cut by http.max_rows was always probed", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{err: errExtraRow}, {body: threeRows, more: true}}}
		rec := engine.get(t, keysetCase{})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "SELECT list FROM items LIMIT 4 OFFSET 0", engine.ran[1])
		require.Equal(t, "true", rec.Header().Get(rowbudget.TruncatedHeader))
	})
	t.Run("the second error is the answer", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{answers: []engineAnswer{{err: errExtraRow}, {err: stateError{"22012", "pq: division by zero"}}}}
		rec := engine.get(t, keysetCase{query: "?_page_size=2"})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.JSONEq(t, `{"error":"pq: division by zero"}`, rec.Body.String())
		require.Len(t, engine.sent, 2)
	})
	t.Run("a stale key goes straight to today's statement", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), stale: true, answers: []engineAnswer{{err: errStaleColumn}, {body: twoRows}}}
		rec := engine.get(t, keysetCase{query: "?_page_size=2"})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, []string{"KEYSET LIMIT 3 OFFSET 0", todays}, engine.ran)
		require.Equal(t, []error{errStaleColumn}, engine.asked)
		require.Equal(t, pageTwo, nextQuery(t, rec), "a full page counts as more")
	})
	t.Run("a refused key order is probed first and then falls back", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{err: errExtraRow}, {body: twoRows}}}
		rec := engine.get(t, keysetCase{query: "?_page_size=2", guard: &rejectingGuard{}})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, []string{probed, todays}, engine.ran)
	})
	t.Run("the request byte budget", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{err: requestbudget.ErrExhausted}, {body: twoRows}}}
		require.Equal(t, http.StatusOK, engine.get(t, keysetCase{query: "?_page_size=2"}).Code)
	})
	t.Run("the second statement has the whole row budget of today", func(t *testing.T) {
		t.Parallel()
		engine := &budgetedEngine{keysetEngine: &keysetEngine{table: itemsTable(), answers: []engineAnswer{{err: errExtraRow}, {body: twoRows}}}}
		rec := engine.get(t, keysetCase{query: "?_page_size=2", guard: engine})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, []int{2, cutMax}, engine.reserved)
	})
	t.Run("an adapter that does not probe already ran it", func(t *testing.T) {
		t.Parallel()
		fake := &readFake{err: errExtraRow}
		rec := tableSelect(t, "?_page_size=2", fake, nil, nil)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Equal(t, 1, fake.runs)
	})
	t.Run("a listing", func(t *testing.T) {
		t.Parallel()
		for _, route := range []string{"databases", "schemas"} {
			fake := &readFake{body: twoRows, probe: true, probeErr: errExtraRow}
			rec := catalogRead(t, route, "?_page_size=2", fake)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, 2, fake.runs)
			require.Equal(t, pageTwo, nextQuery(t, rec))
		}
	})
}

// A read whose statement is wrong by itself fails in the key order too: it runs
// today's statement once more and gives that answer, two statements in all.
func TestTwoStatementsAtMost(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		where string
		err   error
	}{
		{"unknown filter column", `"nosuch" = $1`, stateError{"42703", `pq: column "nosuch" does not exist`}},
		{"table the role may not read", "", stateError{"42501", "pq: permission denied for table items"}},
		{"denied without a state", "", &dberr.IntegrityError{Kind: dberr.IntegrityPrivilege}},
	} {
		for _, stale := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, stale %t", tc.name, stale), func(t *testing.T) {
				t.Parallel()
				read := keysetCase{query: "?_page_size=2", where: tc.where}
				todays := "SELECT list FROM items LIMIT 2 OFFSET 0"
				if tc.where != "" {
					read.values = []interface{}{"1"}
					todays = "SELECT list FROM items WHERE " + tc.where + " LIMIT 2 OFFSET 0"
				}
				engine := &keysetEngine{table: itemsTable(), stale: stale, answers: []engineAnswer{{err: tc.err}, {err: tc.err}, {err: tc.err}}}
				rec := engine.get(t, read)
				plain := httptest.NewRecorder()
				writeReadError(plain, tc.err, "public", "items")
				require.Equal(t, plain.Code, rec.Code)
				require.Equal(t, plain.Body.String(), rec.Body.String())
				require.Len(t, engine.ran, 2)
				require.Equal(t, todays, engine.ran[1])
			})
		}
	}
}

// These failures are not about a row: a second statement would only add load or
// repeat the answer.
func TestNoSecondStatement(t *testing.T) {
	t.Parallel()

	cursor := "&_cursor=" + encodeCursor(t, "", keyset.Cursor{Position: keyset.Position{value("3")}})
	cases := map[string]struct {
		err  error
		done bool
	}{
		"statement timeout":    {err: stateError{"57014", "pq: canceling statement"}},
		"lock timeout":         {err: stateError{"55P03", "pq: lock timeout"}},
		"engine timeout":       {err: &dberr.TimeoutError{Err: errors.New("Error 3024: interrupted")}},
		"request deadline":     {err: context.DeadlineExceeded},
		"cancelled":            {err: context.Canceled},
		"request over":         {err: errExtraRow, done: true},
		"server shutting down": {err: stateError{"57P01", "pq: terminating connection"}},
		"connection lost":      {err: stateError{"08006", "pq: connection failure"}},
		"unavailable":          {err: dberr.ErrUnavailable},
		"missing relation":     {err: dberr.ErrRelationNotFound},
		"row budget":           {err: dberr.ErrTooManyRows},
	}
	for name, tc := range cases {
		for kind, table := range map[string]bool{"numbered": false, "key ordered": true} {
			t.Run(name+", "+kind, func(t *testing.T) {
				t.Parallel()
				engine := &keysetEngine{answers: []engineAnswer{{err: tc.err}, {body: twoRows}}}
				if table {
					engine.table = itemsTable()
				}
				rec := engine.get(t, keysetCase{query: "?_page_size=2", done: tc.done})
				plain := httptest.NewRecorder()
				writeReadError(plain, tc.err, "public", "items")
				require.Equal(t, plain.Code, rec.Code)
				require.Equal(t, plain.Body.String(), rec.Body.String())
				require.Len(t, engine.sent, 1)
			})
		}
	}

	t.Run("guard refusal of today's statement", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{answers: []engineAnswer{{err: &queryguard.RejectionError{Rule: queryguard.RuleSeqScan}}, {body: twoRows}}}
		require.Equal(t, http.StatusUnprocessableEntity, engine.get(t, keysetCase{query: "?_page_size=2"}).Code)
		require.Len(t, engine.sent, 1)
	})
	t.Run("cut by http.max_rows", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{answers: []engineAnswer{{err: errExtraRow}, {body: threeRows}}}
		require.Equal(t, http.StatusBadRequest, engine.get(t, keysetCase{}).Code)
		require.Len(t, engine.sent, 1)
	})
	t.Run("with a cursor", func(t *testing.T) {
		t.Parallel()
		for _, err := range []error{errExtraRow, stateError{"53100", "pq: disk full"}} {
			engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{err: err}, {body: twoRows}}}
			require.Equal(t, http.StatusBadRequest, engine.get(t, keysetCase{query: "?_page_size=2" + cursor}).Code)
			require.Len(t, engine.sent, 1)
		}
	})
}
