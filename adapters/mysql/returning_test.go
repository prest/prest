package mysql

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prest/prest/v2/adapters/mysql/statements"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/stretchr/testify/require"
)

func TestMySQLUpdateReturningMaxRows(t *testing.T) {
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	const update = "UPDATE `shop`.`items` SET `status`=? WHERE `status`=? RETURNING `id`"

	t.Run("more matched rows than max refuses and rolls back before the write", func(t *testing.T) {
		a, mock := withMock(t)
		a.cfg.HTTPMaxRows = 2
		mock.ExpectBegin()
		mock.ExpectQuery(statements.PKColumns).
			WithArgs("shop", "items").
			WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint"))
		// The locked count sees max+1 matching rows, so no key select and no UPDATE may follow.
		mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `status`=? FOR UPDATE").
			WithArgs("open").
			WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(3)))
		mock.ExpectRollback()
		sc := a.UpdateCtx(ctx, update, "closed", "open")
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("exactly max matched rows update and select under a LIMIT", func(t *testing.T) {
		a, mock := withMock(t)
		a.cfg.HTTPMaxRows = 2
		mock.ExpectBegin()
		mock.ExpectQuery(statements.PKColumns).
			WithArgs("shop", "items").
			WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint"))
		mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `status`=? FOR UPDATE").
			WithArgs("open").
			WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(2)))
		// The key select carries LIMIT max as a second bound; MySQL puts LIMIT before FOR UPDATE.
		mock.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE `status`=? LIMIT 2 FOR UPDATE").
			WithArgs("open").
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(7)).AddRow(int64(8)))
		mock.ExpectExec("UPDATE `shop`.`items` SET `status`=? WHERE `status`=?").
			WithArgs("closed", "open").
			WillReturnResult(sqlmock.NewResult(0, 2))
		mock.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE `id` IN (?,?)").
			WithArgs([]byte("7"), []byte("8")).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(7)).AddRow(int64(8)))
		mock.ExpectCommit()
		sc := a.UpdateCtx(ctx, update, "closed", "open")
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"id":7},{"id":8}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a failing count rolls back", func(t *testing.T) {
		a, mock := withMock(t)
		mock.ExpectBegin()
		mock.ExpectQuery(statements.PKColumns).
			WithArgs("shop", "items").
			WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint"))
		mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `status`=? FOR UPDATE").
			WithArgs("open").
			WillReturnError(context.DeadlineExceeded)
		mock.ExpectRollback()
		sc := a.UpdateCtx(ctx, update, "closed", "open")
		require.ErrorIs(t, sc.Err(), context.DeadlineExceeded)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestMySQLDeleteReturningMaxRows(t *testing.T) {
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	const del = "DELETE FROM `shop`.`items` WHERE `status`=? RETURNING `id`"

	t.Run("more matched rows than max refuses and rolls back before the write", func(t *testing.T) {
		a, mock := withMock(t)
		a.cfg.HTTPMaxRows = 2
		mock.ExpectBegin()
		// The locked count sees max+1 matching rows, so no row select and no DELETE may follow.
		mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `status`=? FOR UPDATE").
			WithArgs("open").
			WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(3)))
		mock.ExpectRollback()
		sc := a.DeleteCtx(ctx, del, "open")
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("exactly max matched rows delete and select under a LIMIT", func(t *testing.T) {
		a, mock := withMock(t)
		a.cfg.HTTPMaxRows = 2
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `status`=? FOR UPDATE").
			WithArgs("open").
			WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(2)))
		// The row select carries LIMIT max as a second bound.
		mock.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE `status`=? LIMIT 2 FOR UPDATE").
			WithArgs("open").
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(7)).AddRow(int64(8)))
		mock.ExpectExec("DELETE FROM `shop`.`items` WHERE `status`=?").
			WithArgs("open").
			WillReturnResult(sqlmock.NewResult(0, 2))
		mock.ExpectCommit()
		sc := a.DeleteCtx(ctx, del, "open")
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"id":7},{"id":8}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("an unfiltered delete counts the whole table", func(t *testing.T) {
		a, mock := withMock(t)
		a.cfg.HTTPMaxRows = 1
		mock.ExpectBegin()
		// Without a WHERE the count covers every row of the table.
		mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` FOR UPDATE").
			WithoutArgs().
			WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(2)))
		mock.ExpectRollback()
		sc := a.DeleteCtx(ctx, "DELETE FROM `shop`.`items` RETURNING `id`")
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a failing count rolls back", func(t *testing.T) {
		a, mock := withMock(t)
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `status`=? FOR UPDATE").
			WithArgs("open").
			WillReturnError(context.DeadlineExceeded)
		mock.ExpectRollback()
		sc := a.DeleteCtx(ctx, del, "open")
		require.ErrorIs(t, sc.Err(), context.DeadlineExceeded)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}
