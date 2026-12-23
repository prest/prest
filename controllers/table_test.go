package controllers

import (
	"context"
	"errors"
	"fmt"
	"github.com/prest/prest/v2/dberr"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// showPerms expects the one field ACL question /show asks about public.users.
func showPerms(ctrl *gomock.Controller, fields []string, err error) *mockgen.MockPermissionsChecker {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return(fields, err)
	return perms
}

func showRequest(query string) *http.Request {
	return crudRequest(http.MethodGet, "/show/prest-test/public/users"+query, map[string]string{
		"database": "prest-test", "schema": "public", "table": "users",
	})
}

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

	h := NewTableHandler(executor, showPerms(ctrl, []string{"*"}, nil), db)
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

	h := NewTableHandler(mockgen.NewMockQueryExecutor(ctrl), mockgen.NewMockPermissionsChecker(ctrl), db)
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

	h := NewTableHandler(executor, showPerms(ctrl, []string{"*"}, nil), db)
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
	scanner.EXPECT().Err().Return(fmt.Errorf("%w: Table 'shop.users' doesn't exist", dberr.ErrRelationNotFound))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(scanner)

	h := NewTableHandler(executor, showPerms(ctrl, []string{"*"}, nil), mockDatabaseRegistry(ctrl))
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
			h := NewTableHandler(mockgen.NewMockQueryExecutor(ctrl), mockgen.NewMockPermissionsChecker(ctrl), mockgen.NewMockDatabaseRegistry(ctrl))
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

			h := NewTableHandler(executor, showPerms(ctrl, []string{"*"}, nil), mockDatabaseRegistry(ctrl))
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

// GHSA-qf67-3jm6-mqvv: /show returned the name, type and default of every
// column, although CRUD select and MCP describe_table apply the field ACL.
func TestTableHandler_Show_FiltersColumnsByFieldACL(t *testing.T) {
	t.Parallel()

	const rows = `[{"position": 1, "column_name": "id", "default_value": "nextval('s'::regclass)"}, ` +
		`{"position": 2, "column_name": "name", "default_value": null}, ` +
		`{"position": 3, "column_name": "api_key", "default_value": "'sk_live'::text"}]`

	cases := []struct {
		description string
		fields      []string
		rows        string
		want        string
	}{
		{
			"an allowlist returns only its columns, with the sequence default redacted",
			[]string{"id"}, rows,
			`[{"position": 1, "column_name": "id", "default_value": "redacted"}]`,
		},
		{
			"several allowed columns keep the catalog order",
			[]string{"name", "id"}, rows,
			`[{"position": 1, "column_name": "id", "default_value": "redacted"},` +
				`{"position": 2, "column_name": "name", "default_value": null}]`,
		},
		{"an allowlist matching no column returns an empty list", []string{"gone"}, rows, `[]`},
		{"a row without a column name is dropped", []string{"id"}, `[{"data_type": "text"}]`, `[]`},
		{"an empty catalog answer stays an empty list", []string{"id"}, `[]`, `[]`},
		{
			"the wildcard returns every column, with the sequence default redacted",
			[]string{"*"}, rows,
			`[{"position": 1, "column_name": "id", "default_value": "redacted"}, ` +
				`{"position": 2, "column_name": "name", "default_value": null}, ` +
				`{"position": 3, "column_name": "api_key", "default_value": "'sk_live'::text"}]`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			scanner := mockgen.NewMockScanner(ctrl)
			scanner.EXPECT().Err().Return(nil)
			scanner.EXPECT().Bytes().Return([]byte(tc.rows))
			executor := mockgen.NewMockQueryExecutor(ctrl)
			executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(scanner)

			rec := httptest.NewRecorder()
			NewTableHandler(executor, showPerms(ctrl, tc.fields, nil), mockDatabaseRegistry(ctrl)).
				Show(rec, showRequest(""))

			require.Equal(t, http.StatusOK, rec.Code)
			require.JSONEq(t, tc.want, rec.Body.String())
		})
	}
}

// S55: /show must not emit a column default that names a relation (the
// sequence behind serial), with the wildcard or with an allowlist. A string
// default the classifier accepts and a null default are kept; a non-string
// default is redacted. When nothing is redacted the wildcard body is the
// adapter's bytes, unchanged.
func TestShowRedactsDefaultNamingUnreadableRelation(t *testing.T) {
	t.Parallel()

	const rows = `[{"position": 1, "column_name": "id", "default_value": "nextval('test_id_seq'::regclass)"}, ` +
		`{"position": 2, "column_name": "name", "default_value": "'dflt'::text"}, ` +
		`{"position": 3, "column_name": "note", "default_value": null}, ` +
		`{"position": 4, "column_name": "qty", "default_value": 0}]`
	const redactedRows = `[{"position": 1, "column_name": "id", "default_value": "redacted"}, ` +
		`{"position": 2, "column_name": "name", "default_value": "'dflt'::text"}, ` +
		`{"position": 3, "column_name": "note", "default_value": null}, ` +
		`{"position": 4, "column_name": "qty", "default_value": "redacted"}]`
	const accepted = `[ {"position": 2,  "column_name": "name", "default_value": "'dflt'::text"},` +
		`{"position": 3, "column_name": "note", "default_value": null} ]`

	cases := []struct {
		description string
		fields      []string
		rows        string
		want        string
		sameBytes   bool
	}{
		{"wildcard: sequence and numeric defaults redacted", []string{"*"}, rows, redactedRows, false},
		{"allowlist: sequence and numeric defaults redacted", []string{"qty", "note", "name", "id"}, rows, redactedRows, false},
		{
			"allowlist of the sequence column only: redacted",
			[]string{"id"}, rows,
			`[{"position": 1, "column_name": "id", "default_value": "redacted"}]`, false,
		},
		{"wildcard with accepted defaults only: the adapter bytes, unchanged", []string{"*"}, accepted, accepted, true},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			scanner := mockgen.NewMockScanner(ctrl)
			scanner.EXPECT().Err().Return(nil)
			scanner.EXPECT().Bytes().Return([]byte(tc.rows))
			executor := mockgen.NewMockQueryExecutor(ctrl)
			executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(scanner)

			rec := httptest.NewRecorder()
			NewTableHandler(executor, showPerms(ctrl, tc.fields, nil), mockDatabaseRegistry(ctrl)).
				Show(rec, showRequest(""))

			require.Equal(t, http.StatusOK, rec.Code)
			require.NotContains(t, rec.Body.String(), "test_id_seq")
			require.NotContains(t, rec.Body.String(), "nextval")
			require.JSONEq(t, tc.want, rec.Body.String())
			if tc.sameBytes {
				require.Equal(t, tc.rows, rec.Body.String())
			}
		})
	}
}

