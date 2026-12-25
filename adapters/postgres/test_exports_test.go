package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/prest/prest/v2/adapters"
	"github.com/stretchr/testify/require"
)

// notPostgres is an adapter that is not the postgres adapter.
type notPostgres struct {
	adapters.Adapter
}

func processCapacity() int {
	processStmts.mu.Lock()
	defer processStmts.mu.Unlock()
	return processStmts.capacity
}

func processIdle() (ttl, every time.Duration) {
	processStmts.mu.Lock()
	defer processStmts.mu.Unlock()
	return processStmts.idleTTL, processStmts.sweepEvery
}

func TestSetStmtCacheIdleTTLExported(t *testing.T) {
	// Runs on the process cache: not parallel, and the sweeper is stopped at
	// cleanup. The intervals are minutes long, so no real tick fires while
	// the test runs; the new ticker's interval is checked on a fresh cache in
	// TestStmtCacheIdleExpiry.
	withProcessCapacity(t, 4)
	processStmts.stopSweeper()
	origTTL, origEvery := processIdle()
	require.Equal(t, stmtIdleTTL, origTTL)
	require.Equal(t, stmtSweepEvery, origEvery)

	// No sweeper is running: the values change and none starts.
	restore := SetStmtCacheIdleTTLExported(5*time.Minute, time.Minute)
	ttl, every := processIdle()
	require.Equal(t, 5*time.Minute, ttl)
	require.Equal(t, time.Minute, every)
	sweeping, _, _ := sweeperState(processStmts)
	require.False(t, sweeping)

	// A publish starts a sweeper generation.
	pg, mock, db := withStmtSQLMock(t, true)
	mock.ExpectPrepare("SELECT 1").WillBeClosed()
	require.NoError(t, PrepareExported(pg, db, "SELECT 1"))
	sweeping, _, done1 := sweeperState(processStmts)
	require.True(t, sweeping)

	// Changing the values while sweeping ends that generation and starts a
	// new one.
	restoreInner := SetStmtCacheIdleTTLExported(7*time.Minute, 2*time.Minute)
	waitDone(t, done1)
	sweeping, _, done2 := sweeperState(processStmts)
	require.True(t, sweeping)
	require.NotEqual(t, done1, done2)

	// Restoring walks both values back, restarting each time.
	restoreInner()
	ttl, every = processIdle()
	require.Equal(t, 5*time.Minute, ttl)
	require.Equal(t, time.Minute, every)
	waitDone(t, done2)
	restore()
	ttl, every = processIdle()
	require.Equal(t, origTTL, ttl)
	require.Equal(t, origEvery, every)
	sweeping, _, done3 := sweeperState(processStmts)
	require.True(t, sweeping)
	require.NotEqual(t, done2, done3)
}

