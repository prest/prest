package config

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var sqliteTestEnv = []string{
	"DATABASE_URL", "PREST_DB_URL", "PREST_PG_URL", "PREST_ENGINE",
	"PREST_DB_SQLITE_PATH", "PREST_SQLITE_PATH",
	"PREST_DB_HOST", "PREST_PG_HOST", "PREST_DB_PORT", "PREST_PG_PORT",
	"PREST_DB_USER", "PREST_PG_USER", "PREST_DB_PASS", "PREST_PG_PASS",
	"PREST_DB_DATABASE", "PREST_PG_DATABASE",
	"PREST_DB_SSL_MODE", "PREST_PG_SSL_MODE",
	"PREST_DB_SSL_CERT", "PREST_PG_SSL_CERT",
	"PREST_DB_SSL_KEY", "PREST_PG_SSL_KEY",
	"PREST_DB_SSL_ROOTCERT", "PREST_PG_SSL_ROOTCERT",
	"PREST_PG_MAXOPENCONN", "PREST_DB_MAXOPENCONN",
	"PREST_PG_ALLOWED_DATABASES", "PREST_DB_ALLOWED_DATABASES",
	"PREST_AUTH_SCHEMA", "PREST_DB_AUTH_SCHEMA",
	"PREST_QUERIES_SCHEMA", "PREST_DB_QUERIES_SCHEMA",
	EnvConfigJSON, EnvConfigJSONB64,
}

func loadSQLiteTOML(t *testing.T, body string, env map[string]string) (*Prest, string, error) {
	t.Helper()
	for _, key := range sqliteTestEnv {
		unsetEnvForTest(t, key)
	}
	unsetRegistryEnv(t)
	for key, val := range env {
		t.Setenv(key, val)
	}
	conf := filepath.Join(t.TempDir(), "prest.toml")
	require.NoError(t, os.WriteFile(conf, []byte(body), 0o600))
	t.Setenv("PREST_CONF", conf)

	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))

	cfg, err := Load()
	return cfg, logs.String(), err
}

func absPath(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	require.NoError(t, err)
	return abs
}

func TestLoadSQLiteRoot(t *testing.T) {
	tests := []struct {
		name     string
		toml     string
		env      map[string]string
		path     string
		readOnly bool
		database string
	}{
		{
			name: "toml path setting, relative",
			toml: "engine = \"sqlite\"\n[sqlite]\npath = \"data/shop.db\"\n",
			path: "data/shop.db", database: "shop",
		},
		{
			name: "neutral env path",
			env:  map[string]string{"PREST_ENGINE": "SQLite", "PREST_DB_SQLITE_PATH": "/srv/a.sqlite3"},
			path: "/srv/a.sqlite3", database: "a",
		},
		{
			name: "legacy env path",
			env:  map[string]string{"PREST_ENGINE": "sqlite", "PREST_SQLITE_PATH": "/srv/b"},
			path: "/srv/b", database: "b",
		},
		{
			name: "pg.url read only wins over path",
			toml: "engine = \"sqlite\"\n[sqlite]\npath = \"/srv/ignored.db\"\n[pg]\nurl = \"sqlite:///srv/my%20dir/u.db?mode=ro\"\n",
			path: "/srv/my dir/u.db", readOnly: true, database: "u",
		},
		{
			name: "DATABASE_URL wins over pg.url",
			env: map[string]string{
				"PREST_ENGINE": "sqlite",
				"PREST_DB_URL": "sqlite:///srv/first.db?mode=ro",
				"DATABASE_URL": "sqlite:///srv/second.db?mode=rw",
			},
			path: "/srv/second.db", database: "second",
		},
		{
			name: "explicit database name",
			toml: "engine = \"sqlite\"\n[sqlite]\npath = \"/srv/my.shop.db\"\n[pg]\ndatabase = \"store\"\n",
			path: "/srv/my.shop.db", database: "store",
		},
		{
			name: "memory is an ordinary file name",
			toml: "engine = \"sqlite\"\n[sqlite]\npath = \":memory:\"\n[pg]\ndatabase = \"m\"\n",
			path: ":memory:", database: "m",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _, err := loadSQLiteTOML(t, tt.toml, tt.env)
			require.NoError(t, err)
			require.Equal(t, EngineSQLite, cfg.Engine)
			require.Equal(t, absPath(t, tt.path), cfg.SQLitePath)
			require.Equal(t, tt.readOnly, cfg.SQLiteReadOnly)
			require.Equal(t, tt.database, cfg.PGDatabase)
		})
	}
}

