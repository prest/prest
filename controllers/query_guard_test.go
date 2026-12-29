package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/queryguard"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// stubQueryGuard stands in for the guard the composition root injects: it
// records the executor each read hands it and answers with its own.
type stubQueryGuard struct {
	wrapped []adapters.QueryExecutor
	guarded adapters.QueryExecutor
}

func (s *stubQueryGuard) Wrap(inner adapters.QueryExecutor) adapters.QueryExecutor {
	s.wrapped = append(s.wrapped, inner)
	return s.guarded
}

// selectDeps wires the mocks a successful Select needs, leaving the executor to
// the caller so each test controls what the query returns.
func selectDeps(t *testing.T, ctrl *gomock.Controller) Deps {
	t.Helper()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "orders", "read", "").Return([]string{"id"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"id"}).Return(`"id"`, nil)
	sqlBuilder.EXPECT().SelectSQL(`"id"`, "prest-test", "public", "orders").
		Return(`SELECT "id" FROM "prest-test"."public"."orders"`)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	return Deps{
		Perms:   perms,
		SQL:     sqlBuilder,
		Builder: builder,
		DB:      mockDatabaseRegistry(ctrl),
	}
}

func selectRequest() *http.Request {
	return crudRequest(http.MethodGet, "/prest-test/public/orders", map[string]string{
		"database": "prest-test", "schema": "public", "table": "orders",
	})
}

// A query refused by Query Guard answers 422 with the rule and the reason, so a
// client can tell a policy rejection from a malformed request.
func TestCRUDHandler_Select_QueryGuardRejection(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	rejection := &queryguard.RejectionError{
		Rule:     queryguard.RuleSeqScan,
		Reason:   "Sequential Scan detected.",
		Relation: "public.orders_base",
	}
	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(rejection).AnyTimes()

	// The read runs on what the guard returns; the plain executor is only handed
	// to the guard and never queried.
	plain := mockgen.NewMockQueryExecutor(ctrl)
	guarded := mockgen.NewMockQueryExecutor(ctrl)
	guarded.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	guard := &stubQueryGuard{guarded: guarded}

	deps := selectDeps(t, ctrl)
	deps.Executor = plain
	deps.QueryGuard = guard

	rec := httptest.NewRecorder()
	NewCRUDHandler(deps).Select(rec, selectRequest())

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	var body guardRejection
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "query rejected by Query Guard", body.Error)
	require.Equal(t, "Sequential Scan detected.", body.Reason)
	require.Equal(t, queryguard.RuleSeqScan, body.Rule)
	require.Equal(t, []adapters.QueryExecutor{plain}, guard.wrapped)

	// The relation behind the rejection is for the operator log only: a view
	// would otherwise reveal the base table it hides.
	require.NotContains(t, rec.Body.String(), "orders_base")
}

// Database failures keep answering 400: only policy rejections map to 422.
func TestCRUDHandler_Select_NonGuardErrorStaysBadRequest(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New("connection refused")).AnyTimes()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	deps := selectDeps(t, ctrl)
	deps.Executor = executor

	rec := httptest.NewRecorder()
	NewCRUDHandler(deps).Select(rec, selectRequest())

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "connection refused")
}

