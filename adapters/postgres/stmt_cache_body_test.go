package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/requestbudget"
)

// bodyCtx is the context of a request that carries a body: BodyLimit installs
// a charger on every such request, and the adapter reads that as the signal.
func bodyCtx() context.Context {
	return requestbudget.With(context.Background(), &recordingCharger{})
}

// readCalls runs, on ctx, QueryCtx with two texts that differ only in their
// LIMIT literal, QueryCountCtx, the ctx delete and the script runner's ctx
// write, and fails the test on any error.
func readCalls(t *testing.T, adapter *postgres, ctx context.Context) {
	t.Helper()
	require.NoError(t, adapter.QueryCtx(ctx, readLimit1).Err())
	require.NoError(t, adapter.QueryCtx(ctx, readLimit2).Err())
	require.NoError(t, adapter.QueryCountCtx(ctx, readCount).Err())
	require.NoError(t, adapter.DeleteCtx(ctx, readDelete, 1).Err())
	require.NoError(t, adapter.WriteSQLCtx(ctx, scriptWrite, nil).Err())
}

func aggRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[{"a":1}]`))
}

// The statement texts readCalls passes, in order.
const (
	readLimit1  = `SELECT * FROM t LIMIT 1`
	readLimit2  = `SELECT * FROM t LIMIT 2`
	readCount   = `SELECT COUNT(*) FROM t`
	readDelete  = `DELETE FROM t WHERE id=$1`
	scriptWrite = `UPDATE t SET a=1`
)

// expectUncachedCalls expects the calls of readCalls that prepare per call
// with or without a body: the count, the delete and the script write.
func expectUncachedCalls(mock sqlmock.Sqlmock) {
	mock.ExpectPrepare(readCount).WillBeClosed().ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
	mock.ExpectPrepare(readDelete).WillBeClosed().ExpectExec().WithArgs(1).WillReturnResult(sqlmock.NewResult(0, 1))
	expectWrite(mock, scriptWrite).WillReturnResult(sqlmock.NewResult(0, 1))
}

// During a request with a body, reads (and the ctx delete and script write)
// prepare per call, close the statement once read and keep nothing in the
// cache, so body-shaped SQL such as MCP select_table cannot grow it. Without a
// body each read text is cached once and reused.
func TestBodyRequestReadsNotCached(t *testing.T) {
	t.Parallel()

	t.Run("with a body", func(t *testing.T) {
		t.Parallel()
		adapter, mock, _ := withStmtSQLMock(t, true)
		expectRead(mock, readLimit1).WillBeClosed().ExpectQuery().WillReturnRows(aggRows())
		expectRead(mock, readLimit2).WillBeClosed().ExpectQuery().WillReturnRows(aggRows())
		expectUncachedCalls(mock)

		readCalls(t, adapter, bodyCtx())

		require.Zero(t, snapshotLen(adapter), "a body request must leave no cache entry")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("without a body", func(t *testing.T) {
		t.Parallel()
		adapter, mock, _ := withStmtSQLMock(t, true)
		// The bare text is checked and each read prepared once; the repeat
		// reuses both reads and prepares only the calls that are never cached.
		first := expectRead(mock, readLimit1)
		first.ExpectQuery().WillReturnRows(aggRows())
		second := expectRead(mock, readLimit2)
		second.ExpectQuery().WillReturnRows(aggRows())
		expectUncachedCalls(mock)
		first.ExpectQuery().WillReturnRows(aggRows())
		second.ExpectQuery().WillReturnRows(aggRows())
		expectUncachedCalls(mock)

		readCalls(t, adapter, context.Background())
		require.Equal(t, 2, snapshotLen(adapter), "one entry per read text")
		readCalls(t, adapter, context.Background())
		require.Equal(t, 2, snapshotLen(adapter), "the repeat reuses the entries")
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// A body request that runs SQL already cached by a bodiless one prepares its
// own statement and closes only that one: the cached statement stays open
// and serves the next bodiless call.
func TestBodyRequestReadsNotCached_CachedStatementKept(t *testing.T) {
	t.Parallel()

	adapter, mock, _ := withStmtSQLMock(t, true)
	cached := expectRead(mock, readLimit1)
	cached.ExpectQuery().WillReturnRows(aggRows())
	expectRead(mock, readLimit1).WillBeClosed().ExpectQuery().WillReturnRows(aggRows())
	cached.ExpectQuery().WillReturnRows(aggRows())

	require.NoError(t, adapter.QueryCtx(context.Background(), readLimit1).Err())
	require.NoError(t, adapter.QueryCtx(bodyCtx(), readLimit1).Err())
	require.NoError(t, adapter.QueryCtx(context.Background(), readLimit1).Err())

	require.Equal(t, 1, snapshotLen(adapter))
	require.NoError(t, mock.ExpectationsWereMet())
}

// Body-request edge cases: a failed prepare leaves no entry; a failed read
// still closes; the delete RETURNING and exec error paths close.
func TestBodyRequestReadsNotCached_Errors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		description string
		expect      func(mock sqlmock.Sqlmock)
		run         func(a *postgres) error
	}{
		{
			description: "query prepare error leaves no entry",
			expect: func(mock sqlmock.Sqlmock) {
				expectRead(mock, readLimit1).WillReturnError(errors.New("boom"))
			},
			run: func(a *postgres) error { return a.QueryCtx(bodyCtx(), readLimit1).Err() },
		},
		{
			description: "query scan error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				expectRead(mock, readLimit1).WillBeClosed().ExpectQuery().
					WillReturnRows(sqlmock.NewRows([]string{"a", "b"}).AddRow(1, 2))
			},
			run: func(a *postgres) error { return a.QueryCtx(bodyCtx(), readLimit1).Err() },
		},
		{
			description: "count prepare error leaves no entry",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(readCount).WillReturnError(errors.New("boom"))
			},
			run: func(a *postgres) error { return a.QueryCountCtx(bodyCtx(), readCount).Err() },
		},
		{
			description: "count scan error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(readCount).WillBeClosed().ExpectQuery().WillReturnError(errors.New("boom"))
			},
			run: func(a *postgres) error { return a.QueryCountCtx(bodyCtx(), readCount).Err() },
		},
		{
			description: "delete prepare error leaves no entry",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(readDelete).WillReturnError(errors.New("boom"))
			},
			run: func(a *postgres) error { return a.DeleteCtx(bodyCtx(), readDelete, 1).Err() },
		},
		{
			description: "delete exec error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(readDelete).WillBeClosed().ExpectExec().WillReturnError(errors.New("boom"))
			},
			run: func(a *postgres) error { return a.DeleteCtx(bodyCtx(), readDelete, 1).Err() },
		},
		{
			description: "delete RETURNING closes after the rows are read",
			expect: func(mock sqlmock.Sqlmock) {
				expectOwnTx(mock, cappedReturningText(`DELETE FROM t RETURNING *`, 10000), true, nil)
			},
			run: func(a *postgres) error { return a.DeleteCtx(bodyCtx(), `DELETE FROM t RETURNING *`).Err() },
		},
		{
			description: "script write prepare error leaves no entry",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(writeCountSQL(scriptWrite)).WillReturnError(errors.New("no RETURNING clause"))
				mock.ExpectPrepare(scriptWrite).WillReturnError(errors.New("boom"))
			},
			run: func(a *postgres) error { return a.WriteSQLCtx(bodyCtx(), scriptWrite, nil).Err() },
		},
		{
			description: "script write exec error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				expectWrite(mock, scriptWrite).WillReturnError(errors.New("boom"))
			},
			run: func(a *postgres) error { return a.WriteSQLCtx(bodyCtx(), scriptWrite, nil).Err() },
		},
		{
			description: "script write rows-affected error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				expectWrite(mock, scriptWrite).
					WillReturnResult(sqlmock.NewErrorResult(errors.New("boom")))
			},
			run: func(a *postgres) error { return a.WriteSQLCtx(bodyCtx(), scriptWrite, nil).Err() },
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			adapter, mock, _ := withStmtSQLMock(t, true)
			tc.expect(mock)

			require.Error(t, tc.run(adapter))

			require.Zero(t, snapshotLen(adapter))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// A body request inside a request transaction prepares on the transaction,
// as before, and caches nothing.
func TestBodyRequestReadsNotCached_RequestTx(t *testing.T) {
	t.Parallel()

	adapter, mock, _ := withStmtSQLMock(t, true)
	ctx := pctx.WithRequestSettings(bodyCtx(), pctx.RequestSettings{"request.jwt.claim.sub": "u1"})
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config($1, $2, true)`).WillReturnResult(sqlmock.NewResult(0, 0))
	expectRead(mock, readLimit1).WillBeClosed().ExpectQuery().WillReturnRows(aggRows())
	mock.ExpectCommit()

	require.NoError(t, adapter.QueryCtx(ctx, readLimit1).Err())

	require.Zero(t, snapshotLen(adapter))
	require.NoError(t, mock.ExpectationsWereMet())
}