func TestLoadSQLitePoolSettings(t *testing.T) {
	cfg, _, err := loadSQLiteTOML(t, "engine = \"sqlite\"\n[sqlite]\npath = \"/srv/a.db\"\n[pg]\nmaxopenconn = 3\nmaxidleconn = 2\nconntimeout = 7\ncache = false\n", nil)
	require.NoError(t, err)
	require.Equal(t, 3, cfg.PGMaxOpenConn)
	require.Equal(t, 2, cfg.PGMaxIdleConn)
	require.Equal(t, 7, cfg.PGConnTimeout)
	require.False(t, cfg.PGCache)

	for _, key := range []string{"PREST_PG_MAXIDLECONN", "PREST_PG_MAXOPENCONN", "PREST_PG_CONNTIMEOUT", "PREST_PG_CACHE"} {
		t.Run(key, func(t *testing.T) {
			_, _, err := loadSQLiteTOML(t, "engine = \"sqlite\"\n", map[string]string{key: "x"})
			require.Error(t, err)
		})
	}
}

func TestLoadSQLiteEntries(t *testing.T) {
	body := `
[pg]
host = "pg.internal"
user = "pguser"
pass = "pgpass"
database = "pgdb"
timezone = "America/Sao_Paulo"
maxopenconn = 4

[[databases]]
alias = "plain"
engine = "sqlite"
path = "data/shop.db"

[[databases]]
alias = "named"
engine = "sqlite"
path = "/srv/x.db"
database = "public_name"
- = true

[[databases]]
alias = "fromurl"
url = "sqlite:///srv/ro.db?mode=ro"
path = "/srv/ignored.db"

[[databases]]
alias = "odd"
engine = "sqlite"
path = "/srv/has space.db"
`
	cfg, _, err := loadSQLiteTOML(t, body, map[string]string{
		"DATABASE_ALIAS_1": "envdb",
		"DATABASE_URL_1":   "sqlite:///srv/env.db?mode=ro",
	})
	require.NoError(t, err)

	want := map[string]DatabaseConf{
		"plain":   {Path: absPath(t, "data/shop.db"), Database: "shop"},
		"named":   {Path: absPath(t, "/srv/x.db"), Database: "public_name"},
		"fromurl": {Path: absPath(t, "/srv/ro.db"), Database: "ro", ReadOnly: true},
		"odd":     {Path: absPath(t, "/srv/has space.db"), Database: "odd"},
		"envdb":   {Path: absPath(t, "/srv/env.db"), Database: "env", ReadOnly: true},
	}
	require.Len(t, cfg.Databases, len(want))
	for _, db := range cfg.Databases {
		exp := want[db.Alias]
		require.Equal(t, EngineSQLite, db.Engine, db.Alias)
		require.Equal(t, exp.Path, db.Path, db.Alias)
		require.Equal(t, exp.Database, db.Database, db.Alias)
		require.Equal(t, exp.ReadOnly, db.ReadOnly, db.Alias)
		require.Empty(t, db.Host, db.Alias)
		require.Empty(t, db.User, db.Alias)
		require.Empty(t, db.Pass, db.Alias)
		require.Zero(t, db.Port, db.Alias)
		require.Zero(t, db.SSL, db.Alias)
		require.Empty(t, db.Timezone, db.Alias)
		require.Equal(t, 4, db.MaxOpenConn, db.Alias)
	}
	require.Equal(t, "public", cfg.AuthSchema)
}

func TestLoadSQLiteRootRegistryWithoutRootPath(t *testing.T) {
	cfg, _, err := loadSQLiteTOML(t, "engine = \"sqlite\"\n[[databases]]\nalias = \"a\"\npath = \"/srv/a.db\"\n", nil)
	require.NoError(t, err)
	require.Empty(t, cfg.SQLitePath)
	require.Empty(t, cfg.PGDatabase)
	require.Equal(t, "a", cfg.Databases[0].Database)
}

