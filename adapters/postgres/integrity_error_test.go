package postgres

import (
	"context"
	"testing"

	"github.com/lib/pq"
	"github.com/prest/prest/v2/adapters"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/stretchr/testify/require"
)

// R8 guard for S34: the HTTP layer classifies integrity errors by SQLSTATE, so
// every write path must hand the *pq.Error back through the scanner unwrapped
// (or wrapped with %w). A %v wrap would turn the error into plain text and the
// constraint, table and key value would reach the client again.
func TestWritePathsKeepIntegrityError(t *testing.T) {
	t.Parallel()

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	paths := []struct {
		name string
		run  func(t *testing.T, driverErr error) adapters.Scanner
	}{
		{"InsertCtx", func(t *testing.T, driverErr error) adapters.Scanner {
			adapter, _, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectPrepare(`INSERT INTO "test"."public"."child"`).ExpectQuery().WillReturnError(driverErr)
			ctxMock.ExpectRollback()
			return adapter.InsertCtx(ctx, `INSERT INTO "test"."public"."child"("parent_id") VALUES($1)`, 1)
		}},
		{"UpdateCtx", func(t *testing.T, driverErr error) adapters.Scanner {
			adapter, _, ctxMock := withSQLMocks(t)
			ctxMock.ExpectPrepare(`UPDATE "test"."public"."child"`).ExpectExec().WillReturnError(driverErr)
			return adapter.UpdateCtx(ctx, `UPDATE "test"."public"."child" SET "parent_id"=$1 WHERE "id"=$2`, 2, 1)
		}},
		{"DeleteCtx", func(t *testing.T, driverErr error) adapters.Scanner {
			adapter, _, ctxMock := withSQLMocks(t)
			ctxMock.ExpectPrepare(`DELETE FROM`).ExpectExec().WillReturnError(driverErr)
			return adapter.DeleteCtx(ctx, `DELETE FROM "test"."public"."parent" WHERE "id"=$1`, 1)
		}},
		{"BatchInsertValuesCtx", func(t *testing.T, driverErr error) adapters.Scanner {
			adapter, _, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectPrepare(`INSERT INTO "test"."public"."child"`).ExpectQuery().WillReturnError(driverErr)
			ctxMock.ExpectRollback()
			return adapter.BatchInsertValuesCtx(ctx, `INSERT INTO "test"."public"."child"("parent_id") VALUES($1),($2)`, 1, 2)
		}},
		{"BatchInsertCopy", func(t *testing.T, driverErr error) adapters.Scanner {
			adapter, defaultMock, _ := withSQLMocks(t)
			defaultMock.ExpectBegin()
			defaultMock.ExpectPrepare(`COPY`).ExpectExec().WillReturnError(driverErr)
			defaultMock.ExpectRollback()
			return adapter.BatchInsertCopy(defaultMockDB, "public", "child", []string{`"parent_id"`}, 1)
		}},
		{"BatchInsertCopyCtx", func(t *testing.T, driverErr error) adapters.Scanner {
			adapter, _, ctxMock := withSQLMocks(t)
			ctxMock.ExpectBegin()
			ctxMock.ExpectPrepare(`COPY`).ExpectExec().WillReturnError(driverErr)
			ctxMock.ExpectRollback()
			return adapter.BatchInsertCopyCtx(ctx, contextMockDB, "public", "child", []string{`"parent_id"`}, 1)
		}},
	}
	codes := []struct {
		code pq.ErrorCode
		want dberr.IntegrityKind
	}{
		{"23503", dberr.IntegrityForeignKey},
		{"23505", dberr.IntegrityUnique},
	}

	for _, p := range paths {
		for _, c := range codes {
			driverErr := &pq.Error{Code: c.code, Message: `violates constraint "hidden_fk" on table "hidden_child"`}
			sc := p.run(t, driverErr)
			require.Error(t, sc.Err(), "%s %s", p.name, c.code)
			require.Equal(t, c.want, dberr.Integrity(sc.Err()), "%s %s: %v", p.name, c.code, sc.Err())
		}
	}
}
