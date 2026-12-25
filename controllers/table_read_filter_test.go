package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lib/pq"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/registry"
	"github.com/prest/prest/v2/requestcolumns"
	prestscanner "github.com/prest/prest/v2/scanner"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// recordingChecker allows a fixed set of (database, schema, table) and
// records every triple it approved, so a test can prove each emitted row was
// seen and approved by the check.
type recordingChecker struct {
	mu       sync.Mutex
	allowed  map[[3]string]bool
	approved map[[3]string]bool
}

func newRecordingChecker() *recordingChecker {
	return &recordingChecker{allowed: map[[3]string]bool{}, approved: map[[3]string]bool{}}
}

func (c *recordingChecker) allow(database, schema, table string) {
	c.allowed[[3]string{database, schema, table}] = true
}

func (c *recordingChecker) TablePermissions(database, schema, table, op, _ string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := [3]string{database, schema, table}
	if op != "read" || !c.allowed[key] {
		return false
	}
	c.approved[key] = true
	return true
}

func (c *recordingChecker) FieldsPermissions(_ *http.Request, database, schema, table, _, _ string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.allowed[[3]string{database, schema, table}] {
		return []string{"*"}, nil
	}
	return nil, nil
}

func pageRequest(query string) *http.Request {
	return httptest.NewRequest(http.MethodGet, "/tables?"+query, nil)
}

func TestPageWindow(t *testing.T) {
	t.Parallel()

	cases := []struct {
		query  string
		offset int
		limit  int
		err    bool
	}{
		{query: "", offset: 0, limit: 100},
		{query: "_page_size=3", offset: 0, limit: 3},
		{query: "_page=1", offset: 0, limit: 10},
		{query: "_page=2", offset: 10, limit: 10},
		{query: "_page=3&_page_size=4", offset: 8, limit: 4},
		{query: "_page=0&_page_size=4", offset: 0, limit: 4},
		{query: "_page=-9&_page_size=4", offset: 0, limit: 4},
		{query: "_page=5&_page_size=0", offset: 0, limit: 0},
		{query: "_page=1&_page_size=-1", err: true},
		{query: "_page=x", err: true},
		{query: "_page=", err: true},
		{query: "_page=1&_page_size=x", err: true},
		{query: "_page=1&_page_size=101", err: true},
		{query: "_page=9223372036854775807&_page_size=2", err: true},
		{query: "_page_size=10&_page_size=11", err: true},
		{query: "_page=1&_page=2", err: true},
		{query: "_page=99999999999999999999", err: true},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			offset, limit, err := pageWindow(pageRequest(tc.query), 100)
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.offset, offset)
			require.Equal(t, tc.limit, limit)
		})
	}
}

func TestPageWindowMaxRows(t *testing.T) {
	t.Parallel()

	rows := []map[string]any{{"n": 1}, {"n": 2}, {"n": 3}, {"n": 4}, {"n": 5}}

	w, err := requestRowWindow(pageRequest(""), 3)
	require.NoError(t, err)
	require.Len(t, w.apply(rows), 3)

	w, err = requestRowWindow(pageRequest("_page_size=2"), 3)
	require.NoError(t, err)
	require.Len(t, w.apply(rows), 2)

	w, err = requestRowWindow(pageRequest("_page=2&_page_size=3"), 3)
	require.NoError(t, err)
	require.Len(t, w.apply(rows), 2)

	w, err = requestRowWindow(pageRequest(""), 0)
	require.Error(t, err)
	require.Equal(t, rowWindow{}, w)
}

func TestPageWindowRefusesOversizePage(t *testing.T) {
	t.Parallel()

	for _, query := range []string{
		"_page_size=9223372036854775807",
		"_page=3&_page_size=4611686018427387904",
		"_page=1&_page_size=4",
	} {
		_, _, err := pageWindow(pageRequest(query), 3)
		require.Error(t, err, query)
	}
}

func TestPageRows(t *testing.T) {
	t.Parallel()

	rows := []map[string]any{{"name": "a"}, {"name": "b"}, {"name": "c"}}
	names := func(in []map[string]any) []string {
		out := make([]string, 0, len(in))
		for _, row := range in {
			out = append(out, row["name"].(string))
		}
		return out
	}
	cases := []struct {
		name          string
		offset, limit int
		want          []string
	}{
		{"first page", 0, 2, []string{"a", "b"}},
		{"last partial page", 2, 2, []string{"c"}},
		{"offset at end", 3, 2, []string{}},
		{"offset past end", 9, 2, []string{}},
		{"zero size", 0, 0, []string{}},
		{"huge offset", math.MaxInt, 2, []string{}},
		{"huge limit", 1, math.MaxInt, []string{"b", "c"}},
		{"negative offset", -1, 2, []string{}},
		{"negative limit", 0, -1, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := pageRows(rows, tc.offset, tc.limit)
			require.NotNil(t, got)
			require.Equal(t, tc.want, names(got))
		})
	}
	require.NotNil(t, pageRows(nil, 0, 0))
	require.NotNil(t, pageRows(nil, 0, 10))
}