// bodyInsertText is the statement fullInsert prepares for an INSERT on table t.
func bodyInsertText(insert string) string {
	return cappedInsertText(insert, "t", 10000)
}

// cachedWriteKeys lists every cached statement whose text is an INSERT or an
// UPDATE: body-derived SQL that must never be kept past the request.
func cachedWriteKeys(adapter *postgres) []string {
	var keys []string
	for _, byText := range adapter.GetStmt().PrepareMap {
		for sql := range byText {
			upper := strings.ToUpper(sql)
			if strings.Contains(upper, "INSERT") || strings.Contains(upper, "UPDATE") {
				keys = append(keys, sql)
			}
		}
	}
	return keys
}

// With pg.cache on, insert, batch-values and update statements are shaped by
// the request body, so each one is prepared for the request, closed after its
// result is read and never stored. Reads keep the cache.
func TestBodyDerivedSQLNotCached(t *testing.T) {
	t.Parallel()

	adapter, mock, _ := withStmtSQLMock(t, true)
	ctx := context.Background()

	insertAB := `INSERT INTO "public"."t"("a","b") VALUES($1,$2)`
	insertBA := `INSERT INTO "public"."t"("b","a") VALUES($1,$2)`
	batch2 := `INSERT INTO "public"."t"("a") VALUES($1),($2)`
	batch3 := `INSERT INTO "public"."t"("a") VALUES($1),($2),($3)`
	updateA := `UPDATE "public"."t" SET "a"=$1 WHERE "id"=$2`
	updateB := `UPDATE "public"."t" SET "b"=$1 WHERE "id"=$2 RETURNING *`

	// Two inserts whose column order differs are two statement texts. Each
	// write with an answer runs in its own adapter-owned transaction.
	mock.ExpectBegin()
	mock.ExpectPrepare(bodyInsertText(insertAB)).WillBeClosed().
		ExpectQuery().WithArgs(1, 2).WillReturnRows(insertRows(`{"a":1,"b":2}`))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectPrepare(bodyInsertText(insertBA)).WillBeClosed().
		ExpectQuery().WithArgs(2, 1).WillReturnRows(insertRows(`{"a":1,"b":2}`))
	mock.ExpectCommit()
	// The batch text grows with the record count.
	mock.ExpectBegin()
	mock.ExpectPrepare(bodyInsertText(batch2)).WillBeClosed().
		ExpectQuery().WithArgs(1, 2).WillReturnRows(insertRows(`{"a":1}`, `{"a":2}`))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectPrepare(bodyInsertText(batch3)).WillBeClosed().
		ExpectQuery().WithArgs(1, 2, 3).WillReturnRows(insertRows(`{"a":1}`, `{"a":2}`, `{"a":3}`))
	mock.ExpectCommit()
	// The context-free batch path behaves the same.
	mock.ExpectBegin()
	mock.ExpectPrepare(bodyInsertText(batch2)).WillBeClosed().
		ExpectQuery().WithArgs(4, 5).WillReturnRows(insertRows(`{"a":4}`, `{"a":5}`))
	mock.ExpectCommit()
	// An update without RETURNING executes; one with RETURNING queries, in a
	// transaction.
	mock.ExpectPrepare(updateA).WillBeClosed().
		ExpectExec().WithArgs(1, 7).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectBegin()
	mock.ExpectPrepare(cappedReturningText(updateB, 10000)).WillBeClosed().
		ExpectQuery().WithArgs(2, 7).WillReturnRows(sqlmock.NewRows([]string{"n", "id", "b"}).AddRow(1, 7, 2))
	mock.ExpectCommit()
	// The same read twice is prepared once and served from the cache.
	selectPrep := expectRead(mock, "SELECT 1")
	selectPrep.ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))
	selectPrep.ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))

	sc := adapter.InsertCtx(ctx, insertAB, 1, 2)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"a":1,"b":2}`, string(sc.Bytes()))
	sc = adapter.InsertCtx(ctx, insertBA, 2, 1)
	require.NoError(t, sc.Err())

	sc = adapter.BatchInsertValuesCtx(ctx, batch2, 1, 2)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"a":1},{"a":2}]`, string(sc.Bytes()))
	sc = adapter.BatchInsertValuesCtx(ctx, batch3, 1, 2, 3)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"a":1},{"a":2},{"a":3}]`, string(sc.Bytes()))
	sc = adapter.BatchInsertValues(batch2, 4, 5)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"a":4},{"a":5}]`, string(sc.Bytes()))

	sc = adapter.UpdateCtx(ctx, updateA, 1, 7)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
	sc = adapter.UpdateCtx(ctx, updateB, 2, 7)
	require.NoError(t, sc.Err())

	sc = adapter.Query("SELECT 1")
	require.NoError(t, sc.Err())
	sc = adapter.Query("SELECT 1")
	require.NoError(t, sc.Err())

	require.Empty(t, cachedWriteKeys(adapter), "write statements must not be cached")
	require.Equal(t, 1, snapshotLen(adapter), "only the read is cached")
	require.NoError(t, mock.ExpectationsWereMet())
}

