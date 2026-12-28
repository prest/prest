package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/requestcolumns"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/mux"
	"github.com/prest/prest/v2/access"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/cache"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/middlewares"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/prest/prest/v2/rowbudget"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/buntdb"
	"go.uber.org/mock/gomock"
)

func withTestTimeout(ctx context.Context) context.Context {
	return context.WithValue(ctx, pctx.HTTPTimeoutKey, 60) //nolint:staticcheck
}

func mockDatabaseRegistry(ctrl *gomock.Controller) *mockgen.MockDatabaseRegistry {
	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().Aliases().Return([]string{"prest-test"}).AnyTimes()
	db.EXPECT().IsRegistered(gomock.Any()).Return(true).AnyTimes()
	db.EXPECT().GetDatabase().Return("prest-test").AnyTimes()
	db.EXPECT().PhysicalName(gomock.Any()).DoAndReturn(func(alias string) string { return alias }).AnyTimes()
	return db
}

func crudRequest(method, path string, vars map[string]string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	req = mux.SetURLVars(req, vars)
	return req.WithContext(withTestTimeout(req.Context()))
}

type recordingCacher struct {
	key   string
	value string
}

func (c *recordingCacher) BuntSet(key, value string) {
	c.key = key
	c.value = value
}

func TestCRUDHandler_Select_PermissionDenied(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{}, nil)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{
		Perms:    perms,
		DB:       db,
		Builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
		SQL:      mockgen.NewMockSQLBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
	})

	req := crudRequest(http.MethodGet, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "permission")
}

func TestCRUDHandler_Select_InvalidPath(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{
		DB:       db,
		Builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
		SQL:      mockgen.NewMockSQLBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
		Perms:    mockgen.NewMockPermissionsChecker(ctrl),
	})

	req := crudRequest(http.MethodGet, "/prest-test/bad@schema/test", map[string]string{
		"database": "prest-test", "schema": "bad@schema", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid identifier")
}

func TestCRUDHandler_Select_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return(`"name"`, nil)
	sqlBuilder.EXPECT().SelectSQL(`"name"`, "prest-test", "public", "test").Return(`SELECT "name" FROM "prest-test"."public"."test"`)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"name":"prest"}]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{
		Perms:    perms,
		SQL:      sqlBuilder,
		Builder:  builder,
		Executor: executor,
		DB:       db,
	})

	req := crudRequest(http.MethodGet, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "prest")
}

func TestCRUDHandler_Select_UsesContextAdapter(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	selected := mockgen.NewMockAdapter(ctrl)
	selected.EXPECT().IsRegistered("prest-test").Return(true)
	selected.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil)
	selected.EXPECT().SelectFields([]string{"name"}).Return(`"name"`, nil)
	selected.EXPECT().SelectSQL(`"name"`, "prest-test", "public", "test").Return(`SELECT "name" FROM "prest-test"."public"."test"`)
	selected.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	selected.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	selected.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	selected.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	selected.EXPECT().GroupByClause(gomock.Any()).Return("")
	selected.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	selected.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	selected.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"name":"prest"}]`))
	selected.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{
		Perms:    mockgen.NewMockPermissionsChecker(ctrl),
		SQL:      mockgen.NewMockSQLBuilder(ctrl),
		Builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
		DB:       mockgen.NewMockDatabaseRegistry(ctrl),
	})

	req := crudRequest(http.MethodGet, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	req = req.WithContext(context.WithValue(req.Context(), pctx.AdapterKey, selected))
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "prest")
}

func TestCRUDHandler_Select_TimeBucketClauseError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return(`"name"`, nil)
	sqlBuilder.EXPECT().SelectSQL(`"name"`, "prest-test", "public", "test").Return(`SELECT "name" FROM "prest-test"."public"."test"`)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", errors.New("invalid time_bucket interval"))

	h := NewCRUDHandler(Deps{
		Perms:   perms,
		SQL:     sqlBuilder,
		Builder: builder,
		DB:      mockDatabaseRegistry(ctrl),
	})

	req := crudRequest(http.MethodGet, "/prest-test/public/test?_time_bucket=2h", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "could not perform TimeBucketClause")
	require.Contains(t, rec.Body.String(), "invalid time_bucket interval")
}

func TestCRUDHandler_Select_TimeBucketClauseSuccess(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"*"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"*"}).Return(`*`, nil)
	sqlBuilder.EXPECT().SelectSQL(`*`, "prest-test", "public", "test").Return(`SELECT * FROM "prest-test"."public"."test"`)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("GROUP BY status")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return(`GROUP BY time_bucket('1 hour', "time")`, nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"status":"ok"}]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, sql string, _ ...interface{}) adapters.Scanner {
			require.NotContains(t, sql, "GROUP BY status GROUP BY")
			require.Contains(t, sql, `GROUP BY status, time_bucket('1 hour', "time")`)
			return scanner
		},
	)

	h := NewCRUDHandler(Deps{
		Perms:    perms,
		SQL:      sqlBuilder,
		Builder:  builder,
		Executor: executor,
		DB:       mockDatabaseRegistry(ctrl),
	})

	req := crudRequest(http.MethodGet, "/prest-test/public/test?_groupby=status&_time_bucket=1h", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "ok")
}

type schemaJoinBuilder struct {
	*mockgen.MockRequestQueryBuilder
	schema string
}

func (b *schemaJoinBuilder) JoinByRequestInSchema(_ *http.Request, schema string) ([]string, error) {
	b.schema = schema
	return []string{` INNER JOIN "api"."customers" ON true`}, nil
}

// Select hands the routed schema to the join builder, so the SQL names the
// table the ACL checked (GHSA-69h6-wm35-gwfh).
func TestCRUDHandler_Select_JoinsInRoutedSchema(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "api", "orders", "read", "").Return([]string{"id"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"id"}).Return(`"id"`, nil)
	sqlBuilder.EXPECT().SelectSQL(`"id"`, "prest-test", "api", "orders").Return(`SELECT "id" FROM "api"."orders"`)

	inner := mockgen.NewMockRequestQueryBuilder(ctrl)
	inner.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	inner.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	inner.EXPECT().JoinByRequest(gomock.Any()).Times(0)
	inner.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	inner.EXPECT().GroupByClause(gomock.Any()).Return("")
	inner.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	inner.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	inner.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)
	builder := &schemaJoinBuilder{MockRequestQueryBuilder: inner}

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[]`))

	var ran string
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, sql string, _ ...interface{}) adapters.Scanner {
			ran = sql
			return scanner
		},
	)

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodGet, "/prest-test/api/orders?_join=inner:customers:customers.id:$eq:orders.customer_id", map[string]string{
		"database": "prest-test", "schema": "api", "table": "orders",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "api", builder.schema)
	require.Contains(t, ran, `INNER JOIN "api"."customers"`)
}

type groupByBinderBuilder struct {
	*mockgen.MockRequestQueryBuilder
	placeholderID int
}

func (b *groupByBinderBuilder) GroupByClauseValues(_ *http.Request, initialPlaceholderID int) (string, []any) {
	b.placeholderID = initialPlaceholderID
	return `GROUP BY "status" HAVING AVG("age") > $2`, []any{"o'brien"}
}

func TestCRUDHandler_Select_GroupByBinder(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return(`"name"`, nil)
	sqlBuilder.EXPECT().SelectSQL(`"name"`, "prest-test", "public", "test").Return(`SELECT "name" FROM "prest-test"."public"."test"`)

	inner := mockgen.NewMockRequestQueryBuilder(ctrl)
	inner.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	inner.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	inner.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	inner.EXPECT().WhereByRequest(gomock.Any(), 1).Return("name=$1", []interface{}{"prest"}, nil)
	inner.EXPECT().GroupByClause(gomock.Any()).Times(0)
	inner.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	inner.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	inner.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	builder := &groupByBinderBuilder{MockRequestQueryBuilder: inner}

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"name":"prest"}]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), "prest", "o'brien").DoAndReturn(
		func(_ context.Context, sql string, _ ...interface{}) adapters.Scanner {
			require.Contains(t, sql, `GROUP BY "status" HAVING AVG("age") > $2`)
			return scanner
		},
	)

	h := NewCRUDHandler(Deps{
		Perms:    perms,
		SQL:      sqlBuilder,
		Builder:  builder,
		Executor: executor,
		DB:       mockDatabaseRegistry(ctrl),
	})

	req := crudRequest(http.MethodGet, "/prest-test/public/test?name=$eq.prest", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 2, builder.placeholderID)
}

