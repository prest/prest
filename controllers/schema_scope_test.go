package controllers

import (
	"context"
	"github.com/prest/prest/v2/registry"
	"github.com/prest/prest/v2/requestcolumns"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prest/prest/v2/access"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// scopedAdapter is a registry adapter pinned to schemas it allows, like a
// MySQL alias that serves only its own physical database as {schema}.
type scopedAdapter struct {
	*mockgen.MockAdapter
	allow bool
	// onlyDB, when set, allows a schema only when database == schema.
	onlyDB bool
	seen   *[]string
}

func (a scopedAdapter) AllowsDatabaseSchema(database, schema string) bool {
	if a.seen != nil {
		*a.seen = append(*a.seen, database)
	}
	if a.onlyDB {
		return database == schema
	}
	return a.allow
}

var _ adapters.DatabaseSchemaScoper = scopedAdapter{}

func newScopedAdapter(ctrl *gomock.Controller, allow bool) scopedAdapter {
	a := scopedAdapter{MockAdapter: mockgen.NewMockAdapter(ctrl), allow: allow}
	a.EXPECT().IsRegistered(gomock.Any()).Return(true).AnyTimes()
	a.EXPECT().GetDatabase().Return("shop").AnyTimes()
	return a
}

func withAdapter(req *http.Request, a adapters.Adapter) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), pctx.AdapterKey, a))
}

// validateSchema hands the request's {database} to AllowsDatabaseSchema.
func TestValidateSchema_PassesDatabase(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	var seen []string
	a := newScopedAdapter(ctrl, false)
	a.onlyDB, a.seen = true, &seen
	req := withAdapter(httptest.NewRequest(http.MethodGet, "/", nil), a)

	require.NoError(t, validateSchema(req, "shop", "shop"))
	require.ErrorIs(t, validateSchema(req, "shop", "other"), errSchemaNotInDatabase)
	require.Equal(t, []string{"shop", "shop"}, seen)
}

func TestMCPHandler_ValidateToolTarget_PassesDatabase(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	a := newScopedAdapter(ctrl, false)
	a.onlyDB = true
	registry := registry.NewRegistry()
	require.NoError(t, registry.Register("shop", a))
	h := NewMCPHandler(Deps{AdapterRegistry: registry, DB: mockDatabaseRegistry(ctrl), PGDatabase: "shop"})

	require.NoError(t, h.validateToolTarget("shop", "shop", "items"))
	require.Error(t, h.validateToolTarget("shop", "other", "items"))
}

func TestValidateSchema(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	// No adapter on the request: nothing to scope.
	require.NoError(t, validateSchema(req, "", "other"))
	// A plain adapter (Postgres) does not scope schemas.
	require.NoError(t, validateSchema(withAdapter(req, mockgen.NewMockAdapter(ctrl)), "", "other"))
	require.NoError(t, validateSchema(withAdapter(req, newScopedAdapter(ctrl, true)), "", "shop"))
	require.ErrorIs(t, validateSchema(withAdapter(req, newScopedAdapter(ctrl, false)), "", "other"), errSchemaNotInDatabase)
}

// A MySQL alias must not reach another physical database through {schema}:
// every table route answers 404 before any SQL is built or run.
func TestHandlers_RejectSchemaOutsideAlias(t *testing.T) {
	t.Parallel()

	vars := map[string]string{"database": "shop", "schema": "billing", "table": "invoices"}
	cases := []struct {
		name string
		call func(*gomock.Controller, http.ResponseWriter, *http.Request)
	}{
		{"select", func(c *gomock.Controller, w http.ResponseWriter, r *http.Request) {
			NewCRUDHandler(Deps{}).Select(w, r)
		}},
		{"insert", func(c *gomock.Controller, w http.ResponseWriter, r *http.Request) {
			NewCRUDHandler(Deps{}).Insert(w, r)
		}},
		{"batch insert", func(c *gomock.Controller, w http.ResponseWriter, r *http.Request) {
			NewCRUDHandler(Deps{}).BatchInsert(w, r)
		}},
		{"update", func(c *gomock.Controller, w http.ResponseWriter, r *http.Request) {
			NewCRUDHandler(Deps{}).Update(w, r)
		}},
		{"delete", func(c *gomock.Controller, w http.ResponseWriter, r *http.Request) {
			NewCRUDHandler(Deps{}).Delete(w, r)
		}},
		{"table show", func(c *gomock.Controller, w http.ResponseWriter, r *http.Request) {
			NewTableHandler(nil, nil, nil).Show(w, r)
		}},
		{"list tables by schema", func(c *gomock.Controller, w http.ResponseWriter, r *http.Request) {
			NewCatalogHandler(Deps{}).ListTablesByDatabaseAndSchema(w, r)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			// The scoped adapter has no other expectations: any SQL call fails the test.
			req := withAdapter(crudRequest(http.MethodGet, "/shop/billing/invoices", vars), newScopedAdapter(ctrl, false))
			rec := httptest.NewRecorder()
			tc.call(ctrl, rec, req)

			require.Equal(t, http.StatusNotFound, rec.Code)
			require.Contains(t, rec.Body.String(), errSchemaNotInDatabase.Error())
		})
	}
}

