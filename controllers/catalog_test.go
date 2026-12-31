package controllers

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/prest/prest/v2/registry"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/gorilla/mux"
	"github.com/lib/pq"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/rowbudget"
	prestscanner "github.com/prest/prest/v2/scanner"
	"github.com/prest/prest/v2/template"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestCatalogHandler_ListDatabases_BuilderError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, errors.New("invalid where"))

	h := NewCatalogHandler(Deps{
		Builder:  builder,
		Catalog:  mockgen.NewMockCatalogQuerier(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
		DB:       mockgen.NewMockDatabaseRegistry(ctrl),
	})

	req := httptest.NewRequest(http.MethodGet, "/databases?bad=1", nil)
	rec := httptest.NewRecorder()
	h.ListDatabases(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestCatalogHandler_ListDatabases_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	scanner := mockgen.NewMockScanner(ctrl)

	catalog.EXPECT().DatabaseWhere("").Return("")
	catalog.EXPECT().DatabaseClause(gomock.Any()).Return("SELECT datname FROM pg_database", false)
	catalog.EXPECT().DatabaseOrderBy("", false).Return("")
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"datname":"prest-test"}]`))

	h := NewCatalogHandler(Deps{
		Catalog:  catalog,
		Builder:  builder,
		Executor: executor,
		DB:       mockgen.NewMockDatabaseRegistry(ctrl),
	})

	req := httptest.NewRequest(http.MethodGet, "/databases", nil)
	rec := httptest.NewRecorder()
	h.ListDatabases(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "prest-test")
}

func TestCatalogHandler_ListDatabases_WithOptions(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	scanner := mockgen.NewMockScanner(ctrl)

	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("datname=$1", []interface{}{"prest"}, nil)
	catalog.EXPECT().DatabaseWhere("datname=$1").Return("WHERE datistemplate = false AND datname=$1")
	catalog.EXPECT().DatabaseClause(gomock.Any()).Return("SELECT datname FROM pg_database", false)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("DISTINCT", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("ORDER BY datname DESC", nil)
	catalog.EXPECT().DatabaseOrderBy("ORDER BY datname DESC", false).Return("ORDER BY datname DESC")
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("LIMIT 5", nil)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), "prest").Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"datname":"prest"}]`))

	h := NewCatalogHandler(Deps{Catalog: catalog, Builder: builder, Executor: executor})
	rec := httptest.NewRecorder()
	h.ListDatabases(rec, httptest.NewRequest(http.MethodGet, "/databases?datname=$eq.prest&_distinct=true&_order=datname&_page=1", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "prest")
}

func TestCatalogHandler_ListDatabases_QueryError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	scanner := mockgen.NewMockScanner(ctrl)

	catalog.EXPECT().DatabaseWhere("").Return("")
	catalog.EXPECT().DatabaseClause(gomock.Any()).Return("SELECT datname FROM pg_database", false)
	catalog.EXPECT().DatabaseOrderBy("", false).Return("")
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(errors.New("query failed"))

	h := NewCatalogHandler(Deps{Catalog: catalog, Builder: builder, Executor: executor})
	rec := httptest.NewRecorder()
	h.ListDatabases(rec, httptest.NewRequest(http.MethodGet, "/databases", nil))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "query failed")
}

func TestCatalogHandler_ListSchemas_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	scanner := mockgen.NewMockScanner(ctrl)

	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("nspname=$1", []interface{}{"public"}, nil)
	catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT nspname FROM pg_namespace", false)
	catalog.EXPECT().SchemaOrderBy("", false).Return("")
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), "public").Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"nspname":"public"}]`))

	h := NewCatalogHandler(Deps{Catalog: catalog, Builder: builder, Executor: executor})
	rec := httptest.NewRecorder()
	h.ListSchemas(rec, httptest.NewRequest(http.MethodGet, "/schemas", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "public")
}

func TestCatalogHandler_ListSchemas_WithOptions(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	scanner := mockgen.NewMockScanner(ctrl)

	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("nspname=$1", []interface{}{"public"}, nil)
	catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT nspname FROM pg_namespace", false)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("DISTINCT", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("ORDER BY nspname DESC", nil)
	catalog.EXPECT().SchemaOrderBy("ORDER BY nspname DESC", false).Return("ORDER BY nspname DESC")
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("LIMIT 10", nil)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), "public").Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"nspname":"public"}]`))

	h := NewCatalogHandler(Deps{Catalog: catalog, Builder: builder, Executor: executor})
	rec := httptest.NewRecorder()
	h.ListSchemas(rec, httptest.NewRequest(http.MethodGet, "/schemas?nspname=$eq.public&_distinct=true&_order=nspname&_page=1", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "public")
}

func TestCatalogHandler_ListTables_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	scanner := mockgen.NewMockScanner(ctrl)

	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")
	catalog.EXPECT().TableClause().Return("SELECT tablename FROM pg_tables")
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"schemaname":"public","tablename":"users"}]`))

	h := NewCatalogHandler(Deps{Catalog: catalog, Builder: builder, Executor: executor, Perms: permsDeciding(ctrl, "prest-test", "", allowAll), PGDatabase: "prest-test"})
	rec := httptest.NewRecorder()
	h.ListTables(rec, httptest.NewRequest(http.MethodGet, "/tables", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "users")
}

func TestCatalogHandler_ListTables_WithOptions(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	scanner := mockgen.NewMockScanner(ctrl)

	catalog.EXPECT().TableWhere("").Return("WHERE has_schema_privilege(n.nspname, 'USAGE')")
	catalog.EXPECT().TableOrderBy("").Return("ORDER BY 1, 2")
	catalog.EXPECT().TableClause().Return("SELECT tablename FROM pg_tables")
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, sql string, _ ...interface{}) adapters.Scanner {
		require.Equal(t, "SELECT tablename FROM pg_tables WHERE has_schema_privilege(n.nspname, 'USAGE') ORDER BY 1, 2", sql)
		return scanner
	})
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"schemaname":"public","tablename":"users"},{"schemaname":"public","tablename":"accounts"},{"schemaname":"other","tablename":"users"}]`))

	h := NewCatalogHandler(Deps{Catalog: catalog, Builder: builder, Executor: executor, Perms: permsDeciding(ctrl, "prest-test", "", allowAll), PGDatabase: "prest-test"})
	rec := httptest.NewRecorder()
	h.ListTables(rec, httptest.NewRequest(http.MethodGet, "/tables?tablename=$eq.users&_distinct=true&_order=tablename&_page=1&_page_size=1", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `[{"schemaname":"public","tablename":"users"}]`, rec.Body.String())
}

func TestCatalogHandler_ListTablesByDatabaseAndSchema_InvalidPath(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockDatabaseRegistry(ctrl)

	h := NewCatalogHandler(Deps{
		Builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
		Catalog:  mockgen.NewMockCatalogQuerier(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
		DB:       db,
	})

	req := httptest.NewRequest(http.MethodGet, "/prest-test/bad@schema", nil)
	req = mux.SetURLVars(req, map[string]string{"database": "prest-test", "schema": "bad@schema"})
	rec := httptest.NewRecorder()
	h.ListTablesByDatabaseAndSchema(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestCatalogHandler_ListTablesByDatabaseAndSchema_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	scanner := mockgen.NewMockScanner(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().SchemaTablesWhere("").Return(" AND schemaname=$2")
	catalog.EXPECT().SchemaTablesClause().Return("SELECT tablename FROM pg_tables WHERE table_catalog=$1")
	catalog.EXPECT().SchemaTablesOrderBy("").Return("")
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), "prest-test", "public").Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users"}]`))

	h := NewCatalogHandler(Deps{Catalog: catalog, Builder: builder, Executor: executor, DB: db, Perms: permsDeciding(ctrl, "prest-test", "", allowAll)})
	req := crudRequest(http.MethodGet, "/prest-test/public", map[string]string{"database": "prest-test", "schema": "public"})
	rec := httptest.NewRecorder()
	h.ListTablesByDatabaseAndSchema(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "users")
}

func TestCatalogHandler_ListTablesByDatabaseAndSchema_WithOptions(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	scanner := mockgen.NewMockScanner(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().SchemaTablesWhere("").Return(" AND schemaname=$2")
	catalog.EXPECT().SchemaTablesClause().Return("SELECT tablename FROM pg_tables WHERE table_catalog=$1")
	catalog.EXPECT().SchemaTablesOrderBy("").Return(" ORDER BY tablename ASC")
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), "prest-test", "public").DoAndReturn(
		func(_ context.Context, sql string, _ ...interface{}) adapters.Scanner {
			require.Equal(t, "SELECT tablename FROM pg_tables WHERE table_catalog=$1 AND schemaname=$2 ORDER BY tablename ASC", sql)
			return scanner
		})
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"accounts"},{"schema":"public","name":"logs"},{"schema":"public","name":"users"}]`))

	h := NewCatalogHandler(Deps{Catalog: catalog, Builder: builder, Executor: executor, DB: db, Perms: permsDeciding(ctrl, "prest-test", "", allowAll)})
	req := crudRequest(http.MethodGet, "/prest-test/public?_page=2&_page_size=1&t.tablename=$ne.logs", map[string]string{"database": "prest-test", "schema": "public"})
	rec := httptest.NewRecorder()
	h.ListTablesByDatabaseAndSchema(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `[{"schema":"public","name":"users"}]`, rec.Body.String())
}

func TestCatalogHandler_ListTablesByDatabaseAndSchema_UnregisteredDatabase(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("other").Return(false)
	db.EXPECT().GetDatabase().Return("prest-test").AnyTimes()

	h := NewCatalogHandler(Deps{
		DB:       db,
		Builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
		Catalog:  mockgen.NewMockCatalogQuerier(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
	})

	req := mux.SetURLVars(
		httptest.NewRequest(http.MethodGet, "/other/public", nil),
		map[string]string{"database": "other", "schema": "public"},
	)
	rec := httptest.NewRecorder()
	h.ListTablesByDatabaseAndSchema(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), fmt.Sprintf("database not registered: %v", "other"))
}

// With [[databases]], /databases lists the configured aliases (not the
// server's catalog), each with the physical database its adapter targets.
// This applies to Postgres registry mode as well as MySQL.
func TestCatalogHandler_ListDatabases_RegistryMode(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	shop := mockgen.NewMockAdapter(ctrl)
	shop.EXPECT().PhysicalName("shop").Return("shop_prod")
	analytics := mockgen.NewMockAdapter(ctrl)
	analytics.EXPECT().PhysicalName("analytics").Return("warehouse")
	registry := registry.NewRegistry()
	require.NoError(t, registry.Register("shop", shop))
	require.NoError(t, registry.Register("analytics", analytics))

	// Catalog/Builder/Executor have no expectations: no SQL is run.
	h := NewCatalogHandler(Deps{
		Catalog:         mockgen.NewMockCatalogQuerier(ctrl),
		Builder:         mockgen.NewMockRequestQueryBuilder(ctrl),
		Executor:        mockgen.NewMockQueryExecutor(ctrl),
		AdapterRegistry: registry,
		RegistryMode:    true,
	})

	rec := httptest.NewRecorder()
	h.ListDatabases(rec, httptest.NewRequest(http.MethodGet, "/databases", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.JSONEq(t, `[
		{"datname":"analytics","name":"analytics","physical_name":"warehouse"},
		{"datname":"shop","name":"shop","physical_name":"shop_prod"}
	]`, rec.Body.String())
}

func TestCatalogRegistryDatabasesMaxRows(t *testing.T) {
	t.Parallel()

	newHandler := func(t *testing.T, maxRows int, shopLookups, analyticsLookups int) *CatalogHandler {
		ctrl := gomock.NewController(t)
		shop := mockgen.NewMockAdapter(ctrl)
		shop.EXPECT().PhysicalName("shop").Return("shop_prod").Times(shopLookups)
		analytics := mockgen.NewMockAdapter(ctrl)
		analytics.EXPECT().PhysicalName("analytics").Return("warehouse").Times(analyticsLookups)
		reg := registry.NewRegistry()
		require.NoError(t, reg.Register("shop", shop))
		require.NoError(t, reg.Register("analytics", analytics))
		return NewCatalogHandler(Deps{
			Catalog:         mockgen.NewMockCatalogQuerier(ctrl),
			Builder:         mockgen.NewMockRequestQueryBuilder(ctrl),
			Executor:        mockgen.NewMockQueryExecutor(ctrl),
			AdapterRegistry: reg,
			RegistryMode:    true,
			MaxRows:         maxRows,
		})
	}
	get := func(h *CatalogHandler, query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ListDatabases(rec, httptest.NewRequest(http.MethodGet, "/databases"+query, nil))
		return rec
	}

	t.Run("cap", func(t *testing.T) {
		t.Parallel()
		rec := get(newHandler(t, 1, 0, 1), "")
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "true", rec.Header().Get(rowbudget.TruncatedHeader))
		require.JSONEq(t, `[{"datname":"analytics","name":"analytics","physical_name":"warehouse"}]`, rec.Body.String())
	})

	t.Run("window", func(t *testing.T) {
		t.Parallel()
		rec := get(newHandler(t, 5, 1, 0), "?_page=2&_page_size=1")
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `[{"datname":"shop","name":"shop","physical_name":"shop_prod"}]`, rec.Body.String())

		for _, q := range []string{"?_page_size=0", "?_page=3&_page_size=1"} {
			rec := get(newHandler(t, 5, 0, 0), q)
			require.Equal(t, http.StatusOK, rec.Code, q)
			require.JSONEq(t, `[]`, rec.Body.String(), q)
			require.Empty(t, rec.Header().Values(rowbudget.TruncatedHeader), q)
		}
	})

	t.Run("oversize is capped", func(t *testing.T) {
		t.Parallel()
		for _, q := range []string{"?_page_size=6", "?_page=1&_page_size=6"} {
			rec := get(newHandler(t, 1, 0, 1), q)
			require.Equal(t, http.StatusOK, rec.Code, q)
			require.JSONEq(t, `[{"datname":"analytics","name":"analytics","physical_name":"warehouse"}]`, rec.Body.String(), q)
			require.Equal(t, "true", rec.Header().Get(rowbudget.TruncatedHeader), q)
		}
		rec := get(newHandler(t, 5, 1, 1), "?_page_size=6")
		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Values(rowbudget.TruncatedHeader))
	})

	t.Run("invalid", func(t *testing.T) {
		t.Parallel()
		cases := map[string]string{
			"?_page_size=abc":            template.ErrInvalidPageSize.Error(),
			"?_page_size=-1":             template.ErrInvalidPageSize.Error(),
			"?_page=x":                   template.ErrInvalidPage.Error(),
			"?_page_size=1&_page_size=2": template.ErrInvalidPageSize.Error(),
		}
		for q, msg := range cases {
			rec := get(newHandler(t, 5, 0, 0), q)
			require.Equal(t, http.StatusBadRequest, rec.Code, q)
			require.Contains(t, rec.Body.String(), msg, q)
			require.NotContains(t, rec.Body.String(), "shop", q)
			require.NotContains(t, rec.Body.String(), "analytics", q)
		}
	})
}

// A registry without registry mode (no registry mode) keeps
// querying the server catalog.
func TestCatalogHandler_ListDatabases_RegistryWithoutRegistryMode(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	scanner := mockgen.NewMockScanner(ctrl)
	catalog.EXPECT().DatabaseWhere("").Return("")
	catalog.EXPECT().DatabaseClause(gomock.Any()).Return("SELECT datname FROM pg_database", false)
	catalog.EXPECT().DatabaseOrderBy("", false).Return("")
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"datname":"prest-test"}]`))

	h := NewCatalogHandler(Deps{Catalog: catalog, Builder: builder, Executor: executor, AdapterRegistry: registry.NewRegistry()})
	rec := httptest.NewRecorder()
	h.ListDatabases(rec, httptest.NewRequest(http.MethodGet, "/databases", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "prest-test")
}

