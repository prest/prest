package connection

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/ncruces/go-sqlite3"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/dberr"
)

const probeSQL = `SELECT COUNT(*) FROM sqlite_schema`

func testConf() *config.Prest {
	return &config.Prest{SQLitePath: "/data/shop.db", PGDatabase: "shop"}
}

func newMock(t *testing.T) (*sqlx.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return sqlx.NewDb(db, sqlxDriverName), mock
}

func expectProbe(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(probeSQL).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(3))
}

func neverOpen(t *testing.T) {
	t.Helper()
	t.Cleanup(SetDBOpenForTest(func(string) (*sqlx.DB, error) {
		t.Error("the database must not be opened")
		return nil, errors.New("opened")
	}))
}

func TestCheck(t *testing.T) {
	neverOpen(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "shop.db")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	require.NoError(t, NewManager(&config.Prest{SQLitePath: file}).Check())

	missing := filepath.Join(dir, "missing.db")
	bad := map[string]*config.Prest{
		"missing file":     {SQLitePath: missing},
		"directory":        {SQLitePath: dir},
		"not regular":      {SQLitePath: os.DevNull},
		"under a file":     {SQLitePath: filepath.Join(file, "x.db")},
		"no path":          {},
		"no configuration": nil,
	}
	for name, cfg := range bad {
		t.Run(name, func(t *testing.T) {
			err := NewManager(cfg).Check()
			require.ErrorIs(t, err, config.ErrSQLiteConfig)
			require.False(t, dberr.IsUnavailable(err))
			if cfg != nil {
				require.ErrorContains(t, err, cfg.SQLitePath)
			}
		})
	}

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "Check creates no file")
}

func TestGet_OpensOnceAndProbes(t *testing.T) {
	db, mock := newMock(t)
	expectProbe(mock)
	var opened []string
	t.Cleanup(SetDBOpenForTest(func(dsn string) (*sqlx.DB, error) {
		opened = append(opened, dsn)
		return db, nil
	}))

	cfg := testConf()
	cfg.SQLiteReadOnly = true
	m := NewManager(cfg)
	m.SetDatabase("store")
	first, err := m.Get()
	require.NoError(t, err)
	require.Same(t, db, first)
	for _, name := range []string{"", "store", "shop"} {
		again, err := m.GetOwned(name)
		require.NoError(t, err)
		require.Same(t, db, again)
	}
	want, err := BuildDSN("/data/shop.db", true)
	require.NoError(t, err)
	require.Equal(t, []string{want}, opened)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGet_ConcurrentCallersShareOnePool(t *testing.T) {
	db, mock := newMock(t)
	expectProbe(mock)
	var opens atomic.Int32
	t.Cleanup(SetDBOpenForTest(func(string) (*sqlx.DB, error) {
		opens.Add(1)
		return db, nil
	}))

	m := NewManager(testConf())
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			got, err := m.Get()
			if err != nil || got != db {
				t.Errorf("Get() = %p, %v", got, err)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, opens.Load())
}

func TestGet_FailedProbeIsClosedAndRetried(t *testing.T) {
	broken, brokenMock := newMock(t)
	brokenMock.ExpectQuery(probeSQL).WillReturnError(sqlite3.NOTADB)
	brokenMock.ExpectClose()
	healthy, healthyMock := newMock(t)
	expectProbe(healthyMock)
	pools := []*sqlx.DB{broken, healthy}
	t.Cleanup(SetDBOpenForTest(func(string) (*sqlx.DB, error) {
		db := pools[0]
		pools = pools[1:]
		return db, nil
	}))

	m := NewManager(testConf())
	db, err := m.Get()
	require.Nil(t, db)
	require.ErrorIs(t, err, dberr.ErrUnavailable)
	require.ErrorIs(t, err, sqlite3.NOTADB, "startup tells a wrong file from a locked one")
	require.NotContains(t, err.Error(), "/data/")
	require.NoError(t, brokenMock.ExpectationsWereMet(), "the failed pool is closed")

	db, err = m.Get()
	require.NoError(t, err)
	require.Same(t, healthy, db)
	require.NoError(t, healthyMock.ExpectationsWereMet())
}

func TestGet_OpenFailureHidesThePath(t *testing.T) {
	t.Cleanup(SetDBOpenForTest(func(string) (*sqlx.DB, error) { return nil, sqlite3.CANTOPEN }))
	_, err := NewManager(testConf()).Get()
	require.EqualError(t, err, "database unavailable (sqlite error 14)")
}

func TestGet_WithoutAPathOpensNothing(t *testing.T) {
	neverOpen(t)
	for _, cfg := range []*config.Prest{nil, {}} {
		_, err := NewManager(cfg).Get()
		require.ErrorIs(t, err, config.ErrSQLiteConfig)
	}
}

func TestGetOwned_RefusesUnknownNamesWithoutOpening(t *testing.T) {
	neverOpen(t)
	m := NewManager(testConf())
	m.SetDatabase("store")
	_, err := m.GetOwned("other")
	require.EqualError(t, err, `unknown database alias "other"`)
}

func TestOwns(t *testing.T) {
	t.Parallel()
	m := NewManager(testConf())
	m.SetDatabase("store")
	require.Equal(t, "store", m.GetDatabase())
	for name, want := range map[string]bool{
		"": true, "store": true, "shop": true, "other": false, "/data/shop.db": false,
	} {
		require.Equal(t, want, m.Owns(name), name)
	}
	bare := NewManager(nil)
	require.True(t, bare.Owns(""))
	require.False(t, bare.Owns("shop"))
}

func TestPoolLimits(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                             string
		maxOpen, maxIdle, wantOpen, idle int
	}{
		{"both unset", 0, 0, 10, 10},
		{"negative open", -1, 0, 10, 10},
		{"idle follows open", 4, 0, 4, 4},
		{"explicit idle", 4, 2, 4, 2},
		{"idle with default open", 0, 3, 10, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotOpen, gotIdle := poolLimits(&config.Prest{PGMaxOpenConn: tt.maxOpen, PGMaxIdleConn: tt.maxIdle})
			require.Equal(t, tt.wantOpen, gotOpen)
			require.Equal(t, tt.idle, gotIdle)
		})
	}
}

