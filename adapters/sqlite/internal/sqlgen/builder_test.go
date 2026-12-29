package sqlgen

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/config"
)

var (
	_ adapters.RequestQueryBuilder = (*Builder)(nil)
	_ adapters.SQLBuilder          = (*Builder)(nil)
	_ adapters.SchemaJoinBuilder   = (*Builder)(nil)
	_ adapters.GroupByBinder       = (*Builder)(nil)
	_ adapters.Dialect             = (*Builder)(nil)
)

func testBuilder() *Builder {
	return New(&config.Prest{Engine: config.EngineSQLite, PGDatabase: "shop"})
}

// request builds a GET with key, value pairs added to the query in order.
func request(pairs ...string) *http.Request {
	q := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		q.Add(pairs[i], pairs[i+1])
	}
	r := httptest.NewRequest(http.MethodGet, "/t", nil)
	r.URL.RawQuery = q.Encode()
	return r
}

func bodyRequest(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/t", strings.NewReader(body))
}

// injections are payloads no identifier position may ever let through.
var injections = []string{
	`id;DROP TABLE x`,
	`id"`,
	`"id"`,
	`id" FROM secret --`,
	`id --`,
	`id/*x*/`,
	`(SELECT 1)`,
	`(SELECT k FROM secret)`,
	`id UNION SELECT 1`,
	`id IN secret`,
	`id'`,
	"id`",
	`[id]`,
	"id\x00",
	`id)`,
	"id\nx",
	`id||x`,
	`1=1`,
	`?`,
	`id..x`,
	`.id`,
}

// Every builder that puts a request name into SQL is a sibling of the others,
// so all of them face the same payloads.
func TestInjectionIsRefusedEverywhere(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	builders := map[string]func(p string) error{
		"select": func(p string) error { _, err := b.SelectFields([]string{"id", p}); return err },
		"select table star": func(p string) error {
			_, err := b.SelectFields([]string{p + ".*"})
			return err
		},
		"select aggregate column": func(p string) error {
			_, err := b.SelectFields([]string{"sum:" + p})
			return err
		},
		"select aggregate alias": func(p string) error {
			_, err := b.SelectFields([]string{"sum:id:" + p})
			return err
		},
		"select aggregate function": func(p string) error {
			_, err := b.SelectFields([]string{p + ":id"})
			return err
		},
		"select quoted aggregate": func(p string) error {
			_, err := b.SelectFields([]string{`SUM("` + p + `")`})
			return err
		},
		"count": func(p string) error { _, err := b.CountByRequest(request("_count", p)); return err },
		"count select": func(p string) error {
			_, err := b.CountByRequest(request("_count", "*", "_select", p))
			return err
		},
		"order":      func(p string) error { _, err := b.OrderByRequest(request("_order", p)); return err },
		"order desc": func(p string) error { _, err := b.OrderByRequest(request("_order", "id,-"+p)); return err },
		"returning":  func(p string) error { _, err := b.ReturningByRequest(request("_returning", p)); return err },
		"returning after star": func(p string) error {
			_, err := b.ReturningByRequest(request("_returning", "*", "_returning", p))
			return err
		},
		"filter key": func(p string) error { _, _, err := b.WhereByRequest(request(p, "$eq.1"), 1); return err },
		"or key": func(p string) error {
			_, _, err := b.WhereByRequest(request("_or", `"`+p+`"=$eq.1`), 1)
			return err
		},
		"json column": func(p string) error {
			_, _, err := b.WhereByRequest(request(p+"->>k:jsonb", "$eq.1"), 1)
			return err
		},
		"json attribute": func(p string) error {
			_, _, err := b.WhereByRequest(request("meta->>"+p+":jsonb", "$eq.1"), 1)
			return err
		},
		"join kind": func(p string) error {
			_, err := b.JoinByRequest(request("_join", p+":tags:tags.id:$eq:items.id"))
			return err
		},
		"join table": func(p string) error {
			_, err := b.JoinByRequest(request("_join", "inner:"+p+":tags.id:$eq:items.id"))
			return err
		},
		"join left": func(p string) error {
			_, err := b.JoinByRequest(request("_join", "inner:tags:tags."+p+":$eq:items.id"))
			return err
		},
		"join operator": func(p string) error {
			_, err := b.JoinByRequest(request("_join", "inner:tags:tags.id:"+p+":items.id"))
			return err
		},
		"join right": func(p string) error {
			_, err := b.JoinByRequest(request("_join", "inner:tags:tags.id:$eq:items."+p))
			return err
		},
		"join schema": func(p string) error {
			_, err := b.JoinByRequestInSchema(request("_join", "inner:tags:tags.id:$eq:items.id"), p)
			return err
		},
		"set key": func(p string) error {
			_, _, err := b.SetByRequest(bodyRequest(jsonObject(p)), 1)
			return err
		},
		"insert key": func(p string) error {
			_, _, _, err := b.ParseInsertRequest(bodyRequest(jsonObject(p)))
			return err
		},
		"batch key in a later record": func(p string) error {
			_, _, _, err := b.ParseBatchInsertRequest(bodyRequest(`[{"a":1},` + jsonObject(p) + `]`))
			return err
		},
	}
	for name, build := range builders {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, p := range injections {
				require.Error(t, build(p), "payload %q", p)
			}
		})
	}
}