// A failed prepare of a write statement leaves nothing in the cache.
func TestBodyDerivedSQLNotCached_PrepareError(t *testing.T) {
	t.Parallel()

	adapter, mock, _ := withStmtSQLMock(t, true)
	ctx := context.Background()
	insert := `INSERT INTO "public"."t"("a") VALUES($1)`
	update := `UPDATE "public"."t" SET "a"=$1`
	batch := `INSERT INTO "public"."t"("a") VALUES($1),($2)`

	// The insert and both batches roll back their adapter-owned transaction.
	mock.ExpectBegin()
	mock.ExpectPrepare(bodyInsertText(insert)).WillReturnError(errors.New("prepare insert"))
	mock.ExpectRollback()
	mock.ExpectPrepare(update).WillReturnError(errors.New("prepare update"))
	mock.ExpectBegin()
	mock.ExpectPrepare(bodyInsertText(batch)).WillReturnError(errors.New("prepare batch"))
	mock.ExpectRollback()
	mock.ExpectBegin()
	mock.ExpectPrepare(bodyInsertText(batch)).WillReturnError(errors.New("prepare batch ctx"))
	mock.ExpectRollback()

	require.EqualError(t, adapter.InsertCtx(ctx, insert, 1).Err(), "prepare insert")
	require.EqualError(t, adapter.UpdateCtx(ctx, update, 1).Err(), "prepare update")
	require.EqualError(t, adapter.BatchInsertValues(batch, 1, 2).Err(), "prepare batch")
	require.EqualError(t, adapter.BatchInsertValuesCtx(ctx, batch, 1, 2).Err(), "prepare batch ctx")

	require.Zero(t, snapshotLen(adapter))
	require.NoError(t, mock.ExpectationsWereMet())
}

