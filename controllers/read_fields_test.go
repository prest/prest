package controllers

import (
	"errors"
	"fmt"
	"github.com/prest/prest/v2/requestcolumns"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/internal/reqcols"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// listerBuilder is a request builder that also lists the columns a request
// references, as the Postgres, TimescaleDB and MySQL adapters do.
type listerBuilder struct {
	*mockgen.MockRequestQueryBuilder
	refs requestcolumns.RequestColumns
}

func (b listerBuilder) RequestColumns(*http.Request) (requestcolumns.RequestColumns, error) {
	return b.refs, nil
}

var _ adapters.RequestColumnsLister = listerBuilder{}

// aclPerms answers FieldsPermissions like an adapter would for one table:
// with _select=c it returns c when readable[c], nothing otherwise; without
// _select it returns all, the table's permitted list.
func aclPerms(ctrl *gomock.Controller, all []string, readable map[string]bool) *mockgen.MockPermissionsChecker {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "db", "public", "department", "read", "").
		DoAndReturn(func(r *http.Request, _, _, _, _, _ string) ([]string, error) {
			col := r.URL.Query().Get("_select")
			if col == "" {
				return all, nil
			}
			if readable[col] {
				return []string{col}, nil
			}
			return nil, nil
		}).AnyTimes()
	return perms
}

func refsHandler(ctrl *gomock.Controller, perms adapters.PermissionsChecker, refs requestcolumns.RequestColumns) *CRUDHandler {
	builder := listerBuilder{MockRequestQueryBuilder: mockgen.NewMockRequestQueryBuilder(ctrl), refs: refs}
	return NewCRUDHandler(Deps{Perms: perms, Builder: builder})
}

func departmentRequest(query string) *http.Request {
	return httptest.NewRequest(http.MethodGet, "/db/public/department"+query, nil)
}

// A builder without the lister keeps today's behaviour: no reference check.
func TestUnreadableColumn_NoLister(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	h := NewCRUDHandler(Deps{Perms: mockgen.NewMockPermissionsChecker(ctrl), Builder: mockgen.NewMockRequestQueryBuilder(ctrl)})
	col, err := h.unreadableColumn(departmentRequest("?ssn=$eq.1"), "db", "public", "department", "", nil)
	require.NoError(t, err)
	require.Empty(t, col)
}

// Every referenced column readable: the request goes through.
func TestUnreadableColumn_AllReadable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := aclPerms(ctrl, []string{"dept"}, map[string]bool{"dept": true, "employee.name": true})
	h := refsHandler(ctrl, perms, requestcolumns.RequestColumns{Columns: []string{"dept", "employee.name"}, JoinTables: []string{"employee"}})
	col, err := h.unreadableColumn(departmentRequest(""), "db", "public", "department", "", nil)
	require.NoError(t, err)
	require.Empty(t, col)
}

// The first unreadable reference is reported, the advisory's case.
func TestUnreadableColumn_FirstUnreadable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := aclPerms(ctrl, []string{"dept"}, map[string]bool{"dept": true})
	h := refsHandler(ctrl, perms, requestcolumns.RequestColumns{Columns: []string{"dept", "employee_secret.ssn"}, JoinTables: []string{"employee_secret"}})
	col, err := h.unreadableColumn(departmentRequest(""), "db", "public", "department", "", nil)
	require.NoError(t, err)
	require.Equal(t, "employee_secret.ssn", col)
}

// When the queried table grants "*", a bare name may resolve in SQL to a
// restricted joined table, so it must be readable there too.
func TestUnreadableColumn_BareNameWildcardJoin(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := aclPerms(ctrl, []string{"*"}, map[string]bool{"ssn": true})
	h := refsHandler(ctrl, perms, requestcolumns.RequestColumns{Columns: []string{"ssn"}, JoinTables: []string{"employee_secret"}})
	col, err := h.unreadableColumn(departmentRequest(""), "db", "public", "department", "", nil)
	require.NoError(t, err)
	require.Equal(t, "ssn", col)
}

// An explicit grant on the queried table resolves a bare name there: no
// joined-table lookup is needed.
func TestUnreadableColumn_BareNameExplicitAllow(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := aclPerms(ctrl, []string{"dept"}, map[string]bool{"dept": true})
	h := refsHandler(ctrl, perms, requestcolumns.RequestColumns{Columns: []string{"dept"}, JoinTables: []string{"employee_secret"}})
	col, err := h.unreadableColumn(departmentRequest(""), "db", "public", "department", "", nil)
	require.NoError(t, err)
	require.Empty(t, col)
}

