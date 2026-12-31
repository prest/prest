package controllers

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/keyset"
	"github.com/prest/prest/v2/middlewares"
	"github.com/prest/prest/v2/registry"
	"github.com/prest/prest/v2/rowbudget"
)

func pageLink(page, size string) url.Values {
	return url.Values{"_page": {page}, "_page_size": {size}}
}

func TestSelectNextLink(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		query string
		fake  readFake
		want  url.Values
	}{
		{"full page and one more row", "?_page_size=2", readFake{body: twoRows, probe: true, more: true}, pageLink("2", "2")},
		{"exactly full", "?_page_size=2", readFake{body: twoRows, probe: true}, nil},
		{"last page", "?_page=4&_page_size=2", readFake{body: `[{"n":1}]`, probe: true}, nil},
		{"middle page", "?_page=4&_page_size=2", readFake{body: twoRows, probe: true, more: true}, pageLink("5", "2")},
		{"page without a size", "?_page=1", readFake{body: threeRows, probe: true, more: true}, pageLink("2", "10")},
		{"unpaged", "", readFake{body: threeRows, probe: true, more: true}, pageLink("2", "3")},
		{"size above the limit is kept as sent", "?_page_size=100", readFake{body: threeRows, probe: true, more: true}, pageLink("2", "100")},
		{"size zero", "?_page_size=0", readFake{body: "[]", probe: true}, nil},
		{"unprobed full page may lead to an empty one", "?_page_size=2", readFake{body: twoRows}, pageLink("2", "2")},
		{"unprobed short page", "?_page_size=3", readFake{body: twoRows}, nil},
		{"unprobed size zero", "?_page_size=0", readFake{body: "[]"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := tc.fake
			rec := tableSelect(t, tc.query, &fake, nil, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, tc.want, nextQuery(t, rec))
		})
	}
}