func TestPrepareExportedClosesUncached(t *testing.T) {
	t.Run("pg.cache off: the statement is closed before PrepareExported returns", func(t *testing.T) {
		pg, mock, db := withStmtSQLMock(t, false)
		mock.ExpectPrepare("SELECT 1").WillBeClosed()
		require.NoError(t, PrepareExported(pg, db, "SELECT 1"))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("pg.cache on: the statement stays cached and open", func(t *testing.T) {
		withProcessCapacity(t, 4)
		pg, mock, db := withStmtSQLMock(t, true)
		mock.ExpectPrepare("SELECT 2")
		require.NoError(t, PrepareExported(pg, db, "SELECT 2"))
		require.Equal(t, 1, StmtCacheLenExported())
		var cached int
		for _, byText := range GetStmtExported(pg).PrepareMap {
			cached += len(byText)
			require.False(t, stmtClosed(byText["SELECT 2"]))
		}
		require.Equal(t, 1, cached)
	})

	t.Run("a prepare error is returned", func(t *testing.T) {
		pg, mock, db := withStmtSQLMock(t, false)
		mock.ExpectPrepare("SELECT broken").WillReturnError(errors.New("syntax error"))
		require.Error(t, PrepareExported(pg, db, "SELECT broken"))
	})

	t.Run("non-postgres adapters are refused", func(t *testing.T) {
		require.ErrorIs(t, PrepareExported(notPostgres{}, nil, "SELECT 1"), ErrNotPostgresAdapter)
		require.ErrorIs(t, InjectDBExported(notPostgres{}, nil), ErrNotPostgresAdapter)
	})

	t.Run("SetStmtCacheCapacityExported evicts at once and restore resets the capacity", func(t *testing.T) {
		withProcessCapacity(t, 4)
		pg, mock, db := withStmtSQLMock(t, true)
		mock.ExpectPrepare("SELECT 1").WillBeClosed()
		mock.ExpectPrepare("SELECT 2")
		require.NoError(t, PrepareExported(pg, db, "SELECT 1"))
		require.NoError(t, PrepareExported(pg, db, "SELECT 2"))
		require.Equal(t, 2, StmtCacheLenExported())

		restore := SetStmtCacheCapacityExported(1)
		require.Equal(t, 1, processCapacity())
		require.Equal(t, 1, StmtCacheLenExported())
		require.NoError(t, mock.ExpectationsWereMet())
		restore()
		require.Equal(t, 4, processCapacity())
		require.Equal(t, 1, StmtCacheLenExported())
	})

	t.Run("SetStmtCacheByteBudgetExported evicts at once and StmtCacheBytesExported tracks the cached text", func(t *testing.T) {
		withProcessCapacity(t, 4)
		pg, mock, db := withStmtSQLMock(t, true)
		first, second := sizedSQL("1", 1000), sizedSQL("2", 2000)
		mock.ExpectPrepare(first).WillBeClosed()
		mock.ExpectPrepare(second)
		require.NoError(t, PrepareExported(pg, db, first))
		require.NoError(t, PrepareExported(pg, db, second))
		require.Equal(t, 3000, StmtCacheBytesExported())

		restore := SetStmtCacheByteBudgetExported(2500)
		require.Equal(t, 2000, StmtCacheBytesExported())
		require.Equal(t, 1, StmtCacheLenExported())
		require.NoError(t, mock.ExpectationsWereMet())
		restore()
		processStmts.mu.Lock()
		budget := processStmts.maxBytes
		processStmts.mu.Unlock()
		require.Equal(t, maxCachedBytes, budget)
		require.Equal(t, 2000, StmtCacheBytesExported())
	})

	t.Run("StmtCacheLiveExported and StmtCacheBytesExported count a held evicted entry until release", func(t *testing.T) {
		withProcessCapacity(t, 4)
		pg, mock, db := withStmtSQLMock(t, true)
		mock.ExpectPrepare("SELECT 1").WillBeClosed()
		_, release, err := pg.acquireCachedStmt(context.Background(), db, nil, "SELECT 1")
		require.NoError(t, err)
		require.Equal(t, 1, StmtCacheLiveExported())

		pg.ClearStmt()
		require.Equal(t, 0, StmtCacheLenExported())
		require.Equal(t, processStmts.liveLen(), StmtCacheLiveExported())
		require.Equal(t, 1, StmtCacheLiveExported())
		require.Equal(t, processStmts.byteLen(), StmtCacheBytesExported())
		require.Equal(t, len("SELECT 1"), StmtCacheBytesExported())

		release()
		require.Equal(t, 0, StmtCacheLiveExported())
		require.Equal(t, 0, StmtCacheBytesExported())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("InjectDBExported sets the default database and serves the injected db", func(t *testing.T) {
		db, _, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		sqlxDB := sqlx.NewDb(db, "sqlmock")
		pg := New(defaultTestConf()).(*postgres)
		t.Cleanup(func() { pg.conn.ResetPoolForTest() })

		require.NoError(t, InjectDBExported(pg, sqlxDB))
		require.Equal(t, defaultMockDB, pg.GetDatabase())
		got, err := pg.DB()
		require.NoError(t, err)
		require.Same(t, sqlxDB, got)

		pg.conn.SetDatabase("other")
		require.NoError(t, InjectDBExported(pg, sqlxDB))
		require.Equal(t, "other", pg.GetDatabase())
	})
}