func TestCRUDHandler_Select_WithClauses(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return(`"name"`, nil)
	sqlBuilder.EXPECT().SelectSQL(`"name"`, "prest-test", "public", "test").Return(`SELECT "name" FROM "prest-test"."public"."test"`)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("DISTINCT ON (name)", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return([]string{" JOIN other ON other.id=test.id"}, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("name=$1", []interface{}{"prest"}, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("GROUP BY name")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("ORDER BY name DESC", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("LIMIT 10", nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"name":"prest"}]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), "prest").Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	req := crudRequest(http.MethodGet, "/prest-test/public/test?name=$eq.prest", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "prest")
}

func TestCRUDHandler_Select_CountFirst(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return(`"name"`, nil)
	sqlBuilder.EXPECT().SelectSQL(`"name"`, "prest-test", "public", "test").Return(`SELECT "name" FROM "prest-test"."public"."test"`)
	sqlBuilder.EXPECT().SelectSQL(`SELECT count(*) as count FROM "prest-test"."public"."test"`, "prest-test", "public", "test").Return(`SELECT count(*) as count FROM "prest-test"."public"."test"`)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return(`SELECT count(*) as count FROM "prest-test"."public"."test"`, nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	countScanner := mockgen.NewMockScanner(ctrl)
	countScanner.EXPECT().Err().Return(nil)
	countScanner.EXPECT().Bytes().Return([]byte(`[{"count":1}]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCountCtx(gomock.Any(), gomock.Any()).Return(countScanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	req := crudRequest(http.MethodGet, "/prest-test/public/test?_count=*&_count_first=true", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"count":1`)
}

func TestCRUDHandler_Select_WithCache(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return(`"name"`, nil)
	sqlBuilder.EXPECT().SelectSQL(`"name"`, "prest-test", "public", "test").Return(`SELECT "name" FROM t`)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"name":"cached"}]`)).Times(2)

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	cacher := &recordingCacher{}
	h := NewCRUDHandler(Deps{
		Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db, Cache: cacher,
	})

	url := "/prest-test/public/test?foo=bar"
	req := crudRequest(http.MethodGet, url, map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, middlewares.CacheKey(req), cacher.key)
	require.Contains(t, cacher.value, "cached")
}

// boundedCache is an enabled cache on a temp dir that holds at most five
// entries; its store is closed when the test ends.
func boundedCache(t *testing.T) *cache.Config {
	t.Helper()
	cfg := &cache.Config{
		Enabled:     true,
		Time:        5,
		StoragePath: t.TempDir(),
		SufixFile:   ".cache.prestd.db",
		MaxEntries:  5,
	}
	t.Cleanup(func() { _ = cfg.Close() })
	return cfg
}

// requireBoundedStore asserts that the storage dir holds only the fixed-name
// store file and the store holds between one and five entries.
func requireBoundedStore(t *testing.T, cfg *cache.Config) {
	t.Helper()
	entries, err := os.ReadDir(cfg.StoragePath)
	require.NoError(t, err)
	var files []string
	for _, e := range entries {
		files = append(files, e.Name())
	}
	require.Equal(t, []string{"prestd" + cfg.SufixFile}, files)

	db, err := cfg.BuntConnect("")
	require.NoError(t, err)
	n := 0
	require.NoError(t, db.View(func(tx *buntdb.Tx) error {
		return tx.Ascend("", func(string, string) bool { n++; return true })
	}))
	require.Positive(t, n)
	require.LessOrEqual(t, n, 5)
}

// Twenty GETs with distinct query strings through the CRUD handler, writing
// into a real store capped at five entries: every response is served, and the
// store keeps one file and at most five entries.
func TestCRUDSelectCacheBounded(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const n = 20
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil).Times(n)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return(`"name"`, nil).Times(n)
	sqlBuilder.EXPECT().SelectSQL(`"name"`, "prest-test", "public", "test").Return(`SELECT "name" FROM t`).Times(n)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil).Times(n)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil).Times(n)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil).Times(n)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil).Times(n)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("").Times(n)
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil).Times(n)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil).Times(n)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil).Times(n)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil).Times(n)
	scanner.EXPECT().Bytes().Return([]byte(`[{"name":"row"}]`)).Times(2 * n)

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner).Times(n)

	cfg := boundedCache(t)
	h := NewCRUDHandler(Deps{
		Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: mockDatabaseRegistry(ctrl), Cache: cfg,
	})

	for i := range n {
		req := crudRequest(http.MethodGet, fmt.Sprintf("/prest-test/public/test?_page_size=%d", i), map[string]string{
			"database": "prest-test", "schema": "public", "table": "test",
		})
		rec := httptest.NewRecorder()
		h.Select(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `[{"name":"row"}]`, rec.Body.String())
	}
	requireBoundedStore(t, cfg)
}

// The CRUD handler writes the cache on every GET it serves. Fifty identical
// GETs whose results differ (10 KiB each) are all served with their own body,
// and the store file keeps the size it had after the first (S45).
func TestCRUDSelectRewriteFileFlat(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const n = 50
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil).Times(n)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return(`"name"`, nil).Times(n)
	sqlBuilder.EXPECT().SelectSQL(`"name"`, "prest-test", "public", "test").Return(`SELECT "name" FROM t`).Times(n)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil).Times(n)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil).Times(n)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil).Times(n)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil).Times(n)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("").Times(n)
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil).Times(n)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil).Times(n)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil).Times(n)

	body := func(i int) string {
		return fmt.Sprintf(`[{"name":"row-%d","pad":"%s"}]`, i, strings.Repeat("x", 10*1024))
	}
	call := 0
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, string, ...any) adapters.Scanner {
		scanner := mockgen.NewMockScanner(ctrl)
		scanner.EXPECT().Err().Return(nil)
		scanner.EXPECT().Bytes().Return([]byte(body(call))).AnyTimes()
		call++
		return scanner
	}).Times(n)

	cfg := boundedCache(t)
	h := NewCRUDHandler(Deps{
		Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: mockDatabaseRegistry(ctrl), Cache: cfg,
	})

	file := filepath.Join(cfg.StoragePath, "prestd"+cfg.SufixFile)
	var first int64
	for i := range n {
		req := crudRequest(http.MethodGet, "/prest-test/public/test?same=1", map[string]string{
			"database": "prest-test", "schema": "public", "table": "test",
		})
		rec := httptest.NewRecorder()
		h.Select(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, body(i), rec.Body.String())

		info, err := os.Stat(file)
		require.NoError(t, err)
		if i == 0 {
			first = info.Size()
		}
		require.Equal(t, first, info.Size(), "request %d grew the store file", i)
	}
}

func TestCRUDHandler_Select_RelationNotFound(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "missing", "read", "").Return([]string{"id"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"id"}).Return(`"id"`, nil)
	sqlBuilder.EXPECT().SelectSQL(`"id"`, "prest-test", "public", "missing").Return(`SELECT "id" FROM t`)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New(`pq: relation "public.missing" does not exist`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	req := crudRequest(http.MethodGet, "/prest-test/public/missing", map[string]string{
		"database": "prest-test", "schema": "public", "table": "missing",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestCRUDHandler_Select_ErrRelationNotFound(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "missing", "read", "").Return([]string{"id"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"id"}).Return("`id`", nil)
	sqlBuilder.EXPECT().SelectSQL("`id`", "prest-test", "public", "missing").Return("SELECT `id` FROM t")

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(fmt.Errorf("missing: %w", dberr.ErrRelationNotFound))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	req := crudRequest(http.MethodGet, "/prest-test/public/missing", map[string]string{
		"database": "prest-test", "schema": "public", "table": "missing",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestCRUDHandler_Select_WithUserContext(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "alice").Return([]string{"name"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return(`"name"`, nil)
	sqlBuilder.EXPECT().SelectSQL(`"name"`, "prest-test", "public", "test").Return(`SELECT "name" FROM t`)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	req := crudRequest(http.MethodGet, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	req = req.WithContext(withTestTimeout(
		withUser(req.Context(), auth.User{Username: "alice"}),
	))
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
}

func TestCRUDHandler_Insert_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseInsertRequest(gomock.Any()).Return(`"name"`, "$1", []interface{}{"prest"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().InsertSQL("prest-test", "public", "test", `"name"`, "$1").Return(`INSERT INTO test`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`{"id":1}`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().InsertCtx(gomock.Any(), `INSERT INTO test`, "prest").Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: db})
	req := crudRequest(http.MethodPost, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Insert(rec, req)

	require.Equal(t, http.StatusCreated, rec.Code)
	require.Contains(t, rec.Body.String(), `"id":1`)
}

func TestCRUDHandler_Insert_RelationNotFound(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseInsertRequest(gomock.Any()).Return(`"name"`, "$1", []interface{}{"x"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New(`pq: relation "public.missing" does not exist`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().InsertCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: db})
	req := crudRequest(http.MethodPost, "/prest-test/public/missing", map[string]string{
		"database": "prest-test", "schema": "public", "table": "missing",
	})
	rec := httptest.NewRecorder()
	h.Insert(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Contains(t, rec.Body.String(), "relation does not exist")
}

func TestCRUDHandler_Insert_InvalidPath(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{
		DB:       db,
		Builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
		SQL:      mockgen.NewMockSQLBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
	})

	req := crudRequest(http.MethodPost, "/prest-test/bad@schema/test", map[string]string{
		"database": "prest-test", "schema": "bad@schema", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Insert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid identifier")
}

func TestCRUDHandler_BatchInsert_Values(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(`"name"`, "$1", []interface{}{"a", "b"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().InsertSQL("prest-test", "public", "test", `"name"`, "$1").Return(`INSERT INTO test`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"id":1}]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().BatchInsertValuesCtx(gomock.Any(), `INSERT INTO test`, "a", "b").Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: db})
	req := crudRequest(http.MethodPost, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.BatchInsert(rec, req)

	require.Equal(t, http.StatusCreated, rec.Code)
}

// TestCRUDHandler_BatchInsert_MaxRows: a batch insert returns one row per
// posted record, so the posted record count is reserved from the request row
// budget before any executor call. More records than the budget is refused
// with 400 and nothing runs; the budget is released.
func TestCRUDHandler_BatchInsert_MaxRows(t *testing.T) {
	t.Parallel()

	cases := []struct {
		description  string
		names        string
		placeholders string
		values       []interface{}
		copyMethod   bool
	}{
		{"VALUES path, 3 tuples over a budget of 2", `"name"`, "($1),($2),($3)", []interface{}{"a", "b", "c"}, false},
		{"VALUES path, records counted from values when placeholders have no tuples", `"name","age"`, "", []interface{}{"a", 1, "b", 2, "c", 3}, false},
		{"VALUES path, records of only defaults counted from tuples", "", "(),(),()", nil, false},
		{"copy path, 3 records over a budget of 2", "name", "", []interface{}{"a", "b", "c"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)

			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(tc.names, tc.placeholders, tc.values, nil)
			executor := mockgen.NewMockQueryExecutor(ctrl)

			h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: mockgen.NewMockSQLBuilder(ctrl), Executor: executor, DB: mockDatabaseRegistry(ctrl)})
			req := crudRequest(http.MethodPost, "/prest-test/public/test", map[string]string{
				"database": "prest-test", "schema": "public", "table": "test",
			})
			if tc.copyMethod {
				req.Header.Set("Prest-Batch-Method", "copy")
			}
			budget := rowbudget.New(2)
			req = req.WithContext(rowbudget.WithBudget(req.Context(), budget))
			rec := httptest.NewRecorder()
			h.BatchInsert(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "result exceeds the maximum number of rows")
			require.Equal(t, 2, budget.Remaining())
		})
	}

	t.Run("VALUES path, 2 tuples within a budget of 2 runs once", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)

		builder := mockgen.NewMockRequestQueryBuilder(ctrl)
		builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(`"name"`, "($1),($2)", []interface{}{"a", "b"}, nil)
		sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
		sqlBuilder.EXPECT().InsertSQL("prest-test", "public", "test", `"name"`, "($1),($2)").Return(`INSERT INTO test`)
		scanner := mockgen.NewMockScanner(ctrl)
		scanner.EXPECT().Err().Return(nil)
		scanner.EXPECT().Bytes().Return([]byte(`[{"name":"a"},{"name":"b"}]`))
		executor := mockgen.NewMockQueryExecutor(ctrl)
		executor.EXPECT().BatchInsertValuesCtx(gomock.Any(), `INSERT INTO test`, "a", "b").Return(scanner).Times(1)

		h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
		req := crudRequest(http.MethodPost, "/prest-test/public/test", map[string]string{
			"database": "prest-test", "schema": "public", "table": "test",
		})
		req = req.WithContext(rowbudget.WithBudget(req.Context(), rowbudget.New(2)))
		rec := httptest.NewRecorder()
		h.BatchInsert(rec, req)

		require.Equal(t, http.StatusCreated, rec.Code)
	})
}

func TestCRUDHandler_BatchInsert_Copy(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(`name,age`, "", []interface{}{"a", 1}, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().BatchInsertCopyCtx(gomock.Any(), "prest-test", "public", "test", []string{"name", "age"}, "a", 1).Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: mockgen.NewMockSQLBuilder(ctrl), Executor: executor, DB: db})
	req := crudRequest(http.MethodPost, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	req.Header.Set("Prest-Batch-Method", "copy")
	rec := httptest.NewRecorder()
	h.BatchInsert(rec, req)

	require.Equal(t, http.StatusCreated, rec.Code)
}

func TestCRUDHandler_Delete_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("id=$1", []interface{}{1}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return(`"id"`, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().DeleteSQL("prest-test", "public", "test").Return(`DELETE FROM test`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`{"id":1}`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().DeleteCtx(gomock.Any(), `DELETE FROM test WHERE id=$1 RETURNING "id"`, 1).Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: db})
	req := crudRequest(http.MethodDelete, "/prest-test/public/test?id=1", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Delete(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
}

func TestCRUDHandler_Delete_InvalidPath(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{
		DB:       db,
		Builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
		SQL:      mockgen.NewMockSQLBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
	})

	req := crudRequest(http.MethodDelete, "/prest-test/public/bad;table", map[string]string{
		"database": "prest-test", "schema": "public", "table": "bad;table",
	})
	rec := httptest.NewRecorder()
	h.Delete(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid identifier")
}

func TestCRUDHandler_Update_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"new"}, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("id=$2", []interface{}{1}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().UpdateSQL("prest-test", "public", "test", `name=$1`).Return(`UPDATE test SET name=$1`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`{"id":1}`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().UpdateCtx(gomock.Any(), `UPDATE test SET name=$1 WHERE id=$2`, "new", 1).Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: db})
	req := crudRequest(http.MethodPatch, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
}

func TestCRUDHandler_Update_RelationNotFound(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"x"}, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("id=$2", []interface{}{1}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().UpdateSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`UPDATE t`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New(`pq: relation "public.missing" does not exist`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().UpdateCtx(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: db})
	req := crudRequest(http.MethodPatch, "/prest-test/public/missing", map[string]string{
		"database": "prest-test", "schema": "public", "table": "missing",
	})
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestCRUDHandler_Update_InvalidPath(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockDatabaseRegistry(ctrl)

	h := NewCRUDHandler(Deps{
		DB:       db,
		Builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
		SQL:      mockgen.NewMockSQLBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
	})

	req := crudRequest(http.MethodPatch, "/prest-test/bad@schema/test", map[string]string{
		"database": "prest-test", "schema": "bad@schema", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid identifier")
}

func TestCRUDHandler_Select_UnregisteredDB(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("invalid").Return(false)

	h := NewCRUDHandler(Deps{DB: db})

	req := crudRequest(http.MethodGet, "/invalid/public/test", map[string]string{
		"database": "invalid", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

// Without [[databases]], a name outside pg.database and
// pg.allowed_databases is rejected with 400 before any query, so no pool is
// opened for it.
func TestCRUDHandler_Select_NoRegistry_UnknownDB_400(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("anything").Return(false)

	h := NewCRUDHandler(Deps{
		DB:       db,
		Builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
		Perms:    mockgen.NewMockPermissionsChecker(ctrl),
	})

	req := crudRequest(http.MethodGet, "/anything/public/test", map[string]string{
		"database": "anything", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "database not registered")
}

func TestCRUDHandler_Select_PermissionErrorOnFields(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return(nil, errors.New("permission denied"))

	h := NewCRUDHandler(Deps{
		Perms: perms,
		DB:    mockDatabaseRegistry(ctrl),
	})

	req := crudRequest(http.MethodGet, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestCRUDHandler_Select_NoPermittedFields(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{}, nil)

	h := NewCRUDHandler(Deps{
		Perms: perms,
		DB:    mockDatabaseRegistry(ctrl),
	})

	req := crudRequest(http.MethodGet, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "don't have permission")
}

func TestCRUDHandler_Insert_UnregisteredDB(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("invalid").Return(false)

	h := NewCRUDHandler(Deps{DB: db})

	req := crudRequest(http.MethodPost, "/invalid/public/test", map[string]string{
		"database": "invalid", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Insert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestCRUDHandler_Delete_UnregisteredDB(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("invalid").Return(false)

	h := NewCRUDHandler(Deps{DB: db})

	req := crudRequest(http.MethodDelete, "/invalid/public/test", map[string]string{
		"database": "invalid", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Delete(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestCRUDHandler_Update_UnregisteredDB(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("invalid").Return(false)

	h := NewCRUDHandler(Deps{DB: db})

	req := crudRequest(http.MethodPatch, "/invalid/public/test", map[string]string{
		"database": "invalid", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestCRUDHandler_BatchInsert_UnregisteredDB(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("invalid").Return(false)

	h := NewCRUDHandler(Deps{DB: db})

	req := crudRequest(http.MethodPost, "/invalid/public/test", map[string]string{
		"database": "invalid", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.BatchInsert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func withUser(ctx context.Context, user auth.User) context.Context {
	return context.WithValue(ctx, pctx.UserInfoKey, user)
}

func baseSelectMocks(ctrl *gomock.Controller) (
	*mockgen.MockPermissionsChecker,
	*mockgen.MockSQLBuilder,
	*mockgen.MockRequestQueryBuilder,
	*mockgen.MockQueryExecutor,
	*mockgen.MockDatabaseRegistry,
) {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return(`"name"`, nil)
	sqlBuilder.EXPECT().SelectSQL(`"name"`, "prest-test", "public", "test").Return(`SELECT "name" FROM t`)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	db := mockDatabaseRegistry(ctrl)

	return perms, sqlBuilder, builder, executor, db
}

func expectSelectBuilderHappyPath(builder *mockgen.MockRequestQueryBuilder) {
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)
}

func runSelect(t *testing.T, h *CRUDHandler, method string) *httptest.ResponseRecorder {
	t.Helper()
	req := crudRequest(method, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)
	return rec
}

func TestCRUDHandler_Select_SelectFieldsError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return("", errors.New("invalid column"))

	h := NewCRUDHandler(Deps{
		Perms: perms,
		SQL:   sqlBuilder,
		DB:    mockDatabaseRegistry(ctrl),
	})

	rec := runSelect(t, h, http.MethodGet)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid column")
}

func TestCRUDHandler_Select_DistinctClauseError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms, sqlBuilder, builder, executor, db := baseSelectMocks(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", errors.New("bad distinct"))

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	rec := runSelect(t, h, http.MethodGet)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "Distinct")
}

func TestCRUDHandler_Select_CountByRequestError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms, sqlBuilder, builder, executor, db := baseSelectMocks(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", errors.New("bad count"))

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	rec := runSelect(t, h, http.MethodGet)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "CountByRequest")
}

func TestCRUDHandler_Select_JoinByRequestError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms, sqlBuilder, builder, executor, db := baseSelectMocks(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, errors.New("bad join"))

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	rec := runSelect(t, h, http.MethodGet)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "JoinByRequest")
}

func TestCRUDHandler_Select_WhereByRequestError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms, sqlBuilder, builder, executor, db := baseSelectMocks(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, errors.New("bad where"))

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	rec := runSelect(t, h, http.MethodGet)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "WhereByRequest")
}

func TestCRUDHandler_Select_OrderByRequestError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms, sqlBuilder, builder, executor, db := baseSelectMocks(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", errors.New("bad order"))

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	rec := runSelect(t, h, http.MethodGet)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "OrderByRequest")
}

func TestCRUDHandler_Select_PaginateError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms, sqlBuilder, builder, executor, db := baseSelectMocks(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", errors.New("bad page"))

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	rec := runSelect(t, h, http.MethodGet)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "PaginateIfPossible")
}

func TestCRUDHandler_Select_ExecutorError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms, sqlBuilder, builder, executor, db := baseSelectMocks(ctrl)
	expectSelectBuilderHappyPath(builder)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New("query failed"))
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	rec := runSelect(t, h, http.MethodGet)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "query failed")
}

func TestCRUDHandler_Select_NoCacheOnHead(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms, sqlBuilder, builder, executor, db := baseSelectMocks(ctrl)
	expectSelectBuilderHappyPath(builder)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[]`))
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	cacher := &recordingCacher{}
	h := NewCRUDHandler(Deps{
		Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db, Cache: cacher,
	})
	rec := runSelect(t, h, http.MethodHead)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, cacher.key)
}

