package sqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/ncruces/go-sqlite3"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
)

func testCfg() *config.Prest {
	return &config.Prest{
		Engine:     config.EngineSQLite,
		SQLitePath: "/data/shop.db",
		PGDatabase: "shop",
		AuthSchema: "main",
		AuthTable:  "prest_users",
		QueriesConf: config.QueriesConf{
			Schema: "main",
			Table:  "prest_queries",
		},
	}
}

// withMock returns an adapter whose pool is a sqlmock. The cleanup fails the
// test when an expectation was not met, so "nothing reached the database" is
// proven by setting no expectation.
func withMock(t *testing.T) (*Adapter, sqlmock.Sqlmock) {
	t.Helper()
	raw, mock, err := sqlmock.New(
		sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual),
		sqlmock.MonitorPingsOption(true),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, mock.ExpectationsWereMet())
		_ = raw.Close()
	})
	a := New(testCfg()).(*Adapter)
	a.SetDatabase("shop")
	require.NoError(t, a.conn.InjectDBForTest(sqlx.NewDb(raw, "sqlmock")))
	return a, mock
}

func probeRows() *sqlmock.Rows { return sqlmock.NewRows([]string{"n"}).AddRow(3) }

// withFile gives the adapter a file that exists, so Connect reaches the opener.
func withFile(t *testing.T) *config.Prest {
	t.Helper()
	cfg := testCfg()
	cfg.SQLitePath = filepath.Join(t.TempDir(), "shop.db")
	require.NoError(t, os.WriteFile(cfg.SQLitePath, nil, 0o600))
	return cfg
}

func TestConnect(t *testing.T) {
	tests := map[string]struct {
		probe       error
		config      bool
		unavailable bool
	}{
		"a readable file connects":                   {},
		"a file that is not a database is a mistake": {probe: sqlite3.NOTADB, config: true},
		"a file that cannot be opened is a mistake":  {probe: sqlite3.CANTOPEN, config: true},
		"a busy file is an outage":                   {probe: sqlite3.BUSY, unavailable: true},
		"a recovering file is an outage":             {probe: sqlite3.BUSY_RECOVERY, unavailable: true},
		"a locked file is an outage":                 {probe: sqlite3.LOCKED, unavailable: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			raw, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer raw.Close()
			expect := mock.ExpectQuery(probeSQL)
			if tc.probe != nil {
				expect.WillReturnError(tc.probe)
				mock.ExpectClose()
			} else {
				expect.WillReturnRows(probeRows())
			}
			defer SetDBOpenForTest(func(string) (*sqlx.DB, error) { return sqlx.NewDb(raw, "sqlmock"), nil })()

			a := New(withFile(t))
			err = Connect(a)

			require.Equal(t, tc.config, errors.Is(err, config.ErrSQLiteConfig), "%v", err)
			require.Equal(t, tc.unavailable, errors.Is(err, dberr.ErrUnavailable), "%v", err)
			require.Equal(t, tc.probe == nil, err == nil, "%v", err)
			require.Equal(t, "shop", a.GetDatabase())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestConnect_KeepsTheRegistryAlias(t *testing.T) {
	a, _ := withMock(t)
	a.cfg.SQLitePath = withFile(t).SQLitePath
	a.SetDatabase("reports")
	require.NoError(t, a.Connect())
	require.Equal(t, "reports", a.GetDatabase())
}

func TestConnect_MissingFileOpensNothing(t *testing.T) {
	defer SetDBOpenForTest(func(string) (*sqlx.DB, error) {
		t.Error("the file must not be opened")
		return nil, errors.New("opened")
	})()
	cfg := testCfg()
	cfg.SQLitePath = filepath.Join(t.TempDir(), "missing.db")
	err := New(cfg).(adapters.DatabaseConnector).Connect()
	require.ErrorIs(t, err, config.ErrSQLiteConfig)
	require.NotErrorIs(t, err, dberr.ErrUnavailable)
	require.NoFileExists(t, cfg.SQLitePath)
}

func TestConnect_UnusablePathIsNamedOnce(t *testing.T) {
	defer SetDBOpenForTest(func(string) (*sqlx.DB, error) { return nil, config.ErrSQLiteConfig })()
	err := New(withFile(t)).(*Adapter).Connect()
	require.Equal(t, config.ErrSQLiteConfig, err)
}

func TestConnect_RefusesAnotherAdapter(t *testing.T) {
	require.ErrorIs(t, Connect(nil), errNotConnector)
}

func TestPing(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectQuery(probeSQL).WillReturnRows(probeRows())
	require.NoError(t, a.Ping(context.Background()))

	// The driver's own ping accepts a file that is not a database, so the
	// probe query must decide.
	mock.ExpectQuery(probeSQL).WillReturnError(sqlite3.NOTADB)
	require.ErrorIs(t, a.PingAll(context.Background()), dberr.ErrUnavailable)
}

func TestPing_OpenFailure(t *testing.T) {
	defer SetDBOpenForTest(func(string) (*sqlx.DB, error) { return nil, sqlite3.CANTOPEN })()
	a := New(testCfg()).(*Adapter)
	require.ErrorIs(t, a.Ping(context.Background()), dberr.ErrUnavailable)
	_, err := a.GetTransaction()
	require.ErrorIs(t, err, dberr.ErrUnavailable)
	_, err = a.DB()
	require.ErrorIs(t, err, dberr.ErrUnavailable)
}

func TestServedNames(t *testing.T) {
	t.Parallel()
	single := New(&config.Prest{PGDatabase: "shop", AllowedDatabases: []string{"other"}}).(*Adapter)
	require.Equal(t, []string{"shop"}, single.Aliases())
	require.True(t, single.IsRegistered("shop"))
	require.False(t, single.IsRegistered("other"), "one file is one database")
	require.False(t, single.IsRegistered(""))
	require.Equal(t, "shop", single.PhysicalName("anything"))

	registry := New(&config.Prest{PGDatabase: "shop", Databases: []config.DatabaseConf{{Alias: "reports"}}}).(*Adapter)
	require.Equal(t, []string{"shop"}, registry.Aliases())
	registry.SetDatabase("reports")
	require.Equal(t, []string{"reports"}, registry.Aliases())
	require.True(t, registry.IsRegistered("reports"))
	require.False(t, registry.IsRegistered("elsewhere"))
	require.Equal(t, "shop", registry.PhysicalName("reports"))

	unnamed := New(nil).(*Adapter)
	require.Empty(t, unnamed.Aliases())
	require.False(t, unnamed.IsRegistered("shop"))
	require.Equal(t, "shop", unnamed.PhysicalName("shop"))
}

func TestGetTransaction(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectCommit()
	tx, err := a.GetTransaction()
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	mock.ExpectBegin().WillReturnError(sqlite3.BUSY)
	_, err = a.GetTransactionCtx(context.Background())
	require.ErrorIs(t, err, dberr.ErrUnavailable)
}

func TestAnotherDatabaseIsRefused(t *testing.T) {
	a, _ := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "elsewhere")
	require.ErrorContains(t, a.QueryCtx(ctx, "SELECT 1").Err(), "unknown database alias")
	require.ErrorContains(t, a.InsertCtx(ctx, insertItem, "ada").Err(), "unknown database alias")
	require.ErrorContains(t, a.execScript(ctx, "DELETE FROM t", nil).Err(), "unknown database alias")
}
