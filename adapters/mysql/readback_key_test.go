package mysql

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters/mysql/statements"
	pctx "github.com/prest/prest/v2/context"
)

func typedPKRows(cols ...[2]string) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"})
	for _, c := range cols {
		rows.AddRow(c[0], "", c[1])
	}
	return rows
}

// A JSON boolean is stored in a string key as "0" or "1". The read-back must
// look for that text: bound as a number, MySQL compares every key as a number
// and non-numeric keys of other rows match. Other key types keep the number,
// because ENUM and SET compare it with the member's index.
func TestInsertReadBackBooleanKey(t *testing.T) {
	t.Parallel()
	cases := []struct {
		dataType string
		key      bool
		want     driver.Value
	}{
		{"varchar", false, "0"},
		{"varchar", true, "1"},
		{"char", false, "0"},
		{"tinytext", false, "0"},
		{"text", false, "0"},
		{"mediumtext", false, "0"},
		{"longtext", false, "0"},
		{"binary", false, "0"},
		{"varbinary", false, "0"},
		{"tinyblob", false, "0"},
		{"blob", false, "0"},
		{"mediumblob", false, "0"},
		{"longblob", false, "0"},
		{"VARCHAR", true, "1"},
		{"int", false, false},
		{"bigint", true, true},
		{"enum", true, true},
		{"set", false, false},
		{"bit", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.dataType, func(t *testing.T) {
			t.Parallel()
			a, mock := withMock(t)
			ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
			mock.ExpectBegin()
			mock.ExpectExec("INSERT INTO `shop`.`tags`(`code`) VALUES(?)").
				WithArgs(tc.key).
				WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery(statements.PKColumns).
				WithArgs("shop", "tags").
				WillReturnRows(typedPKRows([2]string{"code", tc.dataType}))
			mock.ExpectQuery("SELECT * FROM `shop`.`tags` WHERE `code`= ? LIMIT 1").
				WithArgs(tc.want).
				WillReturnRows(sqlmock.NewRows([]string{"code"}).AddRow("inserted"))
			mock.ExpectCommit()
			sc := a.InsertCtx(ctx, "INSERT INTO `shop`.`tags`(`code`) VALUES(?)", tc.key)
			require.NoError(t, sc.Err())
			require.JSONEq(t, `{"code":"inserted"}`, string(sc.Bytes()))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// Each column of a composite key follows its own type.
func TestInsertReadBackBooleanCompositeKey(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `shop`.`tags`(`code`,`flag`) VALUES(?,?)").
		WithArgs(false, true).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "tags").
		WillReturnRows(typedPKRows([2]string{"code", "varchar"}, [2]string{"flag", "tinyint"}))
	mock.ExpectQuery("SELECT * FROM `shop`.`tags` WHERE `code`= ? AND `flag`= ? LIMIT 1").
		WithArgs("0", true).
		WillReturnRows(sqlmock.NewRows([]string{"code"}).AddRow("0"))
	mock.ExpectCommit()
	sc := a.InsertCtx(ctx, "INSERT INTO `shop`.`tags`(`code`,`flag`) VALUES(?,?)", false, true)
	require.NoError(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

// One boolean in the IN list is enough to make MySQL compare a string key as a
// number, so every boolean of a batch is bound as text for string keys only. A
// JSON number is a json.Number, which the driver already binds as its text, so
// a batch that mixes both has no number in its list.
func TestBatchReadBackBooleanKeys(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		dataType string
		want     []driver.Value
	}{
		{"varchar", []driver.Value{"0", "zz", "1", "5"}},
		{"enum", []driver.Value{false, "zz", true, "5"}},
	} {
		t.Run(tc.dataType, func(t *testing.T) {
			t.Parallel()
			a, mock := withMock(t)
			ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
			mock.ExpectBegin()
			mock.ExpectExec("INSERT INTO `shop`.`tags`(`code`) VALUES(?),(?),(?),(?)").
				WithArgs(false, "zz", true, "5").
				WillReturnResult(sqlmock.NewResult(0, 4))
			mock.ExpectQuery(statements.PKColumns).
				WithArgs("shop", "tags").
				WillReturnRows(typedPKRows([2]string{"code", tc.dataType}))
			mock.ExpectQuery("SELECT * FROM `shop`.`tags` WHERE `code` IN (?,?,?,?) LIMIT 4").
				WithArgs(tc.want...).
				WillReturnRows(sqlmock.NewRows([]string{"code"}).AddRow("0").AddRow("1").AddRow("5").AddRow("zz"))
			mock.ExpectCommit()
			sc := a.BatchInsertValuesCtx(ctx, "INSERT INTO `shop`.`tags`(`code`) VALUES(?),(?),(?),(?)", false, "zz", true, json.Number("5"))
			require.NoError(t, sc.Err())
			require.JSONEq(t, `[{"code":"0"},{"code":"1"},{"code":"5"},{"code":"zz"}]`, string(sc.Bytes()))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