func TestCRUDHandler_Select_NonUserContextIgnored(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms, sqlBuilder, builder, executor, db := baseSelectMocks(ctrl)
	expectSelectBuilderHappyPath(builder)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[]`))
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	req := crudRequest(http.MethodGet, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	req = req.WithContext(withTestTimeout(context.WithValue(req.Context(), pctx.UserInfoKey, "not-a-user")))
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
}

func TestCRUDHandler_Insert_ParseInsertError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseInsertRequest(gomock.Any()).Return("", "", nil, errors.New("bad body"))

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl),
		Builder: builder,
		DB:      mockDatabaseRegistry(ctrl),
	})
	req := crudRequest(http.MethodPost, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Insert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "InsertInTables")
}

func TestCRUDHandler_Insert_ExecutorError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseInsertRequest(gomock.Any()).Return(`"name"`, "$1", []interface{}{"x"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New("duplicate key"))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().InsertCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPost, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Insert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "InsertInTables")
}

// S34: every CRUD write that fails on an integrity constraint answers 400 with
// the category message and none of the driver text.
func TestCRUDWritesAnswerGenericIntegrityError(t *testing.T) {
	t.Parallel()

	params := map[string]string{"database": "prest-test", "schema": "public", "table": "test"}
	writes := []struct {
		name   string
		prefix string
		run    func(ctrl *gomock.Controller, sc *mockgen.MockScanner) *httptest.ResponseRecorder
	}{
		{"insert", "could not perform InsertInTables: ", func(ctrl *gomock.Controller, sc *mockgen.MockScanner) *httptest.ResponseRecorder {
			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			builder.EXPECT().ParseInsertRequest(gomock.Any()).Return(`"name"`, "$1", []interface{}{"x"}, nil)
			sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
			sqlBuilder.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)
			executor := mockgen.NewMockQueryExecutor(ctrl)
			executor.EXPECT().InsertCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(sc)
			h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
			rec := httptest.NewRecorder()
			h.Insert(rec, crudRequest(http.MethodPost, "/prest-test/public/test", params))
			return rec
		}},
		{"update", "", func(ctrl *gomock.Controller, sc *mockgen.MockScanner) *httptest.ResponseRecorder {
			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"new"}, nil)
			builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("id=$2", []interface{}{1}, nil)
			builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)
			sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
			sqlBuilder.EXPECT().UpdateSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`UPDATE test SET name=$1`)
			executor := mockgen.NewMockQueryExecutor(ctrl)
			executor.EXPECT().UpdateCtx(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(sc)
			h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
			rec := httptest.NewRecorder()
			h.Update(rec, crudRequest(http.MethodPatch, "/prest-test/public/test", params))
			return rec
		}},
		{"delete", "could not perform DeleteFromTable: ", func(ctrl *gomock.Controller, sc *mockgen.MockScanner) *httptest.ResponseRecorder {
			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("id=$1", []interface{}{1}, nil)
			builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)
			sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
			sqlBuilder.EXPECT().DeleteSQL(gomock.Any(), gomock.Any(), gomock.Any()).Return(`DELETE FROM test`)
			executor := mockgen.NewMockQueryExecutor(ctrl)
			executor.EXPECT().DeleteCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(sc)
			h := NewCRUDHandler(Deps{Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
			rec := httptest.NewRecorder()
			h.Delete(rec, crudRequest(http.MethodDelete, "/prest-test/public/test", params))
			return rec
		}},
		{"batch insert", "could not perform BatchInsertInTables: ", func(ctrl *gomock.Controller, sc *mockgen.MockScanner) *httptest.ResponseRecorder {
			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(`"name"`, "$1", []interface{}{"a"}, nil)
			sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
			sqlBuilder.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)
			executor := mockgen.NewMockQueryExecutor(ctrl)
			executor.EXPECT().BatchInsertValuesCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(sc)
			h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
			rec := httptest.NewRecorder()
			h.BatchInsert(rec, crudRequest(http.MethodPost, "/prest-test/public/test", params))
			return rec
		}},
	}
	codes := []struct {
		code string
		msg  string
	}{
		{"23503", "the write violates a foreign key constraint"},
		{"23505", "the write violates a unique constraint"},
	}

	for _, w := range writes {
		for _, c := range codes {
			ctrl := gomock.NewController(t)
			sc := mockgen.NewMockScanner(ctrl)
			sc.EXPECT().Err().Return(sqlStateError{c.code}).AnyTimes()

			rec := w.run(ctrl, sc)
			ctrl.Finish()

			require.Equal(t, http.StatusBadRequest, rec.Code, "%s %s", w.name, c.code)
			var body struct {
				Error string `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "%s %s", w.name, c.code)
			require.Equal(t, w.prefix+c.msg, body.Error, "%s %s", w.name, c.code)
			for _, leak := range integrityLeaks {
				require.NotContains(t, rec.Body.String(), leak, "%s %s", w.name, c.code)
			}
		}
	}
}