// When the alias serves the requested schema the handler proceeds as usual.
func TestTableHandler_Show_AllowedSchemaProceeds(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	a := newScopedAdapter(ctrl, true)
	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id"}]`))
	a.EXPECT().FieldsPermissions(gomock.Any(), "shop", "shop", "items", "read", "").Return([]string{"*"}, nil)
	a.EXPECT().ShowTableCtx(gomock.Any(), "shop", "items").Return(scanner)

	req := withAdapter(crudRequest(http.MethodGet, "/shop/shop/items", map[string]string{
		"database": "shop", "schema": "shop", "table": "items",
	}), a)
	rec := httptest.NewRecorder()
	NewTableHandler(nil, nil, nil).Show(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "column_name")
}

// MCP tools address databases through the registry, not request context; the
// alias's adapter still decides which schemas it serves.
func TestMCPHandler_RejectsSchemaOutsideAlias(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	registry := registry.NewRegistry()
	require.NoError(t, registry.Register("shop", newScopedAdapter(ctrl, false)))
	h := NewMCPHandler(Deps{AdapterRegistry: registry, Dialect: pgDialect{}, DB: mockDatabaseRegistry(ctrl), PGDatabase: "shop"})
	req := httptest.NewRequest(http.MethodGet, "/_mcp", nil)

	_, err := h.selectTable(req, mcpSelectArgs{Database: "shop", Schema: "billing", Table: "invoices"})
	require.ErrorIs(t, err, errSchemaNotInDatabase)

	_, err = h.describeTable(req, mcpDescribeArgs{Database: "shop", Schema: "billing", Table: "invoices"})
	require.ErrorIs(t, err, errSchemaNotInDatabase)
}

func TestMCPHandler_ValidateToolTarget_AllowedSchema(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	registry := registry.NewRegistry()
	require.NoError(t, registry.Register("shop", newScopedAdapter(ctrl, true)))
	h := NewMCPHandler(Deps{AdapterRegistry: registry, DB: mockDatabaseRegistry(ctrl), PGDatabase: "shop"})

	require.NoError(t, h.validateToolTarget("shop", "shop", "items"))
}

func TestRegistryAliases(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	require.Nil(t, registryAliases(nil, ""))
	require.Equal(t, []string{"only"}, registryAliases(nil, "only"))
	require.Nil(t, registryAliases(nil, ""))

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().Aliases().Return([]string{"a", "b", "a"})
	require.Equal(t, []string{"a", "b"}, registryAliases(db, "a"))

	empty := mockgen.NewMockDatabaseRegistry(ctrl)
	empty.EXPECT().Aliases().Return(nil)
	require.Equal(t, []string{"fallback"}, registryAliases(empty, "fallback"))

	// Nil registry and empty default: nothing to list.
	require.Nil(t, registryAliases(nil, ""))
}

func TestPhysicalName(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	require.Equal(t, "alias", physicalName(nil, "alias"))
	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().PhysicalName("alias").Return("real_db")
	require.Equal(t, "real_db", physicalName(db, "alias"))
}

// legacyScopedAdapter implements only the one-argument SchemaScoper, as an
// adapter written before DatabaseSchemaScoper existed.
type legacyScopedAdapter struct {
	*mockgen.MockAdapter
	allow bool
}

func (a legacyScopedAdapter) AllowsSchema(string) bool { return a.allow }

var _ adapters.SchemaScoper = legacyScopedAdapter{}

// checkSchemaScope falls back to the one-argument SchemaScoper, and an adapter
// with neither interface accepts any schema.
func TestCheckSchemaScope_LegacySchemaScoper(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	require.NoError(t, checkSchemaScope(legacyScopedAdapter{MockAdapter: mockgen.NewMockAdapter(ctrl), allow: true}, "shop", "other"))
	require.ErrorIs(t, checkSchemaScope(legacyScopedAdapter{MockAdapter: mockgen.NewMockAdapter(ctrl)}, "shop", "other"), errSchemaNotInDatabase)
	require.NoError(t, checkSchemaScope(mockgen.NewMockAdapter(ctrl), "shop", "other"))
}

// MCP list_tables applies the schema scope before querying: a MySQL entry
// cannot list another database's table names through its {schema} argument.
func TestMCPHandler_ListTables_SchemaScope(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	a := newScopedAdapter(ctrl, false)
	a.onlyDB = true
	registry := registry.NewRegistry()
	require.NoError(t, registry.Register("shop", a))
	h := NewMCPHandler(Deps{AdapterRegistry: registry, DB: mockDatabaseRegistry(ctrl), PGDatabase: "shop"})

	req := httptest.NewRequest(http.MethodPost, "/_mcp", nil)
	_, err := h.listTables(req, mcpListTablesArgs{Database: "shop", Schema: "other"})
	require.ErrorIs(t, err, errSchemaNotInDatabase)
}

