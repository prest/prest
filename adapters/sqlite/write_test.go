package sqlite

import (
	"context"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ncruces/go-sqlite3"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/requestbudget"
)

const (
	insertItem = `INSERT INTO "main"."items"("name") VALUES(?)`
	updateItem = `UPDATE "main"."items" SET "name"=? WHERE "id" = ?`
	deleteItem = `DELETE FROM "main"."items" WHERE "id" = ?`

	insertReturning = insertItem + ` RETURNING *`
)

func itemRows(names ...string) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"name"})
	for _, name := range names {
		rows.AddRow(name)
	}
	return rows
}

func requireIntegrity(t *testing.T, err error, kind dberr.IntegrityKind) {
	t.Helper()
	var integrity *dberr.IntegrityError
	require.ErrorAs(t, err, &integrity)
	require.Equal(t, kind, integrity.Kind)
}

func TestInsert(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectPrepare(insertReturning).WillBeClosed().ExpectQuery().WithArgs("ada").WillReturnRows(itemRows("ada"))
	mock.ExpectCommit()
	sc := a.Insert(insertItem, "ada")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"name":"ada"}`, string(sc.Bytes()))
}

func TestInsert_FailureRollsBack(t *testing.T) {
	tests := map[string]struct {
		expect func(sqlmock.Sqlmock)
		check  func(*testing.T, error)
	}{
		"a constraint found while stepping": {
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(insertReturning).ExpectQuery().WillReturnRows(itemRows("ada").RowError(0, sqlite3.CONSTRAINT_UNIQUE))
				m.ExpectRollback()
			},
			check: func(t *testing.T, err error) { requireIntegrity(t, err, dberr.IntegrityUnique) },
		},
		"a constraint found while closing": {
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(insertReturning).ExpectQuery().WillReturnRows(itemRows("ada").CloseError(sqlite3.CONSTRAINT_CHECK))
				m.ExpectRollback()
			},
			check: func(t *testing.T, err error) { requireIntegrity(t, err, dberr.IntegrityCheck) },
		},
		"a deferred constraint found at commit": {
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(insertReturning).ExpectQuery().WillReturnRows(itemRows("ada"))
				m.ExpectCommit().WillReturnError(sqlite3.CONSTRAINT_FOREIGNKEY)
			},
			check: func(t *testing.T, err error) { requireIntegrity(t, err, dberr.IntegrityForeignKey) },
		},
		"a statement that does not prepare": {
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(insertReturning).WillReturnError(sqlite3.FULL)
				m.ExpectRollback()
			},
			check: func(t *testing.T, err error) { require.ErrorIs(t, err, dberr.ErrUnavailable) },
		},
		"a statement that does not start": {
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(insertReturning).ExpectQuery().WillReturnError(sqlite3.NOMEM)
				m.ExpectRollback()
			},
			check: func(t *testing.T, err error) { require.ErrorIs(t, err, dberr.ErrUnavailable) },
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			a, mock := withMock(t)
			mock.ExpectBegin()
			tc.expect(mock)
			sc := a.Insert(insertItem, "ada")
			require.Empty(t, sc.Bytes())
			tc.check(t, sc.Err())
		})
	}
}

func TestWrite_LockedDatabase(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin().WillReturnError(sqlite3.BUSY)
	require.ErrorIs(t, a.Delete(deleteItem, 1).Err(), dberr.ErrUnavailable)
}

func TestCallerTransactionIsLeftOpen(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectPrepare(insertReturning).ExpectQuery().WithArgs("ada").WillReturnRows(itemRows("ada"))
	mock.ExpectPrepare(updateItem).ExpectExec().WithArgs("bob", 1).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectPrepare(deleteItem).ExpectExec().WithArgs(1).WillReturnError(sqlite3.CONSTRAINT_FOREIGNKEY)
	mock.ExpectCommit()

	tx, err := a.GetTransaction()
	require.NoError(t, err)
	sc := a.InsertWithTransaction(tx, insertItem, "ada")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"name":"ada"}`, string(sc.Bytes()))
	sc = a.UpdateWithTransaction(tx, updateItem, "bob", 1)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":2}`, string(sc.Bytes()))
	requireIntegrity(t, a.DeleteWithTransaction(tx, deleteItem, 1).Err(), dberr.IntegrityForeignKey)
	require.NoError(t, tx.Commit())
}