// No link when the next page has no number: it, or its offset, passes the
// largest integer.
func TestNoLinkPastTheLastPageNumber(t *testing.T) {
	t.Parallel()

	for query, body := range map[string]string{
		fmt.Sprintf("?_page=%d&_page_size=1", math.MaxInt):     `[{"n":1}]`,
		fmt.Sprintf("?_page=%d&_page_size=2", math.MaxInt/2+1): twoRows,
	} {
		rec := tableSelect(t, query, &readFake{body: body, probe: true, more: true}, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Nil(t, nextQuery(t, rec), query)
	}
}

func TestRowWindowMore(t *testing.T) {
	t.Parallel()

	require.True(t, rowWindow{limit: 2}.more(3))
	require.False(t, rowWindow{limit: 2}.more(2))
	require.False(t, rowWindow{limit: 2, offset: 2}.more(4))
	require.False(t, rowWindow{limit: 0}.more(5), "a page of no rows has no next page")
}

// The target is relative and escaped, whatever the client sent.
func TestNextLinkIsAnEscapedQueryReference(t *testing.T) {
	t.Parallel()

	rec := tableSelect(t, "?_page_size=2&name=a%3E%3B%22%0D%0AX%3A+1&_renderer=xml", &readFake{body: twoRows, probe: true, more: true}, nil, nil)
	require.Equal(t,
		[]string{`<?_page=2&_page_size=2&_renderer=xml&name=a%3E%3B%22%0D%0AX%3A+1>; rel="next"`},
		rec.Header().Values("Link"))
}

func TestCatalogNextLink(t *testing.T) {
	t.Parallel()

	for _, route := range []string{"databases", "schemas"} {
		t.Run(route+" paged in SQL", func(t *testing.T) {
			t.Parallel()
			rec := catalogRead(t, route, "?_page_size=2", &readFake{body: twoRows, probe: true, more: true})
			require.Equal(t, pageLink("2", "2"), nextQuery(t, rec))
			require.Empty(t, rec.Header().Values(rowbudget.TruncatedHeader))
			rec = catalogRead(t, route, "?_page_size=2", &readFake{body: twoRows, probe: true})
			require.Nil(t, nextQuery(t, rec))
		})
	}

	readable := func(schema, _ string) bool { return schema == "s0" || schema == "public" }
	for _, tc := range []struct {
		query string
		rows  int
		want  url.Values
	}{
		{"", 5, pageLink("2", "3")},
		{"", 3, nil},
		{"_page_size=2", 5, pageLink("2", "2")},
		{"_page=2&_page_size=2", 5, pageLink("3", "2")},
		{"_page=3&_page_size=2", 5, nil},
		{"_page=2&_page_size=2", 4, nil},
		{"_page=9&_page_size=2", 5, nil},
		{"_page_size=0", 5, nil},
	} {
		t.Run(fmt.Sprintf("tables %q of %d rows", tc.query, tc.rows), func(t *testing.T) {
			t.Parallel()
			f := newCatalogFilterFixture(t)
			f.maxRows = cutMax
			f.respond("SELECT tables", maxRowsTables(tc.rows), nil)
			rec := httptest.NewRecorder()
			f.handler(permsDeciding(f.ctrl, "prest-test", "alice", readable), true).ListTables(rec, tablesRequest(tc.query, "alice"))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, tc.want, nextQuery(t, rec))
		})
	}

	t.Run("hidden tables do not make another page", func(t *testing.T) {
		t.Parallel()
		f := newCatalogFilterFixture(t)
		f.maxRows = cutMax
		f.respond("SELECT tables", maxRowsTables(5), nil)
		allow := func(_, table string) bool { return table == "t1" || table == "t2" }
		rec := httptest.NewRecorder()
		f.handler(permsDeciding(f.ctrl, "prest-test", "alice", allow), true).ListTables(rec, tablesRequest("_page_size=2", "alice"))
		require.Equal(t, []string{"t1", "t2"}, bodyValues(t, rec.Body.Bytes(), "name"))
		require.Nil(t, nextQuery(t, rec))
	})
	t.Run("restricted schemas", func(t *testing.T) {
		t.Parallel()
		list := func(allow func(schema, _ string) bool) *httptest.ResponseRecorder {
			f := newCatalogFilterFixture(t)
			f.maxRows = cutMax
			f.respond("SELECT schemas", `[{"schema_name":"s1"},{"schema_name":"s2"}]`, nil)
			f.respond("SELECT tables", `[{"schema":"s1","name":"t"},{"schema":"s2","name":"t"}]`, nil)
			rec := httptest.NewRecorder()
			f.handler(permsDeciding(f.ctrl, "prest-test", "alice", allow), true).ListSchemas(rec, schemasRequest("_page_size=1", "alice"))
			return rec
		}
		require.Equal(t, pageLink("2", "1"), nextQuery(t, list(func(string, string) bool { return true })))
		require.Nil(t, nextQuery(t, list(func(schema, _ string) bool { return schema == "s1" })))
	})
}

func registryCatalog(t *testing.T, aliases ...string) *CatalogHandler {
	t.Helper()
	ctrl := gomock.NewController(t)
	reg := registry.NewRegistry()
	for _, alias := range aliases {
		db := mockgen.NewMockAdapter(ctrl)
		db.EXPECT().PhysicalName(alias).Return(alias).AnyTimes()
		require.NoError(t, reg.Register(alias, db))
	}
	return NewCatalogHandler(Deps{AdapterRegistry: reg, RegistryMode: true, MaxRows: cutMax})
}

func TestRegistryDatabasesNextLink(t *testing.T) {
	t.Parallel()

	h := registryCatalog(t, "a", "b", "c", "d")
	for query, want := range map[string]url.Values{
		"":                      pageLink("2", "3"),
		"?_page_size=2":         pageLink("2", "2"),
		"?_page=2&_page_size=2": nil,
		"?_page=2&_page_size=3": nil,
		"?_page_size=0":         nil,
	} {
		rec := httptest.NewRecorder()
		h.ListDatabases(rec, httptest.NewRequest(http.MethodGet, "/databases"+query, nil))
		require.Equal(t, http.StatusOK, rec.Code, query)
		require.Equal(t, want, nextQuery(t, rec), query)
	}
}