// A refused connection while listing answers 503 without the driver text.
func TestCatalogHandler_ListDatabases_Unavailable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	scanner := mockgen.NewMockScanner(ctrl)
	catalog.EXPECT().DatabaseWhere("").Return("")
	catalog.EXPECT().DatabaseClause(gomock.Any()).Return("SELECT datname FROM pg_database", false)
	catalog.EXPECT().DatabaseOrderBy("", false).Return("")
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(dialError()).AnyTimes()

	h := NewCatalogHandler(Deps{Catalog: catalog, Builder: builder, Executor: executor})
	rec := httptest.NewRecorder()
	h.ListDatabases(rec, httptest.NewRequest(http.MethodGet, "/databases", nil))

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), "database unavailable")
	require.NotContains(t, rec.Body.String(), "10.0.0.5")
}

func decodeErrBody(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return body["error"]
}

func TestCatalogHandler_ListTablesByDatabaseAndSchema_ExposeTablesDenied(t *testing.T) {
	t.Parallel()

	// No expectations on any mock: any adapter call fails the test.
	for _, database := range []string{"prest-test", "unknown-db"} {
		t.Run(database, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			h := NewCatalogHandler(Deps{
				Catalog:  mockgen.NewMockCatalogQuerier(ctrl),
				Builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
				Executor: mockgen.NewMockQueryExecutor(ctrl),
				DB:       mockgen.NewMockDatabaseRegistry(ctrl),
				Expose:   config.ExposeConf{Enabled: true, TableListing: false},
			})
			req := crudRequest(http.MethodGet, "/"+database+"/public", map[string]string{"database": database, "schema": "public"})
			rec := httptest.NewRecorder()
			h.ListTablesByDatabaseAndSchema(rec, req)

			require.Equal(t, http.StatusUnauthorized, rec.Code)
			require.Equal(t, "unauthorized listing", decodeErrBody(t, rec))
		})
	}
}

func TestCatalogHandler_ListTablesByDatabaseAndSchema_ExposeTablesAllowed(t *testing.T) {
	t.Parallel()

	for name, expose := range map[string]config.ExposeConf{
		"zero value":          {},
		"enabled and listing": {Enabled: true, TableListing: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			catalog := mockgen.NewMockCatalogQuerier(ctrl)
			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			executor := mockgen.NewMockQueryExecutor(ctrl)
			scanner := mockgen.NewMockScanner(ctrl)
			db := mockDatabaseRegistry(ctrl)

			catalog.EXPECT().SchemaTablesWhere("").Return(" AND schemaname=$2")
			catalog.EXPECT().SchemaTablesClause().Return("SELECT tablename FROM pg_tables WHERE table_catalog=$1")
			catalog.EXPECT().SchemaTablesOrderBy("").Return("")
			executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), "prest-test", "public").Return(scanner)
			scanner.EXPECT().Err().Return(nil)
			scanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users"}]`))

			h := NewCatalogHandler(Deps{Catalog: catalog, Builder: builder, Executor: executor, DB: db, Expose: expose, Perms: permsDeciding(ctrl, "prest-test", "", allowAll)})
			req := crudRequest(http.MethodGet, "/prest-test/public", map[string]string{"database": "prest-test", "schema": "public"})
			rec := httptest.NewRecorder()
			h.ListTablesByDatabaseAndSchema(rec, req)

			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "users")
		})
	}
}

// filterPageClause is what the mocked PaginateIfPossible returns. A listing
// that filters must call it (for its 400 path) but never append it to the
// SQL, so the clause showing up in a captured statement is a failure.
const filterPageClause = "LIMIT 7 OFFSET 7"

type cannedResult struct {
	body string
	err  error
}

// catalogFilterFixture wires catalog, builder and executor mocks for the
// listing handlers. The executor answers by SQL prefix and records every
// statement it runs.
type catalogFilterFixture struct {
	t        *testing.T
	ctrl     *gomock.Controller
	catalog  *mockgen.MockCatalogQuerier
	builder  *mockgen.MockRequestQueryBuilder
	executor *mockgen.MockQueryExecutor
	maxRows  int

	mu      sync.Mutex
	results map[string]cannedResult
	sqls    []string
	values  [][]interface{}
}

// newCatalogFilterFixture builds the fixture with a builder that answers only
// PaginateIfPossible: the restricted listings must never hand the caller's
// clauses to WhereByRequest, OrderByRequest or DistinctClause, so such a call
// fails the test. allowBuilderClauses adds them for restrict=false /schemas.
func newCatalogFilterFixture(t *testing.T) *catalogFilterFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	f := &catalogFilterFixture{
		t:        t,
		ctrl:     ctrl,
		catalog:  mockgen.NewMockCatalogQuerier(ctrl),
		builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
		executor: mockgen.NewMockQueryExecutor(ctrl),
		results:  map[string]cannedResult{},
	}
	f.builder.EXPECT().PaginateIfPossible(gomock.Any()).Return(filterPageClause, nil).AnyTimes()
	f.catalog.EXPECT().TableClause().Return("SELECT tables").AnyTimes()
	f.catalog.EXPECT().TableWhere("").Return("WHERE visible").AnyTimes()
	f.catalog.EXPECT().TableOrderBy("").Return("ORDER BY name").AnyTimes()
	f.catalog.EXPECT().SchemaTablesClause().Return("SELECT schema_tables").AnyTimes()
	f.catalog.EXPECT().SchemaTablesWhere("").Return(" WHERE c=$1 AND s=$2").AnyTimes()
	f.catalog.EXPECT().SchemaTablesOrderBy("").Return(" ORDER BY name").AnyTimes()
	f.catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schemas", false).AnyTimes()
	f.catalog.EXPECT().SchemaOrderBy("", false).Return(" ORDER BY schema_name").AnyTimes()
	f.executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, sql string, values ...interface{}) adapters.Scanner {
		return f.answer(sql, values)
	}).AnyTimes()
	f.executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), "prest-test", "public").DoAndReturn(
		func(_ context.Context, sql string, values ...interface{}) adapters.Scanner {
			return f.answer(sql, values)
		}).AnyTimes()
	return f
}

// allowBuilderClauses lets the restrict=false /schemas path, which still
// builds its SQL from the request, consult the builder.
func (f *catalogFilterFixture) allowBuilderClauses(whereErr error) {
	f.builder.EXPECT().WhereByRequest(gomock.Any(), gomock.Any()).Return("", nil, whereErr).AnyTimes()
	f.builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil).AnyTimes()
	f.builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil).AnyTimes()
}

func (f *catalogFilterFixture) respond(prefix, body string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results[prefix] = cannedResult{body: body, err: err}
}

func (f *catalogFilterFixture) answer(sql string, values []interface{}) adapters.Scanner {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sqls = append(f.sqls, sql)
	f.values = append(f.values, values)
	for prefix, res := range f.results {
		if strings.HasPrefix(sql, prefix) {
			return &prestscanner.PrestScanner{Buff: bytes.NewBufferString(res.body), Error: res.err}
		}
	}
	f.t.Errorf("unexpected SQL %q", sql)
	return &prestscanner.PrestScanner{Buff: &bytes.Buffer{}, Error: errors.New("unexpected SQL")}
}

func (f *catalogFilterFixture) statements() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sqls...)
}

func (f *catalogFilterFixture) boundValues() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.values))
	for _, v := range f.values {
		out = append(out, fmt.Sprintf("%v", v))
	}
	return out
}

func (f *catalogFilterFixture) handler(perms adapters.PermissionsChecker, restrict bool) *CatalogHandler {
	return NewCatalogHandler(Deps{
		Catalog:        f.catalog,
		Builder:        f.builder,
		Executor:       f.executor,
		DB:             mockDatabaseRegistry(f.ctrl),
		Perms:          perms,
		PGDatabase:     "prest-test",
		AccessRestrict: restrict,
		MaxRows:        f.maxRows,
	})
}

func TestCatalogTablesMaxRows(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.maxRows = 3
	f.respond("SELECT tables", maxRowsTables(5), nil)
	rec := httptest.NewRecorder()
	f.handler(permsDeciding(f.ctrl, "prest-test", "alice", allowAll), true).ListTables(rec, tablesRequest("", "alice"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"t1", "t2", "t3"}, bodyValues(t, rec.Body.Bytes(), "name"))
}

func TestCatalogSchemaTablesMaxRows(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.maxRows = 3
	f.respond("SELECT schema_tables", maxRowsTables(5), nil)
	rec := httptest.NewRecorder()
	f.handler(permsDeciding(f.ctrl, "prest-test", "alice", allowAll), true).ListTablesByDatabaseAndSchema(rec, schemaTablesRequest("", "alice"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"t1", "t2", "t3"}, bodyValues(t, rec.Body.Bytes(), "name"))
}

func TestCatalogRestrictedSchemasMaxRows(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.maxRows = 3
	schemas := make([]map[string]string, 0, 5)
	tables := make([]map[string]string, 0, 5)
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("s%d", i)
		schemas = append(schemas, map[string]string{"schema_name": name})
		tables = append(tables, map[string]string{"schema": name, "name": "t"})
	}
	rawSchemas, _ := json.Marshal(schemas)
	rawTables, _ := json.Marshal(tables)
	f.respond("SELECT schemas", string(rawSchemas), nil)
	f.respond("SELECT tables", string(rawTables), nil)
	rec := httptest.NewRecorder()
	f.handler(permsDeciding(f.ctrl, "prest-test", "alice", allowAll), true).ListSchemas(rec, schemasRequest("", "alice"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"s1", "s2", "s3"}, bodyValues(t, rec.Body.Bytes(), "schema_name"))
}

