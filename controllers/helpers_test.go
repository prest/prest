package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/rowbudget"
	prestscanner "github.com/prest/prest/v2/scanner"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestValidateDatabase_Registered(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("prest-test").Return(true)

	err := validateDatabase("prest-test", db)
	require.NoError(t, err)
}

func TestValidateDatabase_MultiDB(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("anything").Return(true)

	err := validateDatabase("anything", db)
	require.NoError(t, err)
}

// An allow-listed name is accepted from IsRegistered alone; no default-database lookup.
func TestValidateDatabase_AllowListedAccepted(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("extra").Return(true)

	require.NoError(t, validateDatabase("extra", db))
}

func TestValidateDatabase_RegistryUnknown(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("unknown").Return(false)

	err := validateDatabase("unknown", db)
	require.Error(t, err)
	require.Contains(t, err.Error(), "database not registered")
}

func TestValidatePathSegments(t *testing.T) {
	t.Parallel()

	require.True(t, validatePathSegments("public", "users"))
	require.False(t, validatePathSegments("bad@schema"))
	require.False(t, validatePathSegments("public", "bad-table;drop"))
}

type budgetRows struct {
	rows []map[string]any
	err  error
}

type budgetFake struct {
	adapters.QueryExecutor
	t *testing.T

	mu         sync.Mutex
	inflight   int
	overlapped bool
	plainCalls []string
	ctxs       []context.Context
	sqls       []string
	queries    map[string]budgetRows
	columns    budgetRows
	table      budgetRows
	perAlias   map[string]budgetRows
	queryFn    func(sql string) budgetRows
}

func newBudgetFake(t *testing.T) *budgetFake {
	t.Helper()
	return &budgetFake{t: t, queries: map[string]budgetRows{}, perAlias: map[string]budgetRows{}}
}

func syntheticRows(n int, key string) []map[string]any {
	rows := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, map[string]any{key: fmt.Sprintf("%s%d", key, i)})
	}
	return rows
}

func (f *budgetFake) serve(ctx context.Context, res budgetRows) adapters.Scanner {
	f.mu.Lock()
	if alias, ok := ctx.Value(pctx.DBNameKey).(string); ok {
		if override, found := f.perAlias[alias]; found {
			res = override
		}
	}
	f.inflight++
	if f.inflight > 1 {
		f.overlapped = true
	}
	f.ctxs = append(f.ctxs, ctx)
	f.mu.Unlock()
	time.Sleep(time.Millisecond)
	defer func() {
		f.mu.Lock()
		f.inflight--
		f.mu.Unlock()
	}()

	if res.err != nil {
		return &prestscanner.PrestScanner{Buff: &bytes.Buffer{}, Error: res.err}
	}
	if b, ok := rowbudget.FromContext(ctx); ok {
		granted, err := b.Reserve(len(res.rows))
		if err != nil {
			return &prestscanner.PrestScanner{Buff: &bytes.Buffer{}, Error: err}
		}
		if err := b.Settle(granted, len(res.rows)); err != nil {
			return &prestscanner.PrestScanner{Buff: &bytes.Buffer{}, Error: err}
		}
	}
	raw, err := json.Marshal(res.rows)
	require.NoError(f.t, err)
	return &prestscanner.PrestScanner{Buff: bytes.NewBuffer(raw)}
}

func (f *budgetFake) QueryCtx(ctx context.Context, sql string, _ ...interface{}) adapters.Scanner {
	f.mu.Lock()
	f.sqls = append(f.sqls, sql)
	var res budgetRows
	found := false
	for prefix, r := range f.queries {
		if strings.HasPrefix(sql, prefix) {
			res, found = r, true
		}
	}
	if f.queryFn != nil {
		res, found = f.queryFn(sql), true
	}
	f.mu.Unlock()
	if !found {
		f.t.Errorf("unexpected SQL %q", sql)
	}
	return f.serve(ctx, res)
}

func (f *budgetFake) Query(sql string, _ ...interface{}) adapters.Scanner {
	f.mu.Lock()
	f.plainCalls = append(f.plainCalls, sql)
	f.mu.Unlock()
	f.t.Errorf("non-ctx Query called with %q", sql)
	return &prestscanner.PrestScanner{Buff: &bytes.Buffer{}, Error: errors.New("non-ctx sink")}
}

func (f *budgetFake) ShowColumnsCtx(ctx context.Context) adapters.Scanner {
	return f.serve(ctx, f.columns)
}

func (f *budgetFake) ShowTableCtx(ctx context.Context, _, _ string) adapters.Scanner {
	return f.serve(ctx, f.table)
}

func (f *budgetFake) statements() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sqls...)
}

func (f *budgetFake) contexts() []context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]context.Context(nil), f.ctxs...)
}

func withRequestBudget(req *http.Request, max int) (*http.Request, *rowbudget.Budget) {
	b := rowbudget.New(max)
	return req.WithContext(rowbudget.WithBudget(req.Context(), b)), b
}

func TestListingContextKeepsBudget(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/tables", nil)
	req, budget := withRequestBudget(req, 7)
	req = req.WithContext(context.WithValue(req.Context(), pctx.HTTPTimeoutKey, 30))

	ctx, cancel := listingContext(req)
	defer cancel()

	got, ok := rowbudget.FromContext(ctx)
	require.True(t, ok)
	require.Same(t, budget, got)
	require.Nil(t, ctx.Value(pctx.DBNameKey))
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	require.False(t, deadline.IsZero())

	plain, cancelPlain := listingContext(httptest.NewRequest(http.MethodGet, "/tables", nil))
	defer cancelPlain()
	_, ok = rowbudget.FromContext(plain)
	require.False(t, ok)
	_, ok = plain.Deadline()
	require.False(t, ok)
}
