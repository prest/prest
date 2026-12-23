package mysql

import (
	"testing"

	"github.com/prest/prest/v2/adapters/mysql/statements"
	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
)

// TestTableClauseNamesRowDatabase pins that, without a registry, each table
// row carries its own database (TABLE_SCHEMA) so the ACL decides per row.
func TestTableClauseNamesRowDatabase(t *testing.T) {
	t.Parallel()

	plain := testCfg()
	plain.PGDatabase = "shop"
	plain.AllowedDatabases = []string{"other"}

	reg := testCfg()
	reg.PGDatabase = "other"
	reg.Databases = []config.DatabaseConf{{Alias: "archive", Database: "other"}}

	t.Run("no registry names the database", func(t *testing.T) {
		got := New(plain).(*Adapter).TableClause()
		require.Contains(t, got, "TABLE_SCHEMA AS `database`")
		require.Contains(t, got, "`schema`, `name`, `type`, `owner`, `database`")
		require.Equal(t, statements.TablesFromServed, got)
	})

	t.Run("registry keeps the original clause", func(t *testing.T) {
		got := New(reg).(*Adapter).TableClause()
		require.Equal(t, statements.TablesFrom, got)
		require.NotContains(t, got, "`database`")
	})

	t.Run("nil cfg uses the served clause", func(t *testing.T) {
		require.Equal(t, statements.TablesFromServed, (&Adapter{}).TableClause())
	})

	t.Run("where is unchanged in both modes", func(t *testing.T) {
		require.Equal(t, "WHERE 1=1 AND `schema` IN ('shop', 'other')", New(plain).(*Adapter).TableWhere(""))
		require.Equal(t, "WHERE 1=1 AND `schema` = 'other'", New(reg).(*Adapter).TableWhere(""))
	})
}