// A permission lookup error is returned, not swallowed.
func TestUnreadableColumn_PermissionError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "db", "public", "department", "read", "").
		Return(nil, errors.New("acl down"))
	h := refsHandler(ctrl, perms, requestcolumns.RequestColumns{Columns: []string{"dept"}})
	_, err := h.unreadableColumn(departmentRequest(""), "db", "public", "department", "", nil)
	require.EqualError(t, err, "acl down")
}

// columnRequest asks about one column: only _join survives next to _select.
func TestColumnRequest_KeepsOnlyJoinAndSelect(t *testing.T) {
	t.Parallel()

	r := departmentRequest("?dept=$eq.x&_order=dept&_join=inner:a:b.c:$eq:a.c&_join=left:d:b.e:$eq:d.e&_select=x")
	q := columnRequest(r, "employee.name").URL.Query()
	require.Equal(t, "employee.name", q.Get("_select"))
	require.Equal(t, []string{"inner:a:b.c:$eq:a.c", "left:d:b.e:$eq:d.e"}, q["_join"])
	require.Len(t, q, 2)
	require.Equal(t, "dept=$eq.x&_order=dept&_join=inner:a:b.c:$eq:a.c&_join=left:d:b.e:$eq:d.e&_select=x", r.URL.RawQuery, "original untouched")

	require.Empty(t, columnRequest(r, "").URL.Query().Get("_select"))
}

// countRequest swaps _select for the ACL-filtered list and keeps the rest.
func TestCountRequest_ReplacesSelect(t *testing.T) {
	t.Parallel()

	r := departmentRequest("?_select=dept,employee_secret.ssn&_count=*&_groupby=dept")
	q := countRequest(r, []string{"department.dept"}).URL.Query()
	require.Equal(t, "department.dept", q.Get("_select"))
	require.Equal(t, "*", q.Get("_count"))
	require.Equal(t, "dept", q.Get("_groupby"))
	require.Equal(t, "dept,employee_secret.ssn", r.URL.Query().Get("_select"), "original untouched")
}

// Select rejects a reference to an unreadable column with 403 before any
// query runs (strict mocks: no executor call is expected).
func TestCRUDHandler_Select_UnreadableReferenceIs403(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "department", "read", "").
		DoAndReturn(func(r *http.Request, _, _, _, _, _ string) ([]string, error) {
			if r.URL.Query().Get("_select") == "employee_secret.ssn" {
				return nil, nil
			}
			return []string{"department.dept"}, nil
		}).AnyTimes()
	builder := listerBuilder{
		MockRequestQueryBuilder: mockgen.NewMockRequestQueryBuilder(ctrl),
		refs:                    requestcolumns.RequestColumns{Columns: []string{"dept", "employee_secret.ssn"}, JoinTables: []string{"employee_secret"}},
	}
	h := NewCRUDHandler(Deps{Perms: perms, Builder: builder, SQL: mockgen.NewMockSQLBuilder(ctrl), Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl)})

	req := crudRequest(http.MethodGet, "/prest-test/public/department?_select=dept,employee_secret.ssn&_count=*&_groupby=dept,employee_secret.ssn", map[string]string{
		"database": "prest-test", "schema": "public", "table": "department",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)

	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), `column \"employee_secret.ssn\" is not readable on this table`)
}

// selectParam matches a request whose _select query parameter is want.
type selectParam string

func (m selectParam) Matches(x any) bool {
	r, ok := x.(*http.Request)
	return ok && r.URL.Query().Get("_select") == string(m)
}

func (m selectParam) String() string { return "request with _select=" + string(m) }

