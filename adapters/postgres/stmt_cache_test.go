package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"
)

// stmtMockDB returns a sqlmock database limited to one connection, so a
// prepared statement is never re-prepared on a second driver connection.
func stmtMockDB(t *testing.T) (*sqlx.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return sqlx.NewDb(db, "sqlmock"), mock
}

// testStmtCache is newStmtCache for one test: the sweeper a publish starts is
// stopped at cleanup, so no goroutine outlives the test.
func testStmtCache(t *testing.T, capacity int) *stmtCache {
	t.Helper()
	c := newStmtCache(capacity)
	t.Cleanup(c.stopSweeper)
	return c
}

func prepareOnDB(db *sqlx.DB, SQL string) func(context.Context) (*sql.Stmt, error) {
	return func(ctx context.Context) (*sql.Stmt, error) {
		return db.PrepareContext(ctx, SQL)
	}
}

// stmtClosed reports whether database/sql marks stmt as closed. A closed
// statement fails before it reaches the driver, so no expectation is consumed.
func stmtClosed(stmt *sql.Stmt) bool {
	var v int
	err := stmt.QueryRowContext(context.Background()).Scan(&v)
	return err != nil && strings.Contains(err.Error(), "statement is closed")
}

// cachedEntry returns the entry cached for (db, SQL) and its refs, read under
// the cache lock.
func cachedEntry(c *stmtCache, db *sql.DB, SQL string) (*stmtEntry, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.index[stmtKey{db: db, sql: SQL}]
	if !ok {
		return nil, 0
	}
	e := el.Value.(*stmtEntry)
	return e, e.refs
}

func mustAcquire(t *testing.T, c *stmtCache, owner *Stmt, db *sqlx.DB, SQL string) (*sql.Stmt, func()) {
	t.Helper()
	stmt, release, err := c.acquire(context.Background(), owner, "k", db.DB, SQL, prepareOnDB(db, SQL))
	require.NoError(t, err)
	require.NotNil(t, stmt)
	require.NotNil(t, release)
	return stmt, release
}

func TestStmtCacheBounded(t *testing.T) {
	t.Parallel()

	t.Run("four texts on capacity three evict and close the oldest", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 3)
		owner := &Stmt{}
		mock.ExpectPrepare("SELECT 1").WillBeClosed()
		mock.ExpectPrepare("SELECT 2")
		mock.ExpectPrepare("SELECT 3")
		mock.ExpectPrepare("SELECT 4")

		var first *sql.Stmt
		for i, q := range []string{"SELECT 1", "SELECT 2", "SELECT 3", "SELECT 4"} {
			stmt, release := mustAcquire(t, c, owner, db, q)
			if i == 0 {
				first = stmt
			}
			release()
		}
		require.Equal(t, 3, c.len())
		require.NoError(t, mock.ExpectationsWereMet())
		require.True(t, stmtClosed(first))
		e, _ := cachedEntry(c, db.DB, "SELECT 1")
		require.Nil(t, e)
	})

	t.Run("a hit moves the entry to the front so the next oldest is evicted", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 3)
		owner := &Stmt{}
		mock.ExpectPrepare("SELECT 1")
		mock.ExpectPrepare("SELECT 2").WillBeClosed()
		mock.ExpectPrepare("SELECT 3")
		mock.ExpectPrepare("SELECT 5")

		stmts := map[string]*sql.Stmt{}
		for _, q := range []string{"SELECT 1", "SELECT 2", "SELECT 3"} {
			stmt, release := mustAcquire(t, c, owner, db, q)
			stmts[q] = stmt
			release()
		}
		hit, release := mustAcquire(t, c, owner, db, "SELECT 1")
		require.Same(t, stmts["SELECT 1"], hit)
		release()
		_, release = mustAcquire(t, c, owner, db, "SELECT 5")
		release()

		require.Equal(t, 3, c.len())
		require.NoError(t, mock.ExpectationsWereMet())
		require.True(t, stmtClosed(stmts["SELECT 2"]))
		e, _ := cachedEntry(c, db.DB, "SELECT 1")
		require.NotNil(t, e)
		require.False(t, stmtClosed(stmts["SELECT 1"]))
	})

	t.Run("capacity one with two texts alternating closes each evicted statement", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 1)
		owner := &Stmt{}
		mock.ExpectPrepare("SELECT 1").WillBeClosed()
		mock.ExpectPrepare("SELECT 2").WillBeClosed()
		mock.ExpectPrepare("SELECT 1").WillBeClosed()
		mock.ExpectPrepare("SELECT 2")

		for _, q := range []string{"SELECT 1", "SELECT 2", "SELECT 1", "SELECT 2"} {
			_, release := mustAcquire(t, c, owner, db, q)
			release()
			require.Equal(t, 1, c.len())
		}
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("the same text on two databases gives two entries", func(t *testing.T) {
		t.Parallel()
		db1, mock1 := stmtMockDB(t)
		db2, mock2 := stmtMockDB(t)
		c := testStmtCache(t, 4)
		owner := &Stmt{}
		mock1.ExpectPrepare("SELECT 1")
		mock2.ExpectPrepare("SELECT 1")

		s1, r1 := mustAcquire(t, c, owner, db1, "SELECT 1")
		s2, r2 := mustAcquire(t, c, owner, db2, "SELECT 1")
		r1()
		r2()
		require.NotSame(t, s1, s2)
		require.Equal(t, 2, c.len())
		require.NoError(t, mock1.ExpectationsWereMet())
		require.NoError(t, mock2.ExpectationsWereMet())
	})

	t.Run("a prepare error caches nothing", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 4)
		mock.ExpectPrepare("SELECT broken").WillReturnError(errors.New("syntax error"))

		stmt, release, err := c.acquire(context.Background(), &Stmt{}, "k", db.DB, "SELECT broken", prepareOnDB(db, "SELECT broken"))
		require.Error(t, err)
		require.Nil(t, stmt)
		require.Nil(t, release)
		require.Equal(t, 0, c.len())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("setCapacity to a smaller n evicts at once and returns the previous capacity", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 3)
		owner := &Stmt{}
		mock.ExpectPrepare("SELECT 1").WillBeClosed()
		mock.ExpectPrepare("SELECT 2").WillBeClosed()
		mock.ExpectPrepare("SELECT 3")
		for _, q := range []string{"SELECT 1", "SELECT 2", "SELECT 3"} {
			_, release := mustAcquire(t, c, owner, db, q)
			release()
		}

		require.Equal(t, 3, c.setCapacity(1))
		require.Equal(t, 1, c.len())
		require.NoError(t, mock.ExpectationsWereMet())
		e, _ := cachedEntry(c, db.DB, "SELECT 3")
		require.NotNil(t, e)
	})

	t.Run("capacity zero refuses with errNoSlot and prepares nothing", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 0)

		stmt, release, err := c.acquire(context.Background(), &Stmt{}, "k", db.DB, "SELECT 1", prepareOnDB(db, "SELECT 1"))
		require.ErrorIs(t, err, errNoSlot)
		require.Nil(t, stmt)
		require.Nil(t, release)
		require.Equal(t, 0, c.len())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("dropOwner closes idle entries, defers held ones and keeps other owners", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 8)
		owner, other := &Stmt{}, &Stmt{}
		mock.ExpectPrepare("SELECT 1").WillBeClosed()
		mock.ExpectPrepare("SELECT 2").WillBeClosed()
		mock.ExpectPrepare("SELECT 3")

		idle, releaseIdle := mustAcquire(t, c, owner, db, "SELECT 1")
		releaseIdle()
		held, releaseHeld := mustAcquire(t, c, owner, db, "SELECT 2")
		_, releaseOther := mustAcquire(t, c, other, db, "SELECT 3")
		releaseOther()

		c.dropOwner(owner)
		c.dropOwner(nil)
		require.Equal(t, 1, c.len())
		require.True(t, stmtClosed(idle))
		require.False(t, stmtClosed(held))
		require.Empty(t, c.snapshot(owner))
		require.Len(t, c.snapshot(other)["k"], 1)

		releaseHeld()
		require.True(t, stmtClosed(held))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// liveWithinBound reports whether c's live count and live bytes are within