// A wildcard catalog answer that cannot be decoded keeps the 500 and is not
// disclosed, as the allowlist path already did.
func TestTableHandler_Show_WildcardUndecodableRowsAreNotDisclosed(t *testing.T) {
	t.Parallel()

	for _, body := range []string{`{"column_name":"api_key"}`, `[1]`} {
		ctrl := gomock.NewController(t)
		scanner := mockgen.NewMockScanner(ctrl)
		scanner.EXPECT().Err().Return(nil)
		scanner.EXPECT().Bytes().Return([]byte(body))
		executor := mockgen.NewMockQueryExecutor(ctrl)
		executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(scanner)

		rec := httptest.NewRecorder()
		NewTableHandler(executor, showPerms(ctrl, []string{"*"}, nil), mockDatabaseRegistry(ctrl)).
			Show(rec, showRequest(""))

		require.Equal(t, http.StatusInternalServerError, rec.Code, body)
		require.NotContains(t, rec.Body.String(), "api_key", body)
		ctrl.Finish()
	}
}

// Without a permitted field the request is refused before the catalog is
// queried: the executor has no expectations, so any call fails the test.
func TestTableHandler_Show_FieldACLRefuses(t *testing.T) {
	t.Parallel()

	cases := []struct {
		description string
		fields      []string
		err         error
		want        string
	}{
		{"no permitted field", []string{}, nil, errNoPermittedFields.Error()},
		{"permission lookup fails", nil, errors.New("acl down"), "acl down"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			rec := httptest.NewRecorder()
			NewTableHandler(mockgen.NewMockQueryExecutor(ctrl), showPerms(ctrl, tc.fields, tc.err), mockDatabaseRegistry(ctrl)).
				Show(rec, showRequest(""))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Equal(t, tc.want, decodeErrBody(t, rec))
		})
	}
}

// A catalog answer that cannot be filtered must not reach a restricted caller.
func TestTableHandler_Show_UndecodableRowsAreNotDisclosed(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`{"column_name":"api_key"}`))
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(scanner)

	rec := httptest.NewRecorder()
	NewTableHandler(executor, showPerms(ctrl, []string{"id"}, nil), mockDatabaseRegistry(ctrl)).
		Show(rec, showRequest(""))

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.NotContains(t, rec.Body.String(), "api_key")
}

// The ACL is asked for the signed-in user, without the query string: an adapter
// reads _select and _join from it, and neither means anything on /show.
func TestTableHandler_Show_ACLIgnoresQueryAndUsesCaller(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id"},{"column_name":"api_key"}]`))
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(scanner)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(strippedQuery{}, "prest-test", "public", "users", "read", "ada").
		Return([]string{"id"}, nil)

	req := showRequest("?_select=api_key&_join=inner:other:other.id:$eq:users.id")
	req = req.WithContext(context.WithValue(req.Context(), pctx.UserInfoKey, auth.User{Username: "ada"}))
	rec := httptest.NewRecorder()
	NewTableHandler(executor, perms, mockDatabaseRegistry(ctrl)).Show(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `[{"column_name":"id"}]`, rec.Body.String())
}

// In registry mode the request's own adapter decides, not the default one.
func TestTableHandler_Show_UsesRequestAdapterACL(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	a := newScopedAdapter(ctrl, true)
	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id"},{"column_name":"api_key"}]`))
	a.EXPECT().FieldsPermissions(gomock.Any(), "shop", "shop", "items", "read", "").Return([]string{"id"}, nil)
	a.EXPECT().ShowTableCtx(gomock.Any(), "shop", "items").Return(scanner)

	req := withAdapter(crudRequest(http.MethodGet, "/show/shop/shop/items", map[string]string{
		"database": "shop", "schema": "shop", "table": "items",
	}), a)
	rec := httptest.NewRecorder()
	// The default checker has no expectations: asking it fails the test.
	NewTableHandler(nil, mockgen.NewMockPermissionsChecker(ctrl), nil).Show(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `[{"column_name":"id"}]`, rec.Body.String())
}