// selectCountMocks wires a Select whose count query is built from the request
// CountByRequest receives; want is the _select that request must carry.
func selectCountMocks(t *testing.T, ctrl *gomock.Controller, url, wantSelect string) *httptest.ResponseRecorder {
	t.Helper()
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "department", "read", "").Return([]string{"department.dept"}, nil)

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"department.dept"}).Return(`"department"."dept"`, nil)
	sqlBuilder.EXPECT().SelectSQL(gomock.Any(), "prest-test", "public", "department").Return(`SELECT 1`).Times(2)

	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil)
	builder.EXPECT().CountByRequest(selectParam(wantSelect)).Return(`SELECT COUNT(*) FROM`, nil)
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil)
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil)
	builder.EXPECT().GroupByClause(gomock.Any()).Return("")
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil)
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"count":2}]`))
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)

	h := NewCRUDHandler(Deps{Perms: perms, SQL: sqlBuilder, Builder: builder, Executor: executor, DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodGet, url, map[string]string{"database": "prest-test", "schema": "public", "table": "department"})
	rec := httptest.NewRecorder()
	h.Select(rec, req)
	return rec
}

// _count builds its projection from the ACL-filtered columns, never from the
// raw _select (GHSA-48r9-g6f9-x3gm).
func TestCRUDHandler_Select_CountUsesPermittedColumns(t *testing.T) {
	t.Parallel()

	rec := selectCountMocks(t, gomock.NewController(t),
		"/prest-test/public/department?_select=dept,employee_secret.ssn&_count=*", "department.dept")
	require.Equal(t, http.StatusOK, rec.Code)
}

// Without _select, CountByRequest sees the request unchanged (COUNT only).
func TestCRUDHandler_Select_CountWithoutSelectUnchanged(t *testing.T) {
	t.Parallel()

	rec := selectCountMocks(t, gomock.NewController(t), "/prest-test/public/department?_count=*", "")
	require.Equal(t, http.StatusOK, rec.Code)
}

// With restrict = true a join reports the queried table's "*" as
// "department.*", so the bare-name rule must recognise that form too.
func TestUnreadableColumn_QualifiedWildcardJoin(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := aclPerms(ctrl, []string{"department.*", "employee.id"}, map[string]bool{"data": true, "id": true, "employee.id": true})
	for col, want := range map[string]string{"data": "data", "id": ""} {
		h := refsHandler(ctrl, perms, requestcolumns.RequestColumns{Columns: []string{col}, JoinTables: []string{"employee"}})
		got, err := h.unreadableColumn(departmentRequest(""), "db", "public", "department", "", nil)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

// A reference that is not an identifier cannot be checked by name: it passes
// only when the caller reads every column, and the builder then rejects it.
func TestUnreadableColumn_Unparseable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		all  []string
		want string
	}{
		{"unrestricted", []string{"*"}, ""},
		{"field list", []string{"id"}, "id,bad-col"},
		{"wildcard table in a join", []string{"department.*", "employee.id"}, "id,bad-col"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			perms := aclPerms(ctrl, tc.all, map[string]bool{"id,bad-col": true})
			h := refsHandler(ctrl, perms, requestcolumns.RequestColumns{Columns: []string{"id,bad-col"}})
			got, err := h.unreadableColumn(departmentRequest(""), "db", "public", "department", "", nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// An aggregate kept in the select list has its column checked, with or without
// a lister on the builder.
func TestUnreadableColumn_SelectedAggregate(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := aclPerms(ctrl, []string{"name"}, map[string]bool{"name": true})
	for _, h := range []*CRUDHandler{
		refsHandler(ctrl, perms, requestcolumns.RequestColumns{}),
		NewCRUDHandler(Deps{Perms: perms, Builder: mockgen.NewMockRequestQueryBuilder(ctrl)}),
	} {
		got, err := h.unreadableColumn(departmentRequest(""), "db", "public", "department", "", []string{"name", `max:ssn:x:"name"`})
		require.NoError(t, err)
		require.Equal(t, "ssn", got)

		got, err = h.unreadableColumn(departmentRequest(""), "db", "public", "department", "", []string{`MAX("name") AS "m"`})
		require.NoError(t, err)
		require.Empty(t, got)
	}
}

// A join target must be readable the way a direct GET of it would be: the
// table needs the read permission and at least one readable column.
func TestUnreadableJoin(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		refs   requestcolumns.RequestColumns
		schema string // schema the lookup must use
		table  string
		read   bool
		fields []string
		want   string
	}{
		{"readable", requestcolumns.RequestColumns{JoinTargets: []requestcolumns.JoinTarget{{Table: "employee"}}}, "public", "employee", true, []string{"id"}, ""},
		{"no read permission", requestcolumns.RequestColumns{JoinTargets: []requestcolumns.JoinTarget{{Table: "secret"}}}, "public", "secret", false, nil, "secret"},
		{"named schema", requestcolumns.RequestColumns{JoinTargets: []requestcolumns.JoinTarget{{Schema: "other", Table: "secret"}}}, "other", "secret", false, nil, "secret"},
		{"read permission without columns", requestcolumns.RequestColumns{JoinTargets: []requestcolumns.JoinTarget{{Table: "bare"}}}, "public", "bare", true, nil, "bare"},
		{"lister that fills only JoinTables", requestcolumns.RequestColumns{JoinTables: []string{"secret"}}, "public", "secret", false, nil, "secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			perms := mockgen.NewMockPermissionsChecker(ctrl)
			perms.EXPECT().TablePermissions("db", tc.schema, tc.table, "read", "ana").Return(tc.read)
			if tc.read {
				perms.EXPECT().FieldsPermissions(gomock.Any(), "db", tc.schema, tc.table, "read", "ana").
					DoAndReturn(func(r *http.Request, _, _, _, _, _ string) ([]string, error) {
						require.Empty(t, r.URL.RawQuery, "a plain read: _join would collide with the target itself")
						return tc.fields, nil
					})
			}
			got, err := refsHandler(ctrl, perms, tc.refs).unreadableJoin(departmentRequest("?_join=x"), "db", "public", "ana")
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	// No lister and no join: nothing to check.
	ctrl := gomock.NewController(t)
	h := NewCRUDHandler(Deps{Perms: mockgen.NewMockPermissionsChecker(ctrl), Builder: mockgen.NewMockRequestQueryBuilder(ctrl)})
	got, err := h.unreadableJoin(departmentRequest(""), "db", "public", "ana")
	require.NoError(t, err)
	require.Empty(t, got)
}

// A permission lookup error on a join target is returned, not swallowed.
func TestUnreadableJoin_PermissionError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("db", "public", "employee", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "db", "public", "employee", "read", "").Return(nil, errors.New("acl down"))
	h := refsHandler(ctrl, perms, requestcolumns.RequestColumns{JoinTargets: []requestcolumns.JoinTarget{{Table: "employee"}}})
	_, err := h.unreadableJoin(departmentRequest(""), "db", "public", "")
	require.EqualError(t, err, "acl down")
}

// selectForbidden runs Select with strict mocks, so any SQL built or run fails
// the test, and returns the response.
func selectForbidden(t *testing.T, query string, cols []string, refs requestcolumns.RequestColumns) *httptest.ResponseRecorder {
	t.Helper()

	ctrl := gomock.NewController(t)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "department", "read", "").
		DoAndReturn(func(r *http.Request, _, _, _, _, _ string) ([]string, error) {
			if r.URL.Query().Get("_select") == "ssn" {
				return nil, nil
			}
			return cols, nil
		}).AnyTimes()
	perms.EXPECT().TablePermissions("prest-test", "public", "employee_secret", "read", "").Return(false).AnyTimes()
	builder := listerBuilder{MockRequestQueryBuilder: mockgen.NewMockRequestQueryBuilder(ctrl), refs: refs}
	h := NewCRUDHandler(Deps{Perms: perms, Builder: builder, SQL: mockgen.NewMockSQLBuilder(ctrl), Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl)})
	req := crudRequest(http.MethodGet, "/prest-test/public/department"+query, map[string]string{
		"database": "prest-test", "schema": "public", "table": "department",
	})
	rec := httptest.NewRecorder()
	h.Select(rec, req)
	return rec
}

// Select refuses a join to an unreadable table with 403 before any query runs.
func TestCRUDHandler_Select_UnreadableJoinIs403(t *testing.T) {
	t.Parallel()

	rec := selectForbidden(t, "?_count=*", []string{"department.dept"},
		requestcolumns.RequestColumns{Columns: []string{"department.dept"}, JoinTargets: []requestcolumns.JoinTarget{{Table: "employee_secret"}}})
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), `table \"employee_secret\" is not readable`)
}