func TestCRUDHandler_BatchInsert_InvalidPath(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h := NewCRUDHandler(Deps{DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPost, "/prest-test/bad@schema/test", map[string]string{
		"database": "prest-test", "schema": "bad@schema", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.BatchInsert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid identifier")
}

// A builder that refuses the batch with *batchvalues.LimitError gets 413 with
// the fixed JSON message, and no insert is executed on either batch method.
func TestBatchInsertRecordCap(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"", "copy"} {
		t.Run("method="+method, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)

			limit := &batchvalues.LimitError{Kind: batchvalues.KindRecords, Max: 3}
			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return("", "", nil, limit)

			// No EXPECT on the executor or SQL builder: any insert call fails the test.
			h := NewCRUDHandler(Deps{
				Perms: permsAllowAll(ctrl), Builder: builder, DB: mockDatabaseRegistry(ctrl),
				SQL: mockgen.NewMockSQLBuilder(ctrl), Executor: mockgen.NewMockQueryExecutor(ctrl),
			})
			req := crudRequest(http.MethodPost, "/prest-test/public/test", testTableVars)
			if method != "" {
				req.Header.Set("Prest-Batch-Method", method)
			}
			rec := httptest.NewRecorder()
			h.BatchInsert(rec, req)

			require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
			require.JSONEq(t, `{"error":"batch exceeds the limit of 3 records"}`, rec.Body.String())
		})
	}
}

// A wrapped limit error is still recognised, and a cell refusal maps the same way.
func TestBatchInsertCellCapWrapped(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	limit := fmt.Errorf("parse: %w", &batchvalues.LimitError{Kind: batchvalues.KindCells, Max: 300})
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return("", "", nil, limit)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, DB: mockDatabaseRegistry(ctrl)})
	rec := httptest.NewRecorder()
	h.BatchInsert(rec, crudRequest(http.MethodPost, "/prest-test/public/test", testTableVars))

	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	require.JSONEq(t, `{"error":"batch exceeds the limit of 300 cells (records x columns)"}`, rec.Body.String())
}

func TestCRUDHandler_BatchInsert_ParseError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return("", "", nil, errors.New("bad batch"))

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPost, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.BatchInsert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "BatchInsertInTables")
}

func TestCRUDHandler_BatchInsert_ValuesRelationNotFound(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(`"name"`, "$1", []interface{}{"a"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New(`pq: relation "public.missing" does not exist`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().BatchInsertValuesCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPost, "/prest-test/public/missing", map[string]string{
		"database": "prest-test", "schema": "public", "table": "missing",
	})
	rec := httptest.NewRecorder()
	h.BatchInsert(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Contains(t, rec.Body.String(), "relation does not exist")
}

func TestCRUDHandler_BatchInsert_CopyRelationNotFound(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(`name`, "", []interface{}{"a"}, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New(`pq: relation "public.missing" does not exist`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().BatchInsertCopyCtx(gomock.Any(), "prest-test", "public", "missing", []string{"name"}, "a").Return(scanner)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPost, "/prest-test/public/missing", map[string]string{
		"database": "prest-test", "schema": "public", "table": "missing",
	})
	req.Header.Set("Prest-Batch-Method", "copy")
	rec := httptest.NewRecorder()
	h.BatchInsert(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestCRUDHandler_BatchInsert_ValuesExecutorError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(`"name"`, "$1", []interface{}{"a"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New("batch failed"))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().BatchInsertValuesCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPost, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.BatchInsert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "BatchInsertInTables")
}

func TestCRUDHandler_BatchInsert_CopyExecutorError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(`name`, "", []interface{}{"a"}, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New("copy failed"))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().BatchInsertCopyCtx(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPost, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	req.Header.Set("Prest-Batch-Method", "COPY")
	rec := httptest.NewRecorder()
	h.BatchInsert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestCRUDHandler_Delete_WhereByRequestError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, errors.New("bad where"))

	h := NewCRUDHandler(Deps{Builder: builder, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodDelete, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Delete(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "WhereByRequest")
}

func TestCRUDHandler_Delete_ReturningByRequestError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("id=$1", []interface{}{1}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", errors.New("bad returning"))

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().DeleteSQL("prest-test", "public", "test").Return(`DELETE FROM test`)

	h := NewCRUDHandler(Deps{Builder: builder, SQL: sqlBuilder, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodDelete, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Delete(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "ReturningByRequest")
}

func TestCRUDHandler_Delete_RelationNotFound(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("id=$1", []interface{}{1}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().DeleteSQL("prest-test", "public", "missing").Return(`DELETE FROM missing`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New(`pq: relation "public.missing" does not exist`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().DeleteCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodDelete, "/prest-test/public/missing", map[string]string{
		"database": "prest-test", "schema": "public", "table": "missing",
	})
	rec := httptest.NewRecorder()
	h.Delete(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Contains(t, rec.Body.String(), "relation does not exist")
}

func TestCRUDHandler_Delete_ExecutorError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("id=$1", []interface{}{1}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().DeleteSQL(gomock.Any(), gomock.Any(), gomock.Any()).Return(`DELETE FROM test`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New("delete failed"))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().DeleteCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodDelete, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Delete(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "DeleteFromTable")
}

// An empty WHERE (no filter query params) must never reach the executor:
// a bare DELETE wipes the whole table (GHSA-r867-ghgv-mrp9).
func TestCRUDHandler_Delete_UnscopedRejected(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)

	h := NewCRUDHandler(Deps{
		Builder:  builder,
		SQL:      mockgen.NewMockSQLBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
		DB:       mockDatabaseRegistry(ctrl),
	})
	req := crudRequest(http.MethodDelete, "/prest-test/public/test?_returning=*", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Delete(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "refusing DELETE without a WHERE condition")
}

func TestCRUDHandler_Delete_UnscopedAllowedByConfig(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().DeleteSQL("prest-test", "public", "test").Return(`DELETE FROM test`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().DeleteCtx(gomock.Any(), `DELETE FROM test`).Return(scanner)

	h := NewCRUDHandler(Deps{
		Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl),
		AllowUnscopedWrites: true,
	})
	req := crudRequest(http.MethodDelete, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Delete(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
}

// PUT and PATCH share Update; an empty WHERE would rewrite every row.
func TestCRUDHandler_Update_UnscopedRejected(t *testing.T) {
	t.Parallel()

	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"x"}, nil)
			builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("", nil, nil)

			sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
			sqlBuilder.EXPECT().UpdateSQL("prest-test", "public", "test", `name=$1`).Return(`UPDATE test SET name=$1`)

			h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl),
				Builder:  builder,
				SQL:      sqlBuilder,
				Executor: mockgen.NewMockQueryExecutor(ctrl),
				DB:       mockDatabaseRegistry(ctrl),
			})
			req := crudRequest(method, "/prest-test/public/test", map[string]string{
				"database": "prest-test", "schema": "public", "table": "test",
			})
			rec := httptest.NewRecorder()
			h.Update(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "refusing "+method+" without a WHERE condition")
		})
	}
}

func TestCRUDHandler_Update_UnscopedAllowedByConfig(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"x"}, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("", nil, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().UpdateSQL("prest-test", "public", "test", `name=$1`).Return(`UPDATE test SET name=$1`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`{"rows_affected":2}`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().UpdateCtx(gomock.Any(), `UPDATE test SET name=$1`, "x").Return(scanner)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl),
		Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl),
		AllowUnscopedWrites: true,
	})
	req := crudRequest(http.MethodPatch, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
}

// A record over the column cap is a size refusal on Insert and Update too:
// 413 with the fixed message, and nothing is executed.
func TestInsertUpdateColumnCap(t *testing.T) {
	t.Parallel()
	limit := &batchvalues.LimitError{Kind: batchvalues.KindColumns, Max: batchvalues.MaxColumns}
	want := fmt.Sprintf(`{"error":"record exceeds the limit of %d columns"}`, batchvalues.MaxColumns)

	t.Run("insert", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		builder := mockgen.NewMockRequestQueryBuilder(ctrl)
		builder.EXPECT().ParseInsertRequest(gomock.Any()).Return("", "", nil, limit)
		h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, DB: mockDatabaseRegistry(ctrl),
			Executor: mockgen.NewMockQueryExecutor(ctrl)})
		rec := httptest.NewRecorder()
		h.Insert(rec, crudRequest(http.MethodPost, "/prest-test/public/test", testTableVars))

		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.JSONEq(t, want, rec.Body.String())
	})

	t.Run("update", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		builder := mockgen.NewMockRequestQueryBuilder(ctrl)
		builder.EXPECT().SetByRequest(gomock.Any(), 1).Return("", nil, limit)
		h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, DB: mockDatabaseRegistry(ctrl),
			Executor: mockgen.NewMockQueryExecutor(ctrl)})
		rec := httptest.NewRecorder()
		h.Update(rec, crudRequest(http.MethodPatch, "/prest-test/public/test", testTableVars))

		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.JSONEq(t, want, rec.Body.String())
	})
}