func TestTableIdentity(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		row           map[string]any
		schema, table string
		ok            bool
	}{
		{"schema and name", map[string]any{"schema": "public", "name": "t"}, "public", "t", true},
		{"schemaname and tablename", map[string]any{"schemaname": "s", "tablename": "t"}, "s", "t", true},
		{"schema_name and table_name", map[string]any{"schema_name": "s", "table_name": "t"}, "s", "t", true},
		{"first key wins", map[string]any{"schema": "a", "schemaname": "b", "name": "x", "tablename": "y"}, "a", "x", true},
		{"missing schema", map[string]any{"name": "t"}, "", "", false},
		{"missing table", map[string]any{"schema": "s"}, "", "", false},
		{"empty schema", map[string]any{"schema": "", "name": "t"}, "", "", false},
		{"empty table", map[string]any{"schema": "s", "name": ""}, "", "", false},
		{"numeric schema", map[string]any{"schema": json.Number("1"), "name": "t"}, "", "", false},
		{"numeric table", map[string]any{"schema": "s", "name": 1.0}, "", "", false},
		{"null table", map[string]any{"schema": "s", "name": nil}, "", "", false},
		{"non-string first key does not fall through", map[string]any{"schema": 1.0, "schemaname": "s", "name": "t"}, "", "", false},
		{"nil row", nil, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			schema, table, ok := tableIdentity(tc.row)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.schema, schema)
			require.Equal(t, tc.table, table)
		})
	}
}

func TestTableReadable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("db", "public", "ok", "read", "alice").Return(true)
	perms.EXPECT().TablePermissions("db", "public", "no", "read", "alice").Return(false)
	perms.EXPECT().TablePermissions("db", "public", "anon", "read", "").Return(true)

	alice := userReq(httptest.NewRequest(http.MethodGet, "/tables", nil), "alice")
	anon := httptest.NewRequest(http.MethodGet, "/tables", nil)

	require.True(t, tableReadable(perms, alice, "db", "public", "ok"))
	require.False(t, tableReadable(perms, alice, "db", "public", "no"))
	require.True(t, tableReadable(perms, anon, "db", "public", "anon"))
	require.False(t, tableReadable(nil, alice, "db", "public", "ok"))
	require.False(t, tableReadable(perms, alice, "db", "", "ok"))
	require.False(t, tableReadable(perms, alice, "db", "public", ""))
}

// S50 / AC-17: a table is listed only when it is readable and at least one of
// its fields is, decided on the request with its query stripped.
func TestTableReadableRequiresReadableFields(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("db", gomock.Any(), gomock.Any(), "read", "alice").DoAndReturn(
		func(_, _, table, _, _ string) bool { return table != "e" }).AnyTimes()
	answers := map[string]struct {
		fields []string
		err    error
	}{
		"a": {fields: []string{"*"}},
		"b": {fields: []string{"id"}},
		"c": {fields: []string{}},
		"d": {err: errors.New("boom")},
	}
	perms.EXPECT().FieldsPermissions(gomock.Any(), "db", gomock.Any(), gomock.Any(), "read", "alice").DoAndReturn(
		func(req *http.Request, _, _, table, op, user string) ([]string, error) {
			require.Empty(t, req.URL.RawQuery)
			require.Equal(t, "read", op)
			require.Equal(t, "alice", user)
			ans, ok := answers[table]
			require.True(t, ok, "FieldsPermissions must not be asked about %q", table)
			return ans.fields, ans.err
		}).AnyTimes()

	rows := []map[string]any{
		{"schema": "s1", "name": "a"},
		{"schema": "s1", "name": "b"},
		{"schema": "s2", "name": "c"},
		{"schema": "s2", "name": "d"},
		{"schema": "s3", "name": "e"},
	}
	r := userReq(pageRequest("c.relname=x&_select=id&_page=1"), "alice")

	rd := rowDatabases{served: "db"}
	require.Equal(t, []map[string]any{rows[0], rows[1]}, readableTableRows(perms, rd, r, rows))
	require.Equal(t, map[string]bool{"s1": true}, readableSchemaSet(perms, rd, r, rows))
	require.False(t, tableDataReadable(nil, r, r, "db", "s1", "a"))
}