// No listing can continue from a cursor, and ignoring one would answer the
// first page forever.
func TestCatalogRefusesACursor(t *testing.T) {
	t.Parallel()

	refused := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.JSONEq(t, refusedCursorBody, rec.Body.String())
	}
	for _, query := range []string{"?_cursor=AAAA", "?_cursor=", "?_page=2&_cursor=AAAA"} {
		for _, route := range []string{"databases", "schemas"} {
			fake := &readFake{body: twoRows}
			refused(t, catalogRead(t, route, query, fake))
			require.Empty(t, fake.sql)
		}
		rec := httptest.NewRecorder()
		registryCatalog(t, "a").ListDatabases(rec, httptest.NewRequest(http.MethodGet, "/databases"+query, nil))
		refused(t, rec)

		f := newCatalogFilterFixture(t)
		h := f.handler(permsDeciding(f.ctrl, "prest-test", "alice", func(string, string) bool { return true }), true)
		rec = httptest.NewRecorder()
		h.ListTables(rec, tablesRequest(query[1:], "alice"))
		refused(t, rec)
		rec = httptest.NewRecorder()
		h.ListSchemas(rec, schemasRequest(query[1:], "alice"))
		refused(t, rec)
		rec = httptest.NewRecorder()
		h.expose = config.ExposeConf{Enabled: true, TableListing: true}
		h.ListTablesByDatabaseAndSchema(rec, crudRequest(http.MethodGet, "/prest-test/public"+query,
			map[string]string{"database": "prest-test", "schema": "public"}))
		refused(t, rec)
		require.Empty(t, f.statements())
	}
}

// The real cache replays the link with the body, and a cacher that cannot keep
// headers stores nothing rather than a page that looks like the last one.
func TestLinkSurvivesTheCache(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		query     string
		truncated string
	}{{"?_page_size=2", ""}, {"?_page_size=100", "true"}} {
		cfg := boundedCache(t)
		engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{body: twoRows, more: true, last: keyset.Position{value("2")}}}}
		rec := engine.get(t, keysetCase{query: tc.query, cacher: cfg})
		require.True(t, nextQuery(t, rec).Has("_cursor"))

		hit := httptest.NewRecorder()
		req := crudRequest(http.MethodGet, "/prest-test/public/items"+tc.query, nil)
		require.True(t, cfg.BuntGet(middlewares.CacheKey(req), hit))
		require.Equal(t, twoRows, hit.Body.String())
		require.Equal(t, rec.Header().Values("Link"), hit.Header().Values("Link"))
		require.Equal(t, tc.truncated, hit.Header().Get(rowbudget.TruncatedHeader))
	}

	plain := &plainCacher{}
	tableSelect(t, "?_page_size=2", &readFake{body: twoRows, probe: true, more: true}, plain, nil)
	require.Empty(t, plain.stored)
	tableSelect(t, "?_page_size=2", &readFake{body: twoRows, probe: true}, plain, nil)
	require.Equal(t, []string{twoRows}, plain.stored)
}

// A script reads _cursor like any other parameter and never gets a link.
func TestScriptsGetNoLinkAndKeepTheirCursorParameter(t *testing.T) {
	t.Parallel()

	fake := &readFake{body: threeRows, probe: true, cut: true}
	h, req, rec := scriptRun(t, "GET", "?_cursor=abc&_page_size=100", `SELECT n FROM t WHERE c = '{{index . "_cursor"}}'`, fake, nil)
	h.Execute(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "SELECT n FROM t WHERE c = 'abc'", fake.sql)
	require.Equal(t, "true", rec.Header().Get(rowbudget.TruncatedHeader))
	require.Nil(t, nextQuery(t, rec))
}