// Select refuses an aggregate over an unreadable column with 403.
func TestCRUDHandler_Select_UnreadableAggregateIs403(t *testing.T) {
	t.Parallel()

	rec := selectForbidden(t, "", []string{`max:ssn:x:"dept"`}, requestcolumns.RequestColumns{})
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), `column \"ssn\" is not readable on this table`)
}

// writeACL is the field ACL of one caller on the employee table: the columns
// each operation's rule lists, and whether the caller may read the table.
type writeACL struct {
	canRead             bool
	read, write, delete []string
}

// perms answers like an adapter: with _select=c it returns c when the list
// permits it, without _select the list itself. employee_badge is readable in
// full, employee_secret is not readable at all.
func (acl writeACL) perms(ctrl *gomock.Controller) *mockgen.MockPermissionsChecker {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", gomock.Any(), "read", "").
		DoAndReturn(func(_, _, table, _, _ string) bool {
			return table == "employee_badge" || table == "employee" && acl.canRead
		}).AnyTimes()
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", gomock.Any(), gomock.Any(), "").
		DoAndReturn(func(r *http.Request, _, _, table, op, _ string) ([]string, error) {
			allowed := map[string][]string{"read": acl.read, "write": acl.write, "delete": acl.delete}[op]
			if table == "employee_badge" {
				allowed = []string{"*"}
			}
			col := r.URL.Query().Get("_select")
			if col == "" {
				return allowed, nil
			}
			if containsString(allowed, "*") || containsString(allowed, col) {
				return []string{col}, nil
			}
			return nil, nil
		}).AnyTimes()
	return perms
}