// its limits, read under the cache lock.
func liveWithinBound(c *stmtCache) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.live > c.capacity || c.liveBytes > c.maxBytes || c.live < 0 || c.liveBytes < 0 {
		return fmt.Errorf("live %d bytes %d over capacity %d budget %d", c.live, c.liveBytes, c.capacity, c.maxBytes)
	}
	return nil
}

// churnStmtCache runs 8 goroutines x 50 iterations of acquire, QueryRow and
// release over three texts on c. A request refused with errNoSlot runs on a
// held connection, as acquireCachedStmt does. It fails on any error, in particular
// "statement is closed", and on any step where live exceeds the bound. It
// returns how many requests took the held-connection fallback.
func churnStmtCache(t *testing.T, c *stmtCache) int64 {
	t.Helper()
	db, mock := stmtMockDB(t)
	mock.MatchExpectationsInOrder(false)
	const workers, iterations = 8, 50
	texts := []string{"SELECT 'a'", "SELECT 'b'", "SELECT 'c'"}
	for i := 0; i < workers*iterations; i++ {
		for _, q := range texts {
			mock.ExpectPrepare(q)
			mock.ExpectQuery(q).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(1))
		}
	}
	owner := &Stmt{}

	var fallbacks atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, 4*workers*iterations)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				q := texts[(w+i)%len(texts)]
				stmt, release, err := c.acquire(context.Background(), owner, "k", db.DB, q, prepareOnDB(db, q))
				if errors.Is(err, errNoSlot) {
					fallbacks.Add(1)
					stmt, release, err = prepareHeld(context.Background(), db, q)
				}
				if err != nil {
					errs <- err
					continue
				}
				if err := liveWithinBound(c); err != nil {
					errs <- err
				}
				var v int
				if err := stmt.QueryRowContext(context.Background()).Scan(&v); err != nil {
					errs <- err
				}
				release()
				if err := liveWithinBound(c); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NotContains(t, err.Error(), "statement is closed")
		require.NoError(t, err)
	}
	return fallbacks.Load()
}