// A write that fails after its prepare still closes the statement, on every
// error path, and caches nothing.
func TestBodyDerivedSQLNotCached_ClosedOnError(t *testing.T) {
	t.Parallel()

	insert := `INSERT INTO "public"."t"("a") VALUES($1)`
	batch := `INSERT INTO "public"."t"("a") VALUES($1),($2)`
	update := `UPDATE "public"."t" SET "a"=$1`
	updateReturning := `UPDATE "public"."t" SET "a"=$1 RETURNING *`

	cases := []struct {
		description string
		expect      func(mock sqlmock.Sqlmock)
		run         func(adapter *postgres) error
	}{
		{
			description: "insert query error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectPrepare(bodyInsertText(insert)).WillBeClosed().
					ExpectQuery().WillReturnError(errors.New("boom"))
				mock.ExpectRollback()
			},
			run: func(a *postgres) error { return a.InsertCtx(context.Background(), insert, 1).Err() },
		},
		{
			description: "batch query error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectPrepare(bodyInsertText(batch)).WillBeClosed().
					ExpectQuery().WillReturnError(errors.New("boom"))
				mock.ExpectRollback()
			},
			run: func(a *postgres) error { return a.BatchInsertValuesCtx(context.Background(), batch, 1, 2).Err() },
		},
		{
			description: "context-free batch query error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectPrepare(bodyInsertText(batch)).WillBeClosed().
					ExpectQuery().WillReturnError(errors.New("boom"))
				mock.ExpectRollback()
			},
			run: func(a *postgres) error { return a.BatchInsertValues(batch, 1, 2).Err() },
		},
		{
			description: "batch scan error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectPrepare(bodyInsertText(batch)).WillBeClosed().
					ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c"}).AddRow(1, 2, 3))
				mock.ExpectRollback()
			},
			run: func(a *postgres) error { return a.BatchInsertValuesCtx(context.Background(), batch, 1, 2).Err() },
		},
		{
			description: "context-free batch scan error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectPrepare(bodyInsertText(batch)).WillBeClosed().
					ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c"}).AddRow(1, 2, 3))
				mock.ExpectRollback()
			},
			run: func(a *postgres) error { return a.BatchInsertValues(batch, 1, 2).Err() },
		},
		{
			description: "update exec error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(update).WillBeClosed().
					ExpectExec().WillReturnError(errors.New("boom"))
			},
			run: func(a *postgres) error { return a.UpdateCtx(context.Background(), update, 1).Err() },
		},
		{
			description: "update rows-affected error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(update).WillBeClosed().
					ExpectExec().WillReturnResult(sqlmock.NewErrorResult(errors.New("boom")))
			},
			run: func(a *postgres) error { return a.UpdateCtx(context.Background(), update, 1).Err() },
		},
		{
			description: "update RETURNING query error closes the statement",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectPrepare(cappedReturningText(updateReturning, 10000)).WillBeClosed().
					ExpectQuery().WillReturnError(errors.New("boom"))
				mock.ExpectRollback()
			},
			run: func(a *postgres) error { return a.UpdateCtx(context.Background(), updateReturning, 1).Err() },
		},
	}

	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			adapter, mock, _ := withStmtSQLMock(t, true)
			tc.expect(mock)

			require.Error(t, tc.run(adapter))

			require.Zero(t, snapshotLen(adapter))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// With pg.cache off the only change is that write statements are closed.
