package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	texttemplate "text/template"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/adapters/queryplan"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/middlewares"
	"github.com/prest/prest/v2/queryguard"
	"github.com/prest/prest/v2/rowbudget"
	prestscanner "github.com/prest/prest/v2/scanner"
	"github.com/prest/prest/v2/scriptsource"
	"github.com/prest/prest/v2/template"
)

const cutMax = 3

// readFake answers one read the way an adapter would: in-tree adapters probe
// the statement and report a cut, an out-of-tree adapter does neither.
type readFake struct {
	body  string
	err   error
	probe bool
	cut   bool
	more  bool
	// probeErr is what the extra row raises: only a widened statement meets it.
	probeErr error

	runs       int
	sql        string
	ran        string
	truncation *rowbudget.Truncation
}

func (f *readFake) read(ctx context.Context, sql string) adapters.Scanner {
	f.runs++
	f.sql, f.ran = sql, sql
	f.truncation = rowbudget.TruncationFrom(ctx)
	if f.probe {
		f.ran = f.truncation.Probe(sql)
	}
	if f.probeErr != nil && f.ran != sql {
		return &prestscanner.PrestScanner{Error: f.probeErr}
	}
	if f.cut {
		f.truncation.Cut(cutMax)
	}
	if f.more {
		f.truncation.Cut(f.truncation.Want(cutMax))
	}
	return &prestscanner.PrestScanner{Buff: bytes.NewBufferString(f.body), Error: f.err}
}

func (f *readFake) executor(ctrl *gomock.Controller) *mockgen.MockQueryExecutor {
	executor := mockgen.NewMockQueryExecutor(ctrl)
	run := func(ctx context.Context, sql string, _ ...interface{}) adapters.Scanner { return f.read(ctx, sql) }
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(run).AnyTimes()
	executor.EXPECT().QueryCountCtx(gomock.Any(), gomock.Any()).DoAndReturn(run).AnyTimes()
	return executor
}

func pagingClause(maxRows int) func(*http.Request) (string, error) {
	return func(r *http.Request) (string, error) { return template.Paginate(r.URL.Query(), maxRows) }
}

func cutBuilder(ctrl *gomock.Controller) *mockgen.MockRequestQueryBuilder {
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil).AnyTimes()
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil).AnyTimes()
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil).AnyTimes()
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil).AnyTimes()
	builder.EXPECT().GroupByClause(gomock.Any()).Return("").AnyTimes()
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil).AnyTimes()
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil).AnyTimes()
	builder.EXPECT().PaginateIfPossible(gomock.Any()).DoAndReturn(pagingClause(cutMax)).AnyTimes()
	return builder
}

func tableSelect(t *testing.T, query string, fake *readFake, cacher ResponseCacher, guard QueryGuard) *httptest.ResponseRecorder {
	t.Helper()
	ctrl := gomock.NewController(t)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"name"}, nil)
	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields([]string{"name"}).Return("name", nil)
	sqlBuilder.EXPECT().SelectSQL("name", "prest-test", "public", "test").Return("SELECT name FROM test")

	h := NewCRUDHandler(Deps{
		Perms:      perms,
		SQL:        sqlBuilder,
		Builder:    cutBuilder(ctrl),
		Executor:   fake.executor(ctrl),
		DB:         mockDatabaseRegistry(ctrl),
		Cache:      cacher,
		MaxRows:    cutMax,
		QueryGuard: guard,
	})
	rec := httptest.NewRecorder()
	h.Select(rec, crudRequest(http.MethodGet, "/prest-test/public/test"+query, map[string]string{
		"database": "prest-test", "schema": "public", "table": "test",
	}))
	return rec
}

