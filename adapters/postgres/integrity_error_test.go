package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
	"github.com/prest/prest/v2/adapters"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/stretchr/testify/require"
)

type integrityPath struct {
	name string
	run  func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock)
}

var integrityCodes = []struct {
	code pqerror.Code
	want dberr.IntegrityKind
}{
	{"23503", dberr.IntegrityForeignKey},
	{"23505", dberr.IntegrityUnique},
}

const (
	childInsertSQL      = `INSERT INTO "test"."public"."child"("parent_id") VALUES($1)`
	childBatchInsertSQL = `INSERT INTO "test"."public"."child"("parent_id") VALUES($1),($2)`
	childUpdateSQL      = `UPDATE "test"."public"."child" SET "parent_id"=$1 WHERE "id"=$2`
	childUpdateRetSQL   = `UPDATE "test"."public"."child" SET "parent_id"=$1 WHERE "id"=$2 RETURNING *`
	childInsertPrepare  = `INSERT INTO "test"."public"."child"\("parent_id"\) VALUES\(\$1\) RETURNING row_to_json\("child"\) AS j\)`
	childBatchPrepare   = `INSERT INTO "test"."public"."child"\("parent_id"\) VALUES\(\$1\),\(\$2\) RETURNING row_to_json\("child"\)`
)

func integrityCtx() context.Context {
	return context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
}

// checkIntegrityPaths runs every path with a 23503 and a 23505 *pq.Error and
// requires the scanner to carry the error so dberr.Integrity classifies it,
// with every scripted call (Begin, Prepare, the failing write, Rollback) made
// on both mocks.
func checkIntegrityPaths(t *testing.T, paths []integrityPath) {
	t.Helper()
	for _, p := range paths {
		for _, c := range integrityCodes {
			t.Run(p.name+"/"+string(c.code), func(t *testing.T) {
				t.Parallel()
				driverErr := &pq.Error{Code: c.code, Message: `violates constraint "hidden_fk" on table "hidden_child"`}
				sc, defaultMock, ctxMock := p.run(t, driverErr)
				require.Error(t, sc.Err())
				var pqErr *pq.Error
				require.ErrorAs(t, sc.Err(), &pqErr)
				require.Equal(t, c.want, dberr.Integrity(sc.Err()), "%v", sc.Err())
				require.NoError(t, defaultMock.ExpectationsWereMet())
				require.NoError(t, ctxMock.ExpectationsWereMet())
			})
		}
	}
}

// R8 guard for S34: the HTTP layer classifies integrity errors by SQLSTATE, so
// every write path must hand the *pq.Error back through the scanner unwrapped
// (or wrapped with %w). A %v wrap would turn the error into plain text and the
// constraint, table and key value would reach the client again. Paths that
// open a transaction must also roll it back.
func TestWritePathsKeepIntegrityError(t *testing.T) {
	t.Parallel()

	checkIntegrityPaths(t, []integrityPath{
		// InsertCtx runs in a write transaction: the RETURNING row_to_json
		// query fails and the transaction is rolled back.
		{"InsertCtx", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectPrepare(childInsertPrepare).ExpectQuery().WillReturnError(driverErr)
			ctxMock.ExpectRollback()
			return adapter.InsertCtx(integrityCtx(), childInsertSQL, 1), defaultMock, ctxMock
		}},
		{"BatchInsertValuesCtx", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectPrepare(childBatchPrepare).ExpectQuery().WillReturnError(driverErr)
			ctxMock.ExpectRollback()
			return adapter.BatchInsertValuesCtx(integrityCtx(), childBatchInsertSQL, 1, 2), defaultMock, ctxMock
		}},
		// UpdateCtx without RETURNING and without request settings runs on
		// the pool: no transaction opens.
		{"UpdateCtx", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectPrepare(`UPDATE "test"."public"."child"`).ExpectExec().WillReturnError(driverErr)
			return adapter.UpdateCtx(integrityCtx(), childUpdateSQL, 2, 1), defaultMock, ctxMock
		}},
		// UpdateCtx with RETURNING runs in a write transaction.
		{"UpdateCtx RETURNING", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectPrepare(`UPDATE "test"."public"."child" .* RETURNING \*`).ExpectQuery().WillReturnError(driverErr)
			ctxMock.ExpectRollback()
			return adapter.UpdateCtx(integrityCtx(), childUpdateRetSQL, 2, 1), defaultMock, ctxMock
		}},
		{"DeleteCtx", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectPrepare(`DELETE FROM`).ExpectExec().WillReturnError(driverErr)
			return adapter.DeleteCtx(integrityCtx(), `DELETE FROM "test"."public"."parent" WHERE "id"=$1`, 1), defaultMock, ctxMock
		}},
		{"BatchInsertCopy", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			defaultMock.ExpectBegin()
			defaultMock.ExpectPrepare(`COPY`).ExpectExec().WillReturnError(driverErr)
			defaultMock.ExpectRollback()
			return adapter.BatchInsertCopy(defaultMockDB, "public", "child", []string{`"parent_id"`}, 1), defaultMock, ctxMock
		}},
		{"BatchInsertCopyCtx", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectPrepare(`COPY`).ExpectExec().WillReturnError(driverErr)
			ctxMock.ExpectRollback()
			return adapter.BatchInsertCopyCtx(integrityCtx(), contextMockDB, "public", "child", []string{`"parent_id"`}, 1), defaultMock, ctxMock
		}},
	})
}