func TestLoadSQLiteFailsClosed(t *testing.T) {
	const root = "engine = \"sqlite\"\n"
	const rootOK = root + "[sqlite]\npath = \"/srv/a.db\"\n"
	entry := func(body string) string {
		return "[[databases]]\nalias = \"e\"\n" + body
	}
	tests := []struct {
		name string
		toml string
		env  map[string]string
		want string
	}{
		{name: "root without path", toml: root, want: "root requires sqlite.path"},
		{name: "root name is a path", toml: rootOK + "[pg]\ndatabase = \"/srv/a.db\"\n", want: "set the file with sqlite.path"},
		{name: "root name not derivable", toml: root + "[sqlite]\npath = \"/srv/a b.db\"\n", want: "set pg.database"},
		{name: "root postgres url", toml: rootOK, env: map[string]string{"DATABASE_URL": "postgres://u:S3CRET@h/db"}, want: "root url scheme is not sqlite"},
		{name: "root unparsable other url", toml: rootOK, env: map[string]string{"PREST_DB_URL": "postgres://u:S3CRET@h:x/db"}, want: "root url scheme is not sqlite"},
		{name: "root bad sqlite url", toml: root, env: map[string]string{"DATABASE_URL": "sqlite://u:S3CRET@/a.db"}, want: "user info"},
		{name: "root unparsable sqlite url", toml: root, env: map[string]string{"DATABASE_URL": "sqlite://u:S3CRET/a.db"}, want: "cannot parse"},
		{name: "sqlite url on postgres root", env: map[string]string{"DATABASE_URL": "sqlite://u:S3CRET@/a.db"}, want: "root sqlite url requires engine sqlite"},
		{name: "sqlite url on mysql root", toml: "engine = \"mysql\"\n[pg]\nuser = \"u\"\ndatabase = \"d\"\n", env: map[string]string{"PREST_DB_URL": "sqlite:///srv/a.db"}, want: "root sqlite url requires engine sqlite"},
		{name: "allowed databases", toml: rootOK + "[pg]\nallowed_databases = [\"a\"]\n", want: "pg.allowed_databases"},
		{name: "entry without path", toml: rootOK + entry(""), want: "requires path"},
		{name: "entry never inherits root path", toml: rootOK + entry("engine = \"sqlite\"\n"), want: "requires path"},
		{name: "entry postgres url", toml: entry("engine = \"sqlite\"\nurl = \"postgres://u:S3CRET@h/db\"\n"), want: "database e: url scheme is not sqlite"},
		{name: "entry bad sqlite url", toml: entry("url = \"sqlite://h/a.db\"\n"), want: "host"},
		{name: "entry sqlite url other engine", toml: entry("engine = \"postgres\"\nurl = \"sqlite://u:S3CRET@/a.db\"\n"), want: "database e: sqlite url requires engine sqlite"},
		{name: "env entry postgres url under sqlite root", toml: rootOK, env: map[string]string{"DATABASE_ALIAS_1": "e", "DATABASE_URL_1": "postgres://u:S3CRET@h/db"}, want: "url scheme is not sqlite"},
		{name: "entry connection fields", toml: entry("engine = \"sqlite\"\npath = \"/srv/a.db\"\nhost = \"h\"\nport = 1\nuser = \"u\"\npass = \"S3CRET\"\n[databases.ssl]\nmode = \"require\"\ncert = \"c\"\nkey = \"k\"\nrootcert = \"r\"\n"), want: "host, port, user, pass, ssl.mode, ssl.cert, ssl.key, ssl.rootcert"},
		{name: "entry name is a path", toml: entry("engine = \"sqlite\"\npath = \"/srv/a.db\"\ndatabase = \"../a\"\n"), want: "database must be a name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, logs, err := loadSQLiteTOML(t, tt.toml, tt.env)
			require.ErrorIs(t, err, ErrSQLiteConfig)
			require.Contains(t, err.Error(), tt.want)
			require.NotContains(t, err.Error(), "S3CRET")
			require.NotContains(t, logs, "S3CRET")
		})
	}
}

func TestLoadSQLiteViperDefaultsAreSilent(t *testing.T) {
	cfg, logs, err := loadSQLiteTOML(t, "engine = \"sqlite\"\n[sqlite]\npath = \"/srv/a.db\"\n", nil)
	require.NoError(t, err)
	require.NotContains(t, logs, "do not apply to the sqlite connection")
	require.Empty(t, cfg.PGHost)
	require.Empty(t, cfg.PGUser)
	require.Empty(t, cfg.PGPass)
	require.Empty(t, cfg.PGSSLMode)
	require.Zero(t, cfg.PGPort)
}