// F1/F2: the listing, the join check and the MCP column filter reach the same
// verdict for every combination of table and field decisions.
func TestListingReadableMatchesDataPathDecision(t *testing.T) {
	t.Parallel()

	fieldCases := []struct {
		name   string
		fields []string
		err    error
	}{
		{"star", []string{"*"}, nil},
		{"named", []string{"id"}, nil},
		{"empty", []string{}, nil},
		{"nil", nil, nil},
		{"error", nil, errors.New("boom")},
	}
	for _, tablesOK := range []bool{true, false} {
		for _, fc := range fieldCases {
			t.Run(strconv.FormatBool(tablesOK)+"/"+fc.name, func(t *testing.T) {
				t.Parallel()

				ctrl := gomock.NewController(t)
				perms := mockgen.NewMockPermissionsChecker(ctrl)
				perms.EXPECT().TablePermissions("db", "s", "t", "read", "alice").Return(tablesOK).AnyTimes()
				perms.EXPECT().FieldsPermissions(gomock.Any(), "db", "s", "t", "read", "alice").Return(fc.fields, fc.err).AnyTimes()
				r := userReq(pageRequest("_select=id"), "alice")

				kept := len(readableTableRows(perms, rowDatabases{served: "db"}, r, []map[string]any{{"schema": "s", "name": "t"}})) == 1

				crud := &CRUDHandler{perms: perms}
				joinOK, joinErr := crud.joinReadable(r, "db", "s", "alice", requestcolumns.JoinTarget{Schema: "s", Table: "t"})
				join := joinOK && joinErr == nil

				mcp := NewMCPHandler(Deps{Perms: perms})
				cols, mcpErr := mcp.filterColumnsByPermissions(r, "db", "s", "t", []mcpColumn{{Name: "id"}})
				mcpOK := len(cols) > 0 && mcpErr == nil

				want := tablesOK && len(fc.fields) > 0 && fc.err == nil
				require.Equal(t, want, kept, "listing")
				require.Equal(t, want, join, "join")
				require.Equal(t, want, mcpOK, "mcp")
			})
		}
	}
}

func TestReadableTableRows_KeepsOrderAndDuplicates(t *testing.T) {
	t.Parallel()

	checker := newRecordingChecker()
	checker.allow("req", "public", "a")
	checker.allow("req", "public", "c")
	rows := []map[string]any{
		{"database": "physical", "schema": "public", "name": "c"},
		{"database": "req", "schema": "public", "name": "b"},
		{"schema": "public", "name": "a"},
		{"schema": "public", "name": "c"},
		{"schema": "public"},
	}
	rd := rowDatabases{served: "req", physical: func() string { return "physical" }}
	got := readableTableRows(checker, rd, pageRequest(""), rows)
	require.Equal(t, []map[string]any{rows[0], rows[2], rows[3]}, got)
	require.NotNil(t, readableTableRows(checker, rd, pageRequest(""), nil))
	require.Empty(t, readableTableRows(nil, rd, pageRequest(""), rows))
}

func TestReadableSchemaSet(t *testing.T) {
	t.Parallel()

	checker := newRecordingChecker()
	checker.allow("req", "public", "a")
	checker.allow("other", "hidden", "b")
	rows := []map[string]any{
		{"schema": "public", "name": "a"},
		{"schema": "hidden", "name": "b"},
		{"schema": "empty"},
	}
	rd := rowDatabases{served: "req"}
	require.Equal(t, map[string]bool{"public": true}, readableSchemaSet(checker, rd, pageRequest(""), rows))
	require.Empty(t, readableSchemaSet(nil, rd, pageRequest(""), rows))
}

func TestSchemaRowName(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		row  map[string]any
		want string
		ok   bool
	}{
		{map[string]any{"schema_name": "a"}, "a", true},
		{map[string]any{"schema": "b"}, "b", true},
		{map[string]any{"nspname": "c"}, "c", true},
		{map[string]any{"count": json.Number("6")}, "", false},
		{map[string]any{"schema_name": ""}, "", false},
		{map[string]any{"schema_name": 1.0, "nspname": "c"}, "", false},
	} {
		got, ok := schemaRowName(tc.row)
		require.Equal(t, tc.ok, ok, "%v", tc.row)
		require.Equal(t, tc.want, got)
	}
}

func TestWriteReadableRows(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	writeReadableRows(rec, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, `[]`, rec.Body.String())

	rec = httptest.NewRecorder()
	writeReadableRows(rec, []map[string]any{{"name": "<b>&", "schema": "public", "n": json.Number("12345678901234567890")}})
	require.Equal(t, `[{"n":12345678901234567890,"name":"<b>&","schema":"public"}]`, rec.Body.String())

	// A value the encoder cannot write is refused whole, never half-written.
	rec = httptest.NewRecorder()
	writeReadableRows(rec, []map[string]any{{"name": "secret_tokens", "bad": make(chan int)}})
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.NotContains(t, rec.Body.String(), "secret_tokens")
}

// S41: a listing that names no database decides with the alias that serves
// it. In registry mode that is the default adapter's alias, never pg.database;
// without a registry it stays pg.database.
func TestServedDatabase(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().GetDatabase().Return("main").AnyTimes()

	cases := []struct {
		name         string
		registryMode bool
		pgDB         string
		db           adapters.DatabaseRegistry
		want         string
	}{
		{"registry mode uses the served alias", true, "prest", db, "main"},
		{"registry mode with empty pg.database uses the served alias", true, "", db, "main"},
		{"registry mode without an adapter fails closed to empty", true, "prest", nil, ""},
		{"single database uses pg.database", false, "prest", db, "prest"},
		{"single database without pg.database uses the adapter", false, "", db, "main"},
		{"single database without either is empty", false, "", nil, ""},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, servedDatabase(tc.registryMode, tc.pgDB, tc.db), tc.name)
	}
}

