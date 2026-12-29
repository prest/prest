package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/prest/prest/v2/internal/ident"
	"github.com/spf13/viper"
)

var ErrSQLiteConfig = errors.New("invalid sqlite configuration")

const (
	sqliteURLPrefix = EngineSQLite + "://"
	sqliteSchema    = "main"
	postgresSchema  = "public"
)

func ParseSQLiteURL(raw string) (path string, readOnly bool, err error) {
	if strings.ContainsRune(raw, 0) {
		return "", false, sqliteError("url contains a NUL byte")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false, sqliteError("cannot parse sqlite url")
	}
	if u.Scheme != EngineSQLite {
		return "", false, sqliteError("url scheme is not sqlite")
	}
	switch {
	case u.User != nil:
		return "", false, sqliteError("sqlite url must not have user info")
	case u.Host != "":
		return "", false, sqliteError("sqlite url must not have a host or port")
	case strings.Contains(raw, "#"):
		return "", false, sqliteError("sqlite url must not have a fragment")
	case !strings.HasPrefix(strings.ToLower(raw), sqliteURLPrefix):
		return "", false, sqliteError("sqlite url must have the form sqlite:///absolute/file")
	case u.Path == "" || u.Path == "/":
		return "", false, sqliteError("sqlite url has an empty path")
	case strings.ContainsRune(u.Path, 0):
		return "", false, sqliteError("sqlite url path contains a NUL byte")
	}
	readOnly, err = sqliteReadOnlyMode(u.RawQuery)
	if err != nil {
		return "", false, err
	}
	return sqliteFilePath(runtime.GOOS, u.Path), readOnly, nil
}

func sqliteError(reason string) error {
	return fmt.Errorf("%w: %s", ErrSQLiteConfig, reason)
}

func sqliteReadOnlyMode(rawQuery string) (bool, error) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return false, sqliteError("sqlite url has an invalid query")
	}
	readOnly := false
	for key, values := range query {
		if key != "mode" {
			return false, sqliteError("sqlite url accepts only the mode option")
		}
		if len(values) != 1 {
			return false, sqliteError("sqlite url mode is repeated")
		}
		if values[0] != "ro" && values[0] != "rw" {
			return false, sqliteError("sqlite url mode must be ro or rw")
		}
		readOnly = values[0] == "ro"
	}
	return readOnly, nil
}

func sqliteFilePath(goos, path string) string {
	if goos == "windows" && len(path) >= 3 && path[0] == '/' && path[2] == ':' && isASCIILetter(path[1]) {
		return path[1:]
	}
	return path
}