func catalogRead(t *testing.T, route, query string, fake *readFake) *httptest.ResponseRecorder {
	t.Helper()
	ctrl := gomock.NewController(t)
	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	catalog.EXPECT().DatabaseWhere("").Return("").AnyTimes()
	catalog.EXPECT().DatabaseClause(gomock.Any()).Return("SELECT datname", false).AnyTimes()
	catalog.EXPECT().DatabaseOrderBy("", false).Return("").AnyTimes()
	catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schema_name", false).AnyTimes()
	catalog.EXPECT().SchemaOrderBy("", false).Return("").AnyTimes()

	h := NewCatalogHandler(Deps{
		Catalog:  catalog,
		Builder:  cutBuilder(ctrl),
		Executor: fake.executor(ctrl),
		DB:       mockDatabaseRegistry(ctrl),
		MaxRows:  cutMax,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/"+route+query, nil)
	if route == "databases" {
		h.ListDatabases(rec, req)
	} else {
		h.ListSchemas(rec, req)
	}
	return rec
}

const (
	twoRows   = `[{"n":1},{"n":2}]`
	threeRows = `[{"n":1},{"n":2},{"n":3}]`
)

func TestSQLPagedReadsSignalTruncation(t *testing.T) {
	t.Parallel()

	routes := map[string]func(t *testing.T, query string, fake *readFake) *httptest.ResponseRecorder{
		"table": func(t *testing.T, query string, fake *readFake) *httptest.ResponseRecorder {
			return tableSelect(t, query, fake, nil, nil)
		},
		"databases": func(t *testing.T, query string, fake *readFake) *httptest.ResponseRecorder {
			return catalogRead(t, "databases", query, fake)
		},
		"schemas": func(t *testing.T, query string, fake *readFake) *httptest.ResponseRecorder {
			return catalogRead(t, "schemas", query, fake)
		},
	}
	cases := []struct {
		name       string
		query      string
		fake       readFake
		status     int
		clause     string
		optedIn    bool
		wantHeader bool
	}{
		{"oversize size, probed cut", "?_page_size=100", readFake{body: threeRows, probe: true, cut: true}, 200, "LIMIT 3 OFFSET 0", true, true},
		{"oversize size with page", "?_page=2&_page_size=100", readFake{body: threeRows, probe: true, cut: true}, 200, "LIMIT 3 OFFSET 3", true, true},
		{"unpaged, probed cut", "", readFake{body: threeRows, probe: true, cut: true}, 200, "LIMIT 3 OFFSET 0", true, true},
		{"probed complete page of exactly max", "?_page_size=100", readFake{body: threeRows, probe: true}, 200, "LIMIT 3 OFFSET 0", true, false},
		{"unprobed full page", "?_page_size=100", readFake{body: threeRows}, 200, "LIMIT 3 OFFSET 0", true, true},
		{"unprobed short page", "?_page_size=100", readFake{body: twoRows}, 200, "LIMIT 3 OFFSET 0", true, false},
		{"unprobed count object", "", readFake{body: `{"count":9}`}, 200, "LIMIT 3 OFFSET 0", true, false},
		{"unprobed empty body", "", readFake{body: ``}, 200, "LIMIT 3 OFFSET 0", true, false},
		{"size at the limit", "?_page_size=3", readFake{body: threeRows}, 200, "LIMIT 3 OFFSET 0", true, false},
		{"size within the limit", "?_page=1&_page_size=2", readFake{body: twoRows}, 200, "LIMIT 2 OFFSET 0", true, false},
		{"size zero", "?_page_size=0", readFake{body: `[]`}, 200, "LIMIT 0 OFFSET 0", false, false},
		{"budget partly spent", "?_page_size=100", readFake{err: dberr.ErrTooManyRows, cut: true}, 400, "LIMIT 3 OFFSET 0", true, false},
	}
	for route, call := range routes {
		for _, tc := range cases {
			t.Run(route+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				fake := tc.fake
				rec := call(t, tc.query, &fake)

				require.Equal(t, tc.status, rec.Code, rec.Body.String())
				require.True(t, strings.HasSuffix(fake.sql, tc.clause), fake.sql)
				require.Equal(t, tc.optedIn, fake.truncation != nil)
				if tc.wantHeader {
					require.Equal(t, "true", rec.Header().Get(rowbudget.TruncatedHeader))
					return
				}
				require.Empty(t, rec.Header().Values(rowbudget.TruncatedHeader))
			})
		}
	}
}

type cutPlanner struct{ sql []string }

func (p *cutPlanner) Explain(sql string, _ ...interface{}) (*queryplan.Node, error) {
	p.sql = append(p.sql, sql)
	return &queryplan.Node{Rows: cutMax}, nil
}

func (p *cutPlanner) ExplainCtx(_ context.Context, sql string, params ...interface{}) (*queryplan.Node, error) {
	return p.Explain(sql, params...)
}

type plannedExecutor struct {
	adapters.QueryExecutor
	*cutPlanner
}

type cutGuard struct{ planner *cutPlanner }

func (g cutGuard) Wrap(inner adapters.QueryExecutor) adapters.QueryExecutor {
	return queryguard.NewEnforcer(queryguard.Policies{Default: queryguard.Policy{MaxRows: cutMax}}).
		Wrap(plannedExecutor{inner, g.planner})
}

// The guard explains the statement the handler built, so the probe row stays
// invisible to it and a max_rows equal to http.max_rows keeps accepting reads.
func TestQueryGuardSeesTheCappedLimit(t *testing.T) {
	t.Parallel()

	planner := &cutPlanner{}
	fake := &readFake{body: threeRows, probe: true, cut: true}
	rec := tableSelect(t, "?_page_size=100", fake, nil, cutGuard{planner})

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []string{"SELECT name FROM test LIMIT 3 OFFSET 0"}, planner.sql)
	require.Equal(t, "SELECT name FROM test LIMIT 4 OFFSET 0", fake.ran)
}