type changeRow struct {
	name  string
	query string
	args  []any
	run   func(*Adapter, context.Context, string, ...any) adapters.Scanner
}

func changes() []changeRow {
	return []changeRow{
		{"update", updateItem, []any{"bob", int64(1)}, (*Adapter).UpdateCtx},
		{"delete", deleteItem, []any{int64(1)}, (*Adapter).DeleteCtx},
	}
}

func TestChange_RowsAffected(t *testing.T) {
	for _, tc := range changes() {
		t.Run(tc.name, func(t *testing.T) {
			a, mock := withMock(t)
			mock.ExpectBegin()
			mock.ExpectPrepare(tc.query).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 4))
			mock.ExpectCommit()
			sc := tc.run(a, context.Background(), tc.query, tc.args...)
			require.NoError(t, sc.Err())
			require.JSONEq(t, `{"rows_affected":4}`, string(sc.Bytes()))
		})
	}
}

func TestChange_Returning(t *testing.T) {
	for _, tc := range changes() {
		query := tc.query + ` RETURNING "name"`
		t.Run(tc.name+" returns the array at the cap", func(t *testing.T) {
			a, mock := withMock(t)
			a.cfg.HTTPMaxRows = 2
			mock.ExpectBegin()
			mock.ExpectPrepare(query).ExpectQuery().WillReturnRows(itemRows("a", "b"))
			mock.ExpectCommit()
			sc := tc.run(a, context.Background(), query, tc.args...)
			require.NoError(t, sc.Err())
			require.JSONEq(t, `[{"name":"a"},{"name":"b"}]`, string(sc.Bytes()))
		})
		t.Run(tc.name+" with no match returns an empty array", func(t *testing.T) {
			a, mock := withMock(t)
			mock.ExpectBegin()
			mock.ExpectPrepare(query).ExpectQuery().WillReturnRows(itemRows())
			mock.ExpectCommit()
			sc := tc.run(a, context.Background(), query, tc.args...)
			require.NoError(t, sc.Err())
			require.Equal(t, `[]`, string(sc.Bytes()))
		})
		t.Run(tc.name+" over the cap rolls back", func(t *testing.T) {
			a, mock := withMock(t)
			a.cfg.HTTPMaxRows = 2
			mock.ExpectBegin()
			mock.ExpectPrepare(query).ExpectQuery().WillReturnRows(itemRows("a", "b", "c"))
			mock.ExpectRollback()
			sc := tc.run(a, context.Background(), query, tc.args...)
			require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
			require.Empty(t, sc.Bytes())
		})
	}
}

const (
	batchHead = `INSERT INTO "main"."items"("a","b") VALUES`
	rowBoth   = `INSERT INTO "main"."items"("a","b") VALUES(?,?) RETURNING *`
	rowOnlyA  = `INSERT INTO "main"."items"("a") VALUES(?) RETURNING *`
	rowNone   = `INSERT INTO "main"."items" DEFAULT VALUES RETURNING *`
)

var missing = batchvalues.DefaultValue{}

func mixedBatch() (string, []any) {
	return batchHead + `(?,?),(?,?),(?,DEFAULT),(DEFAULT,DEFAULT)`,
		[]any{int64(1), "x", int64(2), "y", int64(3), missing, missing, missing}
}

func abRows(a, b any) *sqlmock.Rows { return sqlmock.NewRows([]string{"a", "b"}).AddRow(a, b) }