// The transactional write paths can also surface an integrity error after
// the statement starts: on a later row, through rows.Err(), at Commit (a
// deferred constraint), next to a Rollback that fails, or with request
// settings applied first. Each must still reach the client as a classified
// *pq.Error.
func TestWriteTxSurfacingPointsKeepIntegrityError(t *testing.T) {
	t.Parallel()

	checkIntegrityPaths(t, []integrityPath{
		// The first returned row is fine, the second fails (a unique key
		// checked row by row): the whole batch rolls back.
		{"BatchInsertValuesCtx row error mid-batch", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			rows := insertRows(`{"parent_id":1}`, `{"parent_id":2}`).
				RowError(1, driverErr)
			ctxMock.ExpectPrepare(childBatchPrepare).ExpectQuery().WillReturnRows(rows)
			ctxMock.ExpectRollback()
			return adapter.BatchInsertValuesCtx(integrityCtx(), childBatchInsertSQL, 1, 2), defaultMock, ctxMock
		}},
		// The insert's single row never arrives: the error comes from
		// rows.Err() after the first Next.
		{"InsertCtx first-row rows.Err", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			rows := insertRows(`{"parent_id":1}`).
				RowError(0, driverErr)
			ctxMock.ExpectPrepare(childInsertPrepare).ExpectQuery().WillReturnRows(rows)
			ctxMock.ExpectRollback()
			return adapter.InsertCtx(integrityCtx(), childInsertSQL, 1), defaultMock, ctxMock
		}},
		// A deferred constraint fails only at Commit; the server has already
		// aborted the transaction, so no Rollback follows.
		{"InsertCtx Commit error", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			rows := insertRows(`{"parent_id":1}`)
			ctxMock.ExpectPrepare(childInsertPrepare).ExpectQuery().WillReturnRows(rows)
			ctxMock.ExpectCommit().WillReturnError(driverErr)
			return adapter.InsertCtx(integrityCtx(), childInsertSQL, 1), defaultMock, ctxMock
		}},
		{"BatchInsertValuesCtx Commit error", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			rows := insertRows(`{"parent_id":1}`, `{"parent_id":2}`)
			ctxMock.ExpectPrepare(childBatchPrepare).ExpectQuery().WillReturnRows(rows)
			ctxMock.ExpectCommit().WillReturnError(driverErr)
			return adapter.BatchInsertValuesCtx(integrityCtx(), childBatchInsertSQL, 1, 2), defaultMock, ctxMock
		}},
		// The Rollback itself fails (connection lost): the client still gets
		// the integrity error, not the rollback error.
		{"InsertCtx failing Rollback", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectPrepare(childInsertPrepare).ExpectQuery().WillReturnError(driverErr)
			ctxMock.ExpectRollback().WillReturnError(errors.New("rollback failed: connection reset"))
			return adapter.InsertCtx(integrityCtx(), childInsertSQL, 1), defaultMock, ctxMock
		}},
		{"UpdateCtx RETURNING failing Rollback", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectPrepare(`UPDATE "test"."public"."child" .* RETURNING \*`).ExpectQuery().WillReturnError(driverErr)
			ctxMock.ExpectRollback().WillReturnError(errors.New("rollback failed: connection reset"))
			return adapter.UpdateCtx(integrityCtx(), childUpdateRetSQL, 2, 1), defaultMock, ctxMock
		}},
		// With request settings, set_config runs first in the same
		// transaction, then the failing write, then Rollback.
		{"InsertCtx request settings", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectExec(`SELECT set_config`).WillReturnResult(sqlmock.NewResult(0, 0))
			ctxMock.ExpectPrepare(childInsertPrepare).ExpectQuery().WillReturnError(driverErr)
			ctxMock.ExpectRollback()
			ctx := pctx.WithRequestSettings(integrityCtx(), pctx.RequestSettings{"request.jwt.claim.sub": "u1"})
			return adapter.InsertCtx(ctx, childInsertSQL, 1), defaultMock, ctxMock
		}},
		{"UpdateCtx request settings", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectExec(`SELECT set_config`).WillReturnResult(sqlmock.NewResult(0, 0))
			ctxMock.ExpectPrepare(`UPDATE "test"."public"."child"`).ExpectExec().WillReturnError(driverErr)
			ctxMock.ExpectRollback()
			ctx := pctx.WithRequestSettings(integrityCtx(), pctx.RequestSettings{"request.jwt.claim.sub": "u1"})
			return adapter.UpdateCtx(ctx, childUpdateSQL, 2, 1), defaultMock, ctxMock
		}},
		{"DeleteCtx request settings", func(t *testing.T, driverErr error) (adapters.Scanner, sqlmock.Sqlmock, sqlmock.Sqlmock) {
			adapter, defaultMock, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectExec(`SELECT set_config`).WillReturnResult(sqlmock.NewResult(0, 0))
			ctxMock.ExpectPrepare(`DELETE FROM`).ExpectExec().WillReturnError(driverErr)
			ctxMock.ExpectRollback()
			ctx := pctx.WithRequestSettings(integrityCtx(), pctx.RequestSettings{"request.jwt.claim.sub": "u1"})
			return adapter.DeleteCtx(ctx, `DELETE FROM "test"."public"."parent" WHERE "id"=$1`, 1), defaultMock, ctxMock
		}},
	})
}