func isASCIILetter(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

func SQLiteDatabaseName(path string) string {
	base := filepath.Base(path)
	name := strings.TrimSuffix(base, filepath.Ext(base))
	if !ident.IsSafeSegment(name) {
		return ""
	}
	return name
}

func ApplySQLiteRegistrySchemas(dst *Prest) {
	if dst == nil {
		return
	}
	if !dst.authSchemaSet {
		dst.AuthSchema = sqliteSchema
	}
	if !dst.queriesSchemaSet {
		dst.QueriesConf.Schema = sqliteSchema
	}
}

func ApplyPostgresRegistrySchemas(dst *Prest) {
	if dst == nil {
		return
	}
	if !dst.authSchemaSet && (dst.AuthSchema == "" || dst.AuthSchema == sqliteSchema) {
		dst.AuthSchema = postgresSchema
	}
	if !dst.queriesSchemaSet && (dst.QueriesConf.Schema == "" || dst.QueriesConf.Schema == sqliteSchema) {
		dst.QueriesConf.Schema = postgresSchema
	}
}

func isSQLiteURL(raw string) bool {
	return strings.HasPrefix(strings.ToLower(raw), EngineSQLite+":")
}

func absSQLitePath(path string) string {
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}

func parseSQLiteDBConfig(v *viper.Viper, cfg *Prest) (err error) {
	warnSQLiteUnusedKeys(v)
	if cfg.sqlitePGEntry, err = parseSQLitePostgresEntry(v); err != nil {
		return err
	}
	for _, setting := range []struct {
		key string
		dst *int
	}{
		{"pg.maxidleconn", &cfg.PGMaxIdleConn},
		{"pg.maxopenconn", &cfg.PGMaxOpenConn},
		{"pg.conntimeout", &cfg.PGConnTimeout},
	} {
		if *setting.dst, err = configuredInt(v, setting.key); err != nil {
			return err
		}
	}
	if cfg.PGCache, err = configuredBool(v, "pg.cache"); err != nil {
		return err
	}

	cfg.PGTimezone, _ = validTimezone("pg.timezone", "", configuredString(v, "pg.timezone"))

	cfg.PGURL, _ = mysqlExplicitString(v, "pg.url")
	if env := os.Getenv("DATABASE_URL"); env != "" {
		cfg.PGURL = env
	}
	path, _ := mysqlExplicitString(v, "sqlite.path")
	readOnly := false
	if cfg.PGURL != "" {
		if urlPath, urlReadOnly, urlErr := ParseSQLiteURL(cfg.PGURL); urlErr == nil {
			path, readOnly = urlPath, urlReadOnly
		}
	}
	cfg.SQLitePath = absSQLitePath(path)
	cfg.SQLiteReadOnly = readOnly

	if database, ok := mysqlExplicitString(v, "pg.database"); ok && database != "" {
		cfg.PGDatabase = database
	} else {
		cfg.PGDatabase = SQLiteDatabaseName(cfg.SQLitePath)
	}
	return nil
}

func warnSQLiteUnusedKeys(v *viper.Viper) {
	var keys []string
	for _, key := range []string{
		"pg.host", "pg.port", "pg.user", "pg.pass",
		"pg.ssl.mode", "pg.ssl.cert", "pg.ssl.key", "pg.ssl.rootcert",
	} {
		if mysqlConfigured(v, key) {
			keys = append(keys, key)
		}
	}
	if len(keys) > 0 {
		slog.Warn("config keys do not apply to the sqlite connection; postgres registry entries inherit them", "keys", strings.Join(keys, ", "))
	}
}

func parseSQLitePostgresEntry(v *viper.Viper) (DatabaseConf, error) {
	port, err := configuredInt(v, "pg.port")
	if err != nil {
		return DatabaseConf{}, err
	}
	defaults := viper.New()
	setPostgresDefaults(defaults)
	return DatabaseConf{
		Host:     configuredString(v, "pg.host"),
		Port:     port,
		User:     configuredString(v, "pg.user"),
		Pass:     configuredString(v, "pg.pass"),
		Database: defaults.GetString("pg.database"),
		SSL: DatabaseSSLConf{
			Mode:     configuredString(v, "pg.ssl.mode"),
			Cert:     configuredString(v, "pg.ssl.cert"),
			Key:      configuredString(v, "pg.ssl.key"),
			RootCert: configuredString(v, "pg.ssl.rootcert"),
		},
	}, nil
}

func sqlitePostgresRoot(cfg *Prest) *Prest {
	entry := cfg.sqlitePGEntry
	return &Prest{
		PGHost:        entry.Host,
		PGPort:        entry.Port,
		PGUser:        entry.User,
		PGPass:        entry.Pass,
		PGDatabase:    entry.Database,
		PGSSLMode:     entry.SSL.Mode,
		PGSSLCert:     entry.SSL.Cert,
		PGSSLKey:      entry.SSL.Key,
		PGSSLRootCert: entry.SSL.RootCert,
		PGMaxOpenConn: cfg.PGMaxOpenConn,
		PGMaxIdleConn: cfg.PGMaxIdleConn,
	}
}

func finishSQLiteRegistry(cfg *Prest) {
	for i := range cfg.Databases {
		db := &cfg.Databases[i]
		if EffectiveEngine(db, cfg) != EngineSQLite {
			continue
		}
		db.Path = absSQLitePath(db.Path)
		if db.Database == "" {
			db.Database = SQLiteDatabaseName(db.Path)
		}
		if db.Database == "" {
			db.Database = db.Alias
		}
	}
}

func applySQLiteURLToDatabaseConf(db *DatabaseConf) {
	if db.Engine != "" && normalizeEngine(db.Engine) != EngineSQLite {
		return
	}
	db.Engine = EngineSQLite
	path, readOnly, err := ParseSQLiteURL(db.URL)
	if err != nil {
		return
	}
	db.Path = path
	db.ReadOnly = readOnly
}

func (p *Prest) validateSQLiteRoot() error {
	if EffectiveEngine(nil, p) != EngineSQLite {
		if isSQLiteURL(p.PGURL) {
			return sqliteError("root sqlite url requires engine sqlite")
		}
		return nil
	}
	if p.PGURL != "" {
		if !isSQLiteURL(p.PGURL) {
			return sqliteError("root url scheme is not sqlite; check pg.url and DATABASE_URL")
		}
		if _, _, err := ParseSQLiteURL(p.PGURL); err != nil {
			return fmt.Errorf("root: %w", err)
		}
	}
	if len(p.AllowedDatabases) > 0 {
		return sqliteError("pg.allowed_databases is not supported with a sqlite root")
	}
	if !p.HasDatabaseRegistry() && p.SQLitePath == "" {
		return sqliteError("root requires sqlite.path or a sqlite:// url")
	}
	if p.PGDatabase != "" && !ident.IsSafeSegment(p.PGDatabase) {
		return sqliteError("pg.database must be a name, not a path; set the file with sqlite.path")
	}
	if !p.HasDatabaseRegistry() && p.PGDatabase == "" {
		return sqliteError("no database name can be derived from the file name; set pg.database")
	}
	return nil
}

func validateSQLiteEntry(db *DatabaseConf, engine string) error {
	fail := func(reason string) error {
		return fmt.Errorf("%w: database %s: %s", ErrSQLiteConfig, db.Alias, reason)
	}
	if engine != EngineSQLite {
		if isSQLiteURL(db.URL) {
			return fail("sqlite url requires engine sqlite")
		}
		return nil
	}
	if db.URL != "" {
		if !isSQLiteURL(db.URL) {
			return fail("url scheme is not sqlite")
		}
		if _, _, err := ParseSQLiteURL(db.URL); err != nil {
			return fmt.Errorf("database %s: %w", db.Alias, err)
		}
	}
	if keys := sqliteRefusedFields(db); len(keys) > 0 {
		return fail("settings not accepted by sqlite: " + strings.Join(keys, ", "))
	}
	if db.Path == "" {
		return fail("requires path or a sqlite:// url")
	}
	if !ident.IsSafeSegment(db.Database) {
		return fail("database must be a name, not a path; set the file with path")
	}
	return nil
}

func sqliteRefusedFields(db *DatabaseConf) []string {
	var keys []string
	for _, field := range []struct {
		key string
		set bool
	}{
		{"host", db.Host != ""},
		{"port", db.Port != 0},
		{"user", db.User != ""},
		{"pass", db.Pass != ""},
		{"ssl.mode", db.SSL.Mode != ""},
		{"ssl.cert", db.SSL.Cert != ""},
		{"ssl.key", db.SSL.Key != ""},
		{"ssl.rootcert", db.SSL.RootCert != ""},
	} {
		if field.set {
			keys = append(keys, field.key)
		}
	}
	return keys
}