// FuzzReadableTableRows proves the safe direction of F2: every row a fresh
// decode of the written output yields was approved by the checker for the
// request database, and the output is always a JSON array.
func FuzzReadableTableRows(f *testing.F) {
	f.Add("public", "customers", "public", "secret", true, false, "physical")
	f.Add("", "t", "s", "", true, true, "")
	f.Add("s ", "<script>", "s", "t\"x", true, true, "req")
	f.Add("a", "b", "a", "b", false, true, "req")
	f.Add("x", "y", "x", "y", true, false, "other")

	f.Fuzz(func(t *testing.T, schemaA, tableA, schemaB, tableB string, allowA, allowB bool, rowDB string) {
		const requestDB = "req"
		checker := newRecordingChecker()
		if allowA {
			checker.allow(requestDB, schemaA, tableA)
		}
		if allowB {
			checker.allow(requestDB, schemaB, tableB)
		}
		checker.allow(rowDB, schemaB, tableA)

		raw, err := json.Marshal([]map[string]any{
			{"database": rowDB, "schema": schemaA, "name": tableA},
			{"schemaname": schemaB, "tablename": tableB},
			{"schema_name": schemaB, "table_name": tableA, "database": rowDB},
			{"schema": schemaA},
			{"name": tableB},
			{"schema": schemaA, "name": json.Number(strconv.Itoa(len(tableA)))},
		})
		require.NoError(t, err)
		rows, err := decodeJSONRows(raw)
		require.NoError(t, err)

		r := httptest.NewRequest(http.MethodGet, "/tables", nil)
		r = r.WithContext(withUser(r.Context(), auth.User{Username: "fuzz"}))
		rec := httptest.NewRecorder()
		rd := rowDatabases{served: requestDB, physical: func() string { return "physical" }}
		writeReadableRows(rec, readableTableRows(checker, rd, r, rows))

		var out []map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
		require.NotNil(t, out, "output must be a JSON array: %s", rec.Body.String())
		for _, row := range out {
			schema, table, ok := tableIdentity(row)
			require.True(t, ok, "emitted row without identity: %v", row)
			require.True(t, checker.approved[[3]string{requestDB, schema, table}],
				"emitted row not approved for %q: %v", requestDB, row)
		}
	})
}

// listingRegistry is the served view a REST listing resolves rows against:
// served is the decision name, physical its name on the server, registered
// the served set, and scope the adapter's database-aware schema scoper.
type listingRegistry struct {
	served     string
	physical   string
	registered map[string]bool
	scope      func(database, schema string) bool

	mu            sync.Mutex
	physicalCalls int
}

var (
	_ adapters.DatabaseRegistry     = (*listingRegistry)(nil)
	_ adapters.DatabaseSchemaScoper = (*listingRegistry)(nil)
)

func newListingRegistry(scope func(database, schema string) bool) *listingRegistry {
	return &listingRegistry{
		served:     "shop",
		physical:   "shop-phys",
		registered: map[string]bool{"shop": true, "other": true},
		scope:      scope,
	}
}

// sameNameScope is MySQL without a registry: a database serves only the
// schema of the same name.
func sameNameScope(database, schema string) bool { return database == schema }

func (s *listingRegistry) Aliases() []string             { return []string{"shop", "other"} }
func (s *listingRegistry) SetDatabase(string)            {}
func (s *listingRegistry) GetDatabase() string           { return s.served }
func (s *listingRegistry) IsRegistered(name string) bool { return s.registered[name] }

func (s *listingRegistry) PhysicalName(alias string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.physicalCalls++
	if alias == s.served {
		return s.physical
	}
	return alias
}

func (s *listingRegistry) AllowsDatabaseSchema(database, schema string) bool {
	return s.scope(database, schema)
}

func (s *listingRegistry) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.physicalCalls
}

// legacyScoper implements only the one-argument SchemaScoper.
type legacyScoper bool

func (s legacyScoper) AllowsSchema(string) bool { return bool(s) }

// bothScopers implements both scopers with opposite answers, so the test
// proves which one wins.
type bothScopers struct{}

func (bothScopers) AllowsDatabaseSchema(string, string) bool { return false }
func (bothScopers) AllowsSchema(string) bool                 { return true }

