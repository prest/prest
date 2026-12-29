package app_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prest/prest/v2/adapters/sqlite"
	"github.com/prest/prest/v2/app"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/dberr"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	sqlite3 "github.com/ncruces/go-sqlite3"
	"github.com/stretchr/testify/require"
)

// sqliteFile returns an empty regular file; the open hook keeps SQLite away from it.
func sqliteFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shop.db")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	return path
}

// stubSQLiteOpen replaces the SQLite opener. A nil openErr answers the schema probe.
func stubSQLiteOpen(t *testing.T, openErr *error) {
	t.Helper()
	t.Cleanup(sqlite.SetDBOpenForTest(func(string) (*sqlx.DB, error) {
		if openErr != nil && *openErr != nil {
			return nil, *openErr
		}
		db, sqlMock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		sqlMock.ExpectQuery(`sqlite_schema`).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		return sqlx.NewDb(db, "sqlite3"), nil
	}))
}

func forbidPostgresDial(t *testing.T) {
	t.Helper()
	stubDBConnect(t, func(_, dsn string) (*sqlx.DB, error) {
		t.Errorf("unexpected postgres dial: %s", dsn)
		return nil, errors.New("unexpected postgres dial")
	})
}

func sqliteRoot(path string) *config.Prest {
	cfg := &config.Prest{Engine: config.EngineSQLite, SQLitePath: path, PGDatabase: "shop", PGMaxOpenConn: 2}
	config.ApplySQLiteRegistrySchemas(cfg)
	return cfg
}

func TestSQLiteRootSelection(t *testing.T) {
	stubSQLiteOpen(t, nil)
	forbidPostgresDial(t)

	// The CLI path connects the sqlite adapter.
	cfg := sqliteRoot(sqliteFile(t))
	require.NoError(t, app.EnsureAdapter(cfg))
	require.IsType(t, &sqlite.Adapter{}, cfg.Adapter)

	// The server path registers it under the public name and reports the engine.
	cfg = sqliteRoot(sqliteFile(t))
	got, err := app.New(cfg)
	require.NoError(t, err)
	require.IsType(t, &sqlite.Adapter{}, cfg.Adapter)
	require.Equal(t, []string{"shop"}, got.Adapters.GetAll())

	_, err = app.PostgresDB(cfg)
	require.ErrorIs(t, err, app.ErrAdapterNotPostgres)
}

func TestSQLiteRootMissingFileFails(t *testing.T) {
	forbidPostgresDial(t)
	path := filepath.Join(t.TempDir(), "missing.db")

	_, err := app.New(sqliteRoot(path))
	require.ErrorIs(t, err, config.ErrSQLiteConfig)
	require.ErrorIs(t, app.EnsureAdapter(sqliteRoot(path)), config.ErrSQLiteConfig)
	require.NoFileExists(t, path)
}

func TestSQLiteRegistrySelection(t *testing.T) {
	stubSQLiteOpen(t, nil)
	forbidPostgresDial(t)

	cfg := sqliteRoot("")
	cfg.Databases = []config.DatabaseConf{
		{Alias: "one", Engine: config.EngineSQLite, Database: "shop", Path: sqliteFile(t)},
		{Alias: "two", Engine: config.EngineSQLite, Database: "two", Path: sqliteFile(t), ReadOnly: true},
	}
	got, err := app.New(cfg)
	require.NoError(t, err)
	for _, alias := range []string{"one", "two"} {
		ad, err := got.Adapters.Get(alias)
		require.NoError(t, err)
		require.IsType(t, &sqlite.Adapter{}, ad)
		require.Equal(t, []string{alias}, ad.(*sqlite.Adapter).Aliases(), "the alias is set before connecting")
	}
	first, err := got.Adapters.Get("one")
	require.NoError(t, err)
	require.Same(t, first, cfg.Adapter)
}

// One good postgres entry does not excuse a missing sqlite file.
func TestSQLiteRegistryMissingFileFailsStartup(t *testing.T) {
	stubPostgresFallbackConnect(t)
	cfg := connectablePrest("root")
	cfg.Databases = []config.DatabaseConf{
		baseDBConf("pg"),
		{Alias: "lite", Engine: config.EngineSQLite, Database: "lite", Path: filepath.Join(t.TempDir(), "no.db")},
	}

	_, err := app.New(cfg)
	require.ErrorIs(t, err, config.ErrSQLiteConfig)
	require.NotErrorIs(t, err, dberr.ErrUnavailable)
}

// A locked entry is served lazily. When the file is gone or broken by the time
// of a request, the answer is a 503 without the path.
func TestSQLiteRegistryLockedIsLazy(t *testing.T) {
	forbidPostgresDial(t)
	path := sqliteFile(t)
	failure := error(sqlite3.BUSY)
	stubSQLiteOpen(t, nil)
	healthy := sqliteFile(t)
	t.Cleanup(sqlite.SetDBOpenForTest(func(dsn string) (*sqlx.DB, error) {
		if strings.Contains(dsn, path) {
			return nil, failure
		}
		db, sqlMock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		sqlMock.ExpectQuery(`sqlite_schema`).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		return sqlx.NewDb(db, "sqlite3"), nil
	}))

	cfg := sqliteRoot("")
	cfg.HTTPTimeout = 5
	cfg.Databases = []config.DatabaseConf{
		{Alias: "locked", Engine: config.EngineSQLite, Database: "locked", Path: path},
		{Alias: "ok", Engine: config.EngineSQLite, Database: "ok", Path: healthy},
	}

	got, err := app.New(cfg)
	require.NoError(t, err)
	lazy, err := got.Adapters.Get("locked")
	require.NoError(t, err)
	require.IsType(t, &sqlite.Adapter{}, lazy)
	require.Equal(t, []string{"locked"}, lazy.(*sqlite.Adapter).Aliases())
	served, err := got.Adapters.Get("ok")
	require.NoError(t, err)
	require.Same(t, served, cfg.Adapter, "the default alias is the first reachable one")

	require.NoError(t, os.Remove(path))
	for _, broken := range []error{sqlite3.CANTOPEN, sqlite3.NOTADB} {
		failure = broken
		for _, url := range []string{"/locked/main/items", "/show/locked/main/items"} {
			rec := httptest.NewRecorder()
			got.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s %v: %s", url, broken, rec.Body.String())
			require.NotContains(t, rec.Body.String(), filepath.Dir(path))
		}
	}
}

// A postgres root may list a sqlite entry: each keeps its engine and the first
// configured alias is the default.
func TestSQLiteEntryUnderPostgresRoot(t *testing.T) {
	stubSQLiteOpen(t, nil)
	stubPostgresFallbackConnect(t)
	cfg := connectablePrest("root")
	cfg.Databases = []config.DatabaseConf{
		baseDBConf("pg"),
		{Alias: "lite", Engine: config.EngineSQLite, Database: "lite", Path: sqliteFile(t)},
	}

	got, err := app.New(cfg)
	require.NoError(t, err)
	pg, err := got.Adapters.Get("pg")
	require.NoError(t, err)
	require.Same(t, pg, cfg.Adapter)
	lite, err := got.Adapters.Get("lite")
	require.NoError(t, err)
	require.IsType(t, &sqlite.Adapter{}, lite)
}