func TestBatch_OneStatementPerRunOfEqualKeys(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectExec(`PRAGMA defer_foreign_keys=on`).WillReturnResult(sqlmock.NewResult(0, 0))
	both := mock.ExpectPrepare(rowBoth).WillBeClosed()
	both.ExpectQuery().WithArgs(1, "x").WillReturnRows(abRows(1, "x"))
	both.ExpectQuery().WithArgs(2, "y").WillReturnRows(abRows(2, "y"))
	mock.ExpectPrepare(rowOnlyA).WillBeClosed().ExpectQuery().WithArgs(3).WillReturnRows(abRows(3, "dflt"))
	mock.ExpectPrepare(rowNone).WillBeClosed().ExpectQuery().WithoutArgs().WillReturnRows(abRows(9, "dflt"))
	mock.ExpectCommit()

	query, params := mixedBatch()
	sc := a.BatchInsertValues(query, params...)

	require.NoError(t, sc.Err())
	require.Equal(t, `[{"a":1,"b":"x"},{"a":2,"b":"y"},{"a":3,"b":"dflt"},{"a":9,"b":"dflt"}]`, string(sc.Bytes()))
}

func TestBatch_FailureAtTheThirdRecordRollsBack(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectExec(`PRAGMA defer_foreign_keys=on`).WillReturnResult(sqlmock.NewResult(0, 0))
	both := mock.ExpectPrepare(rowBoth)
	both.ExpectQuery().WillReturnRows(abRows(1, "x"))
	both.ExpectQuery().WillReturnRows(abRows(2, "y"))
	mock.ExpectPrepare(rowOnlyA).ExpectQuery().WillReturnRows(abRows(3, "z").RowError(0, sqlite3.CONSTRAINT_NOTNULL))
	mock.ExpectRollback()
	query, params := mixedBatch()
	sc := a.BatchInsertValues(query, params...)
	requireIntegrity(t, sc.Err(), dberr.IntegrityNotNull)
	require.Empty(t, sc.Bytes())
}

func TestBatch_DeferFailureRollsBack(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectExec(`PRAGMA defer_foreign_keys=on`).WillReturnError(sqlite3.IOERR)
	mock.ExpectRollback()
	query, params := mixedBatch()
	require.ErrorIs(t, a.BatchInsertValues(query, params...).Err(), dberr.ErrUnavailable)
}

