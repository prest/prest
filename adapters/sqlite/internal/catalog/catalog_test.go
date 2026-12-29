package catalog

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlgen"
	"github.com/prest/prest/v2/config"
)

const (
	relationKinds = `type IN ('table', 'view', 'virtual')`
	ownNames      = `lower(name) NOT GLOB 'sqlite_*' AND lower(name) NOT GLOB 'pragma_*'` +
		` AND lower(name) NOT IN ('json_each', 'json_tree', 'jsonb_each', 'jsonb_tree',` +
		` 'generate_series', 'dbstat', 'bytecode', 'tables_used')`
	servedRelations = `FROM pragma_table_list WHERE schema = 'main' AND ` + relationKinds + ` AND ` + ownNames
	relationKind    = `CASE type WHEN 'view' THEN 'view' ELSE 'table' END AS "type"`
)

func plain() *Catalog { return New(&config.Prest{PGDatabase: "shop"}) }

func registry() *Catalog {
	return New(&config.Prest{PGDatabase: "shop", Databases: []config.DatabaseConf{{Alias: "shop"}}})
}

func req(url string) *http.Request { return httptest.NewRequest(http.MethodGet, url, nil) }

// flat folds the layout of a statement so the golden text reads on one line.
func flat(sql string) string {
	sql = strings.Join(strings.Fields(sql), " ")
	return strings.NewReplacer("( ", "(", " )", ")").Replace(sql)
}

func TestDatabases(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, url, where, order, want string
		count                         bool
	}{
		{"plain", "/databases", "", "",
			`SELECT datname FROM (SELECT 'shop' AS datname) d WHERE 1=1 ORDER BY datname ASC`, false},
		{"filter and order", "/databases", `"datname" = ?`, ` ORDER BY "datname" DESC`,
			`SELECT datname FROM (SELECT 'shop' AS datname) d WHERE 1=1 AND "datname" = ? ORDER BY "datname" DESC`, false},
		{"count", "/databases?_count=*", "", "",
			`SELECT COUNT(datname) AS "count" FROM (SELECT 'shop' AS datname) d WHERE 1=1`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := plain()
			clause, count := c.DatabaseClause(req(tc.url))
			require.Equal(t, tc.count, count)
			require.Equal(t, tc.want, flat(clause+c.DatabaseWhere(tc.where)+c.DatabaseOrderBy(tc.order, count)))
		})
	}
}

// The public name is data: quotes and format verbs in it stay inside the literal.
func TestDatabasesQuoteTheName(t *testing.T) {
	t.Parallel()

	clause, _ := New(&config.Prest{PGDatabase: "o'%s"}).DatabaseClause(nil)
	require.Equal(t, `SELECT datname FROM (SELECT 'o''%s' AS datname) d`, flat(clause))
	require.Contains(t, New(&config.Prest{PGDatabase: "o'%s"}).TableClause(), `'o''%s' AS "database"`)
}

// The file path must never reach a listing.
func TestListingsNeverHoldThePath(t *testing.T) {
	t.Parallel()

	c := New(&config.Prest{PGDatabase: "shop", SQLitePath: "/srv/private/shop.db"})
	databases, _ := c.DatabaseClause(nil)
	schemas, _ := c.SchemaClause(nil)
	for _, sql := range []string{databases, schemas, c.TableClause(), c.SchemaTablesClause()} {
		require.NotContains(t, sql, "private")
	}
}

func TestSchemas(t *testing.T) {
	t.Parallel()

	for _, c := range []*Catalog{plain(), registry()} {
		clause, count := c.SchemaClause(req("/schemas"))
		require.False(t, count)
		require.Equal(t, `SELECT schema_name FROM (SELECT 'main' AS schema_name) s ORDER BY schema_name ASC`,
			flat(clause+c.SchemaOrderBy("", count)))
		// The controller appends the filter to the clause.
		require.Equal(t, `SELECT schema_name FROM (SELECT 'main' AS schema_name) s WHERE "schema_name" = ? ORDER BY 1`,
			flat(clause+` WHERE "schema_name" = ?`+c.SchemaOrderBy(" ORDER BY 1", count)))

		clause, count = c.SchemaClause(req("/schemas?_count=*"))
		require.True(t, count)
		require.Equal(t, `SELECT COUNT(schema_name) AS "count" FROM (SELECT 'main' AS schema_name) s`,
			flat(clause+c.SchemaOrderBy("", count)))
	}
}

