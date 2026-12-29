package acl

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/access"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlgen"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/requestcolumns"
)

func testCfg() *config.Prest {
	return &config.Prest{Engine: config.EngineSQLite, PGDatabase: "shop", AuthTable: "prest_users"}
}

func restricted(tables ...config.TablesConf) *config.Prest {
	cfg := testCfg()
	cfg.AccessConf.Restrict = true
	cfg.AccessConf.Tables = tables
	return cfg
}

func rule(name string, fields ...string) config.TablesConf {
	return config.TablesConf{Name: name, Permissions: []string{"read"}, Fields: fields}
}

func req(target string) *http.Request {
	return httptest.NewRequest(http.MethodGet, strings.ReplaceAll(target, " ", "%20"), nil)
}

func join(table string) string {
	name := table[strings.LastIndexByte(table, '.')+1:]
	return "_join=inner:" + table + ":items.id:$eq:" + name + ".id"
}

// refusingConfigs are the setups in which a refused name must stay refused: no
// restriction, and a restriction whose rules grant the name everything.
func refusingConfigs(names ...string) map[string]*config.Prest {
	open := restricted(rule("items", "*"))
	for _, name := range names {
		open.AccessConf.Tables = append(open.AccessConf.Tables, rule(name, "*"))
		open.AccessConf.IgnoreTable = append(open.AccessConf.IgnoreTable, name)
	}
	return map[string]*config.Prest{"restrict off": testCfg(), "restrict on, granted": open, "no config": nil}
}

// GET /shop/main/pragma_database_list would answer with the file path, and
// sqlite_master with every table's DDL.
func TestInternalTablesAreRefused(t *testing.T) {
	t.Parallel()

	internals := []string{
		"sqlite_master", "sqlite_schema", "SQLITE_MASTER", "sqlite_temp_schema", "sqlite_sequence", "sqlite_dbpage",
		"pragma_database_list", "PRAGMA_database_list", "pragma_table_list", "pragma_table_xinfo",
		"json_each", "JSON_Tree", "jsonb_each", "jsonb_tree",
		"generate_series", "GENERATE_SERIES", "dbstat", "bytecode", "tables_used",
	}
	for setup, cfg := range refusingConfigs(internals...) {
		c := New(cfg)
		for _, name := range internals {
			t.Run(setup+"/"+name, func(t *testing.T) {
				t.Parallel()

				for _, op := range []string{"read", "write", "delete"} {
					require.False(t, c.TablePermissions("shop", "main", name, op, ""))
				}
				for _, op := range []string{"read", "write", "delete"} {
					_, err := c.FieldsPermissions(req("/t"), "shop", "main", name, op, "")
					require.ErrorIs(t, err, access.ErrReservedTable, "as the table")
				}
				for _, target := range []string{name, "main." + name, "temp." + name, "a.b." + name} {
					_, err := c.FieldsPermissions(req("/t?"+join(target)), "shop", "main", "items", "read", "")
					require.ErrorIs(t, err, access.ErrReservedTable, "joined as %s", target)
					_, err = c.FieldsPermissions(req("/t?"+join("orders")+"&"+join(target)), "shop", "main", "items", "read", "")
					require.ErrorIs(t, err, access.ErrReservedTable, "second join %s", target)
				}
			})
		}
	}
}

// Control-plane tables stay out of reach in both restrict modes (GHSA-2x9q-r7j9-g85f).
func TestReservedTablesAreRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, queries, table, query string
		reserved                    bool
	}{
		{"queried table", "", "prest_queries", "/t", true},
		{"unqualified join target", "", "items", "/t?" + join("prest_queries"), true},
		{"qualified join target", "", "items", "/t?" + join("main.prest_users"), true},
		{"other schema join target", "", "items", "/t?" + join("temp.prest_queries"), true},
		{"three part join target", "", "items", "/t?" + join("a.b.prest_queries"), true},
		{"upper-case join target", "", "items", "/t?" + join("PREST_QUERIES"), true},
		{"configured custom name", "stored_sql", "items", "/t?" + join("stored_sql"), true},
		{"ordinary join target", "", "items", "/t?" + join("orders"), false},
	} {
		for setup, cfg := range refusingConfigs() {
			if cfg == nil {
				continue
			}
			t.Run(tc.name+"/"+setup, func(t *testing.T) {
				t.Parallel()
				cfg.QueriesConf.Table = tc.queries
				_, err := New(cfg).FieldsPermissions(req(tc.query), "shop", "main", tc.table, "read", "")
				if tc.reserved {
					require.ErrorIs(t, err, access.ErrReservedTable)
					return
				}
				require.NoError(t, err)
			})
		}
	}
}