// S51 / AC-18: each listing row resolves to the database CRUD uses for it.
// A physical name maps back to the served name, another served database is
// kept as itself, and anything not served, not a string or outside the
// scoper's schemas for that database is dropped. physical is only asked when
// the row names a database other than the served one.
func TestRowDecisionDatabase(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		row           map[string]any
		want          string
		ok            bool
		physicalCalls int
	}{
		{"absent database decides under served", map[string]any{"schema": "shop", "name": "items"}, "shop", true, 0},
		{"empty database decides under served", map[string]any{"database": "", "schema": "shop", "name": "items"}, "shop", true, 0},
		{"served database decides under served", map[string]any{"database": "shop", "schema": "shop", "name": "items"}, "shop", true, 0},
		{"physical name maps back to served", map[string]any{"database": "shop-phys", "schema": "shop", "name": "items"}, "shop", true, 1},
		{"catalog_name physical name maps back to served", map[string]any{"catalog_name": "shop-phys", "schema": "shop", "name": "items"}, "shop", true, 1},
		{"other served database decides under itself", map[string]any{"database": "other", "schema": "other", "name": "tags"}, "other", true, 1},
		{"other served database outside its schema is dropped", map[string]any{"database": "other", "schema": "shop", "name": "items"}, "", false, 1},
		{"unserved database is dropped", map[string]any{"database": "hidden", "schema": "hidden", "name": "secret"}, "", false, 1},
		{"non-string database is dropped", map[string]any{"database": 42, "schema": "shop", "name": "items"}, "", false, 0},
		{"null database is dropped", map[string]any{"database": nil, "schema": "shop", "name": "items"}, "", false, 0},
		{"absent database outside served schema is dropped", map[string]any{"schema": "other", "name": "tags"}, "", false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db := newListingRegistry(sameNameScope)
			got, ok := catalogRowDatabases("shop", db).resolve(tc.row)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.physicalCalls, db.calls(), "PhysicalName calls")
		})
	}
}

// F3: without a registry only rows naming no database or the served one
// survive; a zero resolver behaves the same and never panics.
func TestRowDecisionDatabase_WithoutRegistry(t *testing.T) {
	t.Parallel()

	for _, rd := range []rowDatabases{catalogRowDatabases("shop", nil), {served: "shop"}} {
		got, ok := rd.resolve(map[string]any{"schema": "shop", "name": "items"})
		require.True(t, ok)
		require.Equal(t, "shop", got)
		got, ok = rd.resolve(map[string]any{"database": "shop", "schema": "x", "name": "items"})
		require.True(t, ok)
		require.Equal(t, "shop", got)
		_, ok = rd.resolve(map[string]any{"database": "other", "schema": "other", "name": "tags"})
		require.False(t, ok)
		_, ok = rd.resolve(map[string]any{"database": "shop-phys", "schema": "shop", "name": "items"})
		require.False(t, ok)
	}
}

// schemaScopeAllows is the one definition of the schema scope: the
// database-aware scoper wins, the legacy scoper is the fallback, and an
// adapter with neither allows any schema.
func TestSchemaScopeAllows(t *testing.T) {
	t.Parallel()

	require.True(t, schemaScopeAllows(nil, "shop", "other"))
	require.True(t, schemaScopeAllows(struct{}{}, "shop", "other"))
	require.True(t, schemaScopeAllows(legacyScoper(true), "shop", "other"))
	require.False(t, schemaScopeAllows(legacyScoper(false), "shop", "shop"))
	db := newListingRegistry(sameNameScope)
	require.True(t, schemaScopeAllows(db, "shop", "shop"))
	require.False(t, schemaScopeAllows(db, "shop", "other"))
	require.False(t, schemaScopeAllows(bothScopers{}, "shop", "shop"))
	require.ErrorIs(t, checkSchemaScope(db, "shop", "other"), errSchemaNotInDatabase)
	require.NoError(t, checkSchemaScope(db, "other", "other"))
	require.NoError(t, checkSchemaScope(nil, "shop", "other"))
}

// parityChecker answers every table with fixed outcomes and records every
// (database, schema, table) it was asked about.
type parityChecker struct {
	tableOK bool
	fields  []string
	err     error

	mu    sync.Mutex
	asked map[[3]string]bool
}

func (c *parityChecker) record(database, schema, table string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.asked == nil {
		c.asked = map[[3]string]bool{}
	}
	c.asked[[3]string{database, schema, table}] = true
}

func (c *parityChecker) TablePermissions(database, schema, table, _, _ string) bool {
	c.record(database, schema, table)
	return c.tableOK
}

func (c *parityChecker) FieldsPermissions(_ *http.Request, database, schema, table, _, _ string) ([]string, error) {
	c.record(database, schema, table)
	return c.fields, c.err
}

func (c *parityChecker) triples() map[[3]string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[[3]string]bool, len(c.asked))
	for k, v := range c.asked {
		out[k] = v
	}
	return out
}

// parityMCPHandler serves shop and other from one MySQL-like adapter whose
// scope answers allowScope and whose permissions are checker. Deps.Perms is a
// strict mock, so a decision that skips the registry adapter fails the test.
func parityMCPHandler(t *testing.T, db adapters.DatabaseRegistry, allowScope bool, checker *parityChecker) *MCPHandler {
	t.Helper()
	ctrl := gomock.NewController(t)
	a := scopedAdapter{MockAdapter: mockgen.NewMockAdapter(ctrl), allow: allowScope}
	a.EXPECT().PhysicalName(gomock.Any()).DoAndReturn(func(alias string) string {
		if alias == "shop" {
			return "shop-phys"
		}
		return alias
	}).AnyTimes()
	a.EXPECT().TablePermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(checker.TablePermissions).AnyTimes()
	a.EXPECT().FieldsPermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(checker.FieldsPermissions).AnyTimes()
	reg := registry.NewRegistry()
	require.NoError(t, reg.Register("shop", a))
	require.NoError(t, reg.Register("other", a))
	return NewMCPHandler(Deps{
		Perms:           mockgen.NewMockPermissionsChecker(ctrl),
		AdapterRegistry: reg,
		DB:              db,
		PGDatabase:      "shop",
	})
}