func budgetCatalogHandler(f *catalogFilterFixture, fake *budgetFake, restrict bool) *CatalogHandler {
	return NewCatalogHandler(Deps{
		Catalog:        f.catalog,
		Builder:        f.builder,
		Executor:       fake,
		DB:             mockDatabaseRegistry(f.ctrl),
		Perms:          permsDeciding(f.ctrl, "prest-test", "alice", allowAll),
		PGDatabase:     "prest-test",
		AccessRestrict: restrict,
		MaxRows:        1000,
	})
}

func schemaNameRows(n int) []map[string]any {
	rows := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, map[string]any{"schema_name": fmt.Sprintf("s%d", i)})
	}
	return rows
}

func publicTableRows(n int) []map[string]any {
	rows := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, map[string]any{"schema": "s0", "name": fmt.Sprintf("t%d", i)})
	}
	return rows
}

func TestCatalogRestrictedSchemasRequestBudget(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		schemas      int
		tables       int
		wantStatus   int
		wantRemained int
	}{
		{"three plus three over a budget of five is refused", 3, 3, http.StatusBadRequest, 2},
		{"two plus two inside a budget of five is served", 2, 2, http.StatusOK, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCatalogFilterFixture(t)
			fake := newBudgetFake(t)
			fake.queries["SELECT schemas"] = budgetRows{rows: schemaNameRows(tc.schemas)}
			fake.queries["SELECT tables"] = budgetRows{rows: publicTableRows(tc.tables)}
			req, budget := withRequestBudget(schemasRequest("", "alice"), 5)
			rec := httptest.NewRecorder()

			budgetCatalogHandler(f, fake, true).ListSchemas(rec, req)

			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			if tc.wantStatus == http.StatusBadRequest {
				require.Contains(t, rec.Body.String(), dberr.ErrTooManyRows.Error())
			}
			require.Equal(t, tc.wantRemained, budget.Remaining())
			require.Len(t, fake.contexts(), 2)
			for _, ctx := range fake.contexts() {
				got, ok := rowbudget.FromContext(ctx)
				require.True(t, ok)
				require.Same(t, budget, got)
			}
		})
	}
}

func TestCatalogListingRefusesOverBudget(t *testing.T) {
	t.Parallel()

	routes := map[string]struct {
		prefix string
		call   func(h *CatalogHandler, w http.ResponseWriter, r *http.Request)
		req    func() *http.Request
	}{
		"tables": {"SELECT tables", func(h *CatalogHandler, w http.ResponseWriter, r *http.Request) { h.ListTables(w, r) },
			func() *http.Request { return tablesRequest("", "alice") }},
		"schema tables": {"SELECT schema_tables", func(h *CatalogHandler, w http.ResponseWriter, r *http.Request) {
			h.ListTablesByDatabaseAndSchema(w, r)
		}, func() *http.Request { return schemaTablesRequest("", "alice") }},
		"restricted schemas first statement": {"SELECT schemas", func(h *CatalogHandler, w http.ResponseWriter, r *http.Request) { h.ListSchemas(w, r) },
			func() *http.Request { return schemasRequest("", "alice") }},
	}
	for name, route := range routes {
		t.Run(name+" over budget is refused", func(t *testing.T) {
			t.Parallel()

			f := newCatalogFilterFixture(t)
			fake := newBudgetFake(t)
			fake.queries[route.prefix] = budgetRows{rows: publicTableRows(6)}
			req, _ := withRequestBudget(route.req(), 5)
			rec := httptest.NewRecorder()

			route.call(budgetCatalogHandler(f, fake, true), rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), dberr.ErrTooManyRows.Error())
		})
		t.Run(name+" other sink error keeps the empty list", func(t *testing.T) {
			t.Parallel()

			f := newCatalogFilterFixture(t)
			fake := newBudgetFake(t)
			fake.queries[route.prefix] = budgetRows{err: errors.New("connection reset")}
			req, _ := withRequestBudget(route.req(), 5)
			rec := httptest.NewRecorder()

			route.call(budgetCatalogHandler(f, fake, true), rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.JSONEq(t, `[]`, rec.Body.String())
		})
	}
}

func TestCatalogRestrictedSchemasSecondStatementOtherError(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	fake := newBudgetFake(t)
	fake.queries["SELECT schemas"] = budgetRows{rows: schemaNameRows(2)}
	fake.queries["SELECT tables"] = budgetRows{err: errors.New("connection reset")}
	req, _ := withRequestBudget(schemasRequest("", "alice"), 5)
	rec := httptest.NewRecorder()

	budgetCatalogHandler(f, fake, true).ListSchemas(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `[]`, rec.Body.String())
}