type plainCacher struct{ stored []string }

func (c *plainCacher) BuntSet(_, value string) { c.stored = append(c.stored, value) }

type markingCacher struct {
	plainCacher
	bodies  []string
	headers []http.Header
}

func (c *markingCacher) BuntSetHeaders(_, value string, header http.Header) {
	c.bodies = append(c.bodies, value)
	c.headers = append(c.headers, header.Clone())
}

func TestPagedResponsesAreCachedWithTheirHeaders(t *testing.T) {
	t.Parallel()

	cut := func() *readFake { return &readFake{body: threeRows, probe: true, cut: true} }

	marking := &markingCacher{}
	tableSelect(t, "", cut(), marking, nil)
	require.Equal(t, []string{threeRows}, marking.bodies)
	require.Equal(t, "true", marking.headers[0].Get(rowbudget.TruncatedHeader))
	require.NotEmpty(t, marking.headers[0].Get("Link"))
	require.Empty(t, marking.stored)

	tableSelect(t, "?_page_size=2", &readFake{body: twoRows, probe: true, more: true}, marking, nil)
	require.Equal(t, []string{threeRows, twoRows}, marking.bodies)
	require.Empty(t, marking.headers[1].Get(rowbudget.TruncatedHeader))

	tableSelect(t, "?_page_size=2", &readFake{body: twoRows, probe: true}, marking, nil)
	require.Equal(t, []string{twoRows}, marking.stored)
	require.Len(t, marking.bodies, 2)

	plain := &plainCacher{}
	rec := tableSelect(t, "", cut(), plain, nil)
	require.Equal(t, "true", rec.Header().Get(rowbudget.TruncatedHeader))
	require.Empty(t, plain.stored, "a truncated body without the flag must not be cached")
}