func TestLoadSQLiteWarnsOnceWithoutValues(t *testing.T) {
	cfg, logs, err := loadSQLiteTOML(t,
		"engine = \"sqlite\"\n[sqlite]\npath = \"/srv/a.db\"\n[pg]\nhost = \"secret-host\"\nport = 9999\n[pg.ssl]\nkey = \"secret-key\"\n",
		map[string]string{"PREST_PG_PASS": "S3CRET", "PREST_DB_USER": "secret-user"})
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(logs, "do not apply to the sqlite connection"))
	require.NotContains(t, logs, "ignored")
	for _, key := range []string{"pg.host", "pg.port", "pg.user", "pg.pass", "pg.ssl.key"} {
		require.Contains(t, logs, key)
	}
	for _, value := range []string{"secret-host", "9999", "secret-user", "S3CRET", "secret-key"} {
		require.NotContains(t, logs, value)
	}
	require.Empty(t, cfg.PGHost)
	require.Empty(t, cfg.PGUser)
	require.Empty(t, cfg.PGPass)
}

func TestLoadSQLiteSchemas(t *testing.T) {
	const rootOK = "engine = \"sqlite\"\n[sqlite]\npath = \"/srv/a.db\"\n"
	cfg, _, err := loadSQLiteTOML(t, rootOK, nil)
	require.NoError(t, err)
	require.Equal(t, "main", cfg.AuthSchema)
	require.Equal(t, "main", cfg.QueriesConf.Schema)

	cfg, _, err = loadSQLiteTOML(t, rootOK+"[auth]\nschema = \"public\"\n[queries]\nschema = \"other\"\n", nil)
	require.NoError(t, err)
	require.Equal(t, "public", cfg.AuthSchema)
	require.Equal(t, "other", cfg.QueriesConf.Schema)
}

func TestApplySQLiteRegistrySchemas(t *testing.T) {
	t.Parallel()

	require.NotPanics(t, func() { ApplySQLiteRegistrySchemas(nil) })

	cfg := &Prest{AuthSchema: "public", QueriesConf: QueriesConf{Schema: "public"}}
	ApplySQLiteRegistrySchemas(cfg)
	require.Equal(t, "main", cfg.AuthSchema)
	require.Equal(t, "main", cfg.QueriesConf.Schema)

	cfg = &Prest{AuthSchema: "a", QueriesConf: QueriesConf{Schema: "q"}, authSchemaSet: true, queriesSchemaSet: true}
	ApplySQLiteRegistrySchemas(cfg)
	require.Equal(t, "a", cfg.AuthSchema)
	require.Equal(t, "q", cfg.QueriesConf.Schema)
}

func TestLoadSQLiteIgnoredInConfigJSON(t *testing.T) {
	cfg, logs, err := loadSQLiteTOML(t, "engine = \"sqlite\"\n[sqlite]\npath = \"/srv/a.db\"\n",
		map[string]string{EnvConfigJSON: `{"sqlite":{"path":"/srv/other.db"}}`})
	require.NoError(t, err)
	require.Equal(t, absPath(t, "/srv/a.db"), cfg.SQLitePath)
	require.Contains(t, logs, "ignoring infrastructure key")
	require.Contains(t, logs, "sqlite")
}