func TestTables(t *testing.T) {
	t.Parallel()

	const columns = `SELECT schema AS "schema", name AS "name", ` + relationKind + `, NULL AS "owner"`
	const served = `SELECT "schema", "name", "type", "owner", "database" FROM (` +
		columns + `, 'shop' AS "database" ` + servedRelations + `) t`
	const registered = `SELECT "schema", "name", "type", "owner" FROM (` + columns + ` ` + servedRelations + `) t`

	for _, tc := range []struct {
		name         string
		catalog      *Catalog
		where, order string
		want         string
	}{
		{"no registry names the database", plain(), "", "", served + ` WHERE 1=1 ORDER BY "schema", "name"`},
		{"registry leaves it out", registry(), "", "", registered + ` WHERE 1=1 ORDER BY "schema", "name"`},
		{"filter and order", plain(), `"name" = ?`, ` ORDER BY "name" DESC`,
			served + ` WHERE 1=1 AND "name" = ? ORDER BY "name" DESC`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sql := strings.Join([]string{tc.catalog.TableClause(), tc.catalog.TableWhere(tc.where), tc.catalog.TableOrderBy(tc.order)}, " ")
			require.Equal(t, tc.want, flat(sql))
		})
	}
}

// The controllers bind the database first and the schema second.
func TestSchemaTables(t *testing.T) {
	t.Parallel()

	const want = `SELECT name AS "name", schema AS "schema", ? AS "database" ` + servedRelations + ` AND schema = ?`
	for _, c := range []*Catalog{plain(), registry()} {
		require.Equal(t, want+` ORDER BY "name" ASC`,
			flat(c.SchemaTablesClause()+c.SchemaTablesWhere("")+c.SchemaTablesOrderBy("")))
		require.Equal(t, want+` AND "name" = ? ORDER BY "name" DESC`,
			flat(c.SchemaTablesClause()+c.SchemaTablesWhere(`"name" = ?`)+c.SchemaTablesOrderBy(` ORDER BY "name" DESC`)))
	}
}

func TestTableNames(t *testing.T) {
	t.Parallel()

	require.Equal(t, `SELECT name `+servedRelations+` ORDER BY name`, flat(TableNames))
	require.NotContains(t, TableNames, "?")
}

func TestShowTable(t *testing.T) {
	t.Parallel()

	own := regexp.MustCompile(`\b(type IN|lower\(name\))`).ReplaceAllStringFunc(relationKinds+` AND `+ownNames, func(m string) string {
		return strings.NewReplacer("type", "t.type", "name", "t.name").Replace(m)
	})
	require.Equal(t, `SELECT t.schema AS table_schema, t.name AS table_name, c.cid + 1 AS position,`+
		` c.name AS column_name, c.type AS data_type, NULL AS max_length,`+
		` CASE WHEN c."notnull" OR (c.pk > 0 AND upper(c.type) = 'INTEGER' AND SUM(c.pk > 0) OVER () = 1)`+
		` THEN 'NO' ELSE 'YES' END AS is_nullable,`+
		` CASE WHEN c.hidden IN (2, 3) THEN 'ALWAYS' ELSE 'NEVER' END AS is_generated,`+
		` CASE WHEN t.type = 'view' OR c.hidden IN (2, 3) THEN 'NO' ELSE 'YES' END AS is_updatable, c.dflt_value AS default_value`+
		` FROM pragma_table_list(?) AS t JOIN pragma_table_xinfo(t.name, 'main') AS c`+
		` WHERE t.schema = 'main' AND `+own+` AND t.schema = ? AND c.hidden <> 1 ORDER BY c.cid`, flat(ShowTable))
}

// The listing hides exactly what the ACL refuses, so no listed table answers 401
// for being internal and no internal name is advertised.
func TestListingHidesWhatTheACLRefuses(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		"json_each", "json_tree", "jsonb_each", "jsonb_tree", "generate_series", "dbstat", "bytecode", "tables_used",
	} {
		require.True(t, sqlgen.InternalTable(name))
		for _, sql := range []string{plain().TableClause(), registry().TableClause(), plain().SchemaTablesWhere(""), TableNames, ShowTable} {
			require.Contains(t, sql, "'"+name+"'")
		}
	}
	list := regexp.MustCompile(`NOT IN \(([^)]*)\)`).FindStringSubmatch(TableNames)
	require.Len(t, list, 2)
	for _, quoted := range strings.Split(list[1], ",") {
		require.True(t, sqlgen.InternalTable(strings.Trim(strings.TrimSpace(quoted), "'")), quoted)
	}
}

func TestAllowsDatabaseSchema(t *testing.T) {
	t.Parallel()

	for _, c := range []*Catalog{plain(), registry(), New(nil)} {
		require.True(t, c.AllowsDatabaseSchema("shop", "main"))
		for _, schema := range []string{"MAIN", "Main", "temp", "public", "shop", "", "main.main"} {
			require.False(t, c.AllowsDatabaseSchema("shop", schema), schema)
		}
	}
}

func TestNilConfig(t *testing.T) {
	t.Parallel()

	c := New(nil)
	clause, _ := c.DatabaseClause(nil)
	require.Equal(t, `SELECT datname FROM (SELECT '' AS datname) d`, flat(clause))
	require.Contains(t, c.TableClause(), `'' AS "database"`)
}
