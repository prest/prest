package controllers

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestTableHandler_Show_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id"}]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewTableHandler(executor, db)
	req := crudRequest(http.MethodGet, "/prest-test/public/users", map[string]string{
		"database": "prest-test", "schema": "public", "table": "users",
	})
	rec := httptest.NewRecorder()
	h.Show(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "id")
}

func TestTableHandler_Show_InvalidPath(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockDatabaseRegistry(ctrl)

	h := NewTableHandler(mockgen.NewMockQueryExecutor(ctrl), db)
	req := crudRequest(http.MethodGet, "/prest-test/bad@schema/users", map[string]string{
		"database": "prest-test", "schema": "bad@schema", "table": "users",
	})
	rec := httptest.NewRecorder()
	h.Show(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid identifier")
}

func TestTableHandler_Show_QueryError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New("schema error"))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(scanner)

	db := mockDatabaseRegistry(ctrl)

	h := NewTableHandler(executor, db)
	req := crudRequest(http.MethodGet, "/prest-test/public/users", map[string]string{
		"database": "prest-test", "schema": "public", "table": "users",
	})
	rec := httptest.NewRecorder()
	h.Show(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "schema error")
}

func TestTableHandler_Show_RelationNotFoundIsBadRequest(t *testing.T) {
	t.Parallel()

	// /show keeps its historical 400 for a missing table (CRUD routes use 404).
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(fmt.Errorf("%w: Table 'shop.users' doesn't exist", adapters.ErrRelationNotFound))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(scanner)

	h := NewTableHandler(executor, mockDatabaseRegistry(ctrl))
	req := crudRequest(http.MethodGet, "/prest-test/public/users", map[string]string{
		"database": "prest-test", "schema": "public", "table": "users",
	})
	rec := httptest.NewRecorder()
	h.Show(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "error to execute query, schema error")
}

func TestTableHandler_Show_ExposeTablesDenied(t *testing.T) {
	t.Parallel()

	for _, database := range []string{"prest-test", "unknown-db"} {
		t.Run(database, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			// No expectations: any executor or registry call fails the test.
			h := NewTableHandler(mockgen.NewMockQueryExecutor(ctrl), mockgen.NewMockDatabaseRegistry(ctrl))
			h.expose = config.ExposeConf{Enabled: true, TableListing: false}
			req := crudRequest(http.MethodGet, "/show/"+database+"/public/users", map[string]string{
				"database": database, "schema": "public", "table": "users",
			})
			rec := httptest.NewRecorder()
			h.Show(rec, req)

			require.Equal(t, http.StatusUnauthorized, rec.Code)
			require.Equal(t, "unauthorized listing", decodeErrBody(t, rec))
		})
	}
}

func TestTableHandler_Show_ExposeTablesAllowed(t *testing.T) {
	t.Parallel()

	for name, expose := range map[string]config.ExposeConf{
		"zero value":          {},
		"enabled and listing": {Enabled: true, TableListing: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			scanner := mockgen.NewMockScanner(ctrl)
			scanner.EXPECT().Err().Return(nil)
			scanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id"}]`))
			executor := mockgen.NewMockQueryExecutor(ctrl)
			executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(scanner)

			h := NewTableHandler(executor, mockDatabaseRegistry(ctrl))
			h.expose = expose
			req := crudRequest(http.MethodGet, "/show/prest-test/public/users", map[string]string{
				"database": "prest-test", "schema": "public", "table": "users",
			})
			rec := httptest.NewRecorder()
			h.Show(rec, req)

			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "id")
		})
	}
}