// joinScopedAdapter is a scoped adapter that also lists the columns and join
// targets of a request and answers permissions through perms. Every other port
// method is a strict mock: building or running SQL fails the test.
type joinScopedAdapter struct {
	scopedAdapter
	refs  requestcolumns.RequestColumns
	perms adapters.PermissionsChecker
}

func (a joinScopedAdapter) RequestColumns(*http.Request) (requestcolumns.RequestColumns, error) {
	return a.refs, nil
}

func (a joinScopedAdapter) TablePermissions(database, schema, table, op, user string) bool {
	return a.perms.TablePermissions(database, schema, table, op, user)
}

func (a joinScopedAdapter) FieldsPermissions(r *http.Request, database, schema, table, op, user string) ([]string, error) {
	return a.perms.FieldsPermissions(r, database, schema, table, op, user)
}

var _ adapters.RequestColumnsLister = joinScopedAdapter{}

// aclPolicy answers permissions from the real ACL rules. With restrict, one
// rule per table and none names a schema, so it matches whichever schema the
// lookup uses.
type aclPolicy struct{ cfg *config.Prest }

func (p aclPolicy) TablePermissions(database, schema, table, op, user string) bool {
	return access.TableAllowed(p.cfg, database, schema, table, op, user)
}

func (p aclPolicy) FieldsPermissions(_ *http.Request, database, schema, table, op, user string) ([]string, error) {
	return access.FieldsFor(p.cfg, database, schema, table, op, user), nil
}

func restrictedPolicy() aclPolicy {
	cfg := &config.Prest{}
	cfg.AccessConf.Restrict = true
	cfg.AccessConf.Tables = []config.TablesConf{
		{Name: "items", Permissions: []string{"read", "write", "delete"}, Fields: []string{"*"}},
		{Name: "tags", Permissions: []string{"read"}, Fields: []string{"*"}},
	}
	return aclPolicy{cfg: cfg}
}

// joinScopeRequest runs h against a request on shop.items in the given wiring:
// the adapter attached to the request context, or only given through Deps.
func joinScopeRequest(t *testing.T, wiring, method, query, body string, target requestcolumns.JoinTarget, policy adapters.PermissionsChecker) *httptest.ResponseRecorder {
	t.Helper()

	ctrl := gomock.NewController(t)
	base := newScopedAdapter(ctrl, false)
	base.onlyDB = true
	a := joinScopedAdapter{
		scopedAdapter: base,
		refs:          requestcolumns.RequestColumns{Columns: []string{"name"}, JoinTargets: []requestcolumns.JoinTarget{target}},
		perms:         policy,
	}
	req := crudRequestBody(method, "/shop/shop/items"+query, body, map[string]string{"database": "shop", "schema": "shop", "table": "items"})
	var h *CRUDHandler
	switch wiring {
	case "context":
		req = withAdapter(req, a)
		h = NewCRUDHandler(Deps{})
	default:
		h = NewCRUDHandler(Deps{DB: a, Perms: a, Builder: a, SQL: mockgen.NewMockSQLBuilder(ctrl), Executor: mockgen.NewMockQueryExecutor(ctrl)})
	}
	rec := httptest.NewRecorder()
	switch method {
	case http.MethodGet:
		h.Select(rec, req)
	case http.MethodPut, http.MethodPatch:
		h.Update(rec, req)
	default:
		h.Delete(rec, req)
	}
	return rec
}

// A read or write whose join target is in a schema the adapter does not serve
// is refused with 403 before any SQL is built or run, in both wirings and with
// and without restrict, even when the table rules allow the table name.
func TestCRUDHandler_JoinTargetOutsideRoutedDatabaseIs403(t *testing.T) {
	t.Parallel()

	foreign := requestcolumns.JoinTarget{Schema: "other", Table: "tags"}
	open := aclPolicy{cfg: &config.Prest{}}
	for _, wiring := range []string{"context", "deps"} {
		for _, pol := range []struct {
			name   string
			policy adapters.PermissionsChecker
		}{{"unrestricted", open}, {"restrict", restrictedPolicy()}} {
			for _, tc := range []struct{ method, query, body string }{
				{http.MethodGet, "?_join=inner:other.tags:tags.id:$eq:items.id", ""},
				{http.MethodPut, "?name=$eq.nope&_join=inner:other.tags:tags.id:$eq:items.id", `{"name":"x"}`},
				{http.MethodPatch, "?name=$eq.nope&_join=inner:other.tags:tags.id:$eq:items.id", `{"name":"x"}`},
				{http.MethodDelete, "?name=$eq.nope&_join=inner:other.tags:tags.id:$eq:items.id", ""},
			} {
				t.Run(wiring+"/"+pol.name+"/"+tc.method, func(t *testing.T) {
					t.Parallel()

					rec := joinScopeRequest(t, wiring, tc.method, tc.query, tc.body, foreign, pol.policy)
					require.Equal(t, http.StatusForbidden, rec.Code)
					require.Contains(t, rec.Body.String(), `table \"tags\" is not readable`)
				})
			}
		}
	}
}