// The real cache replays both the body and the header.
func TestTruncationSurvivesTheCache(t *testing.T) {
	t.Parallel()

	cfg := boundedCache(t)
	rec := tableSelect(t, "?_page_size=100", &readFake{body: threeRows, probe: true, cut: true}, cfg, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	hit := httptest.NewRecorder()
	req := crudRequest(http.MethodGet, "/prest-test/public/test?_page_size=100", nil)
	require.True(t, cfg.BuntGet(middlewares.CacheKey(req), hit))
	require.Equal(t, threeRows, hit.Body.String())
	require.Equal(t, "true", hit.Header().Get(rowbudget.TruncatedHeader))
}

func scriptRun(t *testing.T, method, query, content string, fake *readFake, cacher ResponseCacher) (*ScriptHandler, *http.Request, *httptest.ResponseRecorder) {
	t.Helper()
	ctrl := gomock.NewController(t)
	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().ResolveScript(gomock.Any(), method, "q", "s", "prest-test").Return(scriptsource.ScriptSource{Name: "s", Content: content}, nil)
	scripts.EXPECT().ParseScriptTemplate("s", content, gomock.Any()).DoAndReturn(
		func(name, content string, data map[string]interface{}) (string, []interface{}, error) {
			fr := template.NewFuncRegistry(data)
			fr.MaxRows = cutMax
			parsed, err := texttemplate.New(name).Funcs(fr.RegistryAllFuncs()).Parse(content)
			if err != nil {
				return "", nil, err
			}
			var sql bytes.Buffer
			err = parsed.Execute(&sql, fr.TemplateData)
			return sql.String(), nil, err
		})
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ExecuteScriptsCtx(gomock.Any(), method, gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _, sql string, _ []interface{}) adapters.Scanner { return fake.read(ctx, sql) }).MaxTimes(1)

	h := NewScriptHandler(Deps{
		Scripts:  scripts,
		Executor: executor,
		DB:       mockDatabaseRegistry(ctrl),
		Cache:    cacher,
		MaxRows:  cutMax,
	})
	req := mux.SetURLVars(httptest.NewRequest(method, "/_QUERIES/q/s"+query, nil),
		map[string]string{"queriesLocation": "q", "script": "s", "database": "prest-test"})
	return h, req, httptest.NewRecorder()
}

const (
	wholeScript  = `SELECT n FROM t`
	pagedScript  = `SELECT n FROM t {{limitOffset "1" "100"}}`
	nestedScript = `SELECT n FROM (SELECT n FROM t {{limitOffset "1" "100"}}) x`
	smallScript  = `SELECT n FROM t {{limitOffset "1" "2"}}`
	dotScript    = `SELECT n FROM t WHERE '{{index . "_page_cuts"}}' = ''`
)

func TestScriptTruncation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		method     string
		query      string
		content    string
		fake       readFake
		status     int
		wantSQL    string
		optedIn    bool
		wantHeader bool
	}{
		{"unpaged cut", "GET", "", wholeScript, readFake{body: threeRows, probe: true, cut: true}, 200, "SELECT n FROM t", true, true},
		{"unpaged unprobed full is complete", "GET", "", wholeScript, readFake{body: threeRows, probe: true}, 200, "SELECT n FROM t", true, false},
		{"oversize limitOffset probed cut", "GET", "", pagedScript, readFake{body: threeRows, probe: true, cut: true}, 200, "SELECT n FROM t LIMIT 3 OFFSET 0", true, true},
		{"oversize limitOffset probed complete", "GET", "", pagedScript, readFake{body: twoRows, probe: true}, 200, "SELECT n FROM t LIMIT 3 OFFSET 0", true, false},
		{"oversize limitOffset unprobed", "GET", "", pagedScript, readFake{body: twoRows}, 200, "SELECT n FROM t LIMIT 3 OFFSET 0", true, true},
		{"limitOffset in a subquery", "GET", "", nestedScript, readFake{body: twoRows, probe: true}, 200, "SELECT n FROM (SELECT n FROM t LIMIT 3 OFFSET 0) x", true, true},
		{"limitOffset in a subquery, no rows", "GET", "", nestedScript, readFake{body: `[]`, probe: true}, 200, "SELECT n FROM (SELECT n FROM t LIMIT 3 OFFSET 0) x", true, false},
		{"limitOffset within the limit", "GET", "", smallScript, readFake{body: twoRows}, 200, "SELECT n FROM t LIMIT 2 OFFSET 0", true, false},
		{"collector is reserved", "GET", "?_page_cuts=x", dotScript, readFake{body: `[]`, probe: true}, 200, "SELECT n FROM t WHERE '<no value>' = ''", true, false},
		{"budget partly spent", "GET", "", wholeScript, readFake{err: dberr.ErrTooManyRows}, 400, "SELECT n FROM t", true, false},
		{"POST oversize limitOffset", "POST", "", pagedScript, readFake{}, 400, "", false, false},
		{"PATCH oversize limitOffset", "PATCH", "", pagedScript, readFake{}, 400, "", false, false},
		{"POST never opts in", "POST", "", wholeScript, readFake{body: threeRows, probe: true, cut: true}, 200, "SELECT n FROM t", false, false},
		{"DELETE never opts in", "DELETE", "", wholeScript, readFake{body: threeRows}, 200, "SELECT n FROM t", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := tc.fake
			h, req, rec := scriptRun(t, tc.method, tc.query, tc.content, &fake, nil)
			h.Execute(rec, req)

			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Equal(t, tc.wantSQL, fake.sql)
			require.Equal(t, tc.optedIn, fake.truncation != nil)
			if tc.wantHeader {
				require.Equal(t, "true", rec.Header().Get(rowbudget.TruncatedHeader))
				return
			}
			require.Empty(t, rec.Header().Values(rowbudget.TruncatedHeader))
		})
	}
}