func TestCRUDHandler_Update_SetByRequestError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().SetByRequest(gomock.Any(), 1).Return("", nil, errors.New("bad set"))

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPatch, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "UPDATE")
}

func TestCRUDHandler_Update_WhereByRequestError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"x"}, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("", nil, errors.New("bad where"))

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().UpdateSQL("prest-test", "public", "test", `name=$1`).Return(`UPDATE test SET name=$1`)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPatch, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "WhereByRequest")
}

func TestCRUDHandler_Update_ReturningByRequestError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"x"}, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("id=$2", []interface{}{1}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", errors.New("bad returning"))

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().UpdateSQL("prest-test", "public", "test", `name=$1`).Return(`UPDATE test SET name=$1`)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPatch, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "ReturningByRequest")
}

func TestCRUDHandler_Update_ExecutorError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"x"}, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("id=$2", []interface{}{1}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().UpdateSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`UPDATE t`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New("update failed"))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().UpdateCtx(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPatch, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "update failed")
}

func TestCRUDUpdateReturningTooManyRows(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"x"}, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("id=$2", []interface{}{1}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return("RETURNING id", nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().UpdateSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`UPDATE t`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(dberr.ErrTooManyRows)

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().UpdateCtx(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPatch, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "result exceeds the maximum number of rows", decodeErrBody(t, rec))
}

func TestCRUDHandler_Update_WithReturning(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"new"}, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("id=$2", []interface{}{1}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return(`"id","name"`, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().UpdateSQL("prest-test", "public", "test", `name=$1`).Return(`UPDATE test SET name=$1`)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`{"id":1,"name":"new"}`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().UpdateCtx(gomock.Any(), `UPDATE test SET name=$1 WHERE id=$2 RETURNING "id","name"`, "new", 1).Return(scanner)

	h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodPatch, "/prest-test/public/test", map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	})
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"name":"new"`)
}

func TestNewCRUDHandler(t *testing.T) {
	t.Parallel()

	h := NewCRUDHandler(Deps{})
	require.NotNil(t, h)
}

// A refused connection answers 503 with a fixed message: the driver text
// ("dial tcp 10.0.0.5:5432: connect: connection refused") leaks the host.
func TestCRUDHandler_Select_DatabaseUnavailable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms, sqlBuilder, builder, executor, db := baseSelectMocks(ctrl)
	expectSelectBuilderHappyPath(builder)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(dialError())
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: db})
	rec := runSelect(t, h, http.MethodGet)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), "database unavailable")
	require.NotContains(t, rec.Body.String(), "dial")
}

// Write paths map connection failures the same way as reads.
func TestCRUDHandler_Writes_DatabaseUnavailable(t *testing.T) {
	t.Parallel()

	vars := map[string]string{"database": "prest-test", "schema": "public", "table": "test"}
	cases := []struct {
		name   string
		method string
		setup  func(*mockgen.MockRequestQueryBuilder, *mockgen.MockSQLBuilder, *mockgen.MockQueryExecutor, *mockgen.MockScanner)
		call   func(*CRUDHandler, http.ResponseWriter, *http.Request)
	}{
		{"insert", http.MethodPost, func(b *mockgen.MockRequestQueryBuilder, s *mockgen.MockSQLBuilder, e *mockgen.MockQueryExecutor, sc *mockgen.MockScanner) {
			b.EXPECT().ParseInsertRequest(gomock.Any()).Return(`"name"`, "$1", []interface{}{"x"}, nil)
			s.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)
			e.EXPECT().InsertCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(sc)
		}, (*CRUDHandler).Insert},
		{"batch insert", http.MethodPost, func(b *mockgen.MockRequestQueryBuilder, s *mockgen.MockSQLBuilder, e *mockgen.MockQueryExecutor, sc *mockgen.MockScanner) {
			b.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(`"name"`, "($1)", []interface{}{"x"}, nil)
			s.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)
			e.EXPECT().BatchInsertValuesCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(sc)
		}, (*CRUDHandler).BatchInsert},
		{"delete", http.MethodDelete, func(b *mockgen.MockRequestQueryBuilder, s *mockgen.MockSQLBuilder, e *mockgen.MockQueryExecutor, sc *mockgen.MockScanner) {
			b.EXPECT().WhereByRequest(gomock.Any(), 1).Return("id=$1", []interface{}{1}, nil)
			b.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)
			s.EXPECT().DeleteSQL(gomock.Any(), gomock.Any(), gomock.Any()).Return(`DELETE`)
			e.EXPECT().DeleteCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(sc)
		}, (*CRUDHandler).Delete},
		{"update", http.MethodPut, func(b *mockgen.MockRequestQueryBuilder, s *mockgen.MockSQLBuilder, e *mockgen.MockQueryExecutor, sc *mockgen.MockScanner) {
			b.EXPECT().SetByRequest(gomock.Any(), 1).Return(`"name"=$1`, []interface{}{"x"}, nil)
			b.EXPECT().WhereByRequest(gomock.Any(), 2).Return("id=$2", []interface{}{1}, nil)
			b.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)
			s.EXPECT().UpdateSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`UPDATE`)
			e.EXPECT().UpdateCtx(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(sc)
		}, (*CRUDHandler).Update},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
			executor := mockgen.NewMockQueryExecutor(ctrl)
			scanner := mockgen.NewMockScanner(ctrl)
			scanner.EXPECT().Err().Return(dialError())
			tc.setup(builder, sqlBuilder, executor, scanner)

			h := NewCRUDHandler(Deps{Perms: permsAllowAll(ctrl), Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
			rec := httptest.NewRecorder()
			tc.call(h, rec, crudRequest(tc.method, "/prest-test/public/test", vars))

			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Contains(t, rec.Body.String(), "database unavailable")
			require.NotContains(t, rec.Body.String(), "10.0.0.5")
		})
	}
}

// permsFor returns a PermissionsChecker with the given write and read field
// allowlists; readGranted is the table-level "read" permission.
func permsFor(ctrl *gomock.Controller, write, read []string, readGranted bool) *mockgen.MockPermissionsChecker {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().
		FieldsPermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "write", gomock.Any()).
		Return(write, nil).AnyTimes()
	perms.EXPECT().
		FieldsPermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "read", gomock.Any()).
		Return(read, nil).AnyTimes()
	perms.EXPECT().
		TablePermissions(gomock.Any(), gomock.Any(), gomock.Any(), "read", gomock.Any()).
		Return(readGranted).AnyTimes()
	return perms
}

// permsAllowAll is an unrestricted PermissionsChecker for write tests that are
// not about field permissions.
func permsAllowAll(ctrl *gomock.Controller) *mockgen.MockPermissionsChecker {
	return permsFor(ctrl, []string{"*"}, []string{"*"}, true)
}

func crudRequestBody(method, path, body string, vars map[string]string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = mux.SetURLVars(req, vars)
	return req.WithContext(withTestTimeout(req.Context()))
}

var testTableVars = map[string]string{"database": "prest-test", "schema": "public", "table": "test"}

// strippedQuery matches a request whose query string was removed, proving the
// field allowlist cannot be steered by _select/_join on a write.
type strippedQuery struct{}

func (strippedQuery) Matches(x interface{}) bool {
	r, ok := x.(*http.Request)
	return ok && r.URL.RawQuery == ""
}

func (strippedQuery) String() string { return "request without query string" }

// GHSA-h25q-9rmj-646h: a body setting a column outside the write allowlist is
// rejected before any SQL is built (strict mocks: no builder call expected).
func TestCRUDHandler_Insert_RejectsUnwritableField(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	h := NewCRUDHandler(Deps{
		Builder: mockgen.NewMockRequestQueryBuilder(ctrl), SQL: mockgen.NewMockSQLBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl),
		Perms: permsFor(ctrl, []string{"id", "name"}, []string{"id", "name"}, true),
	})
	req := crudRequestBody(http.MethodPost, "/prest-test/public/test", `{"name":"x","role":"admin"}`, testTableVars)
	rec := httptest.NewRecorder()
	h.Insert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `column \"role\" is not writable`)
}

func TestCRUDHandler_Insert_AllowedFieldsReachBuilder(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	const body = `{"name":"x"}`
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseInsertRequest(gomock.Any()).DoAndReturn(
		func(r *http.Request) (string, string, []interface{}, error) {
			// The gate consumed the body; the builder must still get every byte.
			got, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, body, string(got))
			return `"name"`, "$1", []interface{}{"x"}, nil
		})
	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)
	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`{"id":1,"name":"x"}`))
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().InsertCtx(gomock.Any(), `INSERT`, "x").Return(scanner)

	h := NewCRUDHandler(Deps{
		Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl),
		Perms: permsFor(ctrl, []string{"id", "name"}, []string{"id", "name"}, true),
	})
	rec := httptest.NewRecorder()
	h.Insert(rec, crudRequestBody(http.MethodPost, "/prest-test/public/test", body, testTableVars))

	require.Equal(t, http.StatusCreated, rec.Code)
	require.Equal(t, `{"id":1,"name":"x"}`, rec.Body.String())
}