func TestTablePermissions(t *testing.T) {
	t.Parallel()

	c := New(restricted(rule("items", "id")))
	require.True(t, c.TablePermissions("shop", "main", "items", "read", ""))
	require.False(t, c.TablePermissions("shop", "main", "items", "write", ""))
	require.False(t, c.TablePermissions("shop", "main", "orders", "read", ""))
	// SQLite resolves ITEMS to items, so a spelling without a rule must be denied.
	require.False(t, c.TablePermissions("shop", "main", "ITEMS", "read", ""))
	require.True(t, New(testCfg()).TablePermissions("shop", "main", "items", "write", ""))
	require.False(t, New(testCfg()).TablePermissions("shop", "main", "prest_users", "read", ""))
}

func TestScriptPermissions(t *testing.T) {
	t.Parallel()

	cfg := testCfg()
	require.True(t, New(cfg).ScriptPermissions(context.Background(), "shop", "r", "q", "read", ""))
	cfg = testCfg()
	cfg.QueriesConf.Restrict = true
	cfg.QueriesConf.Scripts = []config.ScriptConf{{Location: "r", Name: "q", Permissions: []string{"read"}}}
	c := New(cfg)
	require.True(t, c.ScriptPermissions(context.Background(), "shop", "r", "q", "read", ""))
	require.False(t, c.ScriptPermissions(context.Background(), "shop", "r", "q", "write", ""))
	require.False(t, c.ScriptPermissions(context.Background(), "shop", "r", "other", "read", ""))
}

