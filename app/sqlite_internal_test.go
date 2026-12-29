package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mock"
	"github.com/prest/prest/v2/adapters/mysql"
	"github.com/prest/prest/v2/adapters/postgres"
	"github.com/prest/prest/v2/adapters/sqlite"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/registry"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"
)

func TestAdapterEngineName_SQLite(t *testing.T) {
	t.Parallel()
	require.Equal(t, "sqlite", adapterEngineName(sqlite.New(&config.Prest{})))
}

func TestScopedConfig_SQLite(t *testing.T) {
	t.Parallel()

	root := &config.Prest{SQLitePath: "/root.db", SQLiteReadOnly: true, PGURL: "sqlite:///root.db"}
	root.AuthSchema, root.QueriesConf.Schema = "main", "main"

	got := scopedConfig(root, &config.DatabaseConf{
		Alias: "a", Engine: config.EngineSQLite, Path: "/a.db", ReadOnly: true, URL: "sqlite:///a.db?mode=ro",
	})
	require.Equal(t, "/a.db", got.SQLitePath)
	require.True(t, got.SQLiteReadOnly)
	require.Equal(t, "sqlite:///a.db?mode=ro", got.PGURL)

	got = scopedConfig(root, &config.DatabaseConf{Alias: "b", Engine: config.EngineSQLite, Path: "/b.db"})
	require.Empty(t, got.PGURL, "the root url must not leak into an entry")
	require.False(t, got.SQLiteReadOnly)

	// A postgres entry under a sqlite root has no file, url or sqlite schema.
	got = scopedConfig(root, &config.DatabaseConf{Alias: "pg", Engine: config.EnginePostgres})
	require.Empty(t, got.SQLitePath)
	require.False(t, got.SQLiteReadOnly)
	require.Empty(t, got.PGURL)

	root.Engine = config.EngineSQLite
	got = scopedConfig(root, &config.DatabaseConf{Alias: "pg", Engine: config.EnginePostgres})
	require.Equal(t, "public", got.AuthSchema)
	require.Equal(t, "public", got.QueriesConf.Schema)
	require.Equal(t, "main", root.AuthSchema, "the root config must not be modified")

	// A sqlite entry under a postgres root gets the sqlite schema.
	pgRoot := &config.Prest{AuthSchema: "public", PGURL: "postgres://h/db"}
	got = scopedConfig(pgRoot, &config.DatabaseConf{Alias: "a", Engine: config.EngineSQLite, Path: "/a.db"})
	require.Equal(t, "main", got.AuthSchema)
	require.Equal(t, "main", got.QueriesConf.Schema)
	require.Empty(t, got.PGURL)
}

// Migrations run per alias and skip the unreachable one.
func TestEnsureSchemaMigrated_SQLiteRegistry(t *testing.T) {
	live := &countingEnsurer{Mock: mock.New(t)}
	down := &countingEnsurer{Mock: mock.New(t)}
	conn, sqlMock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	db := &migrateDBAdapter{db: sqlx.NewDb(conn, "postgres")}
	sqlMock.ExpectExec(`CREATE TABLE IF NOT EXISTS "public"\."prest_users"`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	reg := registry.NewRegistry()
	require.NoError(t, reg.Register("lite", live))
	require.NoError(t, reg.Register("locked", down))
	require.NoError(t, reg.Register("pg", db))
	cfg := &config.Prest{Engine: config.EngineSQLite, AuthSchema: "main"}
	cfg.AuthEnabled, cfg.AuthMigrateOnStartup, cfg.AuthTable = true, true, "prest_users"
	cfg.Databases = []config.DatabaseConf{
		{Alias: "lite", Engine: config.EngineSQLite},
		{Alias: "locked", Engine: config.EngineSQLite},
		{Alias: "pg", Engine: config.EnginePostgres},
	}

	require.NoError(t, ensureSchemaMigrated(cfg, reg, map[string]struct{}{"locked": {}}))
	require.Equal(t, 1, live.authCalls)
	require.Zero(t, down.authCalls)
	require.NoError(t, sqlMock.ExpectationsWereMet(), "a postgres entry migrates into public")
	require.Equal(t, "main", cfg.AuthSchema)
}

// Root engine against default-alias engine. A sqlite default needs main under
// any root, or /auth misses its table. Postgres and mysql roots with a non
// sqlite default keep what they loaded, as before sqlite existed.
func TestNew_RootSchemasFollowDefaultAlias(t *testing.T) {
	cases := []struct {
		description string
		root        string
		entry       string
		loaded      string
		want        string
	}{
		{"postgres root, postgres default is untouched", config.EnginePostgres, config.EnginePostgres, "public", "public"},
		{"postgres root, mysql default is untouched", config.EnginePostgres, config.EngineMySQL, "public", "public"},
		{"postgres root, sqlite default uses main", config.EnginePostgres, config.EngineSQLite, "public", "main"},
		{"mysql root, postgres default is untouched", config.EngineMySQL, config.EnginePostgres, "rootdb", "rootdb"},
		{"mysql root, mysql default is untouched", config.EngineMySQL, config.EngineMySQL, "rootdb", "rootdb"},
		{"mysql root, sqlite default uses main", config.EngineMySQL, config.EngineSQLite, "rootdb", "main"},
		{"sqlite root, postgres default uses public", config.EngineSQLite, config.EnginePostgres, "main", "public"},
		{"sqlite root, mysql default follows its database", config.EngineSQLite, config.EngineMySQL, "main", "shop"},
		{"sqlite root, sqlite default keeps main", config.EngineSQLite, config.EngineSQLite, "main", "main"},
	}

	orig := connectAdapter
	connectAdapter = func(dbCfg *config.Prest, _ *config.DatabaseConf) (adapters.Adapter, error) {
		switch dbCfg.Engine {
		case config.EngineMySQL:
			return mysql.New(dbCfg), nil
		case config.EngineSQLite:
			return sqlite.New(dbCfg), nil
		default:
			return postgres.New(dbCfg), nil
		}
	}
	t.Cleanup(func() { connectAdapter = orig })

	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			cfg := &config.Prest{Engine: tc.root, AuthSchema: tc.loaded}
			cfg.QueriesConf.Schema = tc.loaded
			cfg.Databases = []config.DatabaseConf{{Alias: "a", Engine: tc.entry, Database: "shop"}}

			_, err := New(cfg)
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.AuthSchema)
			require.Equal(t, tc.want, cfg.QueriesConf.Schema)
		})
	}
}

// An operator's schema choice reaches postgres under a sqlite root unchanged;
// only the sqlite default is replaced.
func TestSQLiteRoot_ExplicitSchemaKeptForPostgres(t *testing.T) {
	for _, schema := range []string{"main", "public", "custom"} {
		t.Run(schema, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "prest.toml")
			require.NoError(t, os.WriteFile(path, []byte("engine = \"sqlite\"\n[sqlite]\npath = \"/srv/a.db\"\n"+
				"[auth]\nschema = \""+schema+"\"\n[queries]\nschema = \""+schema+"\"\n"), 0o600))
			t.Setenv("PREST_CONF", path)
			cfg, err := config.Load()
			require.NoError(t, err)

			scoped := scopedConfig(cfg, &config.DatabaseConf{Alias: "pg", Engine: config.EnginePostgres})
			require.Equal(t, schema, scoped.AuthSchema)
			require.Equal(t, schema, scoped.QueriesConf.Schema)

			alignRootSchemas(cfg, postgres.New(&scoped), "")
			require.Equal(t, schema, cfg.AuthSchema)
			require.Equal(t, schema, cfg.QueriesConf.Schema)
		})
	}
}