// insertReachesBuilder runs an Insert whose builder and executor succeed and
// returns the recorder, for tests about which requests pass the gate.
func insertReachesBuilder(t *testing.T, ctrl *gomock.Controller, perms adapters.PermissionsChecker, body, response string) *httptest.ResponseRecorder {
	t.Helper()
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().ParseInsertRequest(gomock.Any()).Return(`"role"`, "$1", []interface{}{"admin"}, nil)
	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)
	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(response))
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().InsertCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl), Perms: perms})
	rec := httptest.NewRecorder()
	h.Insert(rec, crudRequestBody(http.MethodPost, "/prest-test/public/test", body, testTableVars))
	return rec
}

func TestCRUDHandler_Insert_WriteWildcardSkipsGate(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	rec := insertReachesBuilder(t, ctrl, permsAllowAll(ctrl), `{"role":"admin"}`, `{"id":1}`)
	require.Equal(t, http.StatusCreated, rec.Code)
}

// No fields configured on the write grant keeps writes unrestricted.
func TestCRUDHandler_Insert_EmptyWriteAllowlistUnrestricted(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	rec := insertReachesBuilder(t, ctrl, permsFor(ctrl, nil, []string{"*"}, true), `{"role":"admin"}`, `{"id":1}`)
	require.Equal(t, http.StatusCreated, rec.Code)
}

func TestCRUDHandler_Insert_WriteAllowlistIgnoresQuery(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().
		FieldsPermissions(strippedQuery{}, "prest-test", "public", "test", "write", "ada").
		Return([]string{"name"}, nil)
	h := NewCRUDHandler(Deps{
		Builder: mockgen.NewMockRequestQueryBuilder(ctrl), SQL: mockgen.NewMockSQLBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl), Perms: perms,
	})
	req := crudRequestBody(http.MethodPost, "/prest-test/public/test?_select=role", `{"role":"admin"}`, testTableVars)
	req = req.WithContext(context.WithValue(req.Context(), pctx.UserInfoKey, auth.User{Username: "ada"}))
	rec := httptest.NewRecorder()
	h.Insert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestCRUDHandler_Insert_GateRejections(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		description string
		body        string
		contains    string
	}{
		// The builder only decodes the first value, so the first value is what counts.
		{"first JSON value carries an unwritable key", `{"role":"a"} {"name":"x"}`, "not writable"},
		{"column match is case-sensitive", `{"Name":"x"}`, "not writable"},
		{"truncated body fails closed", `{`, "could not parse request body"},
		{"dotted key needs an exact allowlist entry", `{"name.x":"y"}`, "not writable"},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			h := NewCRUDHandler(Deps{
				Builder: mockgen.NewMockRequestQueryBuilder(ctrl), SQL: mockgen.NewMockSQLBuilder(ctrl),
				Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl),
				Perms: permsFor(ctrl, []string{"name"}, []string{"name"}, true),
			})
			rec := httptest.NewRecorder()
			h.Insert(rec, crudRequestBody(http.MethodPost, "/prest-test/public/test", tc.body, testTableVars))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), tc.contains)
		})
	}
}

func TestCRUDHandler_Insert_WritePermissionsError(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "write", gomock.Any()).
		Return(nil, access.ErrReservedTable)
	h := NewCRUDHandler(Deps{
		Builder: mockgen.NewMockRequestQueryBuilder(ctrl), SQL: mockgen.NewMockSQLBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl), Perms: perms,
	})
	rec := httptest.NewRecorder()
	h.Insert(rec, crudRequestBody(http.MethodPost, "/prest-test/public/test", `{"name":"x"}`, testTableVars))

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestCRUDHandler_Update_RejectsUnwritableField(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	h := NewCRUDHandler(Deps{
		Builder: mockgen.NewMockRequestQueryBuilder(ctrl), SQL: mockgen.NewMockSQLBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl),
		Perms: permsFor(ctrl, []string{"name"}, []string{"name"}, true),
	})
	req := crudRequestBody(http.MethodPatch, "/prest-test/public/test?name=$eq.alice", `{"role":"superadmin"}`, testTableVars)
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "not writable")
}

func TestCRUDHandler_BatchInsert_RejectsUnwritableField(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"", "copy"} {
		t.Run("batch method "+method, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			h := NewCRUDHandler(Deps{
				Builder: mockgen.NewMockRequestQueryBuilder(ctrl), SQL: mockgen.NewMockSQLBuilder(ctrl),
				Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl),
				Perms: permsFor(ctrl, []string{"name"}, []string{"name"}, true),
			})
			// The unwritable key only appears in the second record.
			req := crudRequestBody(http.MethodPost, "/batch/prest-test/public/test",
				`[{"name":"a"},{"name":"b","role":"admin"}]`, testTableVars)
			if method != "" {
				req.Header.Set("Prest-Batch-Method", method)
			}
			rec := httptest.NewRecorder()
			h.BatchInsert(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "not writable")
		})
	}
}

// In multi-database mode the request's adapter (and its config) decides, not
// the handler's default permissions checker.
func TestCRUDHandler_Insert_UsesContextAdapterPerms(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	selected := mockgen.NewMockAdapter(ctrl)
	selected.EXPECT().IsRegistered("prest-test").Return(true)
	selected.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "write", "").Return([]string{"name"}, nil)

	h := NewCRUDHandler(Deps{
		Perms: permsAllowAll(ctrl), SQL: mockgen.NewMockSQLBuilder(ctrl),
		Builder: mockgen.NewMockRequestQueryBuilder(ctrl), Executor: mockgen.NewMockQueryExecutor(ctrl),
		DB: mockgen.NewMockDatabaseRegistry(ctrl),
	})
	req := crudRequestBody(http.MethodPost, "/prest-test/public/test", `{"role":"admin"}`, testTableVars)
	req = req.WithContext(context.WithValue(req.Context(), pctx.AdapterKey, selected))
	rec := httptest.NewRecorder()
	h.Insert(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

// GHSA-h25q-9rmj-646h (C:L): write responses only echo readable columns.
func TestCRUDHandler_Insert_ResponseFiltering(t *testing.T) {
	t.Parallel()

	const row = `{"id":1,"name":"x","role":"admin"}`
	testCases := []struct {
		description string
		read        []string
		readGranted bool
		want        string
	}{
		{"read allowlist drops role", []string{"id", "name"}, true, `{"id":1,"name":"x"}`},
		{"write-only caller sees no column", []string{"*"}, false, `{}`},
		{"read wildcard leaves the response untouched", []string{"*"}, true, row},
		{"read grant without fields echoes nothing", nil, true, `{}`},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			rec := insertReachesBuilder(t, ctrl, permsFor(ctrl, []string{"*"}, tc.read, tc.readGranted), `{"name":"x"}`, row)

			require.Equal(t, http.StatusCreated, rec.Code)
			require.Equal(t, tc.want, rec.Body.String())
		})
	}
}

// A read-permission error must surface before the write executes.
func TestCRUDHandler_Insert_ReadPermissionsErrorBeforeExec(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "write", gomock.Any()).Return([]string{"*"}, nil)
	perms.EXPECT().TablePermissions(gomock.Any(), gomock.Any(), gomock.Any(), "read", gomock.Any()).Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "read", gomock.Any()).
		Return(nil, errors.New("bad read rule"))
	h := NewCRUDHandler(Deps{
		Builder: mockgen.NewMockRequestQueryBuilder(ctrl), SQL: mockgen.NewMockSQLBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl), Perms: perms,
	})
	rec := httptest.NewRecorder()
	h.Insert(rec, crudRequestBody(http.MethodPost, "/prest-test/public/test", `{"name":"x"}`, testTableVars))

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

// A response that cannot be filtered is never sent as-is.
func TestCRUDHandler_Insert_UnfilterableResponse(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	rec := insertReachesBuilder(t, ctrl, permsFor(ctrl, []string{"*"}, []string{"id"}, true), `{"name":"x"}`, `not json`)

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Contains(t, rec.Body.String(), "could not filter response columns")
	require.NotContains(t, rec.Body.String(), "not json")
}

func TestCRUDHandler_BatchInsert_ResponseFiltering(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		description string
		copyMethod  bool
		response    string
		want        string
	}{
		{"values filters every row", false, `[{"id":1,"role":"a"},{"id":2,"role":"b"}]`, `[{"id":1},{"id":2}]`},
		{"copy empty body passes through", true, ``, ``},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)

			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(`name`, "", []interface{}{"a"}, nil)
			scanner := mockgen.NewMockScanner(ctrl)
			scanner.EXPECT().Err().Return(nil)
			scanner.EXPECT().Bytes().Return([]byte(tc.response))
			executor := mockgen.NewMockQueryExecutor(ctrl)
			sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
			if tc.copyMethod {
				executor.EXPECT().BatchInsertCopyCtx(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)
			} else {
				sqlBuilder.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)
				executor.EXPECT().BatchInsertValuesCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)
			}

			h := NewCRUDHandler(Deps{
				Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl),
				Perms: permsFor(ctrl, []string{"*"}, []string{"id"}, true),
			})
			req := crudRequestBody(http.MethodPost, "/batch/prest-test/public/test", `[{"name":"a"}]`, testTableVars)
			if tc.copyMethod {
				req.Header.Set("Prest-Batch-Method", "copy")
			}
			rec := httptest.NewRecorder()
			h.BatchInsert(rec, req)

			require.Equal(t, http.StatusCreated, rec.Code)
			require.Equal(t, tc.want, rec.Body.String())
		})
	}
}