func TestFieldsOfOneTable(t *testing.T) {
	t.Parallel()

	list, all := restricted(rule("items", "id", "qty")), restricted(rule("items", "*"))
	for _, tc := range []struct {
		name  string
		cfg   *config.Prest
		query string
		want  []string
	}{
		{"unrestricted defaults to *", testCfg(), "", []string{"*"}},
		{"unrestricted keeps the selection", testCfg(), "?_select=id, name", []string{"id", "name"}},
		{"no config", nil, "?_select=id", []string{"id"}},
		{"wildcard rule defaults to *", all, "", []string{"*"}},
		{"wildcard rule keeps the selection", all, "?_select=id,name", []string{"id", "name"}},
		{"list rule replaces *", list, "", []string{"id", "qty"}},
		{"list rule filters", list, "?_select=id,name", []string{"id"}},
		{"* is not in a list rule", list, "?_select=*", nil},
		{"nothing permitted", list, "?_select=name", nil},
		{"another spelling is not permitted", list, "?_select=ID", nil},
		{"rowid is not permitted", list, "?_select=rowid", nil},
		// Without a join a list rule matches bare names only, as on MySQL and Postgres.
		{"own table's qualifier", list, "?_select=id,items.id", []string{"id"}},
		{"own schema and table", list, "?_select=main.items.id", nil},
		{"own qualifier in an aggregate", list, "?_select=max:items.qty", nil},
		{"own qualifier in a rendered aggregate", list, `?_select=MAX(%22items%22.%22qty%22)`, nil},
		{"own qualifier does not widen a list", list, "?_select=items.*,main.items.*,items.rowid,items.ID", nil},
		{"another table's qualifier", list, "?_select=orders.id,main.orders.id", nil},
		{"another schema's qualifier", list, "?_select=temp.items.id,shop.items.id,main.id", nil},
		{"another spelling of the qualifier", list, "?_select=ITEMS.id,MAIN.items.id", nil},
		{"four part name", list, "?_select=shop.main.items.id", nil},
		{"dotted rule entry, as MySQL matches it", restricted(rule("items", "items.id")), "?_select=items.id,id,items.name", []string{"items.id"}},
		{"aggregate of a permitted column", list, "?_groupby=id&_select=id,sum:qty:total", []string{"id", "sum:qty:total"}},
		{"aggregate of a hidden column", list, "?_groupby=id&_select=id,max:name", []string{"id"}},
		{"rendered aggregate of a hidden column", list, `?_select=id,MAX(%22name%22)%20AS%20%22id%22`, []string{"id"}},
		{"rendered aggregate, table named like a field", list, `?_select=MAX(%22id%22.%22name%22)`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := New(tc.cfg).FieldsPermissions(req("/t"+tc.query), "shop", "main", "items", "read", "")
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// The configured list limits "delete" too, so the controller can check the
// columns a DELETE filters by (GHSA-85q4-xhmq-ghr6).
func TestFieldsForDelete(t *testing.T) {
	t.Parallel()

	r := config.TablesConf{Name: "items", Permissions: []string{"delete"}, Fields: []string{"id"}}
	got, err := New(restricted(r)).FieldsPermissions(req("/t"), "shop", "main", "items", "delete", "")
	require.NoError(t, err)
	require.Equal(t, []string{"id"}, got)
}

func TestFieldsForUser(t *testing.T) {
	t.Parallel()

	cfg := restricted(rule("items", "*"), rule("orders", "*"))
	cfg.AccessConf.Users = []config.UsersConf{{Name: "bob", Tables: []config.TablesConf{
		rule("items", "id"), {Name: "orders", Permissions: []string{"write"}},
	}}}
	c := New(cfg)
	got, err := c.FieldsPermissions(req("/t?"+join("orders")), "shop", "main", "items", "read", "bob")
	require.NoError(t, err)
	require.Equal(t, []string{"items.id"}, got)
	got, err = c.FieldsPermissions(req("/t?"+join("orders")), "shop", "main", "items", "read", "")
	require.NoError(t, err)
	require.Equal(t, []string{"items.*", "orders.*"}, got)
}

// Every _select entry is checked against the table it names, never against the
// queried table's "*" (GHSA-vcmj-hc24-8wfw).
func TestFieldsOfJoinedTables(t *testing.T) {
	t.Parallel()

	secrets := config.TablesConf{Name: "secrets", Permissions: []string{"write"}, Fields: []string{"*"}}
	wide := restricted(rule("items", "*"), rule("orders", "id"), secrets)
	narrow := restricted(rule("items", "id"), rule("orders", "*"))
	for _, tc := range []struct {
		name          string
		cfg           *config.Prest
		joined, query string
		want          []string
	}{
		{"column of an unreadable table", wide, "secrets", "id,main.secrets.token", []string{"items.id"}},
		{"unqualified table, unreadable", wide, "secrets", "id,secrets.token", []string{"items.id"}},
		{"another spelling of an unreadable table", wide, "secrets", "id,SECRETS.token", []string{"items.id"}},
		{"join target spelled another way", wide, "ORDERS", "id,ORDERS.id,orders.id", []string{"items.id"}},
		{"table.* of an unreadable table", wide, "secrets", "main.secrets.*", nil},
		{"four part column", wide, "secrets", "id,db.main.secrets.token", []string{"items.id"}},
		{"aggregate of an unreadable table", wide, "secrets", "id,max:main.secrets.token", []string{"items.id"}},
		{"grouped aggregate of an unreadable table", wide, "secrets", "id,max:main.secrets.token&_groupby=id", []string{"items.id"}},
		{"rendered aggregate of an unreadable table", wide, "secrets", `id,MAX(%22secrets%22.%22token%22)`, []string{"items.id"}},
		{"joined table's list applies", wide, "orders", "main.orders.id,main.orders.total", []string{"main.orders.id"}},
		{"joined table's list applies to aggregates", wide, "orders", "max:orders.id,max:orders.total", []string{"max:orders.id"}},
		{"queried table follows its own rule", wide, "orders", "main.items.id,main.items.*", []string{"main.items.id", "main.items.*"}},
		{"another schema", wide, "orders", "id,other.orders.id", []string{"items.id"}},
		{"* expands per table", wide, "orders", "*", []string{"items.*", "orders.id"}},
		{"* leaves out an unreadable table", wide, "secrets", "*", []string{"items.*"}},
		{"narrow queried table, wide joined one", narrow, "orders", "id,orders.total,secret", []string{"items.id", "orders.total"}},
		{"bare name is the queried table's", narrow, "orders", "total", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			target := "/t?" + join(tc.joined) + "&_select=" + tc.query
			got, err := New(tc.cfg).FieldsPermissions(req(target), "shop", "main", "items", "read", "")
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	got, err := New(narrow).FieldsPermissions(req("/t?"+join("orders")), "shop", "main", "items", "read", "")
	require.NoError(t, err)
	require.Equal(t, []string{"items.id", "orders.*"}, got)
}

// Only a plain column gets the table's name in front: a qualified field already
// has one, and an aggregate or an odd name would become another expression.
func TestQualify(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ description, table, field, want string }{
		{"plain column", "items", "id", "items.id"},
		{"column of a named table", "items", "orders.id", "orders.id"},
		{"column with its schema", "items", "main.orders.id", "main.orders.id"},
		{"dotted and invalid", "items", "orders.my-col", "orders.my-col"},
		{"aggregate", "items", "max:qty", "max:qty"},
		{"rendered aggregate", "items", `MAX("qty")`, `MAX("qty")`},
		{"hyphen in the column", "items", "my-col", "my-col"},
		{"empty field", "items", "", ""},
		{"hyphen in the table", "my-items", "id", "id"},
		{"hyphen in the table and the column", "my-items", "my-col", "my-col"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, scopedTable{name: tc.table}.qualify(tc.field))
		})
	}

	cfg := restricted(rule("items", "id", "orders.id", "max:qty"), rule("orders", "*"))
	got, err := New(cfg).FieldsPermissions(req("/t?"+join("orders")), "shop", "main", "items", "read", "")
	require.NoError(t, err)
	require.Equal(t, []string{"items.id", "orders.id", "max:qty", "orders.*"}, got)
}

// Two tables of one name would let one table's rule answer for the other, and
// SQLite ignores case in names.
func TestRepeatedTableIsRefused(t *testing.T) {
	t.Parallel()

	for _, query := range []string{
		join("items"), join("ITEMS"), join("main.items"),
		join("orders") + "&" + join("Orders"), join("orders") + "&" + join("main.orders"),
	} {
		for _, cfg := range []*config.Prest{testCfg(), restricted(rule("items", "*"))} {
			_, err := New(cfg).FieldsPermissions(req("/t?"+query), "shop", "main", "items", "read", "")
			require.ErrorIs(t, err, errRepeatedTable, query)
		}
	}
}

// The queried name comes from the path and may hold letters outside ASCII, whose
// case folding is not ToLower's: U+017F folds to s, U+212A to k, and U+0130
// folds to nothing although ToLower gives i.
func TestRepeatedTableFolding(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ table, query, repeated string }{
		{"item\u017f", join("ITEMS"), `"ITEMS"`},
		{"\u212aeys", join("keys"), `"keys"`},
		{"\u0130tems", join("items"), ""},
		{"items", join("orders") + "&" + join("main.ORDERS") + "&" + join("items"), `"ORDERS"`},
		{"items", join("orders") + "&" + join("a.b.Orders"), `"Orders"`},
		{"items", join("orders") + "&" + join("orders2"), ""},
	} {
		_, err := New(testCfg()).FieldsPermissions(req("/t?"+tc.query), "shop", "main", tc.table, "read", "")
		if tc.repeated == "" {
			require.NoError(t, err, tc.query)
			continue
		}
		require.ErrorIs(t, err, errRepeatedTable, tc.query)
		require.ErrorContains(t, err, tc.repeated)
	}
}

// The controllers call FieldsPermissions once per checked column with all joins.
func BenchmarkFieldsPermissions800Joins(b *testing.B) {
	clauses := make([]string, 800)
	for i := range clauses {
		clauses[i] = join(fmt.Sprintf("orders%d", i))
	}
	c, r := New(testCfg()), req("/t?_select=id&"+strings.Join(clauses, "&"))
	for b.Loop() {
		if _, err := c.FieldsPermissions(r, "shop", "main", "items", "read", ""); err != nil {
			b.Fatal(err)
		}
	}
}

func TestInvalidAggregateIsRefused(t *testing.T) {
	t.Parallel()

	for _, query := range []string{"_groupby=name&_select=nope:id", "_select=id,nope:id", "_select=sum:a b", "_select=max:id:x.y"} {
		for _, cfg := range []*config.Prest{testCfg(), restricted(rule("items", "id"))} {
			_, err := New(cfg).FieldsPermissions(req("/t?"+query), "shop", "main", "items", "read", "")
			require.ErrorContains(t, err, "error on parse columns from request", query)
		}
	}
}

func TestRequestColumns(t *testing.T) {
	t.Parallel()

	got, err := New(testCfg()).RequestColumns(req("/t?name=$eq.x&_order=-id&" + join("main.tags") + "&_groupby=abs(salary-1)"))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"name", "id", "items.id", "tags.id", "salary"}, got.Columns)
	require.Equal(t, []string{"tags"}, got.JoinTables)
	require.Equal(t, []requestcolumns.JoinTarget{{Schema: "main", Table: "tags"}}, got.JoinTargets)
}