// writeFilterResponses runs the request through Update (PUT and PATCH) and
// Delete. With runs unset the mocks expect no builder or executor call, so a
// refused request that still builds or runs SQL fails the test.
func writeFilterResponses(t *testing.T, acl writeACL, refs requestcolumns.RequestColumns, runs bool, check func(t *testing.T, rec *httptest.ResponseRecorder)) {
	t.Helper()

	vars := map[string]string{"database": "prest-test", "schema": "public", "table": "employee"}
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)

			builder := mockgen.NewMockRequestQueryBuilder(ctrl)
			sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
			executor := mockgen.NewMockQueryExecutor(ctrl)
			if runs {
				scanner := mockgen.NewMockScanner(ctrl)
				scanner.EXPECT().Err().Return(nil)
				scanner.EXPECT().Bytes().Return([]byte(`{"rows_affected":1}`))
				builder.EXPECT().WhereByRequest(gomock.Any(), gomock.Any()).Return("x=$1", []interface{}{1}, nil)
				builder.EXPECT().ReturningByRequest(gomock.Any()).Return("", nil)
				if method == http.MethodDelete {
					sqlBuilder.EXPECT().DeleteSQL(gomock.Any(), gomock.Any(), gomock.Any()).Return("DELETE FROM employee")
					executor.EXPECT().DeleteCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)
				} else {
					builder.EXPECT().SetByRequest(gomock.Any(), 1).Return("name=$1", []interface{}{"x"}, nil)
					sqlBuilder.EXPECT().UpdateSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("UPDATE employee SET name=$1")
					executor.EXPECT().UpdateCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)
				}
			}

			h := NewCRUDHandler(Deps{
				Perms: acl.perms(ctrl), Builder: listerBuilder{MockRequestQueryBuilder: builder, refs: refs},
				SQL: sqlBuilder, Executor: executor, DB: mockDatabaseRegistry(ctrl),
			})
			req := crudRequestBody(method, "/prest-test/public/employee?x=1", `{"name":"x"}`, vars)
			rec := httptest.NewRecorder()
			if method == http.MethodDelete {
				h.Delete(rec, req)
			} else {
				h.Update(rec, req)
			}
			check(t, rec)
		})
	}
}

// A write whose filter or join names something the caller cannot read answers
// 403 before any SQL is built: rows_affected would otherwise tell whether the
// hidden value matched (GHSA-85q4-xhmq-ghr6).
func TestCRUDHandler_Write_UnreadableReferenceIs403(t *testing.T) {
	t.Parallel()

	idName := []string{"id", "name"}
	secretJoin := []requestcolumns.JoinTarget{{Table: "employee_secret"}}
	testCases := []struct {
		description string
		acl         writeACL
		refs        requestcolumns.RequestColumns
		want        string
	}{
		{
			"filter outside the read allowlist",
			writeACL{canRead: true, read: idName, write: idName, delete: idName},
			requestcolumns.RequestColumns{Columns: []string{"id", "role"}}, `column \"role\" is not readable`,
		},
		{
			"filter writable but not readable",
			writeACL{canRead: true, read: idName, write: []string{"*"}, delete: []string{"*"}},
			requestcolumns.RequestColumns{Columns: []string{"role"}}, `column \"role\" is not readable`,
		},
		{
			"filter key that is not an identifier",
			writeACL{canRead: true, read: idName, write: idName, delete: idName},
			requestcolumns.RequestColumns{Columns: []string{"role "}}, `column \"role \" is not readable`,
		},
		{
			"column of a joined table",
			writeACL{canRead: true, read: idName, write: idName, delete: idName},
			requestcolumns.RequestColumns{Columns: []string{"employee_secret.ssn"}, JoinTables: []string{"employee_secret"}, JoinTargets: secretJoin},
			`column \"employee_secret.ssn\" is not readable`,
		},
		{
			"join to an unreadable table, caller reads the queried one",
			writeACL{canRead: true, read: idName, write: idName, delete: idName},
			requestcolumns.RequestColumns{Columns: []string{"id"}, JoinTargets: secretJoin}, `table \"employee_secret\" is not readable`,
		},
		{
			"join to an unreadable table without read permission",
			writeACL{},
			requestcolumns.RequestColumns{Columns: []string{"id"}, JoinTargets: secretJoin}, `column \"id\" is not readable`,
		},
		{
			"no read permission: filter outside the operation's allowlist",
			writeACL{write: idName, delete: idName},
			requestcolumns.RequestColumns{Columns: []string{"id", "role"}}, `not readable`,
		},
		{
			"no read permission: write allowlist does not make a filter readable",
			writeACL{write: idName, delete: idName},
			requestcolumns.RequestColumns{Columns: []string{"name"}}, `column \"name\" is not readable`,
		},
		{
			"no read permission: wildcard write allowlist does not make a filter readable",
			writeACL{write: []string{"*"}, delete: []string{"*"}},
			requestcolumns.RequestColumns{Columns: []string{"role"}}, `column \"role\" is not readable`,
		},
		{
			"no read permission: unrestricted write does not make a filter readable",
			writeACL{read: []string{"*"}},
			requestcolumns.RequestColumns{Columns: []string{"role"}}, `column \"role\" is not readable`,
		},
		{
			"read permission that lists no fields makes no filter readable",
			writeACL{canRead: true},
			requestcolumns.RequestColumns{Columns: []string{"role"}}, `column \"role\" is not readable`,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			writeFilterResponses(t, tc.acl, tc.refs, false, func(t *testing.T, rec *httptest.ResponseRecorder) {
				require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), tc.want)
			})
		})
	}
}