func TestCRUDHandler_Update_ReturningFiltered(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"y"}, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("name=$2", []interface{}{"x"}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return(`*`, nil)
	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().UpdateSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`UPDATE test SET name=$1`)
	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"id":1,"name":"y","role":"a"}]`))
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().UpdateCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{
		Builder: listerBuilder{MockRequestQueryBuilder: builder, refs: requestcolumns.RequestColumns{Columns: []string{"name"}}},
		SQL:     sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl),
		Perms: permsFor(ctrl, []string{"name"}, []string{"name"}, true),
	})
	rec := httptest.NewRecorder()
	h.Update(rec, crudRequestBody(http.MethodPatch, "/prest-test/public/test?name=x&_returning=*", `{"name":"y"}`, testTableVars))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, `[{"name":"y"}]`, rec.Body.String())
}

// Without _returning the response is only a row count, so it needs no
// response-column filtering. The WHERE column still requires read permission.
func TestCRUDHandler_Update_NoReturningSkipsResponseFilter(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	perms := permsFor(ctrl, []string{"name"}, []string{"id"}, true)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"y"}, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("id=$2", []interface{}{1}, nil)
	builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)
	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().UpdateSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`UPDATE test SET name=$1`)
	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`{"rows_affected":1}`))
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().UpdateCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{
		Builder: listerBuilder{MockRequestQueryBuilder: builder, refs: requestcolumns.RequestColumns{Columns: []string{"id"}}},
		SQL:     sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl), Perms: perms,
	})
	rec := httptest.NewRecorder()
	h.Update(rec, crudRequestBody(http.MethodPatch, "/prest-test/public/test?id=1", `{"name":"y"}`, testTableVars))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, `{"rows_affected":1}`, rec.Body.String())
}

func TestCRUDHandler_Delete_ReturningFiltered(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		description string
		response    string
		want        string
	}{
		{"rows lose unreadable columns", `[{"id":1,"name":"x","role":"a"}]`, `[{"name":"x"}]`},
		{"no deleted rows (null) passes through", `null`, `null`},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)

			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("name=$1", []interface{}{"x"}, nil)
			builder.EXPECT().ReturningByRequest(gomock.Any()).Return(`*`, nil)
			sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
			sqlBuilder.EXPECT().DeleteSQL(gomock.Any(), gomock.Any(), gomock.Any()).Return(`DELETE FROM test`)
			scanner := mockgen.NewMockScanner(ctrl)
			scanner.EXPECT().Err().Return(nil)
			scanner.EXPECT().Bytes().Return([]byte(tc.response))
			executor := mockgen.NewMockQueryExecutor(ctrl)
			executor.EXPECT().DeleteCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)

			h := NewCRUDHandler(Deps{
				Builder: listerBuilder{MockRequestQueryBuilder: builder, refs: requestcolumns.RequestColumns{Columns: []string{"name"}}},
				SQL:     sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl),
				Perms: permsFor(ctrl, []string{"*"}, []string{"name"}, true),
			})
			rec := httptest.NewRecorder()
			h.Delete(rec, crudRequestBody(http.MethodDelete, "/prest-test/public/test?name=x&_returning=*", ``, testTableVars))

			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, tc.want, rec.Body.String())
		})
	}
}

// recordingCharger records every charge a request makes, and which of them came
// after the executor returned. A positive limit refuses a charge that would take
// the total past it, like the in-flight body budget.
type recordingCharger struct {
	mu       sync.Mutex
	limit    int64
	total    int64
	calls    []int64
	late     []int64
	returned bool
}

func (c *recordingCharger) Charge(n int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, n)
	if c.returned {
		c.late = append(c.late, n)
	}
	if c.limit > 0 && c.total+n > c.limit {
		return requestbudget.ErrExhausted
	}
	c.total += n
	return nil
}

func (c *recordingCharger) executorReturned() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.returned = true
}

func (c *recordingCharger) snapshot() (calls, late []int64, total int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int64(nil), c.calls...), append([]int64(nil), c.late...), c.total
}

// answerScanner is a write answer as an executor returns it.
type answerScanner struct {
	body []byte
	err  error
}

func (s answerScanner) Scan(interface{}) (int, error) { return 0, s.err }
func (s answerScanner) Bytes() []byte                 { return s.body }
func (s answerScanner) Err() error                    { return s.err }

type writeExec func(ctx context.Context, sql string, params ...interface{}) adapters.Scanner

// S101: when field rules filter a write answer, the filter's copy is reserved
// through the request charger while the executor runs, so a refusal reaches
// the adapter inside its transaction (rolled back) and nothing is charged or
// refused once the write has returned.
func TestFilteredWriteReservesInTx(t *testing.T) {
	const (
		answer   = `[{"id":1,"name":"x","role":"admin"}]`
		filtered = `[{"name":"x"}]`
	)
	n := int64(len(answer))

	ops := []struct {
		name   string
		status int
		setup  func(*mockgen.MockRequestQueryBuilder, *mockgen.MockSQLBuilder, *mockgen.MockQueryExecutor, writeExec)
		call   func(*CRUDHandler, http.ResponseWriter, *http.Request)
		req    func() *http.Request
	}{
		{"insert", http.StatusCreated, func(b *mockgen.MockRequestQueryBuilder, s *mockgen.MockSQLBuilder, e *mockgen.MockQueryExecutor, write writeExec) {
			b.EXPECT().ParseInsertRequest(gomock.Any()).Return(`"name"`, "$1", []interface{}{"x"}, nil)
			s.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)
			e.EXPECT().InsertCtx(gomock.Any(), `INSERT`, "x").DoAndReturn(write)
		}, (*CRUDHandler).Insert, func() *http.Request {
			return crudRequestBody(http.MethodPost, "/prest-test/public/test", `{"name":"x"}`, testTableVars)
		}},
		{"batch insert", http.StatusCreated, func(b *mockgen.MockRequestQueryBuilder, s *mockgen.MockSQLBuilder, e *mockgen.MockQueryExecutor, write writeExec) {
			b.EXPECT().ParseBatchInsertRequest(gomock.Any()).Return(`"name"`, "($1)", []interface{}{"x"}, nil)
			s.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`)
			e.EXPECT().BatchInsertValuesCtx(gomock.Any(), `INSERT`, "x").DoAndReturn(write)
		}, (*CRUDHandler).BatchInsert, func() *http.Request {
			return crudRequestBody(http.MethodPost, "/prest-test/public/test", `[{"name":"x"}]`, testTableVars)
		}},
		{"update", http.StatusOK, func(b *mockgen.MockRequestQueryBuilder, s *mockgen.MockSQLBuilder, e *mockgen.MockQueryExecutor, write writeExec) {
			b.EXPECT().SetByRequest(gomock.Any(), 1).Return(`name=$1`, []interface{}{"x"}, nil)
			b.EXPECT().WhereByRequest(gomock.Any(), 2).Return("name=$2", []interface{}{"x"}, nil)
			b.EXPECT().ReturningByRequest(gomock.Any()).Return(`*`, nil)
			s.EXPECT().UpdateSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`UPDATE`)
			e.EXPECT().UpdateCtx(gomock.Any(), `UPDATE WHERE name=$2 RETURNING *`, "x", "x").DoAndReturn(write)
		}, (*CRUDHandler).Update, func() *http.Request {
			return crudRequestBody(http.MethodPatch, "/prest-test/public/test?name=x&_returning=*", `{"name":"x"}`, testTableVars)
		}},
	}

	cases := []struct {
		description string
		read        []string
		charger     bool
		limit       int64
		// wantCalls is what the request's charger sees from the executor.
		wantCalls func() []int64
		admitted  bool
		wantBody  string
		// sameCharger: the executor's context carries the request's own
		// charger (or none), unwrapped.
		sameCharger bool
	}{
		{"(a) field rules reserve the filter copy with the answer charge", []string{"name"}, true, 0,
			func() []int64 { return []int64{n + filterChargeBound(n)} }, true, filtered, false},
		{"(b) a refused reservation fails the write inside the executor", []string{"name"}, true, n,
			func() []int64 { return []int64{n + filterChargeBound(n)} }, false, "", false},
		{"(c) no field rules leave the charger unwrapped", []string{"*"}, true, 0,
			func() []int64 { return []int64{n} }, true, answer, true},
		{"(c) no charger in the context installs none", []string{"name"}, false, 0,
			func() []int64 { return nil }, true, filtered, true},
	}

	for _, op := range ops {
		for _, tc := range cases {
			t.Run(op.name+"/"+tc.description, func(t *testing.T) {
				t.Parallel()
				ctrl := gomock.NewController(t)

				rc := &recordingCharger{limit: tc.limit}
				var (
					execErr     error
					seen        requestbudget.Charger
					seenCharger bool
				)
				write := func(ctx context.Context, _ string, _ ...interface{}) adapters.Scanner {
					defer rc.executorReturned()
					seen, seenCharger = requestbudget.Lookup(ctx)
					// The adapters charge their answer once, in full, inside the write.
					execErr = requestbudget.From(ctx).Charge(n)
					if execErr != nil {
						return answerScanner{err: execErr}
					}
					return answerScanner{body: []byte(answer)}
				}

				builder := mockgen.NewMockRequestQueryBuilder(ctrl)
				sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
				executor := mockgen.NewMockQueryExecutor(ctrl)
				op.setup(builder, sqlBuilder, executor, write)
				h := NewCRUDHandler(Deps{
					Builder: listerBuilder{MockRequestQueryBuilder: builder, refs: requestcolumns.RequestColumns{Columns: []string{"name"}}},
					SQL:     sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl),
					Perms: permsFor(ctrl, []string{"*"}, tc.read, true),
				})
				req := op.req()
				if tc.charger {
					req = req.WithContext(requestbudget.With(req.Context(), rc))
				}
				rec := httptest.NewRecorder()
				op.call(h, rec, req)

				calls, late, total := rc.snapshot()
				require.Equal(t, tc.wantCalls(), calls, "charges seen during the write")
				require.Empty(t, late, "(d) nothing is charged after the executor returns")
				if tc.admitted {
					require.NoError(t, execErr)
					require.Equal(t, op.status, rec.Code)
					require.Equal(t, tc.wantBody, rec.Body.String())
				} else {
					require.ErrorIs(t, execErr, requestbudget.ErrExhausted, "the executor sees the refusal and rolls back")
					require.Zero(t, total, "the refused reservation holds nothing")
					require.False(t, rec.Code >= 200 && rec.Code < 300, "no 2xx after a refused write, got %d", rec.Code)
				}
				if tc.sameCharger {
					require.Equal(t, tc.charger, seenCharger)
					if tc.charger {
						require.Same(t, rc, seen)
					}
				} else {
					require.True(t, seenCharger)
				}
			})
		}
	}

	// A DELETE answer is stored rows: its executor charges nothing, so the
	// filter copy is unreserved and is filtered as today, never refused (S102).
	t.Run("delete with RETURNING charges nothing and is filtered as today", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		rc := &recordingCharger{limit: 1}

		builder := mockgen.NewMockRequestQueryBuilder(ctrl)
		builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("name=$1", []interface{}{"x"}, nil)
		builder.EXPECT().ReturningByRequest(gomock.Any()).Return(`*`, nil)
		sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
		sqlBuilder.EXPECT().DeleteSQL(gomock.Any(), gomock.Any(), gomock.Any()).Return(`DELETE FROM test`)
		executor := mockgen.NewMockQueryExecutor(ctrl)
		executor.EXPECT().DeleteCtx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(context.Context, string, ...interface{}) adapters.Scanner {
				defer rc.executorReturned()
				return answerScanner{body: []byte(answer)}
			})
		h := NewCRUDHandler(Deps{
			Builder: listerBuilder{MockRequestQueryBuilder: builder, refs: requestcolumns.RequestColumns{Columns: []string{"name"}}},
			SQL:     sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl),
			Perms: permsFor(ctrl, []string{"*"}, []string{"name"}, true),
		})
		req := crudRequestBody(http.MethodDelete, "/prest-test/public/test?name=x&_returning=*", ``, testTableVars)
		req = req.WithContext(requestbudget.With(req.Context(), rc))
		rec := httptest.NewRecorder()
		h.Delete(rec, req)

		calls, _, _ := rc.snapshot()
		require.Empty(t, calls)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, filtered, rec.Body.String())
	})
}