func TestBodyDerivedSQLNotCached_CacheOff(t *testing.T) {
	t.Parallel()

	adapter, mock, _ := withStmtSQLMock(t, false)
	require.False(t, adapter.getStmts().pgCache)
	insert := `INSERT INTO "public"."t"("a") VALUES($1)`
	update := `UPDATE "public"."t" SET "a"=$1`

	mock.ExpectBegin()
	mock.ExpectPrepare(bodyInsertText(insert)).WillBeClosed().
		ExpectQuery().WithArgs(1).WillReturnRows(insertRows(`{"a":1}`))
	mock.ExpectCommit()
	mock.ExpectPrepare(update).WillBeClosed().
		ExpectExec().WithArgs(2).WillReturnResult(sqlmock.NewResult(0, 3))

	sc := adapter.Insert(insert, 1)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"a":1}`, string(sc.Bytes()))
	sc = adapter.Update(update, 2)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":3}`, string(sc.Bytes()))

	require.Zero(t, snapshotLen(adapter))
	require.NoError(t, mock.ExpectationsWereMet())
}

// Inside a request transaction the statements are prepared on the transaction,
// as before, are still closed, and the cache stays empty.
func TestBodyDerivedSQLNotCached_RequestTx(t *testing.T) {
	t.Parallel()

	adapter, mock, _ := withStmtSQLMock(t, true)
	ctx := pctx.WithRequestSettings(context.Background(), pctx.RequestSettings{"request.jwt.claim.sub": "u1"})
	insert := `INSERT INTO "public"."t"("a") VALUES($1)`
	update := `UPDATE "public"."t" SET "a"=$1`

	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config($1, $2, true)`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectPrepare(bodyInsertText(insert)).WillBeClosed().
		ExpectQuery().WithArgs(1).WillReturnRows(insertRows(`{"a":1}`))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config($1, $2, true)`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectPrepare(update).WillBeClosed().
		ExpectExec().WithArgs(2).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	require.NoError(t, adapter.InsertCtx(ctx, insert, 1).Err())
	require.NoError(t, adapter.UpdateCtx(ctx, update, 2).Err())

	require.Zero(t, snapshotLen(adapter))
	require.NoError(t, mock.ExpectationsWereMet())
}

// A statement that fails to close after the write succeeded does not fail the
// write: the row is stored, so the error is only logged. A transaction
// statement reports its driver close error, so the request-tx path shows it.
func TestBodyDerivedSQLNotCached_CloseErrorIsLogged(t *testing.T) {
	t.Parallel()

	adapter, mock, _ := withStmtSQLMock(t, true)
	ctx := pctx.WithRequestSettings(context.Background(), pctx.RequestSettings{"request.jwt.claim.sub": "u1"})
	insert := `INSERT INTO "public"."t"("a") VALUES($1)`

	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config($1, $2, true)`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectPrepare(bodyInsertText(insert)).WillReturnCloseError(errors.New("close failed")).WillBeClosed().
		ExpectQuery().WithArgs(1).WillReturnRows(insertRows(`{"a":1}`))
	mock.ExpectCommit()

	sc := adapter.InsertCtx(ctx, insert, 1)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"a":1}`, string(sc.Bytes()))

	require.Zero(t, snapshotLen(adapter))
	require.NoError(t, mock.ExpectationsWereMet())
}