func TestGet_AppliesPoolLimits(t *testing.T) {
	for name, tt := range map[string]struct{ maxOpen, maxIdle, wantIdle int }{
		"idle follows open": {4, 0, 4},
		"explicit idle":     {4, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock := newMock(t)
			mock.MatchExpectationsInOrder(false)
			expectProbe(mock)
			for range tt.maxOpen {
				mock.ExpectClose()
			}
			t.Cleanup(SetDBOpenForTest(func(string) (*sqlx.DB, error) { return db, nil }))
			cfg := testConf()
			cfg.PGMaxOpenConn, cfg.PGMaxIdleConn = tt.maxOpen, tt.maxIdle
			got, err := NewManager(cfg).Get()
			require.NoError(t, err)
			require.Equal(t, tt.maxOpen, got.Stats().MaxOpenConnections)

			var held []interface{ Close() error }
			for range tt.maxOpen {
				conn, err := got.Conn(context.Background())
				require.NoError(t, err)
				held = append(held, conn)
			}
			for _, conn := range held {
				require.NoError(t, conn.Close())
			}
			require.Equal(t, tt.wantIdle, got.Stats().Idle)
		})
	}
}

func TestCloseAll(t *testing.T) {
	first, firstMock := newMock(t)
	firstMock.ExpectClose()
	m := NewManager(testConf())
	m.CloseAll()
	require.NoError(t, m.InjectDBForTest(first))
	neverOpen(t)
	got, err := m.Get()
	require.NoError(t, err)
	require.Same(t, first, got)
	m.CloseAll()
	require.NoError(t, firstMock.ExpectationsWereMet())

	second, secondMock := newMock(t)
	expectProbe(secondMock)
	t.Cleanup(SetDBOpenForTest(func(string) (*sqlx.DB, error) { return second, nil }))
	got, err = m.Get()
	require.NoError(t, err)
	require.Same(t, second, got)
}

func TestInjectDBForTest_RefusesNil(t *testing.T) {
	t.Parallel()
	require.Error(t, NewManager(testConf()).InjectDBForTest(nil))
}

func TestSetDBOpenForTest_Restores(t *testing.T) {
	restore := SetDBOpenForTest(func(string) (*sqlx.DB, error) { return nil, errStep })
	_, err := openDB("x")
	require.ErrorIs(t, err, errStep)
	restore()

	// Building the pool opens no connection, so no file is touched here.
	dsn, err := BuildDSN("/data/shop.db", false)
	require.NoError(t, err)
	db, err := openDB(dsn)
	require.NoError(t, err)
	require.Equal(t, sqlxDriverName, db.DriverName())
	require.Zero(t, db.Stats().OpenConnections)
	require.NoError(t, db.Close())
	_, err = openDB("file:x?_txlock=nope")
	require.Error(t, err)
}