func TestParseSQLiteURL(t *testing.T) {
	t.Parallel()

	valid := []struct {
		raw      string
		path     string
		readOnly bool
	}{
		{raw: "sqlite:///srv/a.db", path: "/srv/a.db"},
		{raw: "SQLite:///srv/a.db?mode=ro", path: "/srv/a.db", readOnly: true},
		{raw: "sqlite:///srv/a.db?mode=rw", path: "/srv/a.db"},
		{raw: "sqlite:///srv/a%3Fb%23c.db", path: "/srv/a?b#c.db"},
	}
	for _, tt := range valid {
		path, readOnly, err := ParseSQLiteURL(tt.raw)
		require.NoError(t, err, tt.raw)
		require.Equal(t, tt.path, path, tt.raw)
		require.Equal(t, tt.readOnly, readOnly, tt.raw)
	}

	invalid := map[string]string{
		"sqlite://host/a.db":                  "host",
		"sqlite://host:1/a.db":                "host",
		"sqlite://:1/a.db":                    "host",
		"sqlite://u:S3CRET@/a.db":             "user info",
		"sqlite://u:S3CRET@host/a.db":         "user info",
		"sqlite:///a.db#frag":                 "fragment",
		"sqlite:///a.db#":                     "fragment",
		"sqlite:a.db":                         "sqlite:///",
		"sqlite:/a.db":                        "sqlite:///",
		"sqlite:///a.db?mode=memory":          "mode must be ro or rw",
		"sqlite:///a.db?mode=":                "mode must be ro or rw",
		"sqlite:///a.db?cache=shared":         "only the mode option",
		"sqlite:///a.db?vfs=x":                "only the mode option",
		"sqlite:///a.db?mode=ro&mode=rw":      "repeated",
		"sqlite:///a.db?mode=ro;cache=shared": "invalid query",
		"sqlite://":                           "empty path",
		"sqlite:///":                          "empty path",
		"sqlite:///a%00b.db":                  "NUL",
		"sqlite:///a\x00b.db":                 "NUL",
		"sqlite://u:S3CRET/a.db":              "cannot parse",
		"postgres://u:S3CRET@h/db":            "scheme is not sqlite",
		"":                                    "scheme is not sqlite",
	}
	for raw, want := range invalid {
		path, readOnly, err := ParseSQLiteURL(raw)
		require.ErrorIs(t, err, ErrSQLiteConfig, raw)
		require.Contains(t, err.Error(), want, raw)
		require.NotContains(t, err.Error(), "S3CRET", raw)
		require.Empty(t, path, raw)
		require.False(t, readOnly, raw)
	}
}

func TestSQLiteFilePath(t *testing.T) {
	t.Parallel()

	require.Equal(t, "C:/x/a.db", sqliteFilePath("windows", "/C:/x/a.db"))
	require.Equal(t, "c:", sqliteFilePath("windows", "/c:"))
	require.Equal(t, "/srv/a.db", sqliteFilePath("windows", "/srv/a.db"))
	require.Equal(t, "/1:/a.db", sqliteFilePath("windows", "/1:/a.db"))
	require.Equal(t, "/C:/x/a.db", sqliteFilePath("linux", "/C:/x/a.db"))
}

func TestSQLiteDatabaseName(t *testing.T) {
	t.Parallel()

	for path, want := range map[string]string{
		"/srv/shop.db":           "shop",
		"shop":                   "shop",
		"/srv/my-shop_1.sqlite3": "my-shop_1",
		"/srv/my.shop.db":        "",
		"/srv/.db":               "",
		"/srv/a b.db":            "",
		"":                       "",
		"/":                      "",
		"/srv/" + strings.Repeat("a", 64) + ".db": "",
	} {
		require.Equal(t, want, SQLiteDatabaseName(path), path)
	}
}