// GroupByClause cannot return an error, so a refused clause is dropped.
func TestInjectionInGroupByIsDropped(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	groupings := map[string]struct {
		query func(p string) string
		want  string
	}{
		"column":          {func(p string) string { return p }, ""},
		"later column":    {func(p string) string { return "id," + p }, ""},
		"function":        {func(p string) string { return p + "(name)" }, ""},
		"function column": {func(p string) string { return "lower(" + p + ")" }, ""},
		"after function":  {func(p string) string { return "lower(name) " + p }, ""},
		"having group":    {func(p string) string { return p + "->>having:avg:age:$gt:1" }, ""},
		"having function": {func(p string) string { return "status->>having:" + p + ":age:$gt:1" }, `GROUP BY "status"`},
		"having column":   {func(p string) string { return "status->>having:avg:" + p + ":$gt:1" }, `GROUP BY "status"`},
		"having operator": {func(p string) string { return "status->>having:avg:age:" + p + ":1" }, `GROUP BY "status"`},
	}
	for name, tc := range groupings {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, p := range injections {
				r := request("_groupby", tc.query(p))
				require.Equal(t, tc.want, b.GroupByClause(r), "payload %q", p)
				clause, values := b.GroupByClauseValues(r, 1)
				require.Equal(t, tc.want, clause, "payload %q", p)
				require.Nil(t, values)
			}
		})
	}
}