// F2 / S51 / S52: REST and MCP resolve listing rows through one resolver and
// one served source, so for every row database, scope answer and permission
// outcome they keep the same rows and ask about the same triples.
func TestListingDatabaseParityRESTAndMCP(t *testing.T) {
	t.Parallel()

	rowDBs := []struct {
		name     string
		value    any
		present  bool
		decision string
	}{
		{"absent", nil, false, "shop"},
		{"served", "shop", true, "shop"},
		{"physical", "shop-phys", true, "shop"},
		{"other served", "other", true, "other"},
		{"unserved", "hidden", true, ""},
		{"non-string", 7, true, ""},
	}
	fieldCases := []struct {
		name   string
		fields []string
		err    error
	}{
		{"star", []string{"*"}, nil},
		{"nil", nil, nil},
		{"error", nil, errors.New("boom")},
	}
	columns := map[string][]mcpColumn{"s.t": {{Name: "id"}}}

	for _, rdb := range rowDBs {
		for _, allowScope := range []bool{true, false} {
			for _, tableOK := range []bool{true, false} {
				for _, fc := range fieldCases {
					name := rdb.name + "/scope=" + strconv.FormatBool(allowScope) + "/table=" + strconv.FormatBool(tableOK) + "/" + fc.name
					t.Run(name, func(t *testing.T) {
						t.Parallel()

						row := map[string]any{"schema": "s", "name": "t", "type": "table"}
						if rdb.present {
							row["database"] = rdb.value
						}
						rows := []map[string]any{row}
						r := userReq(pageRequest(""), "alice")
						scope := func(string, string) bool { return allowScope }

						restChecker := &parityChecker{tableOK: tableOK, fields: fc.fields, err: fc.err}
						restKept := readableTableRows(restChecker, catalogRowDatabases("shop", newListingRegistry(scope)), r, rows)

						mcpChecker := &parityChecker{tableOK: tableOK, fields: fc.fields, err: fc.err}
						h := parityMCPHandler(t, newListingRegistry(scope), allowScope, mcpChecker)
						mcpKept, err := h.filterAccessibleTablesWithColumns(r, "shop", rows, columns)
						if err != nil {
							mcpKept = []map[string]any{}
						}

						want := rdb.decision != "" && allowScope && tableOK && fc.err == nil && len(fc.fields) > 0
						require.Equal(t, want, len(restKept) == 1, "REST kept")
						require.Equal(t, restKept, mcpKept, "REST and MCP keep the same rows")
						require.Equal(t, restChecker.triples(), mcpChecker.triples(), "REST and MCP ask the same triples")
						for triple := range restChecker.triples() {
							require.Equal(t, rdb.decision, triple[0], "decided under the row's database")
						}
					})
				}
			}
		}
	}
}

// recordingLogHandler keeps every slog record it receives.
type recordingLogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordingLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}

func (h *recordingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *recordingLogHandler) WithGroup(string) slog.Handler { return h }

func (h *recordingLogHandler) snapshot() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slog.Record(nil), h.records...)
}

func recordAttr(r slog.Record, key string) (slog.Value, bool) {
	var found slog.Value
	ok := false
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			found, ok = a.Value, true
			return false
		}
		return true
	})
	return found, ok
}

// S53 / AC-20: a failed listing query reads as the empty result, and the
// driver error goes to the server log (credentials redacted) instead of the
// caller. Not parallel: swaps the default slog logger.
func TestListingRowsLogsDriverError(t *testing.T) {
	logs := &recordingLogHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })

	driverErr := &pq.Error{Code: "22025", Message: "LIKE pattern must not end with escape character"}
	failing := &prestscanner.PrestScanner{Buff: bytes.NewBufferString(`[{"name":"secret"}]`), Error: fmt.Errorf("query: %w", driverErr)}

	require.Equal(t, "[]", string(listingRows(failing)))
	records := logs.snapshot()
	require.Len(t, records, 1)
	require.Equal(t, slog.LevelError, records[0].Level)
	require.Equal(t, "catalog listing query failed", records[0].Message)
	logged, ok := recordAttr(records[0], "err")
	require.True(t, ok, "the record carries the error")
	require.Contains(t, logged.String(), driverErr.Error())

	require.Equal(t, "[]", string(listingRows(nil)))
	require.Len(t, logs.snapshot(), 1, "a nil scanner logs nothing")

	healthy := &prestscanner.PrestScanner{Buff: bytes.NewBufferString(`[{"name":"t"}]`)}
	require.Equal(t, `[{"name":"t"}]`, string(listingRows(healthy)))
	require.Len(t, logs.snapshot(), 1, "a healthy scanner logs nothing")

	withSecret := &prestscanner.PrestScanner{Buff: &bytes.Buffer{}, Error: errors.New("connect failed: password=hunter2 host=db")}
	require.Equal(t, "[]", string(listingRows(withSecret)))
	records = logs.snapshot()
	require.Len(t, records, 2)
	logged, ok = recordAttr(records[1], "err")
	require.True(t, ok)
	require.NotContains(t, logged.String(), "hunter2")
}