// Writes filtered by what the caller may read still run.
func TestCRUDHandler_Write_PermittedReferenceRuns(t *testing.T) {
	t.Parallel()

	idName := []string{"id", "name"}
	role := requestcolumns.RequestColumns{Columns: []string{"role"}}
	testCases := []struct {
		description string
		acl         writeACL
		refs        requestcolumns.RequestColumns
	}{
		{"readable column", writeACL{canRead: true, read: idName, write: idName, delete: idName}, requestcolumns.RequestColumns{Columns: []string{"id", "name"}}},
		{"every column readable", writeACL{canRead: true, read: []string{"*"}, write: []string{"*"}, delete: []string{"*"}}, role},
		{"join to a readable table", writeACL{canRead: true, read: []string{"*"}, write: []string{"*"}, delete: []string{"*"}},
			requestcolumns.RequestColumns{Columns: []string{"id"}, JoinTables: []string{"employee_badge"}, JoinTargets: []requestcolumns.JoinTarget{{Table: "employee_badge"}}}},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			writeFilterResponses(t, tc.acl, tc.refs, true, func(t *testing.T, rec *httptest.ResponseRecorder) {
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			})
		})
	}
}

// An adapter that builds a WHERE clause without listing referenced columns
// cannot prove that a write-only caller is filtering on readable data.
func TestCRUDHandler_Write_UnlistedFilterIs403(t *testing.T) {
	t.Parallel()

	vars := map[string]string{"database": "prest-test", "schema": "public", "table": "employee"}
	for _, withLister := range []bool{false, true} {
		for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
			t.Run(fmt.Sprintf("lister=%t %s", withLister, method), func(t *testing.T) {
				t.Parallel()
				ctrl := gomock.NewController(t)
				builder := mockgen.NewMockRequestQueryBuilder(ctrl)
				sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
				builder.EXPECT().WhereByRequest(gomock.Any(), gomock.Any()).
					Return("role=$1", []interface{}{"secret"}, nil)
				if method != http.MethodDelete {
					builder.EXPECT().SetByRequest(gomock.Any(), 1).
						Return("name=$1", []interface{}{"x"}, nil)
					sqlBuilder.EXPECT().UpdateSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
						Return("UPDATE employee SET name=$1")
				}
				var queryBuilder adapters.RequestQueryBuilder = builder
				if withLister {
					queryBuilder = listerBuilder{MockRequestQueryBuilder: builder}
				}
				h := NewCRUDHandler(Deps{
					Perms: writeACL{}.perms(ctrl), Builder: queryBuilder, SQL: sqlBuilder,
					Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl),
				})
				req := crudRequestBody(method, "/prest-test/public/employee?role=$eq.secret", `{"name":"x"}`, vars)
				rec := httptest.NewRecorder()
				if method == http.MethodDelete {
					h.Delete(rec, req)
				} else {
					h.Update(rec, req)
				}
				require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), "filter columns could not be checked")
			})
		}
	}
}