// A batch of empty objects has no columns, so only the placeholders tell how
// many records it holds. The column named like the VALUES keyword checks that
// the count starts at the last one.
func TestBatch_CountsRecordsFromThePlaceholders(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectExec(`PRAGMA defer_foreign_keys=on`).WillReturnResult(sqlmock.NewResult(0, 0))
	none := mock.ExpectPrepare(rowNone)
	none.ExpectQuery().WillReturnRows(abRows(1, "d"))
	none.ExpectQuery().WillReturnRows(abRows(2, "d"))
	mock.ExpectCommit()
	sc := a.BatchInsertValues(`INSERT INTO "main"."items"() VALUES(),()`)
	require.NoError(t, sc.Err())
	require.Equal(t, `[{"a":1,"b":"d"},{"a":2,"b":"d"}]`, string(sc.Bytes()))

	odd := `INSERT INTO "main"."items"(" VALUES((") VALUES`
	mock.ExpectBegin()
	mock.ExpectExec(`PRAGMA defer_foreign_keys=on`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectPrepare(odd + `(?) RETURNING *`).ExpectQuery().WithArgs(1).WillReturnRows(abRows(1, "d"))
	mock.ExpectCommit()
	require.NoError(t, a.BatchInsertValues(odd+`(?)`, int64(1)).Err())
}

func TestBatch_RefusedBeforeAnyStatement(t *testing.T) {
	a, _ := withMock(t)
	require.ErrorIs(t, a.BatchInsertValues(batchHead+`(?,?),(?,?)`, 1, 2, 3).Err(), errBatchShape)
	require.Error(t, a.BatchInsertValues(`UPDATE t SET a=1`).Err())
	require.ErrorIs(t, a.BatchInsertCopy("shop", "main", "items", []string{`"a"`, `"b"`}, 1, 2, 3).Err(), errBatchShape)
	require.ErrorIs(t, a.BatchInsertCopy("shop", "main", "items", nil).Err(), errNoBatchColumns)
	require.ErrorIs(t, a.BatchInsertCopy("shop", "main", "items", []string{""}).Err(), errNoBatchColumns)
	require.Error(t, a.BatchInsertCopy("shop", "main", "items", []string{`a; DROP TABLE items`}, 1).Err())
}

func TestBatchCopy_RunsTheSameStatements(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectExec(`PRAGMA defer_foreign_keys=on`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectPrepare(rowBoth).ExpectQuery().WithArgs(1, "x").WillReturnRows(abRows(1, "x"))
	mock.ExpectPrepare(rowOnlyA).ExpectQuery().WithArgs(2).WillReturnRows(abRows(2, "d"))
	mock.ExpectCommit()
	sc := a.BatchInsertCopy("shop", "main", "items", []string{`"a"`, `"b"`}, int64(1), "x", int64(2), missing)
	require.NoError(t, sc.Err())
	require.Equal(t, `[{"a":1,"b":"x"},{"a":2,"b":"d"}]`, string(sc.Bytes()))
}

func TestWrite_RefusedChargeRollsBack(t *testing.T) {
	batch := batchHead + `(?,?),(?,?)`
	tests := map[string]struct {
		allowed int
		expect  func(sqlmock.Sqlmock)
		run     func(*Adapter, context.Context) adapters.Scanner
	}{
		"insert send": {
			run: func(a *Adapter, ctx context.Context) adapters.Scanner { return a.InsertCtx(ctx, insertItem, "ada") },
		},
		"update send": {
			run: func(a *Adapter, ctx context.Context) adapters.Scanner { return a.UpdateCtx(ctx, updateItem, "b", 1) },
		},
		"insert read-back": {
			allowed: 1,
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(insertReturning).ExpectQuery().WillReturnRows(itemRows("ada"))
			},
			run: func(a *Adapter, ctx context.Context) adapters.Scanner { return a.InsertCtx(ctx, insertItem, "ada") },
		},
		"delete read-back": {
			allowed: 1,
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(deleteItem + ` RETURNING *`).ExpectQuery().WillReturnRows(itemRows("ada"))
			},
			run: func(a *Adapter, ctx context.Context) adapters.Scanner {
				return a.DeleteCtx(ctx, deleteItem+` RETURNING *`, 1)
			},
		},
		"batch send": {
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectExec(`PRAGMA defer_foreign_keys=on`).WillReturnResult(sqlmock.NewResult(0, 0))
			},
			run: func(a *Adapter, ctx context.Context) adapters.Scanner {
				return a.BatchInsertValuesCtx(ctx, batch, 1, "x", 2, "y")
			},
		},
		"batch read-back of the first record": {
			allowed: 1,
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectExec(`PRAGMA defer_foreign_keys=on`).WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectPrepare(rowBoth).ExpectQuery().WillReturnRows(abRows(1, "x"))
			},
			run: func(a *Adapter, ctx context.Context) adapters.Scanner {
				return a.BatchInsertValuesCtx(ctx, batch, 1, "x", 2, "y")
			},
		},
		// send, scan and row are charged for record one.
		"batch send of the second record": {
			allowed: 3,
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectExec(`PRAGMA defer_foreign_keys=on`).WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectPrepare(rowBoth).ExpectQuery().WillReturnRows(abRows(1, "x"))
			},
			run: func(a *Adapter, ctx context.Context) adapters.Scanner {
				return a.BatchInsertValuesCtx(ctx, batch, 1, "x", 2, "y")
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			a, mock := withMock(t)
			mock.ExpectBegin()
			if tc.expect != nil {
				tc.expect(mock)
			}
			mock.ExpectRollback()
			ctx := requestbudget.With(context.Background(), &refuseAfter{left: tc.allowed})
			sc := tc.run(a, ctx)
			require.ErrorIs(t, sc.Err(), requestbudget.ErrExhausted)
			require.Empty(t, sc.Bytes())
		})
	}
}

const (
	script     = `UPDATE "main"."items" SET "name"=? WHERE 1`
	totalQuery = `SELECT total_changes()`
	resetQuery = `PRAGMA query_only=off`
)

func expectTotal(mock sqlmock.Sqlmock, n int) {
	mock.ExpectQuery(totalQuery).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(n))
}