func TestScriptTruncatedResponseIsCachedWithTheFlag(t *testing.T) {
	t.Parallel()

	cacher := &markingCacher{}
	h, req, rec := scriptRun(t, "GET", "", wholeScript, &readFake{body: threeRows, probe: true, cut: true}, cacher)
	h.Execute(rec, req)

	require.Equal(t, []string{threeRows}, cacher.bodies)
	require.Equal(t, "true", cacher.headers[0].Get(rowbudget.TruncatedHeader))
	require.Empty(t, cacher.stored)
}

// Callers of the exported method cannot see the header, so a cut is an error.
func TestExecuteScriptQueryRefusesACutResult(t *testing.T) {
	t.Parallel()

	h, req, _ := scriptRun(t, "GET", "", wholeScript, &readFake{body: threeRows, probe: true, cut: true}, nil)
	body, err := h.ExecuteScriptQuery(req, "q", "s")
	require.ErrorIs(t, err, dberr.ErrTooManyRows)
	require.Nil(t, body)

	h, req, _ = scriptRun(t, "GET", "", wholeScript, &readFake{body: twoRows, probe: true}, nil)
	body, err = h.ExecuteScriptQuery(req, "q", "s")
	require.NoError(t, err)
	require.Equal(t, twoRows, string(body))
}

func TestInMemoryListingsSignalTruncation(t *testing.T) {
	t.Parallel()

	allow := func(schema, _ string) bool { return schema == "s0" || schema == "public" }
	cases := []struct {
		query      string
		rows       int
		wantRows   int
		wantHeader bool
	}{
		{"", 5, 3, true},
		{"", 3, 3, false},
		{"_page_size=100", 5, 3, true},
		{"_page=2&_page_size=100", 5, 2, false},
		{"_page=3&_page_size=100", 5, 0, false},
		{"_page_size=2", 5, 2, false},
		{"_page_size=3", 5, 3, false},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			f := newCatalogFilterFixture(t)
			f.maxRows = cutMax
			f.respond("SELECT tables", maxRowsTables(tc.rows), nil)
			rec := httptest.NewRecorder()
			f.handler(permsDeciding(f.ctrl, "prest-test", "alice", allow), true).ListTables(rec, tablesRequest(tc.query, "alice"))

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var rows []any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rows))
			require.Len(t, rows, tc.wantRows)
			require.Equal(t, tc.wantHeader, rec.Header().Get(rowbudget.TruncatedHeader) == "true")
		})
	}
}

// Rows the caller may not read do not count as left out.
func TestInMemoryTruncationCountsReadableRowsOnly(t *testing.T) {
	t.Parallel()

	f := newCatalogFilterFixture(t)
	f.maxRows = cutMax
	f.respond("SELECT tables", maxRowsTables(5), nil)
	allow := func(_, table string) bool { return table == "t1" || table == "t2" || table == "t3" }
	rec := httptest.NewRecorder()
	f.handler(permsDeciding(f.ctrl, "prest-test", "alice", allow), true).ListTables(rec, tablesRequest("", "alice"))

	require.Equal(t, []string{"t1", "t2", "t3"}, bodyValues(t, rec.Body.Bytes(), "name"))
	require.Empty(t, rec.Header().Values(rowbudget.TruncatedHeader))
}