// strictListingRun is one listing request against mocks that know no caller
// clause: the builder only answers PaginateIfPossible, so any WhereByRequest,
// OrderByRequest or DistinctClause call fails the test.
type strictListingRun struct {
	mu       sync.Mutex
	sqls     []string
	values   [][]interface{}
	rawQuery []string
}

func (s *strictListingRun) record(sql string, values []interface{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sqls = append(s.sqls, sql)
	s.values = append(s.values, values)
}

func encodeRows(t *testing.T, rows []map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	return string(raw)
}

func rowsWithout(rows []map[string]any, key, value string) []map[string]any {
	kept := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if row[key] != value {
			kept = append(kept, row)
		}
	}
	return kept
}

func approvedTables(c *recordingChecker) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []string{}
	for key := range c.approved {
		out = append(out, key[0]+"/"+key[1]+"/"+key[2])
	}
	slices.Sort(out)
	return out
}

func strictListingHandler(t *testing.T, run *strictListingRun, perms adapters.PermissionsChecker, restrict bool, answers map[string]string) *CatalogHandler {
	t.Helper()
	ctrl := gomock.NewController(t)
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil).AnyTimes()
	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	catalog.EXPECT().TableClause().Return("SELECT tables").AnyTimes()
	catalog.EXPECT().TableWhere("").Return("WHERE visible").AnyTimes()
	catalog.EXPECT().TableOrderBy("").Return("ORDER BY name").AnyTimes()
	catalog.EXPECT().SchemaTablesClause().Return("SELECT schema_tables").AnyTimes()
	catalog.EXPECT().SchemaTablesWhere("").Return(" WHERE c=$1 AND s=$2").AnyTimes()
	catalog.EXPECT().SchemaTablesOrderBy("").Return(" ORDER BY name").AnyTimes()
	catalog.EXPECT().SchemaClause(gomock.Any()).DoAndReturn(func(req *http.Request) (string, bool) {
		run.mu.Lock()
		defer run.mu.Unlock()
		run.rawQuery = append(run.rawQuery, req.URL.RawQuery)
		return "SELECT schemas", false
	}).AnyTimes()
	catalog.EXPECT().SchemaOrderBy("", false).Return(" ORDER BY schema_name").AnyTimes()
	answer := func(sql string, values []interface{}) adapters.Scanner {
		run.record(sql, values)
		for prefix, body := range answers {
			if strings.HasPrefix(sql, prefix) {
				return &prestscanner.PrestScanner{Buff: bytes.NewBufferString(body)}
			}
		}
		t.Errorf("unexpected SQL %q", sql)
		return &prestscanner.PrestScanner{Buff: bytes.NewBufferString("[]")}
	}
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, sql string, values ...interface{}) adapters.Scanner {
		return answer(sql, values)
	}).AnyTimes()
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, sql string, values ...interface{}) adapters.Scanner {
			return answer(sql, values)
		}).AnyTimes()
	return NewCatalogHandler(Deps{
		Catalog:        catalog,
		Builder:        builder,
		Executor:       executor,
		DB:             mockDatabaseRegistry(ctrl),
		Perms:          perms,
		PGDatabase:     "prest-test",
		AccessRestrict: restrict,
	})
}