func TestLoadRegistryRootAndEntryEngines(t *testing.T) {
	const (
		sqliteRoot   = "engine = \"sqlite\"\n[sqlite]\npath = \"/srv/shop.db\"\n[pg]\ntimezone = \"America/Sao_Paulo\"\n"
		postgresRoot = "engine = \"postgres\"\n[pg]\nhost = \"root-h\"\nport = 6000\nuser = \"root-u\"\npass = \"root-p\"\ndatabase = \"rootdb\"\ntimezone = \"America/Sao_Paulo\"\n[pg.ssl]\nmode = \"require\"\n"
		mysqlRoot    = "engine = \"mysql\"\n[pg]\nhost = \"root-h\"\nport = 6000\nuser = \"root-u\"\npass = \"root-p\"\ndatabase = \"rootdb\"\ntimezone = \"America/Sao_Paulo\"\n[pg.ssl]\nmode = \"require\"\n"
		pgEntry      = "engine = \"postgres\"\n"
		mysqlEntry   = "engine = \"mysql\"\nuser = \"u\"\ndatabase = \"d\"\n"
		sqliteEntry  = "engine = \"sqlite\"\npath = \"/srv/e.db\"\n"
		zone         = "America/Sao_Paulo"
	)
	inherited := DatabaseConf{Host: "root-h", Port: 6000, User: "root-u", Pass: "root-p", Database: "rootdb", SSL: DatabaseSSLConf{Mode: "require"}}
	inheritedPG := inherited
	inheritedPG.Timezone = zone
	ownMySQL := DatabaseConf{Port: 3306, User: "u", Database: "d", SSL: DatabaseSSLConf{Mode: "disable"}}
	mysqlUnderMySQL := inherited
	mysqlUnderMySQL.User, mysqlUnderMySQL.Database = "u", "d"
	sqliteProfile := DatabaseConf{Database: "e"}

	tests := []struct {
		name  string
		root  string
		entry string
		want  DatabaseConf
	}{
		{name: "postgres root, postgres entry", root: postgresRoot, entry: pgEntry, want: inheritedPG},
		{name: "postgres root, mysql entry", root: postgresRoot, entry: mysqlEntry, want: ownMySQL},
		{name: "postgres root, sqlite entry", root: postgresRoot, entry: sqliteEntry, want: sqliteProfile},
		{name: "mysql root, postgres entry", root: mysqlRoot, entry: pgEntry, want: inherited},
		{name: "mysql root, mysql entry", root: mysqlRoot, entry: mysqlEntry, want: mysqlUnderMySQL},
		{name: "mysql root, sqlite entry", root: mysqlRoot, entry: sqliteEntry, want: sqliteProfile},
		{name: "sqlite root, postgres entry", root: sqliteRoot, entry: pgEntry, want: DatabaseConf{
			Host: "127.0.0.1", Port: 5432, User: "postgres", Pass: "postgres", Database: "prest",
			SSL: DatabaseSSLConf{Mode: "disable"}, Timezone: zone,
		}},
		{name: "sqlite root, postgres entry with its own settings", root: sqliteRoot,
			entry: pgEntry + "host = \"h\"\nport = 1\nuser = \"u\"\npass = \"p\"\ndatabase = \"d\"\ntimezone = \"UTC\"\n[databases.ssl]\nmode = \"require\"\n",
			want:  DatabaseConf{Host: "h", Port: 1, User: "u", Pass: "p", Database: "d", SSL: DatabaseSSLConf{Mode: "require"}, Timezone: "UTC"}},
		{name: "sqlite root, mysql entry", root: sqliteRoot, entry: mysqlEntry, want: ownMySQL},
		{name: "sqlite root, sqlite entry", root: sqliteRoot, entry: sqliteEntry, want: sqliteProfile},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _, err := loadSQLiteTOML(t, tt.root+"[[databases]]\nalias = \"e\"\n"+tt.entry, nil)
			require.NoError(t, err)
			require.Len(t, cfg.Databases, 1)
			got := cfg.Databases[0]
			require.Equal(t, tt.want.Host, got.Host)
			require.Equal(t, tt.want.Port, got.Port)
			require.Equal(t, tt.want.User, got.User)
			require.Equal(t, tt.want.Pass, got.Pass)
			require.Equal(t, tt.want.Database, got.Database)
			require.Equal(t, tt.want.SSL, got.SSL)
			require.Equal(t, tt.want.Timezone, got.Timezone)
			require.Equal(t, 10, got.MaxOpenConn)
			require.Equal(t, 10, cfg.PGConnTimeout)
		})
	}
}