// The adapter serving a request is chosen per database and reaches the handler
// through the request context. The guard has to wrap that adapter: wrapping only
// the executor from Deps would leave every routed request unguarded.
func TestCRUDHandler_Select_GuardsTheRequestAdapter(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	adapter := mockgen.NewMockAdapter(ctrl)
	adapter.EXPECT().GetDatabase().Return("prest-test").AnyTimes()
	adapter.EXPECT().IsRegistered("prest-test").Return(true).AnyTimes()
	adapter.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "orders", "read", "").Return([]string{"id"}, nil)
	adapter.EXPECT().SelectFields([]string{"id"}).Return(`"id"`, nil)
	adapter.EXPECT().SelectSQL(`"id"`, "prest-test", "public", "orders").
		Return(`SELECT "id" FROM "prest-test"."public"."orders"`)
	adapter.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	adapter.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	adapter.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	adapter.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	adapter.EXPECT().GroupByClause(gomock.Any()).Return("")
	adapter.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	adapter.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	adapter.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(&queryguard.RejectionError{
		Rule:   queryguard.RuleSeqScan,
		Reason: "Sequential Scan detected.",
	}).AnyTimes()
	guarded := mockgen.NewMockQueryExecutor(ctrl)
	guarded.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	guard := &stubQueryGuard{guarded: guarded}

	req := selectRequest()
	req = req.WithContext(context.WithValue(req.Context(), pctx.AdapterKey, adapters.Adapter(adapter)))

	rec := httptest.NewRecorder()
	NewCRUDHandler(Deps{
		Executor:   mockgen.NewMockQueryExecutor(ctrl),
		QueryGuard: guard,
	}).Select(rec, req)

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Equal(t, []adapters.QueryExecutor{adapter}, guard.wrapped)
}

// Without a guard the handler queries the executor it was given, untouched.
func TestGuardedExecutorWithoutGuard(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	plain := mockgen.NewMockQueryExecutor(ctrl)
	require.Same(t, plain, guardedExecutor(nil, plain))
}

// An agent calling select_table gets the rule and reason in the JSON-RPC error
// data, not only inside the wrapped message, so it can rewrite its query.
func TestMCPHandler_RPC_SelectTable_QueryGuardRejection(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", "orders", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "orders", "read", "").Return([]string{"id"}, nil)

	// Column discovery runs on the plain executor: catalog reads are never guarded.
	showScanner := mockgen.NewMockScanner(ctrl)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1}]`))
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "orders").Return(showScanner)

	dialect := mockgen.NewMockDialect(ctrl)
	dialect.EXPECT().QuoteIdentifier(gomock.Any()).DoAndReturn(func(name string) (string, error) {
		return `"` + name + `"`, nil
	}).AnyTimes()

	// The row read runs on the guarded executor and is refused.
	rejection := &queryguard.RejectionError{
		Rule:   queryguard.RuleMaxCost,
		Reason: "Estimated cost 78000.50 exceeds the maximum allowed cost of 50000.00.",
	}
	rowScanner := mockgen.NewMockScanner(ctrl)
	rowScanner.EXPECT().Err().Return(rejection).AnyTimes()
	guarded := mockgen.NewMockQueryExecutor(ctrl)
	guarded.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(rowScanner)
	guard := &stubQueryGuard{guarded: guarded}

	h := NewMCPHandler(Deps{
		Executor:   executor,
		QueryGuard: guard,
		Dialect:    dialect,
		Perms:      perms,
		DB:         mockDatabaseRegistry(ctrl),
		PGDatabase: "prest-test",
	})

	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call",` +
		`"params":{"name":"prest.select_table","arguments":` +
		`{"database":"prest-test","schema":"public","table":"orders","limit":5}}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	var resp struct {
		Error struct {
			Code    int            `json:"code"`
			Message string         `json:"message"`
			Data    guardRejection `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, http.StatusUnprocessableEntity, resp.Error.Code)
	require.Contains(t, resp.Error.Message, "select table failed")
	require.Equal(t, queryguard.ErrRejected.Error(), resp.Error.Data.Error)
	require.Equal(t, queryguard.RuleMaxCost, resp.Error.Data.Rule)
	require.Equal(t, rejection.Reason, resp.Error.Data.Reason)
	// Only the row read went through the guard.
	require.Equal(t, []adapters.QueryExecutor{executor}, guard.wrapped)
}

// Errors that are not policy rejections keep the previous 400 and carry no data.
func TestMCPHandler_RPC_NonGuardErrorStaysBadRequest(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h := NewMCPHandler(Deps{DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})

	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"nope"}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "unsupported method")
	require.NotContains(t, rec.Body.String(), `"data"`)
}