func TestRejectUncheckedWriteFilter_FullReadGrant(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	h := NewCRUDHandler(Deps{
		Perms:   writeACL{canRead: true, read: []string{"*"}}.perms(ctrl),
		Builder: mockgen.NewMockRequestQueryBuilder(ctrl),
	})
	rec := httptest.NewRecorder()
	req := crudRequestBody(http.MethodDelete, "/prest-test/public/employee?role=$eq.x", "", nil)
	require.False(t, h.rejectUncheckedWriteFilter(rec, req, "prest-test", "public", "employee", "role=$1"))
}

// A permission lookup that fails refuses the write instead of letting an
// unchecked filter through.
func TestRejectUnreadableFilter_PermissionError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions(gomock.Any(), gomock.Any(), gomock.Any(), "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "").
		Return(nil, errors.New("lookup failed"))
	h := refsHandler(ctrl, perms, requestcolumns.RequestColumns{Columns: []string{"role"}})
	rec := httptest.NewRecorder()

	require.True(t, h.rejectUnreadableFilter(rec, departmentRequest("?role=1"), "db", "public", "department"))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "lookup failed")
}

// scopedJoinHandler is a handler whose database serves only its own schema, as
// a MySQL alias does, with strict permission mocks.
func scopedJoinHandler(ctrl *gomock.Controller, perms adapters.PermissionsChecker, refs requestcolumns.RequestColumns) *CRUDHandler {
	a := newScopedAdapter(ctrl, false)
	a.onlyDB = true
	builder := listerBuilder{MockRequestQueryBuilder: mockgen.NewMockRequestQueryBuilder(ctrl), refs: refs}
	return NewCRUDHandler(Deps{DB: a, Perms: perms, Builder: builder})
}

// With a scoper, a join target must stay in the routed database: a foreign
// qualifier is refused before any permission lookup, wherever it sits in the
// list and however it is spelled.
func TestUnreadableJoin_RefusesForeignTarget(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		targets []requestcolumns.JoinTarget
		want    string
	}{
		{"other schema", []requestcolumns.JoinTarget{{Schema: "other", Table: "tags"}}, "tags"},
		{"three-part name", []requestcolumns.JoinTarget{{Table: "shop.other.tags"}}, "shop.other.tags"},
		{"dotted table naming another database", []requestcolumns.JoinTarget{{Table: "other.tags"}}, "other.tags"},
		{"case variant of the routed database", []requestcolumns.JoinTarget{{Schema: "SHOP", Table: "items"}}, "items"},
		{"foreign target after an allowed one", []requestcolumns.JoinTarget{{Table: "items"}, {Schema: "other", Table: "tags"}}, "tags"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			perms := mockgen.NewMockPermissionsChecker(ctrl)
			// The allowed first target is the only one looked up.
			perms.EXPECT().TablePermissions("shop", "shop", "items", "read", "ana").Return(true).MaxTimes(1)
			perms.EXPECT().FieldsPermissions(gomock.Any(), "shop", "shop", "items", "read", "ana").Return([]string{"id"}, nil).MaxTimes(1)
			h := scopedJoinHandler(ctrl, perms, requestcolumns.RequestColumns{JoinTargets: tc.targets})
			got, err := h.unreadableJoin(departmentRequest("?_join=x"), "shop", "shop", "ana")
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// With a scoper, an unqualified target and one qualified with the routed
// database still reach the permission lookup, which decides.
func TestUnreadableJoin_ScopedTargetReachesACL(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		target requestcolumns.JoinTarget
		table  string
	}{
		{"unqualified", requestcolumns.JoinTarget{Table: "items"}, "items"},
		{"qualified with the routed database", requestcolumns.JoinTarget{Schema: "shop", Table: "items"}, "items"},
		{"dotted table in the routed database", requestcolumns.JoinTarget{Table: "shop.items"}, "shop.items"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			perms := mockgen.NewMockPermissionsChecker(ctrl)
			perms.EXPECT().TablePermissions("shop", "shop", tc.table, "read", "ana").Return(false)
			h := scopedJoinHandler(ctrl, perms, requestcolumns.RequestColumns{JoinTargets: []requestcolumns.JoinTarget{tc.target}})
			got, err := h.unreadableJoin(departmentRequest("?_join=x"), "shop", "shop", "ana")
			require.NoError(t, err)
			require.Equal(t, tc.table, got, "refused by the permission check, not the scope check")
		})
	}
}