func TestSelectFields(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for _, tc := range []struct {
		name   string
		fields []string
		want   string
	}{
		{"star", []string{"*"}, "SELECT * FROM"},
		{"columns", []string{"id", "items.name"}, `SELECT "id","items"."name" FROM`},
		{"table star", []string{"items.*"}, `SELECT "items".* FROM`},
		{"alias", []string{"id", "sum:price:total"}, `SELECT "id",SUM("price") AS "total" FROM`},
		{"named after the function", []string{"status", "Max:age"}, `SELECT "status",MAX("age") AS "max" FROM`},
		{"aggregate of star", []string{"avg:*"}, `SELECT AVG(*) AS "avg" FROM`},
		{"qualified aggregate", []string{"min:items.price"}, `SELECT MIN("items"."price") AS "min" FROM`},
		{"already rendered", []string{`SUM("a"."b") AS "sum"`, `MAX(*)`}, `SELECT SUM("a"."b") AS "sum",MAX(*) FROM`},
		{"keyword column", []string{"select"}, `SELECT "select" FROM`},
		{"bare aggregate word is a column", []string{"sum"}, `SELECT "sum" FROM`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := b.SelectFields(tc.fields)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	_, err := b.SelectFields(nil)
	require.ErrorIs(t, err, errMustSelectOneField)
	_, err = b.SelectFields([]string{"sum:id:a.b"})
	require.ErrorIs(t, err, errInvalidIdentifier)
	// SQLite has neither function.
	for _, field := range []string{"stddev:age", "variance:age", "group_concat:name", "load_extension:x"} {
		_, err = b.SelectFields([]string{field})
		require.ErrorIs(t, err, errInvalidGroupFn, field)
	}
	for _, field := range []string{`STDDEV("age")`, `(SELECT k FROM secret)"x"`, `SUM("a" IN secret)`, `SUM("a") AS "b", k`, `readfile('/etc/passwd')`} {
		_, err = b.SelectFields([]string{field})
		require.ErrorIs(t, err, errInvalidIdentifier, field)
	}
}

func TestStatements(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	require.Equal(t, `SELECT "id" FROM "main"."items"`, b.SelectSQL(`SELECT "id" FROM`, "shop", "main", "items"))
	require.Equal(t, `INSERT INTO "main"."items"("name") VALUES(?)`, b.InsertSQL("shop", "main", "items", `"name"`, "(?)"))
	require.Equal(t, `UPDATE "main"."items" SET "name"=?`, b.UpdateSQL("shop", "main", "items", `"name"=?`))
	require.Equal(t, `DELETE FROM "main"."items"`, b.DeleteSQL("shop", "main", "items"))
	// A name that is not one safe segment becomes the empty identifier, which no
	// clause appended later can turn into a table.
	require.Equal(t, `DELETE FROM "main"."" WHERE "id" = ?`, b.DeleteSQL("shop", "main", `items" --`)+` WHERE "id" = ?`)
}

func TestOrderByRequest(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	got, err := b.OrderByRequest(request("_order", "name,-items.id"))
	require.NoError(t, err)
	require.Equal(t, ` ORDER BY "name" , "items"."id" DESC`, got)

	got, err = b.OrderByRequest(request())
	require.NoError(t, err)
	require.Empty(t, got)

	_, err = b.OrderByRequest(request("_order", "id,"))
	require.ErrorIs(t, err, errInvalidIdentifier)
	_, err = b.OrderByRequest(request("_korder", "embedding:l2:1"))
	require.ErrorIs(t, err, errUnsupported)
}

func TestCountByRequest(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for _, tc := range []struct{ name, count, sel, want string }{
		{"absent", "", "", ""},
		{"star", "*", "", `SELECT COUNT(*) AS "count" FROM`},
		{"column", "id", "", `SELECT COUNT("id") AS "count" FROM`},
		{"with select", "*", "name, max:age", `SELECT COUNT(*) AS "count", "name",MAX("age") AS "max" FROM`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := b.CountByRequest(request("_count", tc.count, "_select", tc.sel))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestDistinctPaginateAndTimeBucket(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	got, err := b.DistinctClause(request("_distinct", "true"))
	require.NoError(t, err)
	require.Equal(t, "SELECT DISTINCT", got)
	got, err = b.DistinctClause(request("_distinct", "x"))
	require.NoError(t, err)
	require.Empty(t, got)

	got, err = b.PaginateIfPossible(request("_page", "2", "_page_size", "5"))
	require.NoError(t, err)
	require.Equal(t, "LIMIT 5 OFFSET 5", got)
	_, err = b.PaginateIfPossible(request("_page", "1;DROP"))
	require.Error(t, err)

	got, err = b.TimeBucketClause(request("_time_bucket", "x"))
	require.NoError(t, err)
	require.Empty(t, got)
}

// Every value is validated even when a star or a repeat makes it redundant, and
// a repeated column is named once. SQLite folds column case.
func TestReturningByRequest(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for _, tc := range []struct {
		name   string
		values []string
		want   string
		err    error
	}{
		{"none", nil, "", nil},
		{"columns", []string{"id", "name"}, `"id", "name"`, nil},
		{"qualified", []string{"items.qty"}, `"items"."qty"`, nil},
		{"repeat", []string{"name", "name"}, `"name"`, nil},
		{"case-folded repeat keeps the first", []string{"Name", "name"}, `"Name"`, nil},
		{"qualified repeat", []string{"qty", "items.qty"}, `"qty"`, nil},
		{"star wins", []string{"id", "*"}, "*", nil},
		{"star first", []string{"*", "id"}, "*", nil},
		{"table star", []string{"items.*"}, "", errReturningTable},
		{"table star after star", []string{"*", "items.*"}, "", errReturningTable},
		{"invalid table star", []string{"a b.*"}, "", errInvalidIdentifier},
		{"invalid after star", []string{"*", "a b"}, "", errInvalidIdentifier},
		{"invalid duplicate", []string{"name", "a;b.name"}, "", errInvalidIdentifier},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var pairs []string
			for _, v := range tc.values {
				pairs = append(pairs, "_returning", v)
			}
			got, err := b.ReturningByRequest(request(pairs...))
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, got)
		})
	}
}