func TestLoadSQLiteRootPGKeysReachPostgresEntry(t *testing.T) {
	const root = "engine = \"sqlite\"\n[sqlite]\npath = \"/srv/shop.db\"\n"
	const entry = "[[databases]]\nalias = \"p\"\nengine = \"postgres\"\n"
	const file = root + "[pg]\nhost = \"root-h\"\nport = 6000\nuser = \"root-u\"\npass = \"S3CRET\"\ndatabase = \"store\"\nmaxopenconn = 4\n" +
		"[pg.ssl]\nmode = \"verify-full\"\ncert = \"/c.pem\"\nkey = \"/k.pem\"\nrootcert = \"/ca.pem\"\n"
	fromRoot := DatabaseConf{
		Host: "root-h", Port: 6000, User: "root-u", Pass: "S3CRET",
		SSL: DatabaseSSLConf{Mode: "verify-full", Cert: "/c.pem", Key: "/k.pem", RootCert: "/ca.pem"},
	}
	tests := []struct {
		name string
		toml string
		env  map[string]string
		want DatabaseConf
	}{
		{name: "toml", toml: file + entry, want: fromRoot},
		{name: "env", toml: root + entry, want: fromRoot, env: map[string]string{
			"PREST_PG_HOST": "root-h", "PREST_DB_PORT": "6000", "PREST_PG_USER": "root-u", "PREST_DB_PASS": "S3CRET",
			"PREST_PG_DATABASE": "store", "PREST_PG_MAXOPENCONN": "4",
			"PREST_PG_SSL_MODE": "verify-full", "PREST_DB_SSL_CERT": "/c.pem",
			"PREST_PG_SSL_KEY": "/k.pem", "PREST_DB_SSL_ROOTCERT": "/ca.pem",
		}},
		{
			name: "entry values win",
			toml: file + entry + "host = \"h\"\nport = 1\nuser = \"u\"\npass = \"p\"\ndatabase = \"d\"\n[databases.ssl]\nmode = \"require\"\ncert = \"ec\"\nkey = \"ek\"\nrootcert = \"er\"\n",
			want: DatabaseConf{Host: "h", Port: 1, User: "u", Pass: "p", Database: "d",
				SSL: DatabaseSSLConf{Mode: "require", Cert: "ec", Key: "ek", RootCert: "er"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, logs, err := loadSQLiteTOML(t, tt.toml, tt.env)
			require.NoError(t, err)
			got := cfg.Databases[0]
			if tt.want.Database == "" {
				tt.want.Database = "prest"
			}
			require.Equal(t, tt.want.Host, got.Host)
			require.Equal(t, tt.want.Port, got.Port)
			require.Equal(t, tt.want.User, got.User)
			require.Equal(t, tt.want.Pass, got.Pass)
			require.Equal(t, tt.want.Database, got.Database)
			require.Equal(t, tt.want.SSL, got.SSL)
			require.Equal(t, 4, got.MaxOpenConn)
			require.Equal(t, "store", cfg.PGDatabase)
			require.Empty(t, cfg.PGHost)
			require.Zero(t, cfg.PGPort)
			require.Empty(t, cfg.PGUser)
			require.Empty(t, cfg.PGPass)
			require.Empty(t, cfg.PGSSLMode)
			require.Empty(t, cfg.PGSSLCert)
			require.Empty(t, cfg.PGSSLKey)
			require.Empty(t, cfg.PGSSLRootCert)
			require.Contains(t, logs, "do not apply to the sqlite connection")
			require.NotContains(t, logs, "S3CRET")
		})
	}
}

func TestLoadSQLiteRootInvalidPGPort(t *testing.T) {
	_, _, err := loadSQLiteTOML(t, "engine = \"sqlite\"\n[sqlite]\npath = \"/srv/shop.db\"\n", map[string]string{"PREST_PG_PORT": "x"})
	require.ErrorContains(t, err, "pg.port")
}

func TestLoadSQLiteRootMySQLEntryRequiresUserAndDatabase(t *testing.T) {
	for _, entry := range []string{"database = \"d\"\n", "user = \"u\"\n"} {
		_, _, err := loadSQLiteTOML(t, "engine = \"sqlite\"\n[sqlite]\npath = \"/srv/shop.db\"\n[[databases]]\nalias = \"m\"\nengine = \"mysql\"\n"+entry, nil)
		require.ErrorIs(t, err, ErrMySQLConfig, entry)
	}
}

func TestApplyPostgresRegistrySchemas(t *testing.T) {
	t.Parallel()

	require.NotPanics(t, func() { ApplyPostgresRegistrySchemas(nil) })

	cfg := &Prest{AuthSchema: "main", QueriesConf: QueriesConf{Schema: "main"}}
	ApplyPostgresRegistrySchemas(cfg)
	require.Equal(t, "public", cfg.AuthSchema)
	require.Equal(t, "public", cfg.QueriesConf.Schema)

	cfg = &Prest{AuthSchema: "main", QueriesConf: QueriesConf{Schema: "main"}, authSchemaSet: true, queriesSchemaSet: true}
	ApplyPostgresRegistrySchemas(cfg)
	require.Equal(t, "main", cfg.AuthSchema)
	require.Equal(t, "main", cfg.QueriesConf.Schema)

	// A config built in Go has no record of explicit values, so any schema other
	// than the SQLite default is kept.
	cfg = &Prest{AuthSchema: "custom", QueriesConf: QueriesConf{Schema: "custom"}}
	ApplyPostgresRegistrySchemas(cfg)
	require.Equal(t, "custom", cfg.AuthSchema)
	require.Equal(t, "custom", cfg.QueriesConf.Schema)

	cfg = &Prest{}
	ApplyPostgresRegistrySchemas(cfg)
	require.Equal(t, "public", cfg.AuthSchema)
	require.Equal(t, "public", cfg.QueriesConf.Schema)
}