func TestStmtCacheConcurrent(t *testing.T) {
	t.Parallel()

	t.Run("eight goroutines churn three texts on capacity one", func(t *testing.T) {
		t.Parallel()
		c := testStmtCache(t, 1)
		fallbacks := churnStmtCache(t, c)
		t.Logf("held-connection fallbacks: %d", fallbacks)
		require.LessOrEqual(t, c.len(), 1)
		require.LessOrEqual(t, c.liveLen(), 1)
		requireBytesConsistent(t, c)
	})

	t.Run("eight goroutines churn three texts under a one-entry byte budget", func(t *testing.T) {
		t.Parallel()
		c := testStmtCache(t, 100)
		c.maxBytes = len("SELECT 'a'") + 1
		churnStmtCache(t, c)
		require.LessOrEqual(t, c.len(), 1)
		requireBytesConsistent(t, c)
		require.LessOrEqual(t, c.byteLen(), c.maxBytes)
	})

	t.Run("two misses on the same key share the winner and close the loser", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		const q = "SELECT 'race'"
		mock.ExpectPrepare(q)
		mock.ExpectPrepare(q)
		// Capacity 2 lets both misses reserve a slot; the loser gives its
		// reservation back.
		c := testStmtCache(t, 2)
		owner := &Stmt{}

		var arrived sync.WaitGroup
		arrived.Add(2)
		gate := make(chan struct{})
		var mu sync.Mutex
		var prepared []*sql.Stmt
		prepare := func(ctx context.Context) (*sql.Stmt, error) {
			stmt, err := db.PrepareContext(ctx, q)
			mu.Lock()
			prepared = append(prepared, stmt)
			mu.Unlock()
			arrived.Done()
			<-gate
			return stmt, err
		}

		type lease struct {
			stmt    *sql.Stmt
			release func()
			err     error
		}
		results := make(chan lease, 2)
		for i := 0; i < 2; i++ {
			go func() {
				stmt, release, err := c.acquire(context.Background(), owner, "k", db.DB, q, prepare)
				results <- lease{stmt, release, err}
			}()
		}
		arrived.Wait()
		close(gate)
		a, b := <-results, <-results
		require.NoError(t, a.err)
		require.NoError(t, b.err)
		require.Same(t, a.stmt, b.stmt)
		require.Equal(t, 1, c.len())
		_, refs := cachedEntry(c, db.DB, q)
		require.Equal(t, 2, refs)

		require.Len(t, prepared, 2)
		loser := prepared[0]
		if loser == a.stmt {
			loser = prepared[1]
		}
		require.True(t, stmtClosed(loser))
		require.False(t, stmtClosed(a.stmt))

		require.Equal(t, 1, c.liveLen())
		a.release()
		b.release()
		_, refs = cachedEntry(c, db.DB, q)
		require.Equal(t, 0, refs)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestEvictionKeepsInFlight(t *testing.T) {
	t.Parallel()

	t.Run("an insert never evicts a held statement: it is refused with errNoSlot", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 1)
		owner := &Stmt{}
		mock.ExpectPrepare("SELECT 'a'")

		a, releaseA := mustAcquire(t, c, owner, db, "SELECT 'a'")
		_, _, err := c.acquire(context.Background(), owner, "k", db.DB, "SELECT 'b'", prepareOnDB(db, "SELECT 'b'"))
		require.ErrorIs(t, err, errNoSlot)
		e, _ := cachedEntry(c, db.DB, "SELECT 'a'")
		require.NotNil(t, e)
		require.False(t, stmtClosed(a))
		releaseA()
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a held statement evicted by dropOwner still runs and closes at its release", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 1)
		owner := &Stmt{}
		mock.ExpectPrepare("SELECT 'a'").WillBeClosed()
		mock.ExpectQuery("SELECT 'a'").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(7))

		a, releaseA := mustAcquire(t, c, owner, db, "SELECT 'a'")
		c.dropOwner(owner)
		require.Equal(t, 0, c.len())
		require.Equal(t, 1, c.liveLen())

		var v int
		require.NoError(t, a.QueryRowContext(context.Background()).Scan(&v))
		require.Equal(t, 7, v)
		require.Error(t, mock.ExpectationsWereMet())

		releaseA()
		require.NoError(t, mock.ExpectationsWereMet())
		require.True(t, stmtClosed(a))
		require.Equal(t, 0, c.liveLen())
		releaseA()
		require.Equal(t, 0, c.liveLen())
	})

	t.Run("releasing an evicted lease never touches a re-inserted entry of the same text", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 2)
		owner, next := &Stmt{}, &Stmt{}
		mock.ExpectPrepare("SELECT 'a'").WillBeClosed()
		mock.ExpectPrepare("SELECT 'a'")
		mock.ExpectQuery("SELECT 'a'").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(2))

		a1, releaseA1 := mustAcquire(t, c, owner, db, "SELECT 'a'")
		c.dropOwner(owner)
		a2, releaseA2 := mustAcquire(t, c, next, db, "SELECT 'a'")
		require.NotSame(t, a1, a2)
		require.Equal(t, 2, c.liveLen())
		releaseA2()

		releaseA1()
		releaseA1()
		require.True(t, stmtClosed(a1))
		require.Equal(t, 1, c.liveLen())
		e, refs := cachedEntry(c, db.DB, "SELECT 'a'")
		require.NotNil(t, e)
		require.Same(t, a2, e.stmt)
		require.Equal(t, 0, refs)

		var v int
		require.NoError(t, a2.QueryRowContext(context.Background()).Scan(&v))
		require.Equal(t, 2, v)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestLegacyPrepareBounded(t *testing.T) {
	ctx := context.Background()

	t.Run("(*postgres).Prepare and PrepareContext stay within the capacity", func(t *testing.T) {
		withProcessCapacity(t, 2)
		pg, mock, db := withStmtSQLMock(t, true)
		mock.ExpectPrepare("SELECT 1").WillBeClosed()
		mock.ExpectPrepare("SELECT 2").WillBeClosed()
		mock.ExpectPrepare("SELECT 3")
		mock.ExpectPrepare("SELECT 4")

		first, err := pg.Prepare(db, "SELECT 1")
		require.NoError(t, err)
		_, err = pg.Prepare(db, "SELECT 2")
		require.NoError(t, err)
		third, err := pg.PrepareContext(ctx, db, "SELECT 3")
		require.NoError(t, err)
		require.Equal(t, 2, processStmts.len())
		_, err = pg.PrepareContext(ctx, db, "SELECT 4")
		require.NoError(t, err)
		require.Equal(t, 2, processStmts.len())

		hit, err := pg.Prepare(db, "SELECT 3")
		require.NoError(t, err)
		require.Same(t, third, hit)
		require.True(t, stmtClosed(first))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("Stmt.PrepareContext stays within the capacity", func(t *testing.T) {
		withProcessCapacity(t, 2)
		pg, mock, db := withStmtSQLMock(t, true)
		s := pg.getStmts()
		mock.ExpectPrepare("SELECT 4").WillBeClosed()
		mock.ExpectPrepare("SELECT 5")
		mock.ExpectPrepare("SELECT 6")
		for _, q := range []string{"SELECT 4", "SELECT 5", "SELECT 6"} {
			_, err := s.PrepareContext(ctx, "k", db, nil, q)
			require.NoError(t, err)
			require.LessOrEqual(t, processStmts.len(), 2)
		}
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a prepare error is returned and caches nothing", func(t *testing.T) {
		withProcessCapacity(t, 2)
		pg, mock, db := withStmtSQLMock(t, true)
		mock.ExpectPrepare("SELECT broken").WillReturnError(errors.New("syntax error"))
		stmt, err := pg.Prepare(db, "SELECT broken")
		require.Error(t, err)
		require.Nil(t, stmt)
		require.Equal(t, 0, processStmts.len())
	})

	t.Run("uncached paths return a caller-owned statement", func(t *testing.T) {
		pg, mock, db := withStmtSQLMock(t, false)
		mock.ExpectPrepare("SELECT 1").WillBeClosed()
		stmt, err := pg.Prepare(db, "SELECT 1")
		require.NoError(t, err)
		require.Error(t, mock.ExpectationsWereMet())
		require.NoError(t, stmt.Close())
		require.NoError(t, mock.ExpectationsWereMet())

		mock.ExpectBegin()
		tx, err := db.Begin()
		require.NoError(t, err)
		mock.ExpectPrepare("SELECT 2").WillBeClosed()
		mock.ExpectPrepare("SELECT 3").WillBeClosed()
		txStmt, err := pg.PrepareTx(tx, "SELECT 2")
		require.NoError(t, err)
		txStmtCtx, err := pg.PrepareTxContext(ctx, tx, "SELECT 3")
		require.NoError(t, err)
		require.Error(t, mock.ExpectationsWereMet())
		require.NoError(t, txStmt.Close())
		require.NoError(t, txStmtCtx.Close())
		require.NoError(t, mock.ExpectationsWereMet())
		mock.ExpectRollback()
		require.NoError(t, tx.Rollback())
	})

}

// requireRefused checks a legacy wrapper refused with ErrStmtNotCacheable and
// handed out nothing. The mock has no ExpectPrepare for the refused text, so
// any prepare would be an unexpected call and fail ExpectationsWereMet.
func requireRefused(t *testing.T, mock sqlmock.Sqlmock, db *sqlx.DB, stmt *sql.Stmt, err error) {
	t.Helper()
	require.ErrorIs(t, err, ErrStmtNotCacheable)
	require.Nil(t, stmt)
	require.Equal(t, 0, db.Stats().InUse)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestLegacyPrepareRefusesUncacheable(t *testing.T) {
	ctx := context.Background()

	t.Run("pg.cache on: a text over 4 KiB is refused by every wrapper", func(t *testing.T) {
		withProcessCapacity(t, 4)
		pg, mock, db := withStmtSQLMock(t, true)
		long := sizedSQL("long", 4097)

		stmt, err := pg.Prepare(db, long)
		requireRefused(t, mock, db, stmt, err)
		stmt, err = pg.PrepareContext(ctx, db, long)
		requireRefused(t, mock, db, stmt, err)
		stmt, err = pg.getStmts().PrepareContext(ctx, "k", db, nil, long)
		requireRefused(t, mock, db, stmt, err)
		stmt, err = pg.getStmts().Prepare("k", db, nil, long)
		requireRefused(t, mock, db, stmt, err)
		require.Equal(t, 0, processStmts.liveLen())
	})

	t.Run("pg.cache on: no free slot is refused and live stays at the bound", func(t *testing.T) {
		withProcessCapacity(t, 1)
		pg, mock, db := withStmtSQLMock(t, true)
		mock.ExpectPrepare("SELECT 'held'")
		_, releaseHeld, err := pg.acquireCachedStmt(ctx, db, nil, "SELECT 'held'")
		require.NoError(t, err)
		t.Cleanup(releaseHeld)

		stmt, err := pg.Prepare(db, "SELECT 2")
		requireRefused(t, mock, db, stmt, err)
		stmt, err = pg.PrepareContext(ctx, db, "SELECT 3")
		requireRefused(t, mock, db, stmt, err)
		require.Equal(t, 1, processStmts.liveLen())
	})

	t.Run("pg.cache on: capacity zero is refused", func(t *testing.T) {
		withProcessCapacity(t, 0)
		pg, mock, db := withStmtSQLMock(t, true)
		stmt, err := pg.Prepare(db, "SELECT 1")
		requireRefused(t, mock, db, stmt, err)
		require.Equal(t, 0, processStmts.liveLen())
	})

	t.Run("pg.cache on: a Stmt with no cache is refused", func(t *testing.T) {
		_, mock, db := withStmtSQLMock(t, true)
		s := &Stmt{pgCache: true}
		stmt, err := s.Prepare("k", db, nil, "SELECT 9")
		requireRefused(t, mock, db, stmt, err)
	})

	t.Run("kept: pg.cache off returns a caller-owned statement", func(t *testing.T) {
		pg, mock, db := withStmtSQLMock(t, false)
		mock.ExpectPrepare(sizedSQL("long", 4097)).WillBeClosed()
		stmt, err := pg.Prepare(db, sizedSQL("long", 4097))
		require.NoError(t, err)
		require.Error(t, mock.ExpectationsWereMet())
		require.NoError(t, stmt.Close())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("kept: tx wrappers return a tx statement closed at rollback", func(t *testing.T) {
		pg, mock, db := withStmtSQLMock(t, true)
		mock.ExpectBegin()
		tx, err := db.Begin()
		require.NoError(t, err)
		long := sizedSQL("long", 4097)
		mock.ExpectPrepare(long).WillBeClosed()
		mock.ExpectPrepare("SELECT 2").WillBeClosed()
		_, err = pg.PrepareTx(tx, long)
		require.NoError(t, err)
		_, err = pg.PrepareTxContext(ctx, tx, "SELECT 2")
		require.NoError(t, err)
		mock.ExpectRollback()
		require.NoError(t, tx.Rollback())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("kept: a cacheable text with a free slot returns the cached statement", func(t *testing.T) {
		withProcessCapacity(t, 4)
		pg, mock, db := withStmtSQLMock(t, true)
		mock.ExpectPrepare("SELECT 1")
		stmt, err := pg.Prepare(db, "SELECT 1")
		require.NoError(t, err)
		require.NotNil(t, stmt)
		require.Equal(t, 1, processStmts.liveLen())
		hit, err := pg.PrepareContext(ctx, db, "SELECT 1")
		require.NoError(t, err)
		require.Same(t, stmt, hit)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// sizedSQL returns a distinct SQL text of exactly n bytes.
func sizedSQL(tag string, n int) string {
	return "SELECT '" + tag + strings.Repeat("x", n-len("SELECT ''")-len(tag)) + "'"
}

// indexBytes returns the text bytes of the entries in the index and the
// cache's live byte counter, read under the cache lock.
func indexBytes(c *stmtCache) (indexed, counted int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.index {
		indexed += len(key.sql)
	}
	return indexed, c.liveBytes
}

// requireBytesConsistent checks the live counters equal the index when no
// evicted entry is still leased and no prepare is in flight.
func requireBytesConsistent(t *testing.T, c *stmtCache) {
	t.Helper()
	indexed, counted := indexBytes(c)
	require.Equal(t, indexed, counted)
	require.Equal(t, counted, c.byteLen())
	require.Equal(t, c.len(), c.liveLen())
	require.GreaterOrEqual(t, counted, 0)
}

func TestStmtCacheByteBudget(t *testing.T) {
	t.Parallel()

	t.Run("the default budget is 512 KiB", func(t *testing.T) {
		t.Parallel()
		c := testStmtCache(t, 1)
		require.Equal(t, 512<<10, maxCachedBytes)
		require.Equal(t, maxCachedBytes, c.maxBytes)
	})

	t.Run("four 3 KiB texts on a 10 KiB budget keep three and close the oldest", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 100)
		c.maxBytes = 10 << 10
		owner := &Stmt{}
		texts := []string{sizedSQL("1", 3<<10), sizedSQL("2", 3<<10), sizedSQL("3", 3<<10), sizedSQL("4", 3<<10)}
		mock.ExpectPrepare(texts[0]).WillBeClosed()
		for _, q := range texts[1:] {
			mock.ExpectPrepare(q)
		}

		var first *sql.Stmt
		for i, q := range texts {
			stmt, release := mustAcquire(t, c, owner, db, q)
			if i == 0 {
				first = stmt
			}
			release()
			requireBytesConsistent(t, c)
			require.LessOrEqual(t, c.byteLen(), 10<<10)
		}
		require.Equal(t, 3, c.len())
		require.Equal(t, 9<<10, c.byteLen())
		require.NoError(t, mock.ExpectationsWereMet())
		require.True(t, stmtClosed(first))
	})

	t.Run("a held entry is never evicted by bytes and stays counted until its release", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 100)
		c.maxBytes = 4 << 10
		owner := &Stmt{}
		a, b := sizedSQL("a", 3<<10), sizedSQL("b", 3<<10)
		mock.ExpectPrepare(a).WillBeClosed()
		mock.ExpectQuery(a).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(1))

		held, releaseA := mustAcquire(t, c, owner, db, a)
		_, _, err := c.acquire(context.Background(), owner, "k", db.DB, b, prepareOnDB(db, b))
		require.ErrorIs(t, err, errNoSlot)
		requireBytesConsistent(t, c)
		require.Equal(t, 3<<10, c.byteLen())

		// A lowered budget marks the held entry evicted; its bytes stay
		// counted until the lease ends.
		require.Equal(t, 4<<10, c.setByteBudget(1<<10))
		e, _ := cachedEntry(c, db.DB, a)
		require.Nil(t, e)
		require.Equal(t, 3<<10, c.byteLen())

		var v int
		require.NoError(t, held.QueryRowContext(context.Background()).Scan(&v))
		require.Error(t, mock.ExpectationsWereMet())
		releaseA()
		releaseA()
		require.NoError(t, mock.ExpectationsWereMet())
		require.Equal(t, 0, c.byteLen())
		requireBytesConsistent(t, c)
	})

	t.Run("a budget for one 3 KiB entry evicts the previous entry on each insert", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 100)
		c.maxBytes = 4 << 10
		owner := &Stmt{}
		texts := []string{sizedSQL("1", 3<<10), sizedSQL("2", 3<<10), sizedSQL("3", 3<<10)}
		mock.ExpectPrepare(texts[0]).WillBeClosed()
		mock.ExpectPrepare(texts[1]).WillBeClosed()
		mock.ExpectPrepare(texts[2])
		for _, q := range texts {
			_, release := mustAcquire(t, c, owner, db, q)
			release()
			require.Equal(t, 1, c.len())
			requireBytesConsistent(t, c)
		}
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a budget smaller than one entry refuses it with errNoSlot", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 100)
		c.maxBytes = 1 << 10
		q := sizedSQL("big", 3<<10)

		_, _, err := c.acquire(context.Background(), &Stmt{}, "k", db.DB, q, prepareOnDB(db, q))
		require.ErrorIs(t, err, errNoSlot)
		require.Equal(t, 0, c.len())
		requireBytesConsistent(t, c)
		require.Equal(t, 0, c.byteLen())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("dropOwner, setCapacity and setByteBudget reduce bytes to zero", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 100)
		owner, other := &Stmt{}, &Stmt{}
		texts := []string{sizedSQL("1", 1<<10), sizedSQL("2", 2<<10), sizedSQL("3", 3<<10), sizedSQL("4", 1<<10)}
		for _, q := range texts {
			mock.ExpectPrepare(q).WillBeClosed()
		}
		for i, q := range texts {
			o := owner
			if i == 3 {
				o = other
			}
			_, release := mustAcquire(t, c, o, db, q)
			release()
			requireBytesConsistent(t, c)
		}
		require.Equal(t, 7<<10, c.byteLen())

		c.dropOwner(owner)
		requireBytesConsistent(t, c)
		require.Equal(t, 1<<10, c.byteLen())

		require.Equal(t, 100, c.setCapacity(0))
		requireBytesConsistent(t, c)
		require.Equal(t, 0, c.byteLen())
		c.setCapacity(100)

		mock.ExpectPrepare(texts[0]).WillBeClosed()
		_, release := mustAcquire(t, c, owner, db, texts[0])
		release()
		require.Equal(t, 1<<10, c.byteLen())
		require.Equal(t, maxCachedBytes, c.setByteBudget(0))
		requireBytesConsistent(t, c)
		require.Equal(t, 0, c.byteLen())
		require.Equal(t, 0, c.len())
		require.Equal(t, 0, c.setByteBudget(maxCachedBytes))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

type heldLease struct {
	stmt    *sql.Stmt
	release func()
	err     error
}

// waitForPoolWaiter polls until a goroutine is blocked waiting for a pool
// connection, so the test can assert what it did not do while waiting.
func waitForPoolWaiter(t *testing.T, db *sqlx.DB) {
	t.Helper()
	require.Eventually(t, func() bool { return db.Stats().WaitCount >= 1 }, 5*time.Second, 5*time.Millisecond)
}

func TestUncachedPreparesOnHeldConn(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		cache bool
		sql   string
	}{
		{name: "pg.cache off", sql: "SELECT 1"},
		{name: "text over 4 KiB with pg.cache on", cache: true, sql: sizedSQL("long", 4097)},
	} {
		for _, exec := range []bool{false, true} {
			name := tc.name + " query"
			if exec {
				name = tc.name + " exec"
			}
			t.Run(name, func(t *testing.T) {
				pg, mock, db := withStmtSQLMock(t, tc.cache)
				prep := mock.ExpectPrepare(tc.sql).WillBeClosed()
				if exec {
					prep.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 1))
				} else {
					prep.ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(1))
				}

				stmt, release, err := pg.acquireCachedStmt(ctx, db, nil, tc.sql)
				require.NoError(t, err)
				// The prepare kept its connection: the statement runs on it.
				require.Equal(t, 1, db.Stats().InUse)
				if exec {
					_, err = stmt.ExecContext(ctx)
				} else {
					var v int
					err = stmt.QueryRowContext(ctx).Scan(&v)
				}
				require.NoError(t, err)
				require.Equal(t, 1, db.Stats().InUse)
				release()
				release()
				require.Equal(t, 0, db.Stats().InUse)
				require.LessOrEqual(t, db.Stats().OpenConnections, 1)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}

	t.Run("a request waiting for the connection has prepared nothing", func(t *testing.T) {
		pg, mock, db := withStmtSQLMock(t, false)
		mock.ExpectPrepare("SELECT 'one'").WillBeClosed()
		mock.ExpectPrepare("SELECT 'two'").WillBeClosed()

		_, release1, err := pg.acquireCachedStmt(ctx, db, nil, "SELECT 'one'")
		require.NoError(t, err)

		started := make(chan struct{})
		acquired := make(chan heldLease, 1)
		go func() {
			close(started)
			stmt, release, err := pg.acquireCachedStmt(ctx, db, nil, "SELECT 'two'")
			acquired <- heldLease{stmt, release, err}
		}()
		<-started
		waitForPoolWaiter(t, db)
		select {
		case <-acquired:
			t.Fatal("the second request acquired while the first holds the only connection")
		default:
		}
		require.Error(t, mock.ExpectationsWereMet())

		release1()
		second := <-acquired
		require.NoError(t, second.err)
		second.release()
		require.Equal(t, 0, db.Stats().InUse)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a cancelled wait returns context.Canceled and prepares nothing", func(t *testing.T) {
		pg, mock, db := withStmtSQLMock(t, false)
		mock.ExpectPrepare("SELECT 'one'").WillBeClosed()
		_, release1, err := pg.acquireCachedStmt(ctx, db, nil, "SELECT 'one'")
		require.NoError(t, err)

		waitCtx, cancel := context.WithCancel(ctx)
		acquired := make(chan heldLease, 1)
		go func() {
			stmt, release, err := pg.acquireCachedStmt(waitCtx, db, nil, "SELECT 'two'")
			acquired <- heldLease{stmt, release, err}
		}()
		waitForPoolWaiter(t, db)
		cancel()
		res := <-acquired
		require.ErrorIs(t, res.err, context.Canceled)
		require.Nil(t, res.stmt)
		require.Nil(t, res.release)

		release1()
		require.Equal(t, 0, db.Stats().InUse)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a prepare error returns the connection", func(t *testing.T) {
		pg, mock, db := withStmtSQLMock(t, false)
		mock.ExpectPrepare("SELECT broken").WillReturnError(errors.New("syntax error"))
		stmt, release, err := pg.acquireCachedStmt(ctx, db, nil, "SELECT broken")
		require.Error(t, err)
		require.Nil(t, stmt)
		require.Nil(t, release)
		require.Equal(t, 0, db.Stats().InUse)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestEvictedLeasedCounted(t *testing.T) {
	t.Parallel()

	t.Run("a full cache of leased entries refuses a new text with errNoSlot", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 2)
		owner := &Stmt{}
		mock.ExpectPrepare("SELECT 'a'").WillBeClosed()
		mock.ExpectPrepare("SELECT 'b'")

		a, releaseA := mustAcquire(t, c, owner, db, "SELECT 'a'")
		_, releaseB := mustAcquire(t, c, owner, db, "SELECT 'b'")
		stmt, release, err := c.acquire(context.Background(), owner, "k", db.DB, "SELECT 'c'", prepareOnDB(db, "SELECT 'c'"))
		require.ErrorIs(t, err, errNoSlot)
		require.Nil(t, stmt)
		require.Nil(t, release)
		require.Equal(t, 2, c.liveLen())
		require.Equal(t, 2, c.len())
		require.False(t, stmtClosed(a))

		// Once the leases end, the idle tail makes room for the new text.
		releaseA()
		releaseB()
		mock.ExpectPrepare("SELECT 'c'")
		_, releaseC := mustAcquire(t, c, owner, db, "SELECT 'c'")
		releaseC()
		require.Equal(t, 2, c.liveLen())
		require.True(t, stmtClosed(a))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("an entry evicted while leased stays counted until its release", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 2)
		owner, other := &Stmt{}, &Stmt{}
		mock.ExpectPrepare("SELECT 'a'").WillBeClosed()
		mock.ExpectPrepare("SELECT 'b'")

		a, releaseA := mustAcquire(t, c, owner, db, "SELECT 'a'")
		_, releaseB := mustAcquire(t, c, other, db, "SELECT 'b'")
		releaseB()
		c.dropOwner(owner)
		require.Equal(t, 1, c.len())
		require.Equal(t, 2, c.liveLen())
		require.Equal(t, len("SELECT 'a'")+len("SELECT 'b'"), c.byteLen())
		require.False(t, stmtClosed(a))

		releaseA()
		releaseA()
		require.Equal(t, 1, c.liveLen())
		require.Equal(t, len("SELECT 'b'"), c.byteLen())
		require.True(t, stmtClosed(a))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("two held 3 KiB entries on a 6 KiB budget refuse a third text", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		c := testStmtCache(t, 10)
		c.maxBytes = 6 << 10
		owner := &Stmt{}
		a, b, third := sizedSQL("a", 3<<10), sizedSQL("b", 3<<10), sizedSQL("c", 3<<10)
		mock.ExpectPrepare(a)
		mock.ExpectPrepare(b)

		_, releaseA := mustAcquire(t, c, owner, db, a)
		_, releaseB := mustAcquire(t, c, owner, db, b)
		_, _, err := c.acquire(context.Background(), owner, "k", db.DB, third, prepareOnDB(db, third))
		require.ErrorIs(t, err, errNoSlot)
		require.Equal(t, 6<<10, c.byteLen())
		require.Equal(t, 2, c.liveLen())
		releaseA()
		releaseB()
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("capacity zero and a text over the budget refuse without preparing", func(t *testing.T) {
		t.Parallel()
		db, mock := stmtMockDB(t)
		zero := testStmtCache(t, 0)
		_, _, err := zero.acquire(context.Background(), &Stmt{}, "k", db.DB, "SELECT 1", prepareOnDB(db, "SELECT 1"))
		require.ErrorIs(t, err, errNoSlot)

		small := testStmtCache(t, 10)
		small.maxBytes = 1 << 10
		big := sizedSQL("big", 3<<10)
		_, _, err = small.acquire(context.Background(), &Stmt{}, "k", db.DB, big, prepareOnDB(db, big))
		require.ErrorIs(t, err, errNoSlot)
		require.Equal(t, 0, small.liveLen())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// poolCase is one caller family of the adapter driven at a pool of one
// connection: what it prepares, whether it queries or execs, and the call.
type poolCase struct {
	name   string
	expect func(mock sqlmock.Sqlmock, failing bool)
	call   func(ctx context.Context, pg *postgres) interface{ Err() error }
}

func queryResult(q *sqlmock.ExpectedQuery, failing bool, rows *sqlmock.Rows) {
	if failing {
		q.WillReturnError(errors.New("boom"))
		return
	}
	q.WillReturnRows(rows)
}

func execResult(e *sqlmock.ExpectedExec, failing bool) {
	if failing {
		e.WillReturnError(errors.New("boom"))
		return
	}
	e.WillReturnResult(sqlmock.NewResult(0, 1))
}

func poolCases() []poolCase {
	const insertSQL = `INSERT INTO "t"("name") VALUES($1)`
	const deleteSQL = `DELETE FROM "t" WHERE "id"=$1`
	const updateSQL = `UPDATE "t" SET "name"=$1`
	type expectation = func(sqlmock.Sqlmock, bool)
	read := func(mock sqlmock.Sqlmock, failing bool) {
		queryResult(expectRead(mock, "SELECT 1").WillBeClosed().ExpectQuery(), failing, jsonAggRows())
	}
	count := func(mock sqlmock.Sqlmock, failing bool) {
		queryResult(mock.ExpectPrepare("SELECT COUNT(*) FROM t").WillBeClosed().ExpectQuery(), failing,
			sqlmock.NewRows([]string{"count"}).AddRow(1))
	}
	write := func(mock sqlmock.Sqlmock, failing bool) {
		execResult(expectWrite(mock, "UPDATE t SET c = 1"), failing)
	}
	exec := func(SQL string) expectation {
		return func(mock sqlmock.Sqlmock, failing bool) {
			execResult(mock.ExpectPrepare(SQL).WillBeClosed().ExpectExec(), failing)
		}
	}
	insert := func(mock sqlmock.Sqlmock, failing bool) {
		expectOwnTx(mock, cappedInsertText(insertSQL, "t", 10000), failing, insertRows(`{"name":"x"}`))
	}
	returning := func(SQL string) expectation {
		return func(mock sqlmock.Sqlmock, failing bool) {
			expectOwnTx(mock, cappedReturningText(SQL+" RETURNING *", 10000), failing,
				sqlmock.NewRows([]string{"n", "id"}).AddRow(1, 1))
		}
	}
	return []poolCase{
		{"QueryCtx", read, func(ctx context.Context, pg *postgres) interface{ Err() error } {
			return pg.QueryCtx(ctx, "SELECT 1")
		}},
		{"Query", read, func(_ context.Context, pg *postgres) interface{ Err() error } {
			return pg.Query("SELECT 1")
		}},
		{"QueryCount", count, func(_ context.Context, pg *postgres) interface{ Err() error } {
			return pg.QueryCount("SELECT COUNT(*) FROM t")
		}},
		{"QueryCountCtx", count, func(ctx context.Context, pg *postgres) interface{ Err() error } {
			return pg.QueryCountCtx(ctx, "SELECT COUNT(*) FROM t")
		}},
		{"WriteSQL", write, func(_ context.Context, pg *postgres) interface{ Err() error } {
			return pg.WriteSQL("UPDATE t SET c = 1", nil)
		}},
		{"WriteSQLCtx", write, func(ctx context.Context, pg *postgres) interface{ Err() error } {
			return pg.WriteSQLCtx(ctx, "UPDATE t SET c = 1", nil)
		}},
		{"InsertCtx", insert, func(ctx context.Context, pg *postgres) interface{ Err() error } {
			return pg.InsertCtx(ctx, insertSQL, "x")
		}},
		{"DeleteCtx", exec(deleteSQL), func(ctx context.Context, pg *postgres) interface{ Err() error } {
			return pg.DeleteCtx(ctx, deleteSQL, 1)
		}},
		{"DeleteCtx RETURNING", returning(deleteSQL), func(ctx context.Context, pg *postgres) interface{ Err() error } {
			return pg.DeleteCtx(ctx, deleteSQL+" RETURNING *", 1)
		}},
		{"UpdateCtx", exec(updateSQL), func(ctx context.Context, pg *postgres) interface{ Err() error } {
			return pg.UpdateCtx(ctx, updateSQL, "x")
		}},
		{"UpdateCtx RETURNING", returning(updateSQL), func(ctx context.Context, pg *postgres) interface{ Err() error } {
			return pg.UpdateCtx(ctx, updateSQL+" RETURNING *", "x")
		}},
		{"BatchInsertValues", insert, func(_ context.Context, pg *postgres) interface{ Err() error } {
			return pg.BatchInsertValues(insertSQL, "x")
		}},
		{"BatchInsertValuesCtx", insert, func(ctx context.Context, pg *postgres) interface{ Err() error } {
			return pg.BatchInsertValuesCtx(ctx, insertSQL, "x")
		}},
	}
}

// cachedFamily reports whether a pool case goes through the cached entry
// point; every other family takes the uncached held-connection path even
// with pg.cache on.
func cachedFamily(name string) bool {
	switch name {
	case "QueryCtx", "Query":
		return true
	}
	return false
}

func TestHeldConnPoolOfOne(t *testing.T) {
	for _, mode := range []string{"pg.cache off", "no-slot fallback", "pg.cache on"} {
		for _, pc := range poolCases() {
			if mode == "pg.cache on" && cachedFamily(pc.name) {
				continue
			}
			for _, failing := range []bool{false, true} {
				name := mode + "/" + pc.name
				if failing {
					name += "/error"
				}
				t.Run(name, func(t *testing.T) {
					fallback := mode == "no-slot fallback"
					cacheOn := mode == "pg.cache on"
					var pg *postgres
					var mock sqlmock.Sqlmock
					var db *sqlx.DB
					switch {
					case fallback:
						withProcessCapacity(t, 1)
						pg, mock, db = withStmtSQLMock(t, true)
						mock.ExpectPrepare("SELECT 'held'")
						_, releaseHeld, err := pg.acquireCachedStmt(context.Background(), db, nil, "SELECT 'held'")
						require.NoError(t, err)
						t.Cleanup(releaseHeld)
					case cacheOn:
						// Plenty of room: the family must still not cache.
						withProcessCapacity(t, 8)
						pg, mock, db = withStmtSQLMock(t, true)
					default:
						pg, mock, db = withStmtSQLMock(t, false)
					}
					liveBefore := processStmts.liveLen()

					pc.expect(mock, failing)

					// A caller that needed a second connection inside its held
					// window would hang at a pool of one; the deadline fails it.
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					done := make(chan error, 1)
					go func() { done <- pc.call(ctx, pg).Err() }()
					select {
					case err := <-done:
						require.Equal(t, failing, err != nil, "err: %v", err)
					case <-ctx.Done():
						t.Fatalf("%s deadlocked at a pool of one connection", pc.name)
					}
					require.Equal(t, 0, db.Stats().InUse)
					require.NoError(t, mock.ExpectationsWereMet())
					if fallback {
						require.Equal(t, 1, processStmts.liveLen())
					}
					if cacheOn {
						require.Equal(t, liveBefore, processStmts.liveLen())
						require.Equal(t, 0, snapshotLen(pg))
					}
				})
			}
		}
	}
}

func TestReturningNotCached(t *testing.T) {
	const deleteSQL = `DELETE FROM "t" WHERE "id"=$1`
	const updateSQL = `UPDATE "t" SET "name"=$1`
	wideRows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "id", "id"}).AddRow(1, 1, 1)
	}
	for _, tc := range []struct {
		name     string
		prepared string
		query    bool
		counted  bool
		ownTx    bool
		rows     func() *sqlmock.Rows
		failing  bool
		call     func(ctx context.Context, pg *postgres) interface{ Err() error }
	}{
		{name: "DeleteCtx RETURNING *, *, *", prepared: deleteSQL + " RETURNING *, *, *", ownTx: true,
			call: func(ctx context.Context, pg *postgres) interface{ Err() error } {
				return pg.DeleteCtx(ctx, deleteSQL+" RETURNING *, *, *", 1)
			}},
		{name: "UpdateCtx RETURNING *, *, *", prepared: updateSQL + " RETURNING *, *, *", ownTx: true,
			call: func(ctx context.Context, pg *postgres) interface{ Err() error } {
				return pg.UpdateCtx(ctx, updateSQL+" RETURNING *, *, *", "x")
			}},
		{name: "DeleteCtx without RETURNING", prepared: deleteSQL,
			call: func(ctx context.Context, pg *postgres) interface{ Err() error } {
				return pg.DeleteCtx(ctx, deleteSQL, 1)
			}},
		{name: "UpdateCtx without RETURNING", prepared: updateSQL,
			call: func(ctx context.Context, pg *postgres) interface{ Err() error } {
				return pg.UpdateCtx(ctx, updateSQL, "x")
			}},
		// count-first with _select returns three columns; queryCount scans
		// one, so the request fails with a scan error, as before the fix.
		{name: "count-first QueryCountCtx", prepared: `SELECT COUNT(*), SUM("id"), SUM("id") FROM "t"`, query: true, rows: wideRows, failing: true,
			call: func(ctx context.Context, pg *postgres) interface{ Err() error } {
				return pg.QueryCountCtx(ctx, `SELECT COUNT(*), SUM("id"), SUM("id") FROM "t"`)
			}},
		{name: "count-first QueryCount", prepared: `SELECT COUNT(*), SUM("id"), SUM("id") FROM "t"`, query: true, rows: wideRows, failing: true,
			call: func(_ context.Context, pg *postgres) interface{ Err() error } {
				return pg.QueryCount(`SELECT COUNT(*), SUM("id"), SUM("id") FROM "t"`)
			}},
		{name: "SELECT script through WriteSQLCtx", prepared: `SELECT "a", "b", "c" FROM "t"`, counted: true,
			call: func(ctx context.Context, pg *postgres) interface{ Err() error } {
				return pg.WriteSQLCtx(ctx, `SELECT "a", "b", "c" FROM "t"`, nil)
			}},
		{name: "SELECT script through WriteSQL", prepared: `SELECT "a", "b", "c" FROM "t"`, counted: true,
			call: func(_ context.Context, pg *postgres) interface{ Err() error } {
				return pg.WriteSQL(`SELECT "a", "b", "c" FROM "t"`, nil)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withProcessCapacity(t, 8)
			pg, mock, db := withStmtSQLMock(t, true)
			before := processStmts.liveLen()
			switch {
			case tc.ownTx:
				expectOwnTx(mock, cappedReturningText(tc.prepared, 10000), false,
					sqlmock.NewRows([]string{"n", "id", "id", "id"}).AddRow(1, 1, 1, 1))
			case tc.counted:
				expectCountedWrite(mock, tc.prepared).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
			case tc.query:
				mock.ExpectPrepare(tc.prepared).WillBeClosed().ExpectQuery().WillReturnRows(tc.rows())
			default:
				mock.ExpectPrepare(tc.prepared).WillBeClosed().ExpectExec().WillReturnResult(sqlmock.NewResult(0, 1))
			}

			err := tc.call(context.Background(), pg).Err()
			if tc.failing {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, before, processStmts.liveLen())
			require.Equal(t, 0, snapshotLen(pg))
			require.Equal(t, 0, db.Stats().InUse)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("controls: QueryCtx stays cached, InsertCtx runs in its own transaction uncached", func(t *testing.T) {
		withProcessCapacity(t, 8)
		pg, mock, db := withStmtSQLMock(t, true)
		const insertSQL = `INSERT INTO "t"("name") VALUES($1)`
		expectRead(mock, "SELECT 1").ExpectQuery().WillReturnRows(jsonAggRows())
		expectOwnTx(mock, cappedInsertText(insertSQL, "t", 10000), false, insertRows(`{"name":"x"}`))

		require.NoError(t, pg.QueryCtx(context.Background(), "SELECT 1").Err())
		require.NoError(t, pg.InsertCtx(context.Background(), insertSQL, "x").Err())
		require.Equal(t, 1, processStmts.liveLen())
		require.Equal(t, 1, snapshotLen(pg))
		require.Equal(t, 0, db.Stats().InUse)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// fakeClock is the injected clock: tests move it by hand from a fixed base.
type fakeClock struct {
	mu   sync.Mutex
	base time.Time
	t    time.Time
}

func newFakeClock() *fakeClock {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return &fakeClock{base: base, t: base}
}

func (f *fakeClock) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

// at sets the clock to base + d.
func (f *fakeClock) at(d time.Duration) {
	f.mu.Lock()
	f.t = f.base.Add(d)
	f.mu.Unlock()
}

// fakeTickers is the injected ticker factory. Every ticker it hands out has
// an unbuffered channel, so a send returns only once the sweeper took it.
// swept receives one signal per finished sweep (the cache's onSweep), so a
// test waits for the exact sweep its tick started.
type fakeTickers struct {
	mu        sync.Mutex
	chans     []chan time.Time
	intervals []time.Duration
	stopped   int
	swept     chan struct{}
}

func (f *fakeTickers) newTicker(d time.Duration) (<-chan time.Time, func()) {
	ch := make(chan time.Time)
	f.mu.Lock()
	f.chans = append(f.chans, ch)
	f.intervals = append(f.intervals, d)
	f.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			f.mu.Lock()
			f.stopped++
			f.mu.Unlock()
		})
	}
}

func (f *fakeTickers) created() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.chans)
}

// running is the number of tickers handed out and not stopped yet: one per
// sweeper generation still alive.
func (f *fakeTickers) running() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.chans) - f.stopped
}

func (f *fakeTickers) latest() chan time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.chans[len(f.chans)-1]
}

func (f *fakeTickers) interval(i int) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.intervals[i]
}

// idleCache is a fresh cache on the fake clock and ticker factory.
func idleCache(t *testing.T, capacity int) (*stmtCache, *fakeClock, *fakeTickers) {
	t.Helper()
	c := testStmtCache(t, capacity)
	clock, tickers := newFakeClock(), &fakeTickers{swept: make(chan struct{}, 8)}
	c.now, c.newTicker = clock.now, tickers.newTicker
	c.onSweep = func() { tickers.swept <- struct{}{} }
	return c, clock, tickers
}

// sweeperState reads the sweeper fields under the cache lock.
func sweeperState(c *stmtCache) (sweeping bool, stop, done chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sweeping, c.stopCh, c.doneCh
}

// sendTick hands one tick to ch; the deadline only fails a sweeper that is
// not listening, it never paces the test.
func sendTick(t *testing.T, ch chan time.Time) {
	t.Helper()
	select {
	case ch <- time.Time{}:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweeper did not take the tick")
	}
}

// waitSwept waits for the sweep a tick started to finish, closes included.
func waitSwept(t *testing.T, tickers *fakeTickers) {
	t.Helper()
	select {
	case <-tickers.swept:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep did not finish")
	}
}

// tick runs exactly one sweep on the live generation and returns once it
// finished, so no sweep is left running when the test moves the clock.
func tick(t *testing.T, tickers *fakeTickers) {
	t.Helper()
	sendTick(t, tickers.latest())
	waitSwept(t, tickers)
}

// tickExit runs one sweep that must empty the cache, and waits for that
// generation to exit.
func tickExit(t *testing.T, c *stmtCache, tickers *fakeTickers) {
	t.Helper()
	_, _, done := sweeperState(c)
	require.NotNil(t, done, "no sweeper is running")
	sendTick(t, tickers.latest())
	waitSwept(t, tickers)
	waitDone(t, done)
	sweeping, stop, _ := sweeperState(c)
	require.False(t, sweeping)
	require.Nil(t, stop)
}

func waitDone(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweeper generation did not exit")
	}
}

func publishReleased(t *testing.T, c *stmtCache, owner *Stmt, db *sqlx.DB, SQL string) *sql.Stmt {
	t.Helper()
	stmt, release := mustAcquire(t, c, owner, db, SQL)
	release()
	return stmt
}

func TestStmtCacheIdleExpiry(t *testing.T) {
	const sqlA, sqlB, sqlX = "SELECT 'a'", "SELECT 'b'", "SELECT 'x'"

	t.Run("an entry unused for the idle time closes, a re-lease refreshes it", func(t *testing.T) {
		c, clock, tickers := idleCache(t, 8)
		db, mock := stmtMockDB(t)
		mock.ExpectPrepare(sqlA).WillBeClosed()
		mock.ExpectPrepare(sqlB).WillBeClosed()

		// t0: A and B are published and released.
		a := publishReleased(t, c, nil, db, sqlA)
		b := publishReleased(t, c, nil, db, sqlB)
		require.Equal(t, 1, tickers.created(), "the first publish starts the sweeper")
		require.Equal(t, stmtSweepEvery, tickers.interval(0))

		// t0+30 s: A is used again, so its idle time restarts.
		clock.at(30 * time.Second)
		publishReleased(t, c, nil, db, sqlA)

		// t0+59 s: nothing has been idle for 60 s yet.
		clock.at(59 * time.Second)
		tick(t, tickers)
		require.Equal(t, 2, c.liveLen())
		require.False(t, stmtClosed(a))
		require.False(t, stmtClosed(b))

		// t0+61 s: B expires, A (last used at 30 s) stays.
		liveBefore, bytesBefore := c.liveLen(), c.byteLen()
		clock.at(61 * time.Second)
		tick(t, tickers)
		require.True(t, stmtClosed(b))
		require.False(t, stmtClosed(a))
		require.Equal(t, liveBefore-1, c.liveLen())
		require.Equal(t, bytesBefore-len(sqlB), c.byteLen())
		e, _ := cachedEntry(c, db.DB, sqlB)
		require.Nil(t, e)

		// t0+91 s: A expires too; the cache is empty and the sweeper exits.
		clock.at(91 * time.Second)
		tickExit(t, c, tickers)
		require.True(t, stmtClosed(a))
		require.Equal(t, 0, c.liveLen())
		require.Equal(t, 0, c.byteLen())
		require.Equal(t, 0, tickers.running())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("acquire X first, release late; A and B expire, X stays", func(t *testing.T) {
		c, clock, tickers := idleCache(t, 8)
		db, mock := stmtMockDB(t)
		mock.ExpectPrepare(sqlX).WillBeClosed()
		mock.ExpectPrepare(sqlA).WillBeClosed()
		mock.ExpectPrepare(sqlB).WillBeClosed()

		// X is acquired first, so it sits at the LRU tail behind A and B.
		x, releaseX := mustAcquire(t, c, nil, db, sqlX)
		a := publishReleased(t, c, nil, db, sqlA)
		b := publishReleased(t, c, nil, db, sqlB)

		// X is released at t0+50 s: the tail now holds the freshest entry.
		clock.at(50 * time.Second)
		releaseX()

		// t0+61 s: a walk that stopped at the tail would keep A and B.
		clock.at(61 * time.Second)
		tick(t, tickers)
		require.True(t, stmtClosed(a))
		require.True(t, stmtClosed(b))
		require.False(t, stmtClosed(x))
		require.Equal(t, 1, c.liveLen())

		// t0+111 s: X has been idle for 61 s.
		clock.at(111 * time.Second)
		tickExit(t, c, tickers)
		require.True(t, stmtClosed(x))
		require.Equal(t, 0, c.liveLen())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a leased entry is never closed; it expires one idle time after release", func(t *testing.T) {
		c, clock, tickers := idleCache(t, 8)
		db, mock := stmtMockDB(t)
		mock.ExpectPrepare(sqlA).WillBeClosed()

		a, releaseA := mustAcquire(t, c, nil, db, sqlA)

		// t0+61 s: A is still leased, so the sweep skips it.
		clock.at(61 * time.Second)
		tick(t, tickers)
		require.False(t, stmtClosed(a))
		_, refs := cachedEntry(c, db.DB, sqlA)
		require.Equal(t, 1, refs)

		// t1 = t0+70 s: released.
		clock.at(70 * time.Second)
		releaseA()

		// t1+59 s: not yet.
		clock.at(129 * time.Second)
		tick(t, tickers)
		require.False(t, stmtClosed(a))

		// t1+60 s: expired.
		clock.at(130 * time.Second)
		tickExit(t, c, tickers)
		require.True(t, stmtClosed(a))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("the sweeper starts on publish, exits when empty, restarts and stops", func(t *testing.T) {
		c, clock, tickers := idleCache(t, 8)
		db, mock := stmtMockDB(t)
		mock.ExpectPrepare(sqlA).WillBeClosed()
		mock.ExpectPrepare(sqlB).WillBeClosed()
		mock.ExpectPrepare(sqlX).WillBeClosed()

		// No publish yet: no goroutine.
		sweeping, _, _ := sweeperState(c)
		require.False(t, sweeping)
		require.Equal(t, 0, tickers.created())

		// First generation: started by A, ended by A's expiry.
		publishReleased(t, c, nil, db, sqlA)
		sweeping, _, done1 := sweeperState(c)
		require.True(t, sweeping)
		clock.at(61 * time.Second)
		tickExit(t, c, tickers)
		waitDone(t, done1)
		require.Equal(t, 0, tickers.running())

		// Second generation: started by B with new channels, ended by
		// stopSweeper while B is still cached.
		ownerB := &Stmt{}
		publishReleased(t, c, ownerB, db, sqlB)
		sweeping, _, done2 := sweeperState(c)
		require.True(t, sweeping)
		require.Equal(t, 2, tickers.created())
		require.NotEqual(t, done1, done2)
		c.stopSweeper()
		waitDone(t, done2)
		sweeping, stop, done := sweeperState(c)
		require.False(t, sweeping)
		require.Nil(t, stop)
		require.Nil(t, done)
		require.Equal(t, 0, tickers.running())
		c.stopSweeper()

		// Third generation: dropOwner empties the cache, and the next tick
		// ends it.
		owner := &Stmt{}
		c.dropOwner(ownerB)
		publishReleased(t, c, owner, db, sqlX)
		require.Equal(t, 3, tickers.created())
		c.dropOwner(owner)
		require.Equal(t, 0, c.liveLen())
		tickExit(t, c, tickers)
		require.Equal(t, 0, tickers.running())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("an exiting old generation leaves a newer generation attached", func(t *testing.T) {
		c, _, tickers := idleCache(t, 8)
		db, mock := stmtMockDB(t)
		mock.ExpectPrepare(sqlA).WillBeClosed()
		mock.ExpectPrepare(sqlB).WillBeClosed()
		ownerA, ownerB := &Stmt{}, &Stmt{}

		// Generation 1 is detached the way stopSweeper does it, but its stop
		// is not closed yet: it can still take one more tick.
		publishReleased(t, c, ownerA, db, sqlA)
		c.mu.Lock()
		stop1, done1 := c.stopCh, c.doneCh
		c.sweeping, c.stopCh, c.doneCh = false, nil, nil
		c.mu.Unlock()

		// Generation 2 starts, then the cache empties.
		publishReleased(t, c, ownerB, db, sqlB)
		_, stop2, _ := sweeperState(c)
		require.NotEqual(t, stop1, stop2)
		c.dropOwner(ownerA)
		c.dropOwner(ownerB)

		// Generation 1's late tick sees an empty cache: it exits without
		// detaching generation 2.
		require.True(t, c.sweepTick(stop1))
		sweeping, stop, _ := sweeperState(c)
		require.True(t, sweeping)
		require.Equal(t, stop2, stop)

		close(stop1)
		waitDone(t, done1)
		c.stopSweeper()
		require.Equal(t, 0, tickers.running())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a stop racing an exit and a restart closes no channel twice", func(t *testing.T) {
		for i := 0; i < 50; i++ {
			c, _, tickers := idleCache(t, 8)
			db, mock := stmtMockDB(t)
			mock.ExpectPrepare(sqlA)
			mock.ExpectPrepare(sqlB)
			owner := &Stmt{}
			publishReleased(t, c, owner, db, sqlA)
			gen1 := tickers.latest()
			_, _, done1 := sweeperState(c)

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				c.stopSweeper()
			}()
			go func() {
				defer wg.Done()
				// Empty the cache and let generation 1 exit on its tick,
				// unless the stop above ended it first; then publish again.
				c.dropOwner(owner)
				select {
				case gen1 <- time.Time{}:
				case <-done1:
				}
				<-done1
				stmt, release, err := c.acquire(context.Background(), owner, "k", db.DB, sqlB, prepareOnDB(db, sqlB))
				if err == nil && stmt != nil {
					release()
				}
			}()
			wg.Wait()

			require.LessOrEqual(t, tickers.running(), 1)
			c.stopSweeper()
			require.Equal(t, 0, tickers.running())
			sweeping, stop, done := sweeperState(c)
			require.False(t, sweeping)
			require.Nil(t, stop)
			require.Nil(t, done)
			c.dropOwner(owner)
		}
	})

	t.Run("a cache with the default sweep hook expires and exits on a tick", func(t *testing.T) {
		// Only the clock and the ticker are fakes; onSweep keeps its no-op
		// default, so the exit is awaited through done alone.
		c := testStmtCache(t, 8)
		clock, tickers := newFakeClock(), &fakeTickers{}
		c.now, c.newTicker = clock.now, tickers.newTicker
		db, mock := stmtMockDB(t)
		mock.ExpectPrepare(sqlA).WillBeClosed()

		a := publishReleased(t, c, nil, db, sqlA)
		_, _, done := sweeperState(c)
		clock.at(time.Minute)
		sendTick(t, tickers.latest())
		waitDone(t, done)
		require.True(t, stmtClosed(a))
		require.Equal(t, 0, tickers.running())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("changing the idle values restarts a running sweeper on the new interval", func(t *testing.T) {
		c, clock, tickers := idleCache(t, 8)
		db, mock := stmtMockDB(t)
		mock.ExpectPrepare(sqlA).WillBeClosed()

		// No sweeper yet: only the values change.
		prevTTL, prevEvery := c.setIdleTTL(10*time.Second, 5*time.Second)
		require.Equal(t, stmtIdleTTL, prevTTL)
		require.Equal(t, stmtSweepEvery, prevEvery)
		require.Equal(t, 0, tickers.created())

		// The first publish starts a ticker on the set interval.
		publishReleased(t, c, nil, db, sqlA)
		require.Equal(t, 1, tickers.created())
		require.Equal(t, 5*time.Second, tickers.interval(0))
		_, _, done1 := sweeperState(c)

		// A change while sweeping ends that generation and starts one
		// ticker on the new interval.
		c.setIdleTTL(20*time.Second, 7*time.Second)
		waitDone(t, done1)
		require.Equal(t, 2, tickers.created())
		require.Equal(t, 7*time.Second, tickers.interval(1))
		require.Equal(t, 1, tickers.running())

		// The new TTL applies: A expires at 20 s, not at 10 s.
		clock.at(19 * time.Second)
		tick(t, tickers)
		require.Equal(t, 1, c.liveLen())
		clock.at(20 * time.Second)
		tickExit(t, c, tickers)
		require.Equal(t, 0, c.liveLen())

		// With the cache empty and no sweeper, a change starts nothing.
		c.setIdleTTL(stmtIdleTTL, stmtSweepEvery)
		require.Equal(t, 2, tickers.created())
		require.Equal(t, 0, tickers.running())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}