// pgAllocBound mirrors the postgres adapters' rowAllocBound: n + n/4 + 16 up to
// 32 KiB, n + 8 KiB above.
func pgAllocBound(n int) int64 {
	if n <= 32<<10 {
		return int64(n + n/4 + 16)
	}
	return int64(n + 8<<10)
}

// pgRowCharge is collectAnswer's charge per row: the scanned row and its kept
// copy.
func pgRowCharge(n int) int64 { return 2 * pgAllocBound(n) }

// markingRecorder is a recordingCharger with the body layer's transient mark:
// a transient charge raises the mark and charges only the rise, so its total
// is the request's peak as bodyState counts it.
type markingRecorder struct {
	*recordingCharger
	markMu sync.Mutex
	mark   int64
}

func (m *markingRecorder) ChargeTransient(n int64) error {
	m.markMu.Lock()
	defer m.markMu.Unlock()
	if n <= m.mark {
		return nil
	}
	if err := m.Charge(n - m.mark); err != nil {
		return err
	}
	m.mark = n
	return nil
}

// nearCapRun is one run of a near-cap filtered write: the answer, the request's
// peak charge, the charge before the executor ran, and the executor's own
// charges (their sum and the largest).
type nearCapRun struct {
	rec         *httptest.ResponseRecorder
	ran         bool
	total       int64
	beforeExec  int64
	execSum     int64
	execLargest int64
}

func (r *nearCapRun) execCharge(charge func(int64) error, n int64) error {
	if err := charge(n); err != nil {
		return err
	}
	r.execSum += n
	r.execLargest = max(r.execLargest, n)
	return nil
}

// requireNearCapAdmitted runs the write at the default in-flight budget and
// requires it admitted, with the filter reserved once: above the executor's own
// charges the request pays exactly one filter reserve, for the largest of them.
// It then runs the write again with a budget one byte below the measured need
// and requires a refusal, so the need is what the budget really holds.
func requireNearCapAdmitted(t *testing.T, run func(t *testing.T, limit int64) nearCapRun, admitted int) {
	t.Helper()
	got := run(t, config.DefaultHTTPMaxInflightBodyBytes)
	t.Logf("measured need %d bytes (%.1f MiB); executor charged %d, filter reserve %d",
		got.total, float64(got.total)/(1<<20), got.execSum, got.total-got.beforeExec-got.execSum)
	require.Equal(t, admitted, got.rec.Code, "%.200s", got.rec.Body.String())
	require.NotContains(t, got.rec.Body.String(), "role")
	require.True(t, got.ran, "the executor ran")
	require.Equal(t, filterChargeBound(got.execLargest), got.total-got.beforeExec-got.execSum,
		"the filter is reserved once, for the largest executor charge")

	below := run(t, got.total-1)
	require.NotEqual(t, admitted, below.rec.Code, "a budget below the measured need refuses")
	require.Contains(t, below.rec.Body.String(), "request budget exhausted")
}

// Normal writes stay admitted: a field-restricted write whose body is near the
// 10 MiB body cap fits the default in-flight budget, because the filter is
// reserved once, for the answer (about 1.25x), not for every adapter charge.
// The executors charge as the postgres adapters do (rows, encoding, final
// buffer); the builders charge the decode of the body; the request has already
// been charged for the body as read, and its body reports its length, as the
// body-limit middleware's does; the recorder keeps the decoder windows as a
// transient mark, as bodyState does.
func TestFilteredWriteNearBodyCapAdmitted(t *testing.T) {
	// Parallel: every run has its own recorder and mocks; nothing reads
	// process-wide memory.
	t.Parallel()
	big := strings.Repeat("v", 64<<10)

	t.Run("batch insert of 9.5 MiB", func(t *testing.T) {
		t.Parallel()
		const rows = 152
		records := make([]string, rows)
		answerRows := make([]string, rows)
		for i := range records {
			records[i] = `{"name":"` + big + `"}`
			answerRows[i] = fmt.Sprintf(`{"id":%d,"name":"%s","role":"user"}`, i+1, big)
		}
		body := "[" + strings.Join(records, ",") + "]"
		answer := "[" + strings.Join(answerRows, ",") + "]"
		require.Greater(t, len(body), 9<<20)

		run := func(t *testing.T, limit int64) nearCapRun {
			ctrl := gomock.NewController(t)
			rc := &markingRecorder{recordingCharger: &recordingCharger{limit: limit}}
			require.NoError(t, rc.Charge(int64(len(body))))
			var out nearCapRun
			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			// AnyTimes: the run one byte below the need may stop before any of them.
			builder.EXPECT().ParseBatchInsertRequest(gomock.Any()).DoAndReturn(
				func(r *http.Request) (string, string, []interface{}, error) {
					return `"name"`, "($1)", []interface{}{"x"}, requestbudget.From(r.Context()).Charge(pgAllocBound(len(body)))
				}).AnyTimes()
			sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
			sqlBuilder.EXPECT().InsertSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`INSERT`).AnyTimes()
			executor := mockgen.NewMockQueryExecutor(ctrl)
			executor.EXPECT().BatchInsertValuesCtx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ string, _ ...interface{}) adapters.Scanner {
					out.ran = true
					_, _, out.beforeExec = rc.snapshot()
					charge := requestbudget.From(ctx).Charge
					for _, row := range answerRows {
						if err := out.execCharge(charge, pgRowCharge(len(row))); err != nil {
							return answerScanner{err: err}
						}
					}
					if err := out.execCharge(charge, int64(len(answer)+len(answer)/8)); err != nil {
						return answerScanner{err: err}
					}
					return answerScanner{body: []byte(answer)}
				}).AnyTimes()
			h := NewCRUDHandler(Deps{
				Builder: builder, SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl),
				Perms: permsFor(ctrl, []string{"name"}, []string{"id", "name"}, true),
			})
			req := crudRequestBody(http.MethodPost, "/prest-test/public/test", body, testTableVars)
			req.Body = lenBody{bytes.NewReader([]byte(body))}
			req = req.WithContext(requestbudget.With(req.Context(), rc))
			out.rec = httptest.NewRecorder()
			h.BatchInsert(out.rec, req)
			_, _, out.total = rc.snapshot()
			return out
		}
		requireNearCapAdmitted(t, run, http.StatusCreated)
	})

	t.Run("update RETURNING with a 9.5 MiB value", func(t *testing.T) {
		t.Parallel()
		value := strings.Repeat(big, 152)
		body := `{"name":"` + value + `"}`
		answer := `[{"id":1,"name":"` + value + `","role":"user"}]`

		run := func(t *testing.T, limit int64) nearCapRun {
			ctrl := gomock.NewController(t)
			rc := &markingRecorder{recordingCharger: &recordingCharger{limit: limit}}
			require.NoError(t, rc.Charge(int64(len(body))))
			var out nearCapRun
			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			// AnyTimes: the run one byte below the need may stop before any of them.
			builder.EXPECT().SetByRequest(gomock.Any(), 1).DoAndReturn(
				func(r *http.Request, _ int) (string, []interface{}, error) {
					return `name=$1`, []interface{}{"x"}, requestbudget.From(r.Context()).Charge(pgAllocBound(len(body)))
				}).AnyTimes()
			builder.EXPECT().WhereByRequest(gomock.Any(), 2).Return("name=$2", []interface{}{"x"}, nil).AnyTimes()
			builder.EXPECT().ReturningByRequest(gomock.Any()).Return(`*`, nil).AnyTimes()
			sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
			sqlBuilder.EXPECT().UpdateSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(`UPDATE`).AnyTimes()
			executor := mockgen.NewMockQueryExecutor(ctrl)
			executor.EXPECT().UpdateCtx(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ string, _ ...interface{}) adapters.Scanner {
					out.ran = true
					_, _, out.beforeExec = rc.snapshot()
					charge := requestbudget.From(ctx).Charge
					// chargedReturning: the row by type, the encoding, then its copy.
					for _, n := range []int64{128 + 3*112 + pgAllocBound(len(value)) + 16, int64(len(answer) + len(answer)/8), pgAllocBound(len(answer))} {
						if err := out.execCharge(charge, n); err != nil {
							return answerScanner{err: err}
						}
					}
					return answerScanner{body: []byte(answer)}
				}).AnyTimes()
			h := NewCRUDHandler(Deps{
				Builder: listerBuilder{MockRequestQueryBuilder: builder, refs: requestcolumns.RequestColumns{Columns: []string{"name"}}},
				SQL:     sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl),
				Perms: permsFor(ctrl, []string{"name"}, []string{"id", "name"}, true),
			})
			req := crudRequestBody(http.MethodPatch, "/prest-test/public/test?name=x&_returning=*", body, testTableVars)
			req.Body = lenBody{bytes.NewReader([]byte(body))}
			req = req.WithContext(requestbudget.With(req.Context(), rc))
			out.rec = httptest.NewRecorder()
			h.Update(out.rec, req)
			_, _, out.total = rc.snapshot()
			return out
		}
		requireNearCapAdmitted(t, run, http.StatusOK)
	})
}
