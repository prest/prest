package postgres

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// describeCatalogSQL is the catalog read of the describe step; the statement
// name is always bound, never spliced into the text. The view is qualified
// with pg_catalog, so a session search_path cannot shadow it.
const describeCatalogSQL = "SELECT result_types FROM pg_catalog.pg_prepared_statements WHERE name = $1"

// deallocateSameName is a sentinel expectation: the recorder matches it only
// against `DEALLOCATE <name>` where <name> is the one the PREPARE used.
const deallocateSameName = "DEALLOCATE <same name as the PREPARE>"

var describeNameRe = regexp.MustCompile(`^PREPARE (prest_describe_[0-9a-f]{16}) AS `)

// describeRecorder is a sqlmock query matcher that remembers the statement name
// of the describe PREPARE, so a test can prove that the catalog read binds that
// name and that the DEALLOCATE releases that same statement.
type describeRecorder struct {
	mu   sync.Mutex
	name string
}

func (r *describeRecorder) Match(expected, actual string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if expected == deallocateSameName {
		if r.name == "" || actual != "DEALLOCATE "+r.name {
			return fmt.Errorf("want DEALLOCATE of %q, got %q", r.name, actual)
		}
		return nil
	}
	if err := sqlmock.QueryMatcherRegexp.Match(expected, actual); err != nil {
		return err
	}
	if m := describeNameRe.FindStringSubmatch(actual); m != nil {
		r.name = m[1]
	}
	return nil
}

// recordedName matches a bound value equal to the recorded statement name.
type recordedName struct{ r *describeRecorder }

func (a recordedName) Match(v driver.Value) bool {
	a.r.mu.Lock()
	defer a.r.mu.Unlock()
	return a.r.name != "" && v == a.r.name
}

// withDescribeMock is withSQLMock with the recording matcher.
func withDescribeMock(t *testing.T) (*postgres, sqlmock.Sqlmock, *describeRecorder) {
	t.Helper()
	rec := &describeRecorder{}
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(rec))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	pg := New(defaultTestConf()).(*postgres)
	pg.conn.SetDatabase(defaultMockDB)
	pg.conn.InjectDBForTest(pg.conn.GetURI(defaultMockDB), sqlx.NewDb(db, "sqlmock"))
	t.Cleanup(func() { pg.conn.ResetPoolForTest() })
	pg.ClearStmt()
	t.Cleanup(pg.ClearStmt)
	return pg, mock, rec
}

// wantDescribe matches the describe PREPARE of script under any generated name.
func wantDescribe(script string) string {
	return `^PREPARE prest_describe_[0-9a-f]{16} AS ` + regexp.QuoteMeta(script) + `$`
}

func resultTypes(v any) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"result_types"}).AddRow(v)
}