// S54 / AC-21: the caller's filter, _or, _order and _distinct never reach the
// catalog SQL. Each listing runs the constant server-built statement, decides
// rows with the table and field checks, and only then evaluates the caller's
// clauses over the approved rows, so a hidden row cannot change the answer.
func TestCallerFiltersRunOnlyOverReadableRows(t *testing.T) {
	t.Parallel()

	tableRows := []map[string]any{
		{"schema": "public", "name": "prest_users"},
		{"schema": "public", "name": "prest_audit"},
		{"schema": "public", "name": "test"},
		{"schema": "public", "name": "prest_x"},
	}
	visibleTables := func() *recordingChecker {
		c := newRecordingChecker()
		for _, name := range []string{"prest_audit", "test", "prest_x"} {
			c.allow("prest-test", "public", name)
		}
		return c
	}
	wantApproved := []string{"prest-test/public/prest_audit", "prest-test/public/prest_x", "prest-test/public/test"}

	for _, restrict := range []bool{false, true} {
		t.Run(fmt.Sprintf("tables restrict=%v", restrict), func(t *testing.T) {
			t.Parallel()
			query := url.Values{
				"c.relname": {"$like.prest%"},
				"_or":       {`c.relname=$eq.prest_audit OR c.relname=$like.prest_users%`},
				"_order":    {"-c.relname"},
				"_distinct": {"true"},
			}.Encode()
			call := func(rows []map[string]any) (*httptest.ResponseRecorder, *strictListingRun, *recordingChecker, *http.Request) {
				run := &strictListingRun{}
				checker := visibleTables()
				h := strictListingHandler(t, run, checker, restrict, map[string]string{"SELECT tables": encodeRows(t, rows)})
				req := userReq(httptest.NewRequest(http.MethodGet, "/tables?"+query, nil), "alice")
				rec := httptest.NewRecorder()
				h.ListTables(rec, req)
				return rec, run, checker, req
			}

			rec, run, checker, req := call(tableRows)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, []string{"SELECT tables WHERE visible ORDER BY name"}, run.sqls)
			require.Len(t, run.values, 1)
			require.Empty(t, run.values[0], "no caller value reaches the SQL")
			require.Equal(t, wantApproved, approvedTables(checker))

			q, err := parseListingQuery(req.URL.Query(), columnsFor(listingTablesRoute))
			require.NoError(t, err)
			approved := readableTableRows(checker, rowDatabases{served: "prest-test"}, req, tableRows)
			require.Equal(t, rowsWithout(tableRows, "name", "prest_users"), approved)
			require.JSONEq(t, encodeRows(t, q.apply(approved)), rec.Body.String())
			require.Equal(t, []string{"prest_audit"}, bodyValues(t, rec.Body.Bytes(), "name"))

			withoutHidden, _, _, _ := call(rowsWithout(tableRows, "name", "prest_users"))
			require.Equal(t, withoutHidden.Body.String(), rec.Body.String())
		})
	}

	t.Run("schema tables", func(t *testing.T) {
		t.Parallel()
		rows := make([]map[string]any, 0, len(tableRows))
		for _, row := range tableRows {
			rows = append(rows, map[string]any{"name": row["name"], "schema": "public", "database": "prest-test"})
		}
		query := url.Values{
			"t.tablename": {"$like.prest%"},
			"_or":         {`t.tablename=$eq.prest_audit OR t.tablename=$like.prest_users%`},
		}.Encode()
		call := func(rows []map[string]any) (*httptest.ResponseRecorder, *strictListingRun, *recordingChecker) {
			run := &strictListingRun{}
			checker := visibleTables()
			h := strictListingHandler(t, run, checker, true, map[string]string{"SELECT schema_tables": encodeRows(t, rows)})
			rec := httptest.NewRecorder()
			h.ListTablesByDatabaseAndSchema(rec, schemaTablesRequest(query, "alice"))
			return rec, run, checker
		}

		rec, run, checker := call(rows)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, []string{"SELECT schema_tables WHERE c=$1 AND s=$2 ORDER BY name"}, run.sqls)
		require.Equal(t, [][]interface{}{{"prest-test", "public"}}, run.values)
		require.Equal(t, wantApproved, approvedTables(checker))
		require.Equal(t, []string{"prest_audit"}, bodyValues(t, rec.Body.Bytes(), "name"))

		withoutHidden, _, _ := call(rowsWithout(rows, "name", "prest_users"))
		require.Equal(t, withoutHidden.Body.String(), rec.Body.String())
	})

	t.Run("schemas under restrict", func(t *testing.T) {
		t.Parallel()
		schemaRows := []map[string]any{{"schema_name": "hidden"}, {"schema_name": "public"}, {"schema_name": "pubx"}}
		schemaTableRows := []map[string]any{
			{"schema": "hidden", "name": "h1"},
			{"schema": "public", "name": "t1"},
			{"schema": "pubx", "name": "t2"},
		}
		query := url.Values{
			"schema_name": {"$like.pub%"},
			"_or":         {`schema_name=$eq.public OR schema_name=$like.hidden%`},
			"_count":      {"*"},
		}.Encode()
		call := func(schemas []map[string]any) (*httptest.ResponseRecorder, *strictListingRun, *recordingChecker) {
			run := &strictListingRun{}
			checker := newRecordingChecker()
			checker.allow("prest-test", "public", "t1")
			checker.allow("prest-test", "pubx", "t2")
			h := strictListingHandler(t, run, checker, true, map[string]string{
				"SELECT schemas": encodeRows(t, schemas),
				"SELECT tables":  encodeRows(t, schemaTableRows),
			})
			rec := httptest.NewRecorder()
			h.ListSchemas(rec, schemasRequest(query, "alice"))
			return rec, run, checker
		}

		rec, run, checker := call(schemaRows)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, []string{"SELECT schemas ORDER BY schema_name", "SELECT tables WHERE visible ORDER BY name"}, run.sqls)
		require.Len(t, run.values, 2)
		require.Empty(t, run.values[0])
		require.Empty(t, run.values[1])
		require.Equal(t, []string{""}, run.rawQuery, "SchemaClause must not see the caller's query")
		require.Equal(t, []string{"prest-test/public/t1", "prest-test/pubx/t2"}, approvedTables(checker))
		require.Equal(t, []string{"public"}, bodyValues(t, rec.Body.Bytes(), "schema_name"))

		withoutHidden, _, _ := call(rowsWithout(schemaRows, "schema_name", "hidden"))
		require.Equal(t, withoutHidden.Body.String(), rec.Body.String())
	})
}