// Without a scoper, schema-qualified and three-part targets reach the
// permission lookup as before.
func TestUnreadableJoin_NoScoperLeavesTargetsToACL(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		target requestcolumns.JoinTarget
		schema string
		table  string
	}{
		{"readable in a named schema", requestcolumns.JoinTarget{Schema: "other", Table: "tags"}, "other", "tags"},
		{"three-part name", requestcolumns.JoinTarget{Table: "a.b.c"}, "public", "a.b.c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			perms := mockgen.NewMockPermissionsChecker(ctrl)
			perms.EXPECT().TablePermissions("db", tc.schema, tc.table, "read", "ana").Return(true)
			perms.EXPECT().FieldsPermissions(gomock.Any(), "db", tc.schema, tc.table, "read", "ana").Return([]string{"id"}, nil)
			h := NewCRUDHandler(Deps{DB: mockDatabaseRegistry(ctrl), Perms: perms,
				Builder: listerBuilder{MockRequestQueryBuilder: mockgen.NewMockRequestQueryBuilder(ctrl), refs: requestcolumns.RequestColumns{JoinTargets: []requestcolumns.JoinTarget{tc.target}}}})
			got, err := h.unreadableJoin(departmentRequest("?_join=x"), "db", "public", "ana")
			require.NoError(t, err)
			require.Empty(t, got)
		})
	}
}

// groupByRefs builds the refs a Postgres-style adapter would list, from the
// real parser output for the request's query string.
func groupByRefs(t *testing.T, groupBy string) (*http.Request, requestcolumns.RequestColumns) {
	t.Helper()
	req := departmentRequest("?" + url.Values{"_groupby": {groupBy}}.Encode())
	return req, requestcolumns.RequestColumns{Columns: reqcols.Extract(req.URL.Query())}
}

// GHSA-p3g9-5vc2-f2f9: both _groupby variants reach the handler as refs that
// are not readable, so Select answers 403 naming the column, before any query
// (strict mocks: no SQL builder or executor call is expected).
func TestCRUDHandler_Select_GroupByAdvisoryVariantsAre403(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		groupBy string
		named   string
	}{
		{
			"variant 1: odd quotes hide a predicate on ssn",
			`coalesce('a),coalesce(' IS NOT NULL AND id BETWEEN 1 AND 2 AND ssn BETWEEN '123' AND '124')`,
			`coalesce('a)`,
		},
		{"variant 2: numeric literal after the column", `abs(salary-1)`, `salary`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			perms := aclPerms2(ctrl, "prest-test", []string{"id", "name"})
			req0, refs := groupByRefs(t, tc.groupBy)
			builder := listerBuilder{MockRequestQueryBuilder: mockgen.NewMockRequestQueryBuilder(ctrl), refs: refs}
			h := NewCRUDHandler(Deps{Perms: perms, Builder: builder, SQL: mockgen.NewMockSQLBuilder(ctrl), Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl)})

			req := crudRequest(http.MethodGet, "/prest-test/public/department?"+req0.URL.RawQuery, map[string]string{
				"database": "prest-test", "schema": "public", "table": "department",
			})
			rec := httptest.NewRecorder()
			h.Select(rec, req)

			require.Equal(t, http.StatusForbidden, rec.Code)
			require.Contains(t, rec.Body.String(), tc.named)
			require.Contains(t, rec.Body.String(), "is not readable on this table")
		})
	}
}

// aclPerms2 answers FieldsPermissions for table department in database db:
// with _select=c it returns c only when c is in readable, otherwise nothing;
// without _select it returns readable.
func aclPerms2(ctrl *gomock.Controller, db string, readable []string) *mockgen.MockPermissionsChecker {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), db, "public", "department", "read", "").
		DoAndReturn(func(r *http.Request, _, _, _, _, _ string) ([]string, error) {
			col := r.URL.Query().Get("_select")
			if col == "" {
				return readable, nil
			}
			if slices.Contains(readable, col) {
				return []string{col}, nil
			}
			return nil, nil
		}).AnyTimes()
	return perms
}

// Permitted functions over readable columns are not refused: the check returns
// "" and no error.
func TestUnreadableColumn_GroupByPermittedFunctions(t *testing.T) {
	t.Parallel()

	for _, groupBy := range []string{"abs(id-1)", "lower(name)"} {
		t.Run(groupBy, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			req, refs := groupByRefs(t, groupBy)
			h := refsHandler(ctrl, aclPerms2(ctrl, "db", []string{"id", "name"}), refs)
			col, err := h.unreadableColumn(req, "db", "public", "department", "", nil)
			require.NoError(t, err)
			require.Empty(t, col)
		})
	}
}