func expectReset(mock sqlmock.Sqlmock) {
	mock.ExpectExec(resetQuery).WillReturnResult(sqlmock.NewResult(0, 0))
}

func TestScript_RowsAffected(t *testing.T) {
	tests := map[string]struct {
		before, after int
		body          string
	}{
		"rows changed":                        {before: 5, after: 8, body: `{"rows_affected":3}`},
		"a stale count is not reported":       {before: 5, after: 5, body: `{"rows_affected":0}`},
		"the first change after an open pool": {before: 0, after: 1, body: `{"rows_affected":3}`},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			a, mock := withMock(t)
			mock.ExpectBegin()
			expectTotal(mock, tc.before)
			mock.ExpectPrepare(script).WillBeClosed().ExpectExec().WithArgs("x").WillReturnResult(sqlmock.NewResult(0, 3))
			expectTotal(mock, tc.after)
			mock.ExpectCommit()
			expectReset(mock)
			sc := a.execScript(context.Background(), script, []any{"x"})
			require.NoError(t, sc.Err())
			require.JSONEq(t, tc.body, string(sc.Bytes()))
		})
	}
}

func TestScript_EveryFailureRollsBackAndResets(t *testing.T) {
	tests := map[string]func(sqlmock.Sqlmock){
		"begin": func(m sqlmock.Sqlmock) { m.ExpectBegin().WillReturnError(sqlite3.BUSY) },
		"count before": func(m sqlmock.Sqlmock) {
			m.ExpectBegin()
			m.ExpectQuery(totalQuery).WillReturnError(sqlite3.BUSY)
			m.ExpectRollback()
		},
		"statement": func(m sqlmock.Sqlmock) {
			m.ExpectBegin()
			expectTotal(m, 1)
			m.ExpectPrepare(script).ExpectExec().WillReturnError(sqlite3.BUSY)
			m.ExpectRollback()
		},
		"count after": func(m sqlmock.Sqlmock) {
			m.ExpectBegin()
			expectTotal(m, 1)
			m.ExpectPrepare(script).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectQuery(totalQuery).WillReturnError(sqlite3.BUSY)
			m.ExpectRollback()
		},
		"commit": func(m sqlmock.Sqlmock) {
			m.ExpectBegin()
			expectTotal(m, 1)
			m.ExpectPrepare(script).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 1))
			expectTotal(m, 2)
			m.ExpectCommit().WillReturnError(sqlite3.BUSY)
		},
	}
	for name, expect := range tests {
		t.Run(name, func(t *testing.T) {
			a, mock := withMock(t)
			expect(mock)
			expectReset(mock)
			sc := a.execScript(context.Background(), script, []any{"x"})
			require.ErrorIs(t, sc.Err(), dberr.ErrUnavailable)
			require.Empty(t, sc.Bytes())
		})
	}
}

func TestScript_FailedResetDiscardsTheConnection(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin()
	expectTotal(mock, 1)
	mock.ExpectPrepare(script).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 1))
	expectTotal(mock, 2)
	mock.ExpectCommit()
	mock.ExpectExec(resetQuery).WillReturnError(sqlite3.IOERR)
	mock.ExpectClose()
	sc := a.execScript(context.Background(), script, []any{"x"})
	require.NoError(t, sc.Err(), "the write is committed")
	db, err := a.DB()
	require.NoError(t, err)
	require.Zero(t, db.Stats().OpenConnections)
}

func TestScript_CancelledRequestStillResets(t *testing.T) {
	t.Parallel()
	a, rec := withRecorder(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec.onExec = func(query string) {
		if query == script {
			cancel()
		}
	}
	require.ErrorIs(t, a.execScript(ctx, script, []any{"x"}).Err(), context.Canceled)
	events := rec.seen()
	require.Contains(t, events, "exec "+resetQuery)
	require.Contains(t, events, "rollback")
	require.False(t, slices.Contains(events, "commit"))

	db, err := a.DB()
	require.NoError(t, err)
	require.Zero(t, db.Stats().InUse)
}

func TestScript_NoConnection(t *testing.T) {
	a, _ := withMock(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, a.execScript(ctx, script, nil).Err(), context.Canceled)
}