// expectDescribed expects the whole describe step for script: the PREPARE, the
// catalog read answering types (nil for a statement without a result) and the
// DEALLOCATE.
func expectDescribed(mock sqlmock.Sqlmock, script string, types any) {
	mock.ExpectPrepare(wantDescribe(script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(sqlmock.AnyArg()).WillReturnRows(resultTypes(types))
	mock.ExpectExec(`^DEALLOCATE prest_describe_[0-9a-f]{16}$`).WillReturnResult(sqlmock.NewResult(0, 0))
}

// TestWriteFallbackRefusesRowReturning: a statement the count wrap cannot nest,
// but which PostgreSQL describes as returning rows (here a RETURNING on a table
// with a rule), is refused before it runs. The describe step prepares it under
// a fresh name, reads result_types with the name bound, and deallocates it.
// No Exec of the script is expected, and the error carries no SQL.
func TestWriteFallbackRefusesRowReturning(t *testing.T) {
	t.Parallel()

	const script = "UPDATE t SET v = 1 RETURNING id"
	for name, run := range map[string]func(a *postgres) error{
		"WriteSQLCtx": func(a *postgres) error { return a.WriteSQLCtx(context.Background(), script, nil).Err() },
		"WriteSQL":    func(a *postgres) error { return a.WriteSQL(script, nil).Err() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adapter, mock, rec := withDescribeMock(t)
			expectWrapRefused(mock, script)
			mock.ExpectPrepare(exactSQL(script))
			mock.ExpectPrepare(wantDescribe(script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(recordedName{rec}).
				WillReturnRows(resultTypes("{integer}"))
			mock.ExpectExec(deallocateSameName).WillReturnResult(sqlmock.NewResult(0, 0))

			err := run(adapter)
			require.ErrorIs(t, err, errUncountedWriteRows)
			require.Equal(t, "write script returns rows that cannot be counted", err.Error())
			require.NotContains(t, err.Error(), "UPDATE")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// TestWriteFallbackNullResultRunsExec: a statement without a result (DML
// without RETURNING) is deallocated, then today's Exec runs on the same session
// and reports its tag.
func TestWriteFallbackNullResultRunsExec(t *testing.T) {
	t.Parallel()

	const script = "DELETE FROM t WHERE id > $1"
	adapter, mock, rec := withDescribeMock(t)
	expectWrapRefused(mock, script)
	bare := mock.ExpectPrepare(exactSQL(script))
	mock.ExpectPrepare(wantDescribe(script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(recordedName{rec}).WillReturnRows(resultTypes(nil))
	mock.ExpectExec(deallocateSameName).WillReturnResult(sqlmock.NewResult(0, 0))
	bare.ExpectExec().WithArgs(7).WillReturnResult(sqlmock.NewResult(0, 4))

	sc := adapter.WriteSQLCtx(context.Background(), script, []interface{}{7})
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":4}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestWriteFallbackRowsAffectedError: when the driver cannot report the tag of
// today's Exec, the error is returned with today's prefix and no body.
func TestWriteFallbackRowsAffectedError(t *testing.T) {
	t.Parallel()

	const script = "DELETE FROM t"
	adapter, mock := withSQLMock(t)
	expectWrapRefused(mock, script)
	bare := mock.ExpectPrepare(exactSQL(script))
	expectDescribed(mock, script, nil)
	bare.ExpectExec().WillReturnResult(sqlmock.NewErrorResult(errors.New("no tag")))

	sc := adapter.WriteSQLCtx(context.Background(), script, nil)
	require.EqualError(t, sc.Err(), "could not rows affected: no tag")
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestWriteFallbackUnpreparableKeepsPath: a statement PostgreSQL cannot PREPARE
// keeps today's path only when its leading keyword is on the allowlist of
// statements that never return rows (DDL and utility statements); any other
// keyword (SELECT INTO here) is refused and runs nothing. On servers without
// pg_prepared_statements.result_types (PostgreSQL < 16) the same allowlist
// decides. Any other describe failure fails closed with today's prepare prefix
// and runs nothing.
func TestWriteFallbackUnpreparableKeepsPath(t *testing.T) {
	t.Parallel()

	t.Run("PREPARE syntax error 42601 on an allowlisted keyword runs today's Exec", func(t *testing.T) {
		t.Parallel()
		const script = "CREATE TABLE x (id int)"
		adapter, mock := withSQLMock(t)
		expectWrapRefused(mock, script)
		bare := mock.ExpectPrepare(exactSQL(script))
		mock.ExpectPrepare(wantDescribe(script)).WillReturnError(&pq.Error{Code: "42601", Message: "syntax error"})
		bare.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))

		sc := adapter.WriteSQLCtx(context.Background(), script, nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":0}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("PREPARE of SELECT INTO fails 42P14 at execution and is refused: SELECT is not allowlisted", func(t *testing.T) {
		t.Parallel()
		const script = "SELECT * INTO y FROM t"
		adapter, mock := withSQLMock(t)
		expectWrapRefused(mock, script)
		mock.ExpectPrepare(exactSQL(script))
		mock.ExpectPrepare(wantDescribe(script)).ExpectExec().
			WillReturnError(&pq.Error{Code: "42P14", Message: "utility statements cannot be prepared"})

		sc := adapter.WriteSQLCtx(context.Background(), script, nil)
		require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("42703 on the catalog read deallocates and refuses DML: it is not allowlisted", func(t *testing.T) {
		t.Parallel()
		const script = "UPDATE t SET v = 2"
		adapter, mock, rec := withDescribeMock(t)
		expectWrapRefused(mock, script)
		mock.ExpectPrepare(exactSQL(script))
		mock.ExpectPrepare(wantDescribe(script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(recordedName{rec}).
			WillReturnError(&pq.Error{Code: "42703", Message: `column "result_types" does not exist`})
		mock.ExpectExec(deallocateSameName).WillReturnResult(sqlmock.NewResult(0, 0))

		sc := adapter.WriteSQLCtx(context.Background(), script, nil)
		require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	failClosed := []struct {
		description string
		expect      func(mock sqlmock.Sqlmock, script string)
	}{
		{"catalog read fails with another code: deallocate, then refuse", func(mock sqlmock.Sqlmock, script string) {
			mock.ExpectPrepare(wantDescribe(script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(sqlmock.AnyArg()).
				WillReturnError(&pq.Error{Code: "57014", Message: "canceling statement"})
			mock.ExpectExec(`^DEALLOCATE prest_describe_[0-9a-f]{16}$`).WillReturnResult(sqlmock.NewResult(0, 0))
		}},
		{"catalog read finds no row: deallocate, then refuse", func(mock sqlmock.Sqlmock, script string) {
			mock.ExpectPrepare(wantDescribe(script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(sqlmock.AnyArg()).
				WillReturnRows(sqlmock.NewRows([]string{"result_types"}))
			mock.ExpectExec(`^DEALLOCATE prest_describe_[0-9a-f]{16}$`).WillReturnResult(sqlmock.NewResult(0, 0))
		}},
		{"DEALLOCATE fails", func(mock sqlmock.Sqlmock, script string) {
			mock.ExpectPrepare(wantDescribe(script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(sqlmock.AnyArg()).WillReturnRows(resultTypes(nil))
			mock.ExpectExec(`^DEALLOCATE prest_describe_[0-9a-f]{16}$`).WillReturnError(errors.New("deallocate failed"))
		}},
		{"42703 on the catalog read, then DEALLOCATE fails: refuse rather than run", func(mock sqlmock.Sqlmock, script string) {
			mock.ExpectPrepare(wantDescribe(script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(sqlmock.AnyArg()).
				WillReturnError(&pq.Error{Code: "42703"})
			mock.ExpectExec(`^DEALLOCATE prest_describe_[0-9a-f]{16}$`).WillReturnError(errors.New("deallocate failed"))
		}},
		{"PREPARE fails without a server error", func(mock sqlmock.Sqlmock, script string) {
			mock.ExpectPrepare(wantDescribe(script)).WillReturnError(errors.New("driver: bad connection"))
		}},
		{"PREPARE name already in use (42P05) is not an unpreparable statement", func(mock sqlmock.Sqlmock, script string) {
			mock.ExpectPrepare(wantDescribe(script)).ExpectExec().
				WillReturnError(&pq.Error{Code: "42P05", Message: "prepared statement already exists"})
		}},
	}
	for _, tc := range failClosed {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			const script = "UPDATE t SET v = 3"
			adapter, mock := withSQLMock(t)
			expectWrapRefused(mock, script)
			mock.ExpectPrepare(exactSQL(script))
			tc.expect(mock, script)

			sc := adapter.WriteSQLCtx(context.Background(), script, nil)
			require.Error(t, sc.Err())
			require.True(t, strings.HasPrefix(sc.Err().Error(), "could not prepare sql:"), sc.Err().Error())
			require.NotErrorIs(t, sc.Err(), errUncountedWriteRows)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("session cannot be pinned", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		sc := adapter.WriteSQLCtx(ctx, "UPDATE t SET v = 4", nil)
		require.Error(t, sc.Err())
		require.True(t, strings.HasPrefix(sc.Err().Error(), "could not prepare sql:"), sc.Err().Error())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// TestWriteFallbackDescribeInRequestTx: in a request transaction a failed
// PREPARE or catalog read would abort the transaction, so the describe step runs
// under the write-count savepoint. PREPARE is not transactional, so DEALLOCATE
// always runs, after a ROLLBACK TO when the step failed.
func TestWriteFallbackDescribeInRequestTx(t *testing.T) {
	t.Parallel()

	const script = "UPDATE t SET v = 1 RETURNING id"

	t.Run("refusal rolls the request tx back and runs nothing", func(t *testing.T) {
		t.Parallel()
		adapter, mock, rec := withDescribeMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectWrapRefused(mock, script)
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(exactSQL(script))
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(wantDescribe(script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(recordedName{rec}).
			WillReturnRows(resultTypes("{integer}"))
		mock.ExpectExec(deallocateSameName).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(exactSQL(releaseSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectRollback()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), script, nil)
		require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("PREPARE failure rolls back to the savepoint, runs today's Exec and commits", func(t *testing.T) {
		t.Parallel()
		const ddl = "CREATE TABLE x (id int)"
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectWrapRefused(mock, ddl)
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		bare := mock.ExpectPrepare(exactSQL(ddl))
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(wantDescribe(ddl)).WillReturnError(&pq.Error{Code: "42601", Message: "syntax error"})
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		bare.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectCommit()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), ddl, nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":0}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("null result releases the savepoint, runs today's Exec and commits", func(t *testing.T) {
		t.Parallel()
		const dml = "UPDATE t SET v = 1"
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectWrapRefused(mock, dml)
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		bare := mock.ExpectPrepare(exactSQL(dml))
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectDescribed(mock, dml, nil)
		mock.ExpectExec(exactSQL(releaseSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		bare.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 5))
		mock.ExpectCommit()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), dml, nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":5}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("42703 rolls back to the savepoint before DEALLOCATE, then refuses DML and rolls the tx back", func(t *testing.T) {
		t.Parallel()
		const dml = "UPDATE t SET v = 1"
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectWrapRefused(mock, dml)
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(exactSQL(dml))
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(wantDescribe(dml)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(sqlmock.AnyArg()).
			WillReturnError(&pq.Error{Code: "42703"})
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(`^DEALLOCATE prest_describe_[0-9a-f]{16}$`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectRollback()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), dml, nil)
		require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("42703 whose rollback to savepoint fails closed and runs nothing", func(t *testing.T) {
		t.Parallel()
		const dml = "UPDATE t SET v = 1"
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectWrapRefused(mock, dml)
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(exactSQL(dml))
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(wantDescribe(dml)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(sqlmock.AnyArg()).
			WillReturnError(&pq.Error{Code: "42703"})
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnError(errors.New("rollback to failed"))
		mock.ExpectExec(`^DEALLOCATE prest_describe_[0-9a-f]{16}$`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectRollback()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), dml, nil)
		require.ErrorContains(t, sc.Err(), "rollback to failed")
		require.True(t, strings.HasPrefix(sc.Err().Error(), "could not prepare sql:"), sc.Err().Error())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("describe savepoint fails closed", func(t *testing.T) {
		t.Parallel()
		const dml = "UPDATE t SET v = 1"
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectWrapRefused(mock, dml)
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(exactSQL(dml))
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnError(errors.New("savepoint failed"))
		mock.ExpectRollback()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), dml, nil)
		require.ErrorContains(t, sc.Err(), "savepoint failed")
		require.True(t, strings.HasPrefix(sc.Err().Error(), "could not prepare sql:"), sc.Err().Error())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("rollback to savepoint after a failed PREPARE fails closed", func(t *testing.T) {
		t.Parallel()
		const ddl = "CREATE TABLE x (id int)"
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectWrapRefused(mock, ddl)
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(exactSQL(ddl))
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(wantDescribe(ddl)).WillReturnError(&pq.Error{Code: "42601"})
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnError(errors.New("rollback to failed"))
		mock.ExpectRollback()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), ddl, nil)
		require.ErrorContains(t, sc.Err(), "rollback to failed")
		require.True(t, strings.HasPrefix(sc.Err().Error(), "could not prepare sql:"), sc.Err().Error())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("release after describe fails closed", func(t *testing.T) {
		t.Parallel()
		const dml = "UPDATE t SET v = 1"
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectWrapRefused(mock, dml)
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(exactSQL(dml))
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectDescribed(mock, dml, nil)
		mock.ExpectExec(exactSQL(releaseSavepointSQL)).WillReturnError(errors.New("release failed"))
		mock.ExpectRollback()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), dml, nil)
		require.ErrorContains(t, sc.Err(), "release failed")
		require.True(t, strings.HasPrefix(sc.Err().Error(), "could not prepare sql:"), sc.Err().Error())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// TestWriteRefusesCopyBeforePrepare: a write script that starts with COPY is
// refused at the entry of the write path, before the request transaction, the
// count wrap, the bare prepare and the describe PREPARE. The sqlmock has no
// expectations, so any Begin, SAVEPOINT, Prepare or PREPARE fails the test.
func TestWriteRefusesCopyBeforePrepare(t *testing.T) {
	t.Parallel()

	scripts := []string{
		"COPY t FROM '/tmp/x'",
		"/* c */ COPY (SELECT 1) TO STDOUT",
		"copyx",
	}
	for _, script := range scripts {
		runs := map[string]func(a *postgres) error{
			"WriteSQLCtx without a tx": func(a *postgres) error {
				return a.WriteSQLCtx(context.Background(), script, nil).Err()
			},
			"WriteSQLCtx in a request tx": func(a *postgres) error {
				return a.WriteSQLCtx(requestSettingsCtx(), script, nil).Err()
			},
			"WriteSQL": func(a *postgres) error { return a.WriteSQL(script, nil).Err() },
			"ExecuteScriptsCtx POST": func(a *postgres) error {
				return a.ExecuteScriptsCtx(requestSettingsCtx(), "POST", script, nil).Err()
			},
			"ExecuteScripts PUT": func(a *postgres) error { return a.ExecuteScripts("PUT", script, nil).Err() },
			"writeSQL": func(a *postgres) error {
				db, err := a.conn.Get()
				require.NoError(t, err)
				return a.writeSQL(context.Background(), db, nil, script, nil).Err()
			},
		}
		for name, run := range runs {
			t.Run(name+" "+script, func(t *testing.T) {
				t.Parallel()
				adapter, mock := withSQLMock(t)
				err := run(adapter)
				require.ErrorIs(t, err, errUncountedWriteRows)
				require.EqualError(t, err, "write script returns rows that cannot be counted")
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}

	t.Run("prepareDescribe refuses COPY as defence in depth", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		db, err := adapter.conn.Get()
		require.NoError(t, err)
		err = prepareDescribe(context.Background(), db, describeName(), "COPY t TO STDOUT")
		require.ErrorIs(t, err, errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// TestWriteFallbackRefusesUnknownStatements: when the count wrap cannot nest a
// statement and PostgreSQL cannot PREPARE it either (42601), Exec runs only for
// a leading keyword on the allowlist of statements that never return rows.
// Session objects (prepared statements, cursors), transaction control, SHOW,
// EXPLAIN and SELECT INTO are refused and never run. CALL is allowed: a
// procedure returns at most one row of OUT parameters.
func TestWriteFallbackRefusesUnknownStatements(t *testing.T) {
	t.Parallel()

	refused := []string{
		"EXECUTE p",
		"FETCH ALL FROM c",
		"MOVE c",
		"SHOW ALL",
		"EXPLAIN SELECT 1",
		"DECLARE c CURSOR FOR SELECT 1",
		"PREPARE q AS SELECT 1",
		"BEGIN",
		"SELECT 1 INTO t2",
		"COMMIT",
		"DEALLOCATE ALL",
		"WITH x AS (SELECT 1) SELECT * FROM x",
		"VALUES (1)",
		"TABLE t",
		"IMPORT FOREIGN SCHEMA s FROM SERVER f INTO public",
		"SECURITY LABEL ON TABLE t IS 'x'",
		"(SELECT 1)",
		"-- only a comment",
		"/* unterminated EXECUTE p",
	}
	allowed := []struct {
		script string
		rows   int64
	}{
		{"/* x */ TRUNCATE t", 0},
		{"CREATE TABLE z (i int)", 0},
		{"SET search_path TO public", 0},
		{"VACUUM t", 0},
		{"DO $$BEGIN END$$", 0},
		{"CALL p()", 0},
		{"-- note\nCOMMENT ON TABLE t IS 'x'", 0},
		{"/* a /* nested */ */ refresh MATERIALIZED VIEW mv", 3},
	}
	syntaxErr := &pq.Error{Code: "42601", Message: "syntax error"}

	for _, script := range refused {
		t.Run("refused without a tx: "+script, func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			expectWrapRefused(mock, script)
			mock.ExpectPrepare(exactSQL(script))
			mock.ExpectPrepare(wantDescribe(script)).WillReturnError(syntaxErr)

			sc := adapter.WriteSQLCtx(context.Background(), script, nil)
			require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
			require.NotContains(t, sc.Err().Error(), script)
			require.NoError(t, mock.ExpectationsWereMet())
		})
		t.Run("refused in a request tx: "+script, func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			expectRequestSettings(mock)
			mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			expectWrapRefused(mock, script)
			mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectPrepare(exactSQL(script))
			mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectPrepare(wantDescribe(script)).WillReturnError(syntaxErr)
			mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectRollback()

			sc := adapter.WriteSQLCtx(requestSettingsCtx(), script, nil)
			require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	for _, tc := range allowed {
		t.Run("allowed without a tx: "+tc.script, func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			expectWrapRefused(mock, tc.script)
			bare := mock.ExpectPrepare(exactSQL(tc.script))
			mock.ExpectPrepare(wantDescribe(tc.script)).WillReturnError(syntaxErr)
			bare.ExpectExec().WillReturnResult(sqlmock.NewResult(0, tc.rows))

			sc := adapter.WriteSQLCtx(context.Background(), tc.script, nil)
			require.NoError(t, sc.Err())
			require.JSONEq(t, fmt.Sprintf(`{"rows_affected":%d}`, tc.rows), string(sc.Bytes()))
			require.NoError(t, mock.ExpectationsWereMet())
		})
		t.Run("allowed in a request tx: "+tc.script, func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			expectRequestSettings(mock)
			mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			expectWrapRefused(mock, tc.script)
			mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			bare := mock.ExpectPrepare(exactSQL(tc.script))
			mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectPrepare(wantDescribe(tc.script)).WillReturnError(syntaxErr)
			mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			bare.ExpectExec().WillReturnResult(sqlmock.NewResult(0, tc.rows))
			mock.ExpectCommit()

			sc := adapter.WriteSQLCtx(requestSettingsCtx(), tc.script, nil)
			require.NoError(t, sc.Err())
			require.JSONEq(t, fmt.Sprintf(`{"rows_affected":%d}`, tc.rows), string(sc.Bytes()))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("feature not supported (0A000) on PREPARE follows the same allowlist", func(t *testing.T) {
		t.Parallel()
		const script = "FETCH ALL FROM c"
		adapter, mock := withSQLMock(t)
		expectWrapRefused(mock, script)
		mock.ExpectPrepare(exactSQL(script))
		mock.ExpectPrepare(wantDescribe(script)).ExpectExec().WillReturnError(&pq.Error{Code: "0A000"})

		sc := adapter.WriteSQLCtx(context.Background(), script, nil)
		require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// TestLeadingKeyword: the keyword is read the way PostgreSQL's lexer reads it,
// after its whitespace, line comments ending at \n or \r, and nested block
// comments. Anything that is not an identifier start (a parenthesis, a quote, a
// digit) and a text with no token at all yield no keyword, which the fallback
// refuses.
func TestLeadingKeyword(t *testing.T) {
	t.Parallel()

	cases := []struct {
		description string
		in          string
		want        string
	}{
		{"plain keyword, upper-cased", "truncate t", "TRUNCATE"},
		{"mixed case", "cReAtE TABLE z", "CREATE"},
		{"nested block comment", "/* a /* b */ c */ VACUUM", "VACUUM"},
		{"unbalanced nested comment never closes", "/* a /* b */ VACUUM", ""},
		{"line comment ending at newline", "-- x\nSET a = 1", "SET"},
		{"line comment ending at carriage return", "-- x\rSET a = 1", "SET"},
		{"line comment with no end", "-- SET a = 1", ""},
		{"form feed and vertical tab are whitespace", "\f\v\t\r\n DO $$BEGIN END$$", "DO"},
		{"keyword followed by a parenthesis", "CALL(1)", "CALL"},
		{"keyword with digits, underscore and dollar", "a_1$b x", "A_1$B"},
		{"underscore starts an identifier", "_x", "_X"},
		{"non-ASCII bytes belong to the word", "CREATEé x", "CREATEé"},
		{"leading parenthesis", "(SELECT 1)", ""},
		{"leading semicolon", "; CREATE TABLE z (i int)", ""},
		{"quoted identifier", `"SET" x`, ""},
		{"leading digit", "1 SET", ""},
		{"empty text", "", ""},
		{"only whitespace", " \t\n", ""},
		{"comment only", "/* nothing */ -- here", ""},
		{"unterminated block comment", "/* SET", ""},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, leadingKeyword(tc.in))
		})
	}

	for _, kw := range []string{"SET", "RESET", "DISCARD", "LOCK", "NOTIFY", "LISTEN", "UNLISTEN", "VACUUM",
		"ANALYZE", "REFRESH", "CREATE", "ALTER", "DROP", "COMMENT", "GRANT", "REVOKE", "TRUNCATE", "CLUSTER",
		"REINDEX", "CHECKPOINT", "DO", "CALL"} {
		require.True(t, rowlessStatement(strings.ToLower(kw)+" x"), kw)
	}
	for _, kw := range []string{"EXECUTE", "FETCH", "MOVE", "SHOW", "EXPLAIN", "PREPARE", "DECLARE",
		"DEALLOCATE", "BEGIN", "START", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE", "END", "ABORT", "SELECT",
		"VALUES", "TABLE", "WITH", "IMPORT", "SECURITY", "COPY", "MERGE", "INSERT", "UPDATE", "DELETE"} {
		require.False(t, rowlessStatement(kw+" x"), kw)
	}
}

// TestLeadingKeywordMatchesScanL pins the postgres gap scanner to scan.l:
// whitespace is [ \t\n\r\f\v]; a -- comment ends at newline, which scan.l
// defines as [\n\r]; block comments nest; an identifier starts with
// [A-Za-z\200-\377_] and continues with those plus [0-9$]. \v is whitespace
// only from PostgreSQL 16: on an older server "\vTRUNCATE" is a lexer error,
// so the bare prepare fails before describe or Exec and nothing runs.
func TestLeadingKeywordMatchesScanL(t *testing.T) {
	t.Parallel()

	cases := []struct {
		description string
		in          string
		want        string
	}{
		{"-- ends at a lone \\r", "-- c\rTRUNCATE t", "TRUNCATE"},
		{"-- ends at \\n", "-- c\nselect 1", "SELECT"},
		{"nested block comments close in pairs", "/* a /* b */ c */ VACUUM", "VACUUM"},
		{"one close leaves the text inside the outer comment", "/* a /* b */ VACUUM", ""},
		{"\\f, \\v and \\t are whitespace (\\v from PostgreSQL 16)", "\f\v\t TRUNCATE", "TRUNCATE"},
		{"underscore start, dollar and digit continuation", "_x$1 y", "_X$1"},
		{"a digit is not an identifier start", "1abc", ""},
		{"high bytes are identifier bytes and are not upper-cased", "état", "\xc3\xa9TAT"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, leadingKeyword(tc.in))
		})
	}
	require.False(t, rowlessStatement("état"))
}

// TestWriteFallbackDescribeUnavailableFailsClosed: on PostgreSQL < 16 the
// catalog read of result_types fails with 42703, so the describe step cannot
// tell whether the statement returns rows. After the rollback to the savepoint
// (request tx only) and the DEALLOCATE, Exec runs only for a statement on the
// allowlist of utility statements that never return rows; anything else (DML
// with or without RETURNING) is refused and never runs. The allowlisted cases
// fail their PREPARE first in reality; here the 42703 branch is forced to pin
// the rule.
func TestWriteFallbackDescribeUnavailableFailsClosed(t *testing.T) {
	t.Parallel()

	undefined := &pq.Error{Code: "42703", Message: `column "result_types" does not exist`}
	cases := []struct {
		script  string
		allowed bool
	}{
		{"WITH x AS (UPDATE t SET v = 1 RETURNING id) SELECT * FROM x", false},
		{"INSERT INTO t VALUES (1)", false},
		{"UPDATE t SET v = 1", false},
		{"CREATE TABLE z (i int)", true},
		{"TRUNCATE t", true},
	}
	for _, tc := range cases {
		t.Run("without a tx: "+tc.script, func(t *testing.T) {
			t.Parallel()
			adapter, mock, rec := withDescribeMock(t)
			expectWrapRefused(mock, tc.script)
			bare := mock.ExpectPrepare(exactSQL(tc.script))
			mock.ExpectPrepare(wantDescribe(tc.script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(recordedName{rec}).WillReturnError(undefined)
			mock.ExpectExec(deallocateSameName).WillReturnResult(sqlmock.NewResult(0, 0))
			if tc.allowed {
				bare.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
			}

			sc := adapter.WriteSQLCtx(context.Background(), tc.script, nil)
			if tc.allowed {
				require.NoError(t, sc.Err())
				require.JSONEq(t, `{"rows_affected":0}`, string(sc.Bytes()))
			} else {
				require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
				require.Equal(t, "write script returns rows that cannot be counted", sc.Err().Error())
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
		t.Run("in a request tx: "+tc.script, func(t *testing.T) {
			t.Parallel()
			adapter, mock, rec := withDescribeMock(t)
			expectRequestSettings(mock)
			mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			expectWrapRefused(mock, tc.script)
			mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			bare := mock.ExpectPrepare(exactSQL(tc.script))
			mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectPrepare(wantDescribe(tc.script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(exactSQL(describeCatalogSQL)).WithArgs(recordedName{rec}).WillReturnError(undefined)
			mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec(deallocateSameName).WillReturnResult(sqlmock.NewResult(0, 0))
			if tc.allowed {
				bare.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectCommit()
			} else {
				mock.ExpectRollback()
			}

			sc := adapter.WriteSQLCtx(requestSettingsCtx(), tc.script, nil)
			if tc.allowed {
				require.NoError(t, sc.Err())
				require.JSONEq(t, `{"rows_affected":0}`, string(sc.Bytes()))
			} else {
				require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// TestDescribeReadsCatalogQualified: the result_types read names
// pg_catalog.pg_prepared_statements, so a view a session puts earlier on its
// search_path (SET and CREATE are allowlisted write scripts) cannot answer for
// the catalog. The expectation matches the whole statement text exactly.
func TestDescribeReadsCatalogQualified(t *testing.T) {
	t.Parallel()

	const want = "SELECT result_types FROM pg_catalog.pg_prepared_statements WHERE name = $1"
	require.Equal(t, want, describeResultTypes)

	const script = "UPDATE t SET v = 1 RETURNING id"
	adapter, mock, rec := withDescribeMock(t)
	expectWrapRefused(mock, script)
	mock.ExpectPrepare(exactSQL(script))
	mock.ExpectPrepare(wantDescribe(script)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(exactSQL(want)).WithArgs(recordedName{rec}).WillReturnRows(resultTypes("{integer}"))
	mock.ExpectExec(deallocateSameName).WillReturnResult(sqlmock.NewResult(0, 0))

	sc := adapter.WriteSQLCtx(context.Background(), script, nil)
	require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestSessionHooks: the integration hooks run setup SQL and read one value on
// the adapter's own pool, and accept only the postgres adapter.
func TestSessionHooks(t *testing.T) {
	t.Parallel()

	t.Run("exec and value run on the adapter's pool", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		mock.ExpectExec(exactSQL("PREPARE p AS SELECT 1")).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(exactSQL("FETCH 1 FROM c")).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("1"))

		require.NoError(t, SessionExecExported(context.Background(), adapter, "PREPARE p AS SELECT 1"))
		v, err := SessionValueExported(context.Background(), adapter, "FETCH 1 FROM c")
		require.NoError(t, err)
		require.Equal(t, "1", v)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("other adapters are refused", func(t *testing.T) {
		t.Parallel()
		require.ErrorIs(t, SessionExecExported(context.Background(), nil, "SELECT 1"), ErrNotPostgresAdapter)
		_, err := SessionValueExported(context.Background(), nil, "SELECT 1")
		require.ErrorIs(t, err, ErrNotPostgresAdapter)
	})
}

// TestSessionHooksConnectError: a pool that cannot connect fails both hooks
// before any statement. Not parallel: withFailingDBConnect swaps a package hook.
func TestSessionHooksConnectError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	require.ErrorContains(t, SessionExecExported(context.Background(), adapter, "SELECT 1"), "connect failed")
	_, err := SessionValueExported(context.Background(), adapter, "SELECT 1")
	require.ErrorContains(t, err, "connect failed")
}

// TestDescribeNamesUnique: names generated concurrently never collide, so two
// requests describing on one session or in parallel never share a statement.
func TestDescribeNamesUnique(t *testing.T) {
	t.Parallel()

	const workers, perWorker = 50, 20
	shape := regexp.MustCompile(`^prest_describe_[0-9a-f]{16}$`)
	names := make(chan string, workers*perWorker)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range perWorker {
				names <- describeName()
			}
		})
	}
	wg.Wait()
	close(names)

	seen := make(map[string]bool, workers*perWorker)
	for n := range names {
		require.Regexp(t, shape, n)
		require.False(t, seen[n], "duplicate name %s", n)
		seen[n] = true
	}
	require.Len(t, seen, workers*perWorker)
}