// Guards against drift between the lister and the SQL builders, both ways: a
// listed column is in the SQL, and every quoted name in the SQL is listed.
func TestRequestColumns_MatchesBuilders(t *testing.T) {
	t.Parallel()

	c, b := New(testCfg()), sqlgen.New(testCfg())
	for _, query := range []string{
		"name=$eq.1&items.qty=$gt.1",
		"meta->>k:jsonb=$eq.v",
		"meta->>k:jsonb:1=$eq.v",
		"meta->>k:jsonb=$null.",
		"_or=a=$eq.1 OR b.c=$eq.2",
		"_or=OR a=$eq.1",
		"_or=a=$eq.1||meta->>k:jsonb=$eq.2",
		"_count=name,id",
		"_groupby=name,qty",
		"_groupby=name->>having:sum:qty:$gt:1",
		"_groupby=lower(name)",
		"_groupby=coalesce(name - items.qty),abs(-salary - 'x y' - 2.5)",
		"_order=-qty,name",
		"_join=inner:main.tags:items.id:$like:tags.a&_join=left:v:v.c:$gt:items.d",
	} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()

			key, value, _ := strings.Cut(query, "=")
			r := req("/t")
			r.URL.RawQuery = url.QueryEscape(key) + "=" + url.QueryEscape(value)
			if strings.Contains(query, "&") {
				r = req("/t?" + query)
			}
			refs, err := c.RequestColumns(r)
			require.NoError(t, err)
			require.NotEmpty(t, refs.Columns)

			where, _, err := b.WhereByRequest(r, 1)
			require.NoError(t, err)
			count, err := b.CountByRequest(r)
			require.NoError(t, err)
			order, err := b.OrderByRequest(r)
			require.NoError(t, err)
			joins, err := b.JoinByRequestInSchema(r, "main")
			require.NoError(t, err)
			group := b.GroupByClause(r)
			sql := strings.Join(append(joins, where, count, group, order), " ")

			for _, target := range refs.JoinTargets {
				sql = strings.Replace(sql, sqlgen.TableRef("main", target.Table), "", 1)
			}
			sql = strings.Replace(sql, `AS "count"`, "", 1)
			for _, col := range refs.Columns {
				quoted, err := sqlgen.QuoteIdent(col)
				require.NoError(t, err)
				require.Contains(t, sql, quoted, "listed, but not in the SQL")
				sql = strings.ReplaceAll(sql, quoted, "")
			}
			require.NotContains(t, sql, `"`, "in the SQL, but not listed")
		})
	}
}