// A restricted /schemas is filtered and paged in memory, so its flag counts
// readable schemas, not every schema the catalog returned.
func TestRestrictedSchemasSignalTruncation(t *testing.T) {
	t.Parallel()

	const (
		schemas = `[{"schema_name":"s1"},{"schema_name":"s2"},{"schema_name":"s3"},{"schema_name":"s4"},{"schema_name":"s5"}]`
		tables  = `[{"schema":"s1","name":"t"},{"schema":"s2","name":"t"},{"schema":"s3","name":"t"},{"schema":"s4","name":"t"},{"schema":"s5","name":"t"}]`
	)
	cases := []struct {
		description string
		query       string
		readable    []string
		want        []string
		wantHeader  bool
	}{
		{"unpaged, more readable than max", "", []string{"s1", "s2", "s3", "s4", "s5"}, []string{"s1", "s2", "s3"}, true},
		{"oversized page, more readable than max", "_page_size=100", []string{"s1", "s2", "s3", "s4", "s5"}, []string{"s1", "s2", "s3"}, true},
		{"last page of a capped size", "_page=2&_page_size=100", []string{"s1", "s2", "s3", "s4", "s5"}, []string{"s4", "s5"}, false},
		{"hidden schemas do not count", "", []string{"s1", "s3", "s5"}, []string{"s1", "s3", "s5"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			f := newCatalogFilterFixture(t)
			f.maxRows = cutMax
			f.respond("SELECT schemas", schemas, nil)
			f.respond("SELECT tables", tables, nil)
			allow := func(schema, _ string) bool { return slices.Contains(tc.readable, schema) }
			rec := httptest.NewRecorder()
			f.handler(permsDeciding(f.ctrl, "prest-test", "alice", allow), true).ListSchemas(rec, schemasRequest(tc.query, "alice"))

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, tc.want, bodyValues(t, rec.Body.Bytes(), "schema_name"))
			require.Equal(t, tc.wantHeader, rec.Header().Get(rowbudget.TruncatedHeader) == "true")
		})
	}
}

// Without a probe the body decides, so anything that is not an array of rows
// must read as complete.
func TestArrayHasAtLeast(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, body string
		n          int
		want       bool
	}{
		{"exactly n", `[{"id":1},{"id":2}]`, 2, true},
		{"more than n", `[{"id":1},{"id":2}]`, 1, true},
		{"fewer than n", `[{"id":1},{"id":2}]`, 3, false},
		{"empty array", `[]`, 1, false},
		{"count object", `{"count":1}`, 1, false},
		{"broken array", `[{`, 1, false},
		{"empty body", ``, 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, arrayHasAtLeast([]byte(tc.body), tc.n))
		})
	}
}

// One row is enough to flag a script whose capped limitOffset sits in a
// subquery: nobody can tell what the inner cut left out.
func TestScriptReadCutFlagsASingleRow(t *testing.T) {
	t.Parallel()

	data := map[string]interface{}{}
	cuts := &template.PageCuts{}
	data[template.PageCutsKey] = cuts
	fr := template.NewFuncRegistry(data)
	fr.MaxRows = 5
	script, err := fr.Parse("q", `SELECT count(*) FROM (SELECT id FROM events {{limitOffset "1" "6"}}) s`)
	require.NoError(t, err)
	sql, err := script.SQL()
	require.NoError(t, err)

	ctx, cut := scriptReadCut(context.Background(), 5, cuts)
	require.Equal(t, sql, rowbudget.TruncationFrom(ctx).Probe(sql))
	require.True(t, cut.more([]byte(`[{"count":5}]`)))
	require.False(t, cut.more([]byte(`[]`)))
}