func TestCatalogUsesCtxSinks(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.allowBuilderClauses(nil)
	f.catalog.EXPECT().DatabaseClause(gomock.Any()).Return("SELECT dbs", false).AnyTimes()
	f.catalog.EXPECT().DatabaseWhere("").Return("").AnyTimes()
	f.catalog.EXPECT().DatabaseOrderBy("", false).Return("").AnyTimes()
	fake := newBudgetFake(t)
	fake.queries["SELECT dbs"] = budgetRows{rows: syntheticRows(1, "datname")}
	fake.queries["SELECT schemas"] = budgetRows{rows: schemaNameRows(1)}
	fake.queries["SELECT tables"] = budgetRows{rows: publicTableRows(1)}
	h := budgetCatalogHandler(f, fake, false)

	req, budget := withRequestBudget(httptest.NewRequest(http.MethodGet, "/databases", nil), 100)
	rec := httptest.NewRecorder()
	h.ListDatabases(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	req, _ = withRequestBudget(httptest.NewRequest(http.MethodGet, "/schemas", nil), 100)
	rec = httptest.NewRecorder()
	h.ListSchemas(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	req, _ = withRequestBudget(tablesRequest("", "alice"), 100)
	rec = httptest.NewRecorder()
	budgetCatalogHandler(f, fake, true).ListTables(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	require.Empty(t, fake.plainCalls)
	ctxs := fake.contexts()
	require.Len(t, ctxs, 3)
	for _, ctx := range ctxs {
		_, ok := rowbudget.FromContext(ctx)
		require.True(t, ok)
		require.Nil(t, ctx.Value(pctx.DBNameKey))
	}
	require.Less(t, budget.Remaining(), 100)
}

func maxRowsTables(n int) string {
	rows := make([]map[string]string, 0, n)
	for i := 1; i <= n; i++ {
		rows = append(rows, map[string]string{"schema": "public", "name": fmt.Sprintf("t%d", i)})
	}
	raw, _ := json.Marshal(rows)
	return string(raw)
}

func TestCatalogOversizePageRefused(t *testing.T) {
	t.Parallel()

	listings := map[string]func(h *CatalogHandler, w http.ResponseWriter, query string){
		"tables": func(h *CatalogHandler, w http.ResponseWriter, query string) {
			h.ListTables(w, tablesRequest(query, "alice"))
		},
		"schema tables": func(h *CatalogHandler, w http.ResponseWriter, query string) {
			h.ListTablesByDatabaseAndSchema(w, schemaTablesRequest(query, "alice"))
		},
		"schemas": func(h *CatalogHandler, w http.ResponseWriter, query string) {
			h.ListSchemas(w, schemasRequest(query, "alice"))
		},
	}
	queries := []string{
		"_page_size=abc",
		"_page_size=-1",
		"_page=9223372036854775807&_page_size=2",
		"_page_size=10&_page_size=11",
	}
	for name, call := range listings {
		for _, query := range queries {
			t.Run(name+"/"+query, func(t *testing.T) {
				t.Parallel()
				f := newCatalogFilterFixture(t)
				rec := httptest.NewRecorder()
				call(f.handler(mockgen.NewMockPermissionsChecker(f.ctrl), true), rec, query)

				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Empty(t, f.statements())
			})
		}
	}
}

func TestCatalogListingReadsPagingOnce(t *testing.T) {
	t.Parallel()

	newHandler := func(ctrl *gomock.Controller) (*CatalogHandler, *mockgen.MockQueryExecutor) {
		catalog := mockgen.NewMockCatalogQuerier(ctrl)
		catalog.EXPECT().TableClause().Return("SELECT tables").AnyTimes()
		catalog.EXPECT().TableWhere("").Return("").AnyTimes()
		catalog.EXPECT().TableOrderBy("").Return("").AnyTimes()
		executor := mockgen.NewMockQueryExecutor(ctrl)
		return NewCatalogHandler(Deps{
			Catalog:    catalog,
			Builder:    mockgen.NewMockRequestQueryBuilder(ctrl),
			Executor:   executor,
			DB:         mockDatabaseRegistry(ctrl),
			Perms:      mockgen.NewMockPermissionsChecker(ctrl),
			PGDatabase: "prest-test",
		}), executor
	}

	t.Run("refuses a bad size without the builder", func(t *testing.T) {
		t.Parallel()
		h, _ := newHandler(gomock.NewController(t))
		rec := httptest.NewRecorder()
		h.ListTables(rec, tablesRequest("_page_size=x", "alice"))
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("lists without the builder", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		h, executor := newHandler(ctrl)
		executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(&prestscanner.PrestScanner{Buff: bytes.NewBufferString(`[]`)})
		rec := httptest.NewRecorder()
		h.ListTables(rec, tablesRequest("", "alice"))
		require.Equal(t, http.StatusOK, rec.Code)
	})
}

// permsDeciding answers TablePermissions only for the given database and user;
// a call with any other database or user is an unexpected call and fails.
func permsDeciding(ctrl *gomock.Controller, database, user string, allow func(schema, table string) bool) *mockgen.MockPermissionsChecker {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions(database, gomock.Any(), gomock.Any(), "read", user).DoAndReturn(
		func(_, schema, table, _, _ string) bool { return allow(schema, table) }).AnyTimes()
	perms.EXPECT().FieldsPermissions(gomock.Any(), database, gomock.Any(), gomock.Any(), "read", user).DoAndReturn(
		func(_ *http.Request, _, schema, table, _, _ string) ([]string, error) {
			if allow(schema, table) {
				return []string{"*"}, nil
			}
			return nil, nil
		}).AnyTimes()
	return perms
}

// S50 / AC-17: a listing row needs a readable field as well as a readable
// table, so a table whose read rule names no fields is hidden, and a schema
// holding only such tables is hidden with it.
func TestCatalogHandler_ListingsHideTablesWithNoReadableField(t *testing.T) {
	t.Parallel()

	newPerms := func(f *catalogFilterFixture) *mockgen.MockPermissionsChecker {
		perms := mockgen.NewMockPermissionsChecker(f.ctrl)
		perms.EXPECT().TablePermissions("prest-test", gomock.Any(), gomock.Any(), "read", "alice").Return(true).AnyTimes()
		perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", gomock.Any(), gomock.Any(), "read", "alice").DoAndReturn(
			func(_ *http.Request, _, _, table, _, _ string) ([]string, error) {
				if table == "keep" {
					return []string{"*"}, nil
				}
				return nil, nil
			}).AnyTimes()
		return perms
	}
	tableRows := `[
		{"schema":"public","name":"nofields"},
		{"schema":"public","name":"keep"},
		{"schema":"other","name":"nofields2"}
	]`

	f := newCatalogFilterFixture(t)
	f.respond("SELECT tables", tableRows, nil)
	rec := httptest.NewRecorder()
	f.handler(newPerms(f), true).ListTables(rec, tablesRequest("", "alice"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"keep"}, bodyValues(t, rec.Body.Bytes(), "name"))

	f = newCatalogFilterFixture(t)
	f.respond("SELECT schema_tables", `[{"schema":"public","name":"nofields"},{"schema":"public","name":"keep"}]`, nil)
	rec = httptest.NewRecorder()
	f.handler(newPerms(f), true).ListTablesByDatabaseAndSchema(rec, schemaTablesRequest("", "alice"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"keep"}, bodyValues(t, rec.Body.Bytes(), "name"))

	f = newCatalogFilterFixture(t)
	f.respond("SELECT schemas", `[{"schema_name":"other"},{"schema_name":"public"}]`, nil)
	f.respond("SELECT tables", tableRows, nil)
	rec = httptest.NewRecorder()
	f.handler(newPerms(f), true).ListSchemas(rec, schemasRequest("", "alice"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"public"}, bodyValues(t, rec.Body.Bytes(), "schema_name"))

	f = newCatalogFilterFixture(t)
	f.respond("SELECT tables", tableRows, nil)
	rec = httptest.NewRecorder()
	f.handler(newPerms(f), true).ListTables(rec, tablesRequest("_page=1&_page_size=1", "alice"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"keep"}, bodyValues(t, rec.Body.Bytes(), "name"))
}

func allowTableNames(names ...string) func(string, string) bool {
	return func(_, table string) bool { return slices.Contains(names, table) }
}

func allowAll(string, string) bool { return true }

func userReq(req *http.Request, user string) *http.Request {
	return req.WithContext(withUser(req.Context(), auth.User{Username: user}))
}

func tablesRequest(query, user string) *http.Request {
	return userReq(httptest.NewRequest(http.MethodGet, "/tables?"+query, nil), user)
}

func schemaTablesRequest(query, user string) *http.Request {
	vars := map[string]string{"database": "prest-test", "schema": "public"}
	return userReq(crudRequest(http.MethodGet, "/prest-test/public?"+query, vars), user)
}

func schemasRequest(query, user string) *http.Request {
	return userReq(httptest.NewRequest(http.MethodGet, "/schemas?"+query, nil), user)
}

func bodyValues(t *testing.T, body []byte, key string) []string {
	t.Helper()
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(body, &rows), string(body))
	require.NotNil(t, rows, "listing must be a JSON array, got %s", body)
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		v, _ := row[key].(string)
		out = append(out, v)
	}
	return out
}

func requireNoPageClause(t *testing.T, sqls []string) {
	t.Helper()
	require.NotEmpty(t, sqls)
	for _, sql := range sqls {
		require.NotContains(t, sql, "LIMIT", sql)
		require.NotContains(t, sql, "OFFSET", sql)
	}
}

// S2 / AC-2: /{database}/{schema} drops tables the caller cannot read. The
// decision uses the URL alias, never the physical name the row carries.
func TestCatalogHandler_ListTablesByDatabaseAndSchema_HidesDeniedTables(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.respond("SELECT schema_tables", `[
		{"database":"physical","schema":"public","name":"customers"},
		{"database":"physical","schema":"public","name":"secret_tokens"},
		{"database":"physical","schema":"public","name":"orders"}
	]`, nil)
	perms := permsDeciding(f.ctrl, "prest-test", "alice", allowTableNames("customers", "orders"))
	h := f.handler(perms, true)
	h.db = physicalAliasRegistry(f.ctrl, "prest-test", "physical")

	rec := httptest.NewRecorder()
	h.ListTablesByDatabaseAndSchema(rec, schemaTablesRequest("", "alice"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"customers", "orders"}, bodyValues(t, rec.Body.Bytes(), "name"))
	require.NotContains(t, rec.Body.String(), "secret_tokens")
}

// S1 / AC-3: /tables applies the same decision keyed on the default database.
func TestCatalogHandler_ListTables_HidesDeniedTables(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.respond("SELECT tables", `[
		{"schema":"public","name":"customers"},
		{"schema":"public","name":"secret_tokens"}
	]`, nil)
	perms := permsDeciding(f.ctrl, "prest-test", "alice", allowTableNames("customers"))

	rec := httptest.NewRecorder()
	f.handler(perms, true).ListTables(rec, tablesRequest("", "alice"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"customers"}, bodyValues(t, rec.Body.Bytes(), "name"))
	require.NotContains(t, rec.Body.String(), "secret_tokens")
}

// S5 / AC-7: with restrict=true, /schemas keeps only schemas holding at least
// one readable table, and its SQL carries no page clause.
func TestCatalogHandler_ListSchemas_HidesSchemasWithoutReadableTable(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.respond("SELECT schemas", `[{"schema_name":"hidden"},{"schema_name":"public"},{"schema_name":"empty"}]`, nil)
	f.respond("SELECT tables", `[
		{"schema":"hidden","name":"secret"},
		{"schema":"public","name":"customers"}
	]`, nil)
	perms := permsDeciding(f.ctrl, "prest-test", "alice", allowTableNames("customers"))

	rec := httptest.NewRecorder()
	f.handler(perms, true).ListSchemas(rec, schemasRequest("", "alice"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"public"}, bodyValues(t, rec.Body.Bytes(), "schema_name"))
	requireNoPageClause(t, f.statements())
}

// servedHandler builds a listing handler whose pg.database and served adapter
// alias differ, as a registry whose default alias is not pg.database does.
func (f *catalogFilterFixture) servedHandler(perms adapters.PermissionsChecker, registryMode bool, db adapters.DatabaseRegistry) *CatalogHandler {
	return NewCatalogHandler(Deps{
		Catalog:        f.catalog,
		Builder:        f.builder,
		Executor:       f.executor,
		DB:             db,
		Perms:          perms,
		PGDatabase:     "prest",
		RegistryMode:   registryMode,
		AccessRestrict: true,
	})
}

func servedAliasRegistry(ctrl *gomock.Controller) *mockgen.MockDatabaseRegistry {
	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().GetDatabase().Return("main").AnyTimes()
	return db
}

// permsGrantingOnlyDatabase grants read on every table, but only for the given
// database, and records every database it was asked about.
func permsGrantingOnlyDatabase(ctrl *gomock.Controller, database string, asked *[]string, mu *sync.Mutex) *mockgen.MockPermissionsChecker {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions(gomock.Any(), gomock.Any(), gomock.Any(), "read", "alice").DoAndReturn(
		func(db, _, _, _, _ string) bool {
			mu.Lock()
			defer mu.Unlock()
			*asked = append(*asked, db)
			return db == database
		}).AnyTimes()
	perms.EXPECT().FieldsPermissions(gomock.Any(), database, gomock.Any(), gomock.Any(), "read", "alice").Return([]string{"*"}, nil).AnyTimes()
	return perms
}

// S1 / S41 / AC-11: in registry mode /tables decides with the alias that
// serves the request (the default adapter's alias), the same key CRUD and
// AccessControl use, never pg.database.
func TestCatalogHandler_ListTables_UsesRoutedAlias(t *testing.T) {
	t.Parallel()

	tableRows := `[
		{"schema":"public","name":"customers"},
		{"schema":"public","name":"secret_tokens"}
	]`

	// Registry mode: the strict checker only answers for "main"; a decision
	// keyed on pg.database ("prest") is an unexpected call and fails the test.
	f := newCatalogFilterFixture(t)
	f.respond("SELECT tables", tableRows, nil)
	perms := permsDeciding(f.ctrl, "main", "alice", allowTableNames("customers"))
	rec := httptest.NewRecorder()
	f.servedHandler(perms, true, servedAliasRegistry(f.ctrl)).ListTables(rec, tablesRequest("", "alice"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"customers"}, bodyValues(t, rec.Body.Bytes(), "name"))
	require.NotContains(t, rec.Body.String(), "secret_tokens")

	// Pin: without a registry the decision stays on pg.database.
	f = newCatalogFilterFixture(t)
	f.respond("SELECT tables", tableRows, nil)
	perms = permsDeciding(f.ctrl, "prest", "alice", allowTableNames("customers"))
	rec = httptest.NewRecorder()
	f.servedHandler(perms, false, servedAliasRegistry(f.ctrl)).ListTables(rec, tablesRequest("", "alice"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"customers"}, bodyValues(t, rec.Body.Bytes(), "name"))

	// Registry mode without an adapter: the database is empty, so a grant
	// scoped to "main" never matches and no row is listed.
	f = newCatalogFilterFixture(t)
	f.respond("SELECT tables", tableRows, nil)
	var mu sync.Mutex
	var asked []string
	perms = permsGrantingOnlyDatabase(f.ctrl, "main", &asked, &mu)
	rec = httptest.NewRecorder()
	f.servedHandler(perms, true, nil).ListTables(rec, tablesRequest("", "alice"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, bodyValues(t, rec.Body.Bytes(), "name"))
	mu.Lock()
	require.Equal(t, []string{"", ""}, asked)
	mu.Unlock()
}

// S5 / S41 / AC-11: in registry mode with restrict on, /schemas builds its
// schema set from decisions keyed on the served alias.
func TestCatalogHandler_ListSchemas_UsesRoutedAlias(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.respond("SELECT schemas", `[{"schema_name":"join_api"},{"schema_name":"public"}]`, nil)
	f.respond("SELECT tables", `[
		{"schema":"join_api","name":"join_orders"},
		{"schema":"public","name":"customers"}
	]`, nil)
	perms := permsDeciding(f.ctrl, "main", "alice", allowTableNames("customers"))

	rec := httptest.NewRecorder()
	f.servedHandler(perms, true, servedAliasRegistry(f.ctrl)).ListSchemas(rec, schemasRequest("", "alice"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"public"}, bodyValues(t, rec.Body.Bytes(), "schema_name"))
	require.NotContains(t, rec.Body.String(), "join_api")
}

// physicalAliasRegistry serves every name and maps alias to physical, as a
// registry entry whose database on the server has another name.
func physicalAliasRegistry(ctrl *gomock.Controller, alias, physical string) *mockgen.MockDatabaseRegistry {
	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().Aliases().Return([]string{alias}).AnyTimes()
	db.EXPECT().IsRegistered(gomock.Any()).Return(true).AnyTimes()
	db.EXPECT().GetDatabase().Return(alias).AnyTimes()
	db.EXPECT().PhysicalName(gomock.Any()).DoAndReturn(func(name string) string {
		if name == alias {
			return physical
		}
		return name
	}).AnyTimes()
	return db
}

// listingACLPerms is the S51 policy: shop.shop.items is readable, and
// other.other.tags is denied under its own database. No expectation exists for
// (shop, other, tags), so deciding tags under the served database fails the
// test.
func listingACLPerms(ctrl *gomock.Controller) *mockgen.MockPermissionsChecker {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("shop", "shop", "items", "read", "alice").Return(true).AnyTimes()
	perms.EXPECT().FieldsPermissions(gomock.Any(), "shop", "shop", "items", "read", "alice").Return([]string{"*"}, nil).AnyTimes()
	perms.EXPECT().TablePermissions("other", "other", "tags", "read", "alice").Return(false).AnyTimes()
	return perms
}

// S51 / AC-18: on MySQL without a registry /tables and /schemas list rows of
// every served database. Each row is decided under its own database, the one
// CRUD uses, never under pg.database; a row naming no database whose schema
// the served database does not serve is dropped without a permission call.
func TestCatalogHandler_ListingDecidesEachRowUnderItsDatabase(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		rows string
	}{
		{"rows name their database", `[
			{"schema":"shop","name":"items","database":"shop"},
			{"schema":"other","name":"tags","database":"other"}
		]`},
		{"rows name no database", `[
			{"schema":"shop","name":"items"},
			{"schema":"other","name":"tags"}
		]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCatalogFilterFixture(t)
			f.respond("SELECT tables", tc.rows, nil)
			f.respond("SELECT schemas", `[{"schema_name":"other"},{"schema_name":"shop"}]`, nil)
			h := NewCatalogHandler(Deps{
				Catalog:        f.catalog,
				Builder:        f.builder,
				Executor:       f.executor,
				DB:             newListingRegistry(sameNameScope),
				Perms:          listingACLPerms(f.ctrl),
				PGDatabase:     "shop",
				AccessRestrict: true,
			})

			rec := httptest.NewRecorder()
			h.ListTables(rec, tablesRequest("", "alice"))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, []string{"items"}, bodyValues(t, rec.Body.Bytes(), "name"))

			rec = httptest.NewRecorder()
			h.ListSchemas(rec, schemasRequest("", "alice"))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, []string{"shop"}, bodyValues(t, rec.Body.Bytes(), "schema_name"))
		})
	}
}

// AC-4 regression: with restrict=false /schemas is byte-for-byte the adapter
// output, keeps the SQL page clause and runs no extra query or decision.
func TestCatalogHandler_ListSchemas_UnfilteredWithoutRestrict(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.allowBuilderClauses(nil)
	raw := `[{"schema_name": "pg_catalog"}, {"schema_name": "public"}]`
	f.respond("SELECT schemas", raw, nil)
	strict := mockgen.NewMockPermissionsChecker(f.ctrl)

	rec := httptest.NewRecorder()
	f.handler(strict, false).ListSchemas(rec, schemasRequest("_page=1", "alice"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, raw, rec.Body.String())
	sqls := f.statements()
	require.Len(t, sqls, 1)
	require.Contains(t, sqls[0], filterPageClause)
}

// AC-5 / R2 / S53: if the table lookup behind the /schemas reduction fails,
// the listing reads as empty (no readable table) and no schema name or
// driver text is returned.
func TestCatalogHandler_ListSchemas_TableQueryErrorReadsAsEmpty(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.respond("SELECT schemas", `[{"schema_name":"hidden"},{"schema_name":"public"}]`, nil)
	f.respond("SELECT tables", ``, errors.New("catalog lookup failed"))
	perms := permsDeciding(f.ctrl, "prest-test", "alice", allowAll)

	rec := httptest.NewRecorder()
	f.handler(perms, true).ListSchemas(rec, schemasRequest("", "alice"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "[]", rec.Body.String())
	require.NotContains(t, rec.Body.String(), "catalog lookup failed")
	require.NotContains(t, rec.Body.String(), "hidden")
	require.NotContains(t, rec.Body.String(), "public")
}

// S27 / AC-4: with restrict=false the checker still denies reserved tables,
// and the listing honours that decision.
func TestCatalogHandler_ListTables_HidesReservedTablesWithoutRestrict(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.respond("SELECT tables", `[
		{"schema":"public","name":"prest_users"},
		{"schema":"public","name":"test7"}
	]`, nil)
	perms := permsDeciding(f.ctrl, "prest-test", "", func(_, table string) bool { return table != "prest_users" })

	rec := httptest.NewRecorder()
	f.handler(perms, false).ListTables(rec, tablesRequest("", ""))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"test7"}, bodyValues(t, rec.Body.Bytes(), "name"))
}

// S12 / AC-5: a handler built without a PermissionsChecker lists nothing.
func TestCatalogHandler_Listings_FailClosedWithoutChecker(t *testing.T) {
	t.Parallel()

	rows := `[{"schema":"public","name":"customers"},{"schema":"public","name":"secret_tokens"}]`
	cases := map[string]func(h *CatalogHandler, w http.ResponseWriter){
		"tables": func(h *CatalogHandler, w http.ResponseWriter) {
			h.ListTables(w, tablesRequest("", "alice"))
		},
		"schema tables": func(h *CatalogHandler, w http.ResponseWriter) {
			h.ListTablesByDatabaseAndSchema(w, schemaTablesRequest("", "alice"))
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCatalogFilterFixture(t)
			f.respond("SELECT tables", rows, nil)
			f.respond("SELECT schema_tables", rows, nil)

			rec := httptest.NewRecorder()
			call(f.handler(nil, true), rec)

			require.Equal(t, http.StatusOK, rec.Code)
			require.JSONEq(t, `[]`, rec.Body.String())
		})
	}
}

// F3 / AC-5: rows whose identity cannot be read are dropped, and a listing
// that cannot be decoded is refused with a fixed message naming no table.
func TestCatalogHandler_Listings_DropRowsWithoutTableIdentity(t *testing.T) {
	t.Parallel()

	t.Run("rows without identity", func(t *testing.T) {
		t.Parallel()
		f := newCatalogFilterFixture(t)
		f.respond("SELECT tables", `[
			{"name":"no_schema"},
			{"schema":"public"},
			{"schema":"public","name":""},
			{"schema":7,"name":"numeric_schema"},
			{"schema":"public","name":["array_name"]},
			{"schema":"public","name":"kept"}
		]`, nil)
		perms := permsDeciding(f.ctrl, "prest-test", "alice", allowAll)

		rec := httptest.NewRecorder()
		f.handler(perms, true).ListTables(rec, tablesRequest("", "alice"))

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, []string{"kept"}, bodyValues(t, rec.Body.Bytes(), "name"))
	})

	for name, call := range map[string]func(h *CatalogHandler, w http.ResponseWriter){
		"tables": func(h *CatalogHandler, w http.ResponseWriter) {
			h.ListTables(w, tablesRequest("", "alice"))
		},
		"schema tables": func(h *CatalogHandler, w http.ResponseWriter) {
			h.ListTablesByDatabaseAndSchema(w, schemaTablesRequest("", "alice"))
		},
		"schemas": func(h *CatalogHandler, w http.ResponseWriter) {
			h.ListSchemas(w, schemasRequest("", "alice"))
		},
		"schemas table listing": nil,
	} {
		t.Run("undecodable "+name, func(t *testing.T) {
			t.Parallel()
			f := newCatalogFilterFixture(t)
			broken := `[{"schema":"public","name":"secret_tokens"`
			f.respond("SELECT tables", broken, nil)
			f.respond("SELECT schema_tables", broken, nil)
			f.respond("SELECT schemas", `[{"schema_name":"secret_schema"`, nil)
			if call == nil {
				f.respond("SELECT schemas", `[{"schema_name":"secret_schema"}]`, nil)
				call = func(h *CatalogHandler, w http.ResponseWriter) {
					h.ListSchemas(w, schemasRequest("", "alice"))
				}
			}
			perms := permsDeciding(f.ctrl, "prest-test", "alice", allowAll)

			rec := httptest.NewRecorder()
			call(f.handler(perms, true), rec)

			require.Equal(t, http.StatusInternalServerError, rec.Code)
			require.Equal(t, "could not filter catalog rows", decodeErrBody(t, rec))
			require.NotContains(t, rec.Body.String(), "secret")
		})
	}
}

// Shared place / AC-1: when a request adapter is selected, its checker
// decides; the injected Deps.Perms is never consulted.
func TestCatalogHandler_UsesRequestAdapterChecker(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	selected := mockgen.NewMockAdapter(ctrl)
	selected.EXPECT().WhereByRequest(gomock.Any(), gomock.Any()).Return("", nil, nil).AnyTimes()
	selected.EXPECT().OrderByRequest(gomock.Any()).Return("", nil).AnyTimes()
	selected.EXPECT().DistinctClause(gomock.Any()).Return("", nil).AnyTimes()
	selected.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil).AnyTimes()
	selected.EXPECT().TableClause().Return("SELECT tables").AnyTimes()
	selected.EXPECT().TableWhere("").Return("").AnyTimes()
	selected.EXPECT().TableOrderBy("").Return("").AnyTimes()
	selected.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(&prestscanner.PrestScanner{
		Buff: bytes.NewBufferString(`[{"schema":"public","name":"customers"},{"schema":"public","name":"secret_tokens"}]`),
	})
	selected.EXPECT().TablePermissions("prest-test", "public", gomock.Any(), "read", "alice").DoAndReturn(
		func(_, _, table, _, _ string) bool { return table == "customers" }).Times(2)
	selected.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "customers", "read", "alice").Return([]string{"*"}, nil).AnyTimes()
	strict := mockgen.NewMockPermissionsChecker(ctrl)

	h := NewCatalogHandler(Deps{
		Catalog:    mockgen.NewMockCatalogQuerier(ctrl),
		Builder:    mockgen.NewMockRequestQueryBuilder(ctrl),
		Executor:   mockgen.NewMockQueryExecutor(ctrl),
		Perms:      strict,
		PGDatabase: "prest-test",
	})
	req := withAdapter(tablesRequest("", "alice"), selected)
	rec := httptest.NewRecorder()
	h.ListTables(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{"customers"}, bodyValues(t, rec.Body.Bytes(), "name"))
}

// S22 / B1: paging applies to the kept rows only. Hidden rows change no page,
// and the SQL never carries the adapter's LIMIT/OFFSET on a filtered listing.
func TestCatalogHandler_PaginatesAfterFilter(t *testing.T) {
	t.Parallel()

	type route struct {
		key   string
		setup func(f *catalogFilterFixture, names []string)
		allow func(schema, table string) bool
		call  func(h *CatalogHandler, w http.ResponseWriter, query string)
	}
	tableRows := func(names []string) string {
		rows := make([]map[string]string, 0, len(names))
		for _, n := range names {
			rows = append(rows, map[string]string{"schema": "public", "name": n})
		}
		raw, _ := json.Marshal(rows)
		return string(raw)
	}
	okName := func(name string) bool { return strings.HasSuffix(name, "_ok") }
	routes := map[string]route{
		"tables": {
			key: "name",
			setup: func(f *catalogFilterFixture, names []string) {
				f.respond("SELECT tables", tableRows(names), nil)
			},
			allow: func(_, table string) bool { return okName(table) },
			call: func(h *CatalogHandler, w http.ResponseWriter, query string) {
				h.ListTables(w, tablesRequest(query, "alice"))
			},
		},
		"schema tables": {
			key: "name",
			setup: func(f *catalogFilterFixture, names []string) {
				f.respond("SELECT schema_tables", tableRows(names), nil)
			},
			allow: func(_, table string) bool { return okName(table) },
			call: func(h *CatalogHandler, w http.ResponseWriter, query string) {
				h.ListTablesByDatabaseAndSchema(w, schemaTablesRequest(query, "alice"))
			},
		},
		"schemas under restrict": {
			key: "schema_name",
			setup: func(f *catalogFilterFixture, names []string) {
				schemas := make([]map[string]string, 0, len(names))
				tables := make([]map[string]string, 0, len(names))
				for _, n := range names {
					schemas = append(schemas, map[string]string{"schema_name": n})
					tables = append(tables, map[string]string{"schema": n, "name": "t"})
				}
				rawSchemas, _ := json.Marshal(schemas)
				rawTables, _ := json.Marshal(tables)
				f.respond("SELECT schemas", string(rawSchemas), nil)
				f.respond("SELECT tables", string(rawTables), nil)
			},
			allow: func(schema, _ string) bool { return okName(schema) },
			call: func(h *CatalogHandler, w http.ResponseWriter, query string) {
				h.ListSchemas(w, schemasRequest(query, "alice"))
			},
		},
	}
	all := []string{"a_hidden", "b_ok", "c_hidden", "d_ok"}
	visible := []string{"b_ok", "d_ok"}
	cases := []struct {
		query string
		want  []string
	}{
		{"_page=1&_page_size=1", []string{"b_ok"}},
		{"_page=2&_page_size=1", []string{"d_ok"}},
		{"_page=3&_page_size=1", []string{}},
		{"_page=1", []string{"b_ok", "d_ok"}},
		{"", []string{"b_ok", "d_ok"}},
		{"_page_size=1", []string{"b_ok"}},
		{"_page=0&_page_size=1", []string{"b_ok"}},
		{"_page=-4&_page_size=1", []string{"b_ok"}},
		{"_page=1&_page_size=0", []string{}},
	}

	for name, rt := range routes {
		for _, tc := range cases {
			t.Run(name+"/"+tc.query, func(t *testing.T) {
				t.Parallel()
				run := func(names []string) (*httptest.ResponseRecorder, []string) {
					f := newCatalogFilterFixture(t)
					rt.setup(f, names)
					perms := permsDeciding(f.ctrl, "prest-test", "alice", rt.allow)
					rec := httptest.NewRecorder()
					rt.call(f.handler(perms, true), rec, tc.query)
					return rec, f.statements()
				}

				withHidden, sqls := run(all)
				require.Equal(t, http.StatusOK, withHidden.Code, withHidden.Body.String())
				require.Equal(t, tc.want, bodyValues(t, withHidden.Body.Bytes(), rt.key))
				requireNoPageClause(t, sqls)

				withoutHidden, _ := run(visible)
				require.Equal(t, withoutHidden.Body.String(), withHidden.Body.String(),
					"hidden rows must not change any page")
			})
		}
	}
}

// An adapter whose PaginateIfPossible accepts a page the Go window rejects
// (here a negative size) still gets a 400, before any SQL runs.
func TestCatalogHandler_Listings_WindowErrorIs400(t *testing.T) {
	t.Parallel()

	for name, call := range map[string]func(h *CatalogHandler, w http.ResponseWriter){
		"tables": func(h *CatalogHandler, w http.ResponseWriter) {
			h.ListTables(w, tablesRequest("_page=1&_page_size=-1", "alice"))
		},
		"schema tables": func(h *CatalogHandler, w http.ResponseWriter) {
			h.ListTablesByDatabaseAndSchema(w, schemaTablesRequest("_page=1&_page_size=-1", "alice"))
		},
		"schemas": func(h *CatalogHandler, w http.ResponseWriter) {
			h.ListSchemas(w, schemasRequest("_page=1&_page_size=-1", "alice"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCatalogFilterFixture(t)
			rec := httptest.NewRecorder()
			call(f.handler(mockgen.NewMockPermissionsChecker(f.ctrl), true), rec)

			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "invalid page size")
			require.Empty(t, f.statements())
		})
	}
}

// A request-builder error on restrict=false /schemas, the one listing that
// still builds its SQL from the request, answers 400 before any SQL runs. The
// other listings never consult the builder's clauses: an unsupported filter
// there is refused by the listing parser with a fixed 400, before any SQL.
func TestCatalogHandler_Listings_BuilderErrorsAre400(t *testing.T) {
	t.Parallel()

	listings := map[string]func(h *CatalogHandler, w http.ResponseWriter, query string){
		"tables": func(h *CatalogHandler, w http.ResponseWriter, query string) {
			h.ListTables(w, tablesRequest(query, "alice"))
		},
		"schema tables": func(h *CatalogHandler, w http.ResponseWriter, query string) {
			h.ListTablesByDatabaseAndSchema(w, schemaTablesRequest(query, "alice"))
		},
		"schemas": func(h *CatalogHandler, w http.ResponseWriter, query string) {
			h.ListSchemas(w, schemasRequest(query, "alice"))
		},
	}
	for name, call := range listings {
		t.Run(name+"/unsupported filter", func(t *testing.T) {
			t.Parallel()
			f := newCatalogFilterFixture(t)
			rec := httptest.NewRecorder()
			call(f.handler(mockgen.NewMockPermissionsChecker(f.ctrl), true), rec, "c.rolooo=$eq.test")

			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Equal(t, "unsupported listing filter: c.rolooo", decodeErrBody(t, rec))
			require.Empty(t, f.statements())
		})
	}
	for _, step := range []string{"where", "distinct", "order", "page"} {
		{
			call := listings["schemas"]
			t.Run("schemas without restrict/"+step, func(t *testing.T) {
				t.Parallel()
				ctrl := gomock.NewController(t)
				stub := errors.New(step + " stub")
				errFor := func(s string) error {
					if s == step {
						return stub
					}
					return nil
				}
				builder := mockgen.NewMockRequestQueryBuilder(ctrl)
				builder.EXPECT().WhereByRequest(gomock.Any(), gomock.Any()).Return("", nil, errFor("where")).AnyTimes()
				builder.EXPECT().DistinctClause(gomock.Any()).Return("", errFor("distinct")).AnyTimes()
				builder.EXPECT().OrderByRequest(gomock.Any()).Return("", errFor("order")).AnyTimes()
				builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", errFor("page")).AnyTimes()
				catalog := mockgen.NewMockCatalogQuerier(ctrl)
				catalog.EXPECT().TableClause().Return("SELECT tables").AnyTimes()
				catalog.EXPECT().TableWhere(gomock.Any()).Return("").AnyTimes()
				catalog.EXPECT().TableOrderBy(gomock.Any()).Return("").AnyTimes()
				catalog.EXPECT().SchemaTablesClause().Return("SELECT schema_tables").AnyTimes()
				catalog.EXPECT().SchemaTablesWhere(gomock.Any()).Return("").AnyTimes()
				catalog.EXPECT().SchemaTablesOrderBy(gomock.Any()).Return("").AnyTimes()
				catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schemas", false).AnyTimes()
				catalog.EXPECT().SchemaOrderBy(gomock.Any(), false).Return("").AnyTimes()

				h := NewCatalogHandler(Deps{
					Catalog:    catalog,
					Builder:    builder,
					Executor:   mockgen.NewMockQueryExecutor(ctrl),
					DB:         mockDatabaseRegistry(ctrl),
					Perms:      mockgen.NewMockPermissionsChecker(ctrl),
					PGDatabase: "prest-test",
				})
				rec := httptest.NewRecorder()
				call(h, rec, "")

				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Contains(t, rec.Body.String(), step+" stub")
			})
		}
	}
}

// Without restrict a failed /schemas query keeps answering the statement error.
func TestCatalogHandler_ListSchemas_QueryErrorWithoutRestrict(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.allowBuilderClauses(nil)
	f.respond("SELECT schemas", ``, errors.New("schema lookup failed"))

	rec := httptest.NewRecorder()
	f.handler(mockgen.NewMockPermissionsChecker(f.ctrl), false).ListSchemas(rec, schemasRequest("", "alice"))

	require.NotEqual(t, http.StatusOK, rec.Code)
}

// S53: with restrict a failed schema query reads as the empty listing and
// stops before the table lookup, as a schema query with no row does.
func TestCatalogHandler_ListSchemas_QueryErrorWithRestrict(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.respond("SELECT schemas", ``, errors.New("schema lookup failed"))

	rec := httptest.NewRecorder()
	f.handler(mockgen.NewMockPermissionsChecker(f.ctrl), true).ListSchemas(rec, schemasRequest("", "alice"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "[]", rec.Body.String())
	require.Len(t, f.statements(), 1)
}

// A bad _page still answers 400 on every listing, from the one window parser
// and without the builder's PaginateIfPossible, before any SQL runs.
func TestCatalogHandler_Listings_BadPageIs400(t *testing.T) {
	t.Parallel()

	for name, call := range map[string]func(h *CatalogHandler, w http.ResponseWriter){
		"tables": func(h *CatalogHandler, w http.ResponseWriter) {
			h.ListTables(w, tablesRequest("_page=x", "alice"))
		},
		"schema tables": func(h *CatalogHandler, w http.ResponseWriter) {
			h.ListTablesByDatabaseAndSchema(w, schemaTablesRequest("_page=x", "alice"))
		},
		"schemas": func(h *CatalogHandler, w http.ResponseWriter) {
			h.ListSchemas(w, schemasRequest("_page=x", "alice"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			builder.EXPECT().WhereByRequest(gomock.Any(), gomock.Any()).Return("", nil, nil).AnyTimes()
			builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil).AnyTimes()
			builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil).AnyTimes()
			catalog := mockgen.NewMockCatalogQuerier(ctrl)
			catalog.EXPECT().TableClause().Return("SELECT tables").AnyTimes()
			catalog.EXPECT().TableWhere("").Return("").AnyTimes()
			catalog.EXPECT().TableOrderBy("").Return("").AnyTimes()
			catalog.EXPECT().SchemaTablesClause().Return("SELECT schema_tables").AnyTimes()
			catalog.EXPECT().SchemaTablesWhere("").Return("").AnyTimes()
			catalog.EXPECT().SchemaTablesOrderBy("").Return("").AnyTimes()
			catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schemas", false).AnyTimes()
			catalog.EXPECT().SchemaOrderBy("", false).Return("").AnyTimes()

			h := NewCatalogHandler(Deps{
				Catalog:        catalog,
				Builder:        builder,
				Executor:       mockgen.NewMockQueryExecutor(ctrl),
				DB:             mockDatabaseRegistry(ctrl),
				Perms:          mockgen.NewMockPermissionsChecker(ctrl),
				PGDatabase:     "prest-test",
				AccessRestrict: true,
			})
			rec := httptest.NewRecorder()
			call(h, rec)

			require.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
}

// listingOracleRoute is one catalog listing whose query the caller's filters
// reach. failing is the statement that fails in the error run and answers []
// in the miss run; rows primes statements that answer the same in both runs.
type listingOracleRoute struct {
	name          string
	route         listingRoute
	nameKey       string
	forceRestrict bool
	failing       string
	rows          map[string]string
	call          func(h *CatalogHandler, w http.ResponseWriter, query, user string)
}

var listingOracleRoutes = []listingOracleRoute{
	{
		name:    "tables",
		route:   listingTablesRoute,
		nameKey: "relname",
		failing: "SELECT tables",
		call: func(h *CatalogHandler, w http.ResponseWriter, query, user string) {
			h.ListTables(w, tablesRequest(query, user))
		},
	},
	{
		name:    "schema tables",
		route:   listingSchemaTablesRoute,
		nameKey: "relname",
		failing: "SELECT schema_tables",
		call: func(h *CatalogHandler, w http.ResponseWriter, query, user string) {
			h.ListTablesByDatabaseAndSchema(w, schemaTablesRequest(query, user))
		},
	},
	{
		name:          "restricted schemas, schema query fails",
		route:         listingSchemasRoute,
		nameKey:       "schema_name",
		forceRestrict: true,
		failing:       "SELECT schemas",
		call: func(h *CatalogHandler, w http.ResponseWriter, query, user string) {
			h.ListSchemas(w, schemasRequest(query, user))
		},
	},
	{
		name:          "restricted schemas, table lookup fails",
		route:         listingSchemasRoute,
		nameKey:       "schema_name",
		forceRestrict: true,
		failing:       "SELECT tables",
		rows:          map[string]string{"SELECT schemas": `[{"schema_name":"secret"},{"schema_name":"public"}]`},
		call: func(h *CatalogHandler, w http.ResponseWriter, query, user string) {
			h.ListSchemas(w, schemasRequest(query, user))
		},
	},
}

type listingOutcome struct {
	status int
	header http.Header
	body   string
	sqls   []string
}

// listingOraclePerms allows every table except "secret", for any user.
func listingOraclePerms(ctrl *gomock.Controller) *mockgen.MockPermissionsChecker {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_, _, table, _, _ string) bool { return table != "secret" }).AnyTimes()
	perms.EXPECT().FieldsPermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ *http.Request, _, _, table, _, _ string) ([]string, error) {
			if table == "secret" {
				return nil, nil
			}
			return []string{"*"}, nil
		}).AnyTimes()
	return perms
}

// runListingOracle runs one listing request. With failErr nil every catalog
// statement answers no row (the miss); otherwise route.failing fails with it.
func runListingOracle(t *testing.T, route listingOracleRoute, restrict bool, user, query string, failErr error) listingOutcome {
	t.Helper()
	f := newCatalogFilterFixture(t)
	for _, prefix := range []string{"SELECT tables", "SELECT schema_tables", "SELECT schemas"} {
		f.respond(prefix, `[]`, nil)
	}
	for prefix, body := range route.rows {
		f.respond(prefix, body, nil)
	}
	if failErr != nil {
		f.respond(route.failing, ``, failErr)
	}
	rec := httptest.NewRecorder()
	route.call(f.handler(listingOraclePerms(f.ctrl), restrict || route.forceRestrict), rec, query, user)
	return listingOutcome{status: rec.Code, header: rec.Header().Clone(), body: rec.Body.String(), sqls: f.statements()}
}

func requireSameListingOutcome(t *testing.T, miss, hit listingOutcome) {
	t.Helper()
	require.Equal(t, miss.status, hit.status, "status: miss %s, hit %s", miss.body, hit.body)
	require.Equal(t, miss.body, hit.body)
	require.Equal(t, miss.header, hit.header)
	require.Equal(t, miss.sqls, hit.sqls)
}

// S53 / AC-20: a listing whose catalog query fails after the request was
// accepted answers exactly what the same request answers when its filters
// match no row, so a filter that errors only on a hidden row cannot tell the
// caller that the row exists. No part of the driver error reaches the body.
func TestCatalogListingQueryErrorReadsAsEmpty(t *testing.T) {
	t.Parallel()

	likeErr := &pq.Error{Code: "22025", Message: "LIKE pattern must not end with escape character"}
	failures := []struct {
		name  string
		err   error
		leaks []string
	}{
		{"postgres LIKE escape", likeErr, []string{"LIKE", "escape", "22025"}},
		{"mysql invalid JSON", &mysql.MySQLError{Number: 3141, SQLState: [5]byte{'2', '2', '0', '3', '2'}, Message: "Invalid JSON text"}, []string{"Error 3141", "22032", "JSON"}},
		{"bad connection", driver.ErrBadConn, []string{"bad connection"}},
		{"deadline", context.DeadlineExceeded, []string{"deadline"}},
		{"wrapped pq error", fmt.Errorf("wrap: %w", likeErr), []string{"wrap", "LIKE", "22025"}},
		{"missing relation", errors.New(`relation "secret" does not exist`), []string{"relation", "does not exist"}},
	}
	for _, route := range listingOracleRoutes {
		query := url.Values{route.nameKey: {`$like.secret%\`}}.Encode()
		for _, failure := range failures {
			t.Run(route.name+"/"+failure.name, func(t *testing.T) {
				t.Parallel()

				miss := runListingOracle(t, route, true, "alice", query, nil)
				hit := runListingOracle(t, route, true, "alice", query, failure.err)

				require.Equal(t, http.StatusOK, miss.status)
				require.Equal(t, "[]", miss.body)
				requireSameListingOutcome(t, miss, hit)
				require.Equal(t, miss.header.Get("Content-Type"), hit.header.Get("Content-Type"))
				require.NotContains(t, hit.body, failure.err.Error())
				require.NotContains(t, hit.body, "secret")
				for _, leak := range failure.leaks {
					require.NotContains(t, hit.body, leak)
				}
			})
		}
	}
}

var (
	listingFuzzKeys      = []string{"relname", "name", "tablename", "schema_name", "TABLE_NAME", "_or", "_order", "_distinct", "_count", "_page", "_page_size"}
	listingFuzzOps       = []string{"$eq", "$like", "$ilike", "$in", "$gt", "$nin"}
	listingFuzzValues    = []string{`prest_users%\`, `secret%`, `a_b`, `\`, `%`, `_`, `test`, `x,y`, `pg_toas%\`}
	listingFuzzOrGroups  = []string{`name->>a:jsonb=x`, `TABLE_NAME->>a:jsonb=x`, `(relname=$like.secret%\,name=x)`, `relname=$eq.test`}
	listingFuzzOrders    = []string{"name", "-relname", "schema_name,-name"}
	listingFuzzCounts    = []string{"*", "name", "relname"}
	listingFuzzPageSizes = []string{"1", "2", "0", "-1", "x", "1000000", ""}
)

// listingFuzzQuery reads tokens three at a time (key, operator or special
// value, plain value) and assembles a query string from the filter grammar.
func listingFuzzQuery(tokens []byte) string {
	values := url.Values{}
	for i := 0; i+2 < len(tokens) && i < 90; i += 3 {
		key := listingFuzzKeys[int(tokens[i])%len(listingFuzzKeys)]
		a, b := int(tokens[i+1]), int(tokens[i+2])
		switch key {
		case "_or":
			values.Add(key, listingFuzzOrGroups[a%len(listingFuzzOrGroups)])
		case "_order":
			values.Add(key, listingFuzzOrders[a%len(listingFuzzOrders)])
		case "_distinct":
			values.Add(key, "true")
		case "_count":
			values.Add(key, listingFuzzCounts[a%len(listingFuzzCounts)])
		case "_page", "_page_size":
			values.Add(key, listingFuzzPageSizes[a%len(listingFuzzPageSizes)])
		default:
			values.Add(key, listingFuzzOps[a%len(listingFuzzOps)]+"."+listingFuzzValues[b%len(listingFuzzValues)])
		}
	}
	return values.Encode()
}

func listingFuzzError(kind uint8, text string) error {
	switch kind % 6 {
	case 0:
		return errors.New(text)
	case 1:
		return &pq.Error{Code: "22025", Message: text}
	case 2:
		return &mysql.MySQLError{Number: 3141, SQLState: [5]byte{'2', '2', '0', '3', '2'}, Message: text}
	case 3:
		return fmt.Errorf("wrap: %w", errors.New(text))
	case 4:
		return fmt.Errorf("%s: %w", text, driver.ErrBadConn)
	default:
		return fmt.Errorf("%s: %w", text, context.DeadlineExceeded)
	}
}

// S53 / AC-20, generated: across the filter grammar, routes, users, restrict
// modes and error kinds, a failing catalog query answers byte for byte what
// the same request answers when the query matches no row, runs the same SQL,
// and never echoes the error. A request the listing parser or the window
// rejects is refused with the same 400 before any SQL in both runs; reject
// adds a key the parser refuses.
func FuzzListingQueryErrorReadsAsEmpty(f *testing.F) {
	trap := func(key, op, value int) []byte { return []byte{byte(key), byte(op), byte(value)} }
	f.Add(uint8(0), false, uint8(0), trap(0, 1, 0), false, uint8(1), "LIKE pattern must not end with escape character")
	f.Add(uint8(0), true, uint8(0), trap(0, 1, 0), false, uint8(1), "LIKE pattern must not end with escape character")
	f.Add(uint8(1), true, uint8(1), trap(2, 1, 0), false, uint8(1), "LIKE pattern must not end with escape character")
	f.Add(uint8(2), true, uint8(0), trap(3, 1, 8), false, uint8(1), "LIKE pattern must not end with escape character")
	f.Add(uint8(3), true, uint8(2), trap(3, 1, 8), false, uint8(0), `relation "secret" does not exist`)
	f.Add(uint8(0), false, uint8(0), append(trap(1, 0, 6), trap(5, 0, 0)...), false, uint8(2), "Invalid JSON text")
	f.Add(uint8(1), true, uint8(0), append(trap(4, 0, 6), trap(5, 1, 0)...), false, uint8(2), "Invalid JSON text")
	f.Add(uint8(0), true, uint8(0), append(trap(0, 1, 1), trap(9, 0, 0)...), false, uint8(4), "connection refused")
	f.Add(uint8(1), false, uint8(1), append(trap(0, 1, 1), append(trap(9, 1, 0), trap(10, 3, 0)...)...), false, uint8(5), "canceled")
	f.Add(uint8(2), true, uint8(2), trap(9, 4, 0), false, uint8(3), "x")
	f.Add(uint8(0), true, uint8(0), trap(0, 1, 0), true, uint8(0), "where stub")
	f.Add(uint8(3), true, uint8(0), append(trap(6, 1, 0), append(trap(7, 0, 0), trap(8, 0, 0)...)...), false, uint8(0), "")

	f.Fuzz(func(t *testing.T, routeSel uint8, restrict bool, userSel uint8, tokens []byte, reject bool, errKind uint8, errText string) {
		route := listingOracleRoutes[int(routeSel)%len(listingOracleRoutes)]
		user := []string{"alice", "bob", ""}[int(userSel)%3]
		query := listingFuzzQuery(tokens)
		if reject {
			query += "&c.rolooo=$eq.x"
		}

		miss := runListingOracle(t, route, restrict, user, query, nil)
		hit := runListingOracle(t, route, restrict, user, query, listingFuzzError(errKind, errText))

		requireSameListingOutcome(t, miss, hit)
		if errText != "" && !strings.Contains(miss.body, errText) {
			require.NotContains(t, hit.body, errText)
		}
		parsed := httptest.NewRequest(http.MethodGet, "/?"+query, nil)
		_, windowErr := requestRowWindow(parsed, 10000)
		_, parseErr := parseListingQuery(parsed.URL.Query(), columnsFor(route.route))
		if reject || windowErr != nil || parseErr != nil {
			require.Equal(t, http.StatusBadRequest, hit.status)
			require.Empty(t, hit.sqls)
			require.Empty(t, miss.sqls)
			return
		}
		require.Equal(t, http.StatusOK, hit.status)
		require.Equal(t, "[]", hit.body)
	})
}

// hiddenTables are denied to every user; everything else is readable.
var hiddenTables = map[string]bool{
	"prest_users":        true,
	"secret":             true,
	"employee_secret":    true,
	"prest_users_id_seq": true,
	"pg_toast_x":         true,
}

func hiddenTablePerms(ctrl *gomock.Controller) *mockgen.MockPermissionsChecker {
	hidden := func(table string) bool { return hiddenTables[table] || strings.HasPrefix(table, "hidden_") }
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_, _, table, _, _ string) bool { return !hidden(table) }).AnyTimes()
	perms.EXPECT().FieldsPermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ *http.Request, _, _, table, _, _ string) ([]string, error) {
			if hidden(table) {
				return nil, nil
			}
			return []string{"*"}, nil
		}).AnyTimes()
	return perms
}

type anchorRun struct {
	call     func(h *CatalogHandler, w http.ResponseWriter, query, user string)
	restrict bool
	user     string
}

func runAnchor(t *testing.T, run anchorRun, rows, query string) listingOutcome {
	t.Helper()
	f := newCatalogFilterFixture(t)
	f.respond("SELECT tables", rows, nil)
	f.respond("SELECT schema_tables", rows, nil)
	rec := httptest.NewRecorder()
	run.call(f.handler(hiddenTablePerms(f.ctrl), run.restrict), rec, query, run.user)
	return listingOutcome{status: rec.Code, header: rec.Header().Clone(), body: rec.Body.String(), sqls: f.statements()}
}

// S53 / AC-21, the r8 vector: an _or anchor on a visible table next to a LIKE
// pattern with a trailing escape once made the catalog query fail only when a
// hidden row matched the pattern's prefix. The caller's clauses now run over
// readable rows only, so a hidden-prefix pattern and a miss answer byte for
// byte the same, and both list the anchor. The MySQL JSON-path vectors (r7 and
// the two-group form) are refused with the same fixed 400 before any SQL.
func TestCatalogListingOrAnchorIsNoOracle(t *testing.T) {
	t.Parallel()

	rows := `[{"schema":"public","name":"prest_users"},{"schema":"public","name":"test"},{"schema":"public","name":"employee_secret"}]`
	tables := func(h *CatalogHandler, w http.ResponseWriter, query, user string) {
		h.ListTables(w, tablesRequest(query, user))
	}
	schemaTables := func(h *CatalogHandler, w http.ResponseWriter, query, user string) {
		h.ListTablesByDatabaseAndSchema(w, schemaTablesRequest(query, user))
	}
	anchors := []struct {
		name      string
		run       anchorRun
		key       string
		hit, miss string
	}{
		{"tables", anchorRun{tables, false, ""}, "c.relname", `prest_users%\`, `prest_userz%\`},
		{"tables restrict alice", anchorRun{tables, true, "alice"}, "c.relname", `prest_users%\`, `prest_userz%\`},
		{"tables restrict alice employee", anchorRun{tables, true, "alice"}, "c.relname", `employee_secre%\`, `zqzq%\`},
		{"tables restrict alice sequence", anchorRun{tables, true, "alice"}, "c.relname", `prest_users_id_se%\`, `zqzq%\`},
		{"schema tables", anchorRun{schemaTables, true, "alice"}, "t.tablename", `employee_secre%\`, `zqzq%\`},
		{"schema tables anonymous", anchorRun{schemaTables, false, ""}, "t.tablename", `prest_users%\`, `prest_userz%\`},
	}
	for _, tc := range anchors {
		t.Run("r8/"+tc.name, func(t *testing.T) {
			t.Parallel()
			query := func(pattern string) string {
				return url.Values{"_or": {tc.key + "=$eq.test OR " + tc.key + "=$like." + pattern}}.Encode()
			}
			hit := runAnchor(t, tc.run, rows, query(tc.hit))
			miss := runAnchor(t, tc.run, rows, query(tc.miss))

			require.Equal(t, http.StatusOK, hit.status, hit.body)
			requireSameListingOutcome(t, miss, hit)
			require.Equal(t, []string{"test"}, bodyValues(t, []byte(hit.body), "name"))
		})
	}

	jsonVectors := []struct {
		name      string
		run       anchorRun
		hit, miss string
		key       string
	}{
		{
			"r7 tables", anchorRun{tables, true, "alice"},
			"name=$eq.prest_users&_or=" + url.QueryEscape("name->>a:jsonb=x"),
			"name=$eq.zqzq&_or=" + url.QueryEscape("name->>a:jsonb=x"),
			"name->>a:jsonb",
		},
		{
			"two-group tables", anchorRun{tables, false, ""},
			url.Values{"_or": {"name=$eq.test OR name=$eq.prest_users", "name=$eq.test OR name->>a:jsonb=x"}}.Encode(),
			url.Values{"_or": {"name=$eq.test OR name=$eq.zqzq", "name=$eq.test OR name->>a:jsonb=x"}}.Encode(),
			"name->>a:jsonb",
		},
		{
			"two-group schema tables", anchorRun{schemaTables, true, "alice"},
			url.Values{"_or": {"TABLE_NAME=$eq.test OR TABLE_NAME=$eq.prest_users", "TABLE_NAME=$eq.test OR TABLE_NAME->>a:jsonb=x"}}.Encode(),
			url.Values{"_or": {"TABLE_NAME=$eq.test OR TABLE_NAME=$eq.zqzq", "TABLE_NAME=$eq.test OR TABLE_NAME->>a:jsonb=x"}}.Encode(),
			"TABLE_NAME->>a:jsonb",
		},
	}
	for _, tc := range jsonVectors {
		t.Run("json/"+tc.name, func(t *testing.T) {
			t.Parallel()
			hit := runAnchor(t, tc.run, rows, tc.hit)
			miss := runAnchor(t, tc.run, rows, tc.miss)

			require.Equal(t, http.StatusBadRequest, hit.status, hit.body)
			requireSameListingOutcome(t, miss, hit)
			require.JSONEq(t, `{"error":"unsupported listing filter: `+tc.key+`"}`, hit.body)
			require.Empty(t, hit.sqls)
		})
	}
}

// rowIndependenceRoute is one listing for FuzzListingQueryIsRowIndependent:
// rows primes the catalog statements with the readable rows, plus the hidden
// ones interleaved when withHidden is set, and sqls is the constant SQL.
type rowIndependenceRoute struct {
	name          string
	route         listingRoute
	forceRestrict bool
	sqls          []string
	values        []string
	rows          func(t *testing.T, withHidden bool) map[string]string
	call          func(h *CatalogHandler, w http.ResponseWriter, query, user string)
}

var (
	rowFuzzReadable = []string{"test", "prest_audit", "Alpha", "a_b", `back\slash`, "x,y", "employee", "line\nbreak"}
	rowFuzzHidden   = []string{"prest_users", "secret", "employee_secret", "prest_users_id_seq", "pg_toast_x"}
)

func rowFuzzNames(withHidden bool) []string {
	if !withHidden {
		return rowFuzzReadable
	}
	out := make([]string, 0, len(rowFuzzReadable)+len(rowFuzzHidden))
	for i, name := range rowFuzzReadable {
		out = append(out, name)
		if i < len(rowFuzzHidden) {
			out = append(out, rowFuzzHidden[len(rowFuzzHidden)-1-i])
		}
	}
	return out
}

var rowIndependenceRoutes = []rowIndependenceRoute{
	{
		name:   "tables",
		route:  listingTablesRoute,
		sqls:   []string{"SELECT tables WHERE visible ORDER BY name"},
		values: []string{"[]"},
		rows: func(t *testing.T, withHidden bool) map[string]string {
			rows := []map[string]any{}
			for _, name := range rowFuzzNames(withHidden) {
				var owner any = "postgres"
				if len(name)%3 == 0 {
					owner = nil
				}
				rows = append(rows, map[string]any{"schema": []string{"public", "other"}[len(name)%2], "name": name, "type": "table", "owner": owner})
			}
			return map[string]string{"SELECT tables": encodeRows(t, rows)}
		},
		call: func(h *CatalogHandler, w http.ResponseWriter, query, user string) {
			h.ListTables(w, tablesRequest(query, user))
		},
	},
	{
		name:   "schema tables",
		route:  listingSchemaTablesRoute,
		sqls:   []string{"SELECT schema_tables WHERE c=$1 AND s=$2 ORDER BY name"},
		values: []string{"[prest-test public]"},
		rows: func(t *testing.T, withHidden bool) map[string]string {
			rows := []map[string]any{}
			for _, name := range rowFuzzNames(withHidden) {
				rows = append(rows, map[string]any{"name": name, "schema": "public", "database": "prest-test"})
			}
			return map[string]string{"SELECT schema_tables": encodeRows(t, rows)}
		},
		call: func(h *CatalogHandler, w http.ResponseWriter, query, user string) {
			h.ListTablesByDatabaseAndSchema(w, schemaTablesRequest(query, user))
		},
	},
	{
		name:          "schemas",
		route:         listingSchemasRoute,
		forceRestrict: true,
		sqls:          []string{"SELECT schemas ORDER BY schema_name", "SELECT tables WHERE visible ORDER BY name"},
		values:        []string{"[]", "[]"},
		rows: func(t *testing.T, withHidden bool) map[string]string {
			readable := []string{"public", "Accounts", "a_b", "employee", `back\slash`}
			hidden := []string{"secret", "prest_private", "employee_secret"}
			schemas := []map[string]any{}
			tables := []map[string]any{}
			for i, name := range readable {
				schemas = append(schemas, map[string]any{"schema_name": name})
				tables = append(tables, map[string]any{"schema": name, "name": "t" + strconv.Itoa(i)})
				if withHidden && i < len(hidden) {
					schemas = append(schemas, map[string]any{"schema_name": hidden[i]})
					tables = append(tables, map[string]any{"schema": hidden[i], "name": "hidden_" + hidden[i]})
				}
			}
			return map[string]string{"SELECT schemas": encodeRows(t, schemas), "SELECT tables": encodeRows(t, tables)}
		},
		call: func(h *CatalogHandler, w http.ResponseWriter, query, user string) {
			h.ListSchemas(w, schemasRequest(query, user))
		},
	},
}

var (
	rowFuzzKeys = []string{
		"name", "c.relname", "relname", "t.tablename", "tablename", "TABLE_NAME", "table_name",
		"schema", "n.nspname", "nspname", "t.schemaname", "TABLE_SCHEMA", "schema_name", "type", "owner", "database",
		"c.rolooo", "TABLE_ROWS", "name->>a:jsonb", "name:tsquery", "embedding:vecdist",
		"_or", "_order", "_distinct", "_page", "_page_size", "_count", "_select", "_korder", "_junk",
	}
	rowFuzzFilterKeys = 21
	rowFuzzOps        = []string{"", "$eq.", "$ne.", "$gt.", "$gte.", "$lt.", "$lte.", "$in.", "$nin.", "$like.", "$ilike.", "$nlike.", "$nilike.", "$null", "$notnull", "$any.", "$foo.", "$like "}
	rowFuzzValues     = []string{`prest_users%\`, `prest_userz%\`, "test", "%", "_", `\`, `a\_b`, "pre%", "%s%", "x,y", "TEST", `employee_secre%\`, "", "public", "p%", "%e%", "line_break"}
	rowFuzzSeps       = []string{" OR ", "||", " or ", " OR  "}
	rowFuzzDistinct   = []string{"true", "false", "maybe", ""}
	rowFuzzPages      = []string{"1", "2", "0", "-1", "x", ""}
)

func rowFuzzPick(list []string, i int) string { return list[i%len(list)] }

// rowFuzzQuery reads tokens four at a time and assembles a query from the
// listing grammar, then merges raw when it parses as a query string.
func rowFuzzQuery(tokens []byte, raw string) string {
	values := url.Values{}
	filterKey := func(i int) string { return rowFuzzKeys[i%rowFuzzFilterKeys] }
	for i := 0; i+3 < len(tokens) && i < 120; i += 4 {
		key := rowFuzzPick(rowFuzzKeys, int(tokens[i]))
		a, b, c := int(tokens[i+1]), int(tokens[i+2]), int(tokens[i+3])
		switch key {
		case "_or":
			values.Add(key, filterKey(a)+"="+rowFuzzPick(rowFuzzOps, b)+rowFuzzPick(rowFuzzValues, c)+
				rowFuzzPick(rowFuzzSeps, a)+filterKey(c)+"="+rowFuzzPick(rowFuzzOps, c)+rowFuzzPick(rowFuzzValues, b))
		case "_order":
			order := filterKey(a)
			if b%2 == 1 {
				order = "-" + order
			}
			if c%3 == 1 {
				order += "," + filterKey(c)
			}
			values.Add(key, order)
		case "_distinct":
			values.Add(key, rowFuzzPick(rowFuzzDistinct, a))
		case "_page", "_page_size":
			values.Add(key, rowFuzzPick(rowFuzzPages, a))
		case "_count", "_select", "_korder", "_junk":
			values.Add(key, rowFuzzPick(rowFuzzValues, a))
		default:
			values.Add(key, rowFuzzPick(rowFuzzOps, a)+rowFuzzPick(rowFuzzValues, b))
		}
	}
	if extra, err := url.ParseQuery(raw); err == nil {
		for key, vs := range extra {
			values[key] = append(values[key], vs...)
		}
	}
	return values.Encode()
}

type rowIndependenceOutcome struct {
	listingOutcome
	values []string
}

func runRowIndependence(t *testing.T, route rowIndependenceRoute, restrict bool, user, query string, withHidden bool) rowIndependenceOutcome {
	t.Helper()
	f := newCatalogFilterFixture(t)
	for prefix, body := range route.rows(t, withHidden) {
		f.respond(prefix, body, nil)
	}
	rec := httptest.NewRecorder()
	route.call(f.handler(hiddenTablePerms(f.ctrl), restrict || route.forceRestrict), rec, query, user)
	return rowIndependenceOutcome{
		listingOutcome: listingOutcome{status: rec.Code, header: rec.Header().Clone(), body: rec.Body.String(), sqls: f.statements()},
		values:         f.boundValues(),
	}
}

// F2 / S53 / AC-21, generated: for any two queries built from the listing
// grammar, on any route, restrict mode and user, the executed SQL text and
// values are the same constant statement, the answer over readable plus hidden
// rows is byte-equal to the answer over the readable rows alone, and a
// rejected query answers a 400 with no SQL. No query can tell a hidden row
// from a missing one.
func FuzzListingQueryIsRowIndependent(f *testing.F) {
	r8 := func(key, pattern string) string {
		return url.Values{"_or": {key + "=$eq.test OR " + key + "=$like." + pattern}}.Encode()
	}
	r7 := func(name string) string {
		return url.Values{"name": {"$eq." + name}, "_or": {"name->>a:jsonb=x"}}.Encode()
	}
	twoGroup := func(name string) string {
		return url.Values{"_or": {"name=$eq.test OR name=$eq." + name, "name=$eq.test OR name->>a:jsonb=x"}}.Encode()
	}
	f.Add(uint8(0), false, uint8(2), []byte(nil), r8("c.relname", `prest_users%\`), []byte(nil), r8("c.relname", `prest_userz%\`))
	f.Add(uint8(0), true, uint8(0), []byte(nil), r8("c.relname", `employee_secre%\`), []byte(nil), r8("c.relname", `zqzq%\`))
	f.Add(uint8(0), true, uint8(0), []byte(nil), r8("c.relname", `prest_users_id_se%\`), []byte(nil), r8("c.relname", `zqzq%\`))
	f.Add(uint8(1), true, uint8(0), []byte(nil), r8("t.tablename", `employee_secre%\`), []byte(nil), r8("t.tablename", `zqzq%\`))
	f.Add(uint8(2), true, uint8(1), []byte(nil), r8("schema_name", `secre%\`), []byte(nil), r8("schema_name", `zqzq%\`))
	f.Add(uint8(0), true, uint8(0), []byte(nil), r7("prest_users"), []byte(nil), r7("zqzq"))
	f.Add(uint8(1), false, uint8(2), []byte(nil), twoGroup("prest_users"), []byte(nil), twoGroup("zqzq"))
	f.Add(uint8(0), false, uint8(0), []byte(nil), "c.relname=$like.prest%25&_order=-name&_distinct=true", []byte(nil), "name=$ilike.%25E%25&_page=1&_page_size=2")
	f.Add(uint8(0), true, uint8(1), []byte{1, 9, 0, 0, 21, 1, 2, 3, 22, 1, 1, 1}, "", []byte{0, 13, 0, 0, 23, 0, 0, 0}, "")
	f.Add(uint8(2), true, uint8(2), []byte{12, 10, 7, 0, 22, 12, 0, 0}, "", []byte{16, 1, 2, 0}, "")

	f.Fuzz(func(t *testing.T, routeSel uint8, restrict bool, userSel uint8, tokensA []byte, rawA string, tokensB []byte, rawB string) {
		route := rowIndependenceRoutes[int(routeSel)%len(rowIndependenceRoutes)]
		user := []string{"alice", "bob", ""}[int(userSel)%3]

		var accepted []rowIndependenceOutcome
		for _, query := range []string{rowFuzzQuery(tokensA, rawA), rowFuzzQuery(tokensB, rawB)} {
			withHidden := runRowIndependence(t, route, restrict, user, query, true)
			readable := runRowIndependence(t, route, restrict, user, query, false)

			require.Equal(t, readable.status, withHidden.status, "query %q: %s vs %s", query, readable.body, withHidden.body)
			require.Equal(t, readable.header, withHidden.header, query)
			require.Equal(t, readable.body, withHidden.body, "hidden rows changed the answer to %q", query)
			require.Equal(t, readable.sqls, withHidden.sqls, query)
			require.Equal(t, readable.values, withHidden.values, query)

			if withHidden.status != http.StatusOK {
				require.Equal(t, http.StatusBadRequest, withHidden.status, query)
				require.Empty(t, withHidden.sqls, "a rejected query runs no SQL: %q", query)
				continue
			}
			for _, hidden := range rowFuzzHidden {
				require.NotContains(t, withHidden.body, `"`+hidden+`"`, query)
			}
			require.Equal(t, route.sqls, withHidden.sqls, query)
			require.Equal(t, route.values, withHidden.values, query)
			accepted = append(accepted, withHidden)
		}
		if len(accepted) == 2 {
			require.Equal(t, accepted[0].sqls, accepted[1].sqls)
			require.Equal(t, accepted[0].values, accepted[1].values)
		}
	})
}

func TestCatalogOversizePageCapped(t *testing.T) {
	t.Parallel()

	for query, want := range map[string][]string{
		"_page_size=4611686018427387904":         {"t1", "t2", "t3"},
		"_page=2&_page_size=4611686018427387904": {"t4", "t5"},
	} {
		f := newCatalogFilterFixture(t)
		f.maxRows = 3
		f.respond("SELECT tables", maxRowsTables(5), nil)
		rec := httptest.NewRecorder()
		f.handler(permsDeciding(f.ctrl, "prest-test", "alice", allowAll), true).ListTables(rec, tablesRequest(query, "alice"))

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, want, bodyValues(t, rec.Body.Bytes(), "name"), query)
		require.Equal(t, len(want) == 3, rec.Header().Get(rowbudget.TruncatedHeader) == "true", query)
	}
}
