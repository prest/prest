package mysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/prest/prest/v2/adapters/mysql/statements"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/rowbudget"
	"github.com/stretchr/testify/require"
)

func testCfg() *config.Prest {
	return &config.Prest{
		Engine:     config.EngineMySQL,
		PGHost:     "db.internal",
		PGPort:     3306,
		PGUser:     "app",
		PGPass:     "pw",
		PGDatabase: "shop",
		PGSSLMode:  "disable",
		AuthSchema: "shop",
		AuthTable:  "prest_users",
		QueriesConf: config.QueriesConf{
			Schema: "shop",
			Table:  "prest_queries",
		},
	}
}

func withMock(t *testing.T) (*Adapter, sqlmock.Sqlmock) {
	t.Helper()
	raw, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	a := New(testCfg()).(*Adapter)
	a.SetDatabase("shop")
	require.NoError(t, a.conn.InjectDBForTest(sqlx.NewDb(raw, "sqlmock")))
	return a, mock
}

func req(raw string) *http.Request {
	r, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		panic(err)
	}
	return r
}

func TestWhereOrderJoinSelect(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)

	where, vals, err := a.WhereByRequest(req("/t?name=$eq.ada"), 9)
	require.NoError(t, err)
	require.Equal(t, "`name` = ?", where)
	require.Equal(t, []any{"ada"}, vals)
	where, vals, err = a.WhereByRequest(req("/t?id=$in.1,2"), 1)
	require.NoError(t, err)
	require.Equal(t, "`id` IN (?,?)", where)
	require.Equal(t, []any{"1", "2"}, vals)
	where, _, err = a.WhereByRequest(req("/t?nick=$ilike.a"), 1)
	require.NoError(t, err)
	require.Equal(t, "`nick` LIKE ?", where)
	where, vals, err = a.WhereByRequest(req("/t?tags=$any.x,y"), 1)
	require.NoError(t, err)
	require.Equal(t, "`tags` IN (?,?)", where)
	require.Equal(t, []any{"x", "y"}, vals)

	_, _, err = a.WhereByRequest(req("/t?body=$tsquery.hello"), 1)
	require.ErrorIs(t, err, errUnsupported)
	_, _, err = a.WhereByRequest(req("/t?path=$ltreelanc.a"), 1)
	require.ErrorIs(t, err, errUnsupported)
	_, _, err = a.WhereByRequest(req("/t?n=$all.1,2"), 1)
	require.ErrorIs(t, err, errUnsupported)
	_, _, err = a.WhereByRequest(req("/t?tags=$contains.x"), 1)
	require.ErrorIs(t, err, errUnsupported)

	where, vals, err = a.WhereByRequest(req("/t?meta->>kind:jsonb=$eq.hat"), 1)
	require.NoError(t, err)
	require.Equal(t, "`meta`->>'$.kind' = ?", where)
	require.Equal(t, []any{"hat"}, vals)

	order, err := a.OrderByRequest(req("/t?_order=name,-id"))
	require.NoError(t, err)
	require.Equal(t, " ORDER BY `name` , `id` DESC", order)
	_, err = a.OrderByRequest(req("/t?_korder=embedding:l2:1"))
	require.ErrorIs(t, err, errUnsupported)

	joins, err := a.JoinByRequest(req("/t?_join=INNER:orders:orders.id:$eq:items.id"))
	require.NoError(t, err)
	require.Equal(t, []string{" INNER JOIN `orders` ON `orders`.`id` = `items`.`id` "}, joins)
	_, err = a.JoinByRequest(req("/t?_join=FULL:orders:orders.id:$eq:items.id"))
	require.ErrorIs(t, err, errUnsupported)

	sel, err := a.SelectFields([]string{"id", "sum:price:total"})
	require.NoError(t, err)
	require.Equal(t, "SELECT `id`,SUM(`price`) AS `total` FROM", sel)
	require.Equal(t, "SELECT `id` FROM `shop`.`items`", a.SelectSQL("SELECT `id` FROM", "alias", "shop", "items"))
	require.Contains(t, a.InsertSQL("alias", "shop", "items", "`name`", "(?)"), "INSERT INTO `shop`.`items`(`name`) VALUES(?)")

	page, err := a.PaginateIfPossible(req("/t?_page=2&_page_size=5"))
	require.NoError(t, err)
	require.Equal(t, "LIMIT 5 OFFSET 5", page)
	require.Equal(t, "GROUP BY `name`", a.GroupByClause(req("/t?_groupby=name")))
	tb, err := a.TimeBucketClause(req("/t"))
	require.NoError(t, err)
	require.Empty(t, tb)

	count, err := a.CountByRequest(req("/t?_count=id"))
	require.NoError(t, err)
	require.Equal(t, "SELECT COUNT(`id`) AS `count` FROM", count)

	// Postgres names the column count implicitly; MySQL must alias it to match.
	count, err = a.CountByRequest(req("/t?_count=*&_select=name"))
	require.NoError(t, err)
	require.Equal(t, "SELECT COUNT(*) AS `count`, `name` FROM", count)
}

func TestParseInsertSortsAndMarshalsSlice(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)
	r := req("/t")
	r.Body = io.NopCloser(strings.NewReader(`{"b":[1,2],"a":"x"}`))
	names, ph, vals, err := a.ParseInsertRequest(r)
	require.NoError(t, err)
	require.Equal(t, "`a`, `b`", names)
	require.Equal(t, "(?,?)", ph)
	require.Equal(t, "x", vals[0])
	require.Equal(t, "[1,2]", vals[1])
}

func TestCatalogSQL(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)
	q, count := a.DatabaseClause(req("/databases"))
	require.False(t, count)
	require.Contains(t, q, "SCHEMA_NAME AS datname")
	require.Contains(t, q, "information_schema")
	q, count = a.DatabaseClause(req("/databases?_count=datname"))
	require.True(t, count)
	require.Contains(t, q, "COUNT(datname)")
	require.Contains(t, a.DatabaseWhere("`datname` = ?"), "WHERE 1=1 AND")
	require.Contains(t, a.DatabaseWhere(""), "datname IN ('shop')")
	require.Equal(t, " ORDER BY datname ASC", a.DatabaseOrderBy("", false))
	require.Empty(t, a.DatabaseOrderBy("", true))

	s, _ := a.SchemaClause(req("/schemas"))
	require.Contains(t, s, "schema_name")
	require.Contains(t, a.TableClause(), "`schema`")
	require.Contains(t, a.TableClause(), "BASE TABLE")
	require.Contains(t, a.TableWhere("`name` = ?"), "WHERE 1=1 AND")
	require.Contains(t, a.SchemaTablesClause(), "? AS `database`")
	require.Contains(t, a.SchemaTablesWhere("`name` = ?"), "TABLE_SCHEMA = ?")
	require.Contains(t, statements.ShowColumns, "is_generated")
	require.Contains(t, statements.ShowTableWhere, "TABLE_NAME = ?")
}

func TestQueryJSONScan(t *testing.T) {
	a, mock := withMock(t)
	when := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	mock.ExpectQuery("SELECT `id` FROM `shop`.`items`").
		WillReturnRows(sqlmock.NewRows([]string{"id", "amount", "doc", "seen"}).
			AddRow(int64(1), []byte("12.50"), []byte(`{"a":1}`), when).
			AddRow(nil, []byte("true"), []byte("hello"), nil))
	sc := a.Query("SELECT `id` FROM `shop`.`items`")
	require.NoError(t, sc.Err())
	body := string(sc.Bytes())
	require.Contains(t, body, `"id":1`)
	require.Contains(t, body, `"amount":"12.50"`)
	require.Contains(t, body, `"doc":{"a":1}`)
	require.Contains(t, body, `"seen":"2024-01-02T03:04:05Z"`)
	require.Contains(t, body, `"hello"`)
	require.NoError(t, mock.ExpectationsWereMet())

	mock.ExpectQuery("SELECT 1").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	sc = a.Query("SELECT 1")
	require.NoError(t, sc.Err())
	require.Equal(t, "[]", string(sc.Bytes()))

	mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items`").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))
	sc = a.QueryCount("SELECT COUNT(*) FROM `shop`.`items`")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"count":3}`, string(sc.Bytes()))
}

func TestQueryRelationNotFound(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectQuery("SELECT 1").WillReturnError(&mysql.MySQLError{Number: 1146, Message: "Table 'shop.missing' doesn't exist"})
	sc := a.Query("SELECT 1")
	require.ErrorIs(t, sc.Err(), dberr.ErrRelationNotFound)
}

func TestInsertUpdateDelete(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `shop`.`items`(`name`) VALUES(?)").
		WithArgs("ada").
		WillReturnResult(sqlmock.NewResult(4, 1))
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint"))
	mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id`= ? LIMIT 1").
		WithArgs(int64(4)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(4), "ada"))
	mock.ExpectCommit()
	sc := a.InsertCtx(ctx, "INSERT INTO `shop`.`items`(`name`) VALUES(?)", "ada")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"id":4,"name":"ada"}`, string(sc.Bytes()))

	mock.ExpectExec("UPDATE `shop`.`items` SET `name`=?").
		WithArgs("bea").
		WillReturnResult(sqlmock.NewResult(0, 1))
	sc = a.UpdateCtx(ctx, "UPDATE `shop`.`items` SET `name`=?", "bea")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `id`=? FOR UPDATE").
		WithArgs(int64(4)).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(1)))
	mock.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE `id`=? LIMIT 10000 FOR UPDATE").
		WithArgs(int64(4)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)))
	mock.ExpectExec("UPDATE `shop`.`items` SET `name`=? WHERE `id`=?").
		WithArgs("bea", int64(4)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT `id`, `name` FROM `shop`.`items` WHERE `id` = ?").
		WithArgs([]byte("4")).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(4), "bea"))
	mock.ExpectCommit()
	sc = a.UpdateCtx(ctx, "UPDATE `shop`.`items` SET `name`=? WHERE `id`=? RETURNING `id`, `name`", "bea", int64(4))
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"id":4,"name":"bea"}]`, string(sc.Bytes()))

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `id`=? FOR UPDATE").
		WithArgs(int64(4)).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(1)))
	mock.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE `id`=? LIMIT 10000 FOR UPDATE").
		WithArgs(int64(4)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)))
	mock.ExpectExec("DELETE FROM `shop`.`items` WHERE `id`=?").
		WithArgs(int64(4)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	sc = a.DeleteCtx(ctx, "DELETE FROM `shop`.`items` WHERE `id`=? RETURNING `id`", int64(4))
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"id":4}]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestBatchInsertCopy(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `shop`.`items`(`name`) VALUES(?),(?)").
		WithArgs("a", "b").
		WillReturnResult(sqlmock.NewResult(10, 2))
	mock.ExpectQuery("SELECT @@auto_increment_increment").
		WillReturnRows(sqlmock.NewRows([]string{"@@auto_increment_increment"}).AddRow(int64(1)))
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint"))
	mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id` IN (?,?) LIMIT 2").
		WithArgs(int64(10), int64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(10), "a").AddRow(int64(11), "b"))
	mock.ExpectCommit()
	sc := a.BatchInsertCopyCtx(ctx, "alias", "shop", "items", []string{"`name`"}, "a", "b")
	require.NoError(t, sc.Err())
	require.Contains(t, string(sc.Bytes()), `"name":"a"`)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestBatchInsertAutoIncrementStep(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `shop`.`items`(`name`) VALUES(?),(?)").
		WithArgs("a", "b").
		WillReturnResult(sqlmock.NewResult(10, 2))
	mock.ExpectQuery("SELECT @@auto_increment_increment").
		WillReturnRows(sqlmock.NewRows([]string{"@@auto_increment_increment"}).AddRow(int64(2)))
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint"))
	mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id` IN (?,?) LIMIT 2").
		WithArgs(int64(10), int64(12)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(10), "a").AddRow(int64(12), "b"))
	mock.ExpectCommit()
	sc := a.BatchInsertCopyCtx(ctx, "alias", "shop", "items", []string{"`name`"}, "a", "b")
	require.NoError(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestScriptTemplatePlaceholders(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)
	sql, vals, err := a.ParseScriptTemplate("q", `SELECT * FROM {{ident "tbl"}} WHERE id = {{sqlVal "id"}}`, map[string]any{
		"tbl": "items",
		"id":  7,
	})
	require.NoError(t, err)
	require.Equal(t, "SELECT * FROM `items` WHERE id = ?", sql)
	require.Equal(t, []any{7}, vals)
}

func TestPingAndUnknownAlias(t *testing.T) {
	raw, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	a := New(testCfg()).(*Adapter)
	a.SetDatabase("shop")
	require.NoError(t, a.conn.InjectDBForTest(sqlx.NewDb(raw, "sqlmock")))
	mock.ExpectPing()
	require.NoError(t, a.Ping(context.Background()))
	_, err = a.dbFromCtx(context.WithValue(context.Background(), pctx.DBNameKey, "other"))
	require.Error(t, err)
	require.Equal(t, []string{"shop"}, a.Aliases())
	require.Equal(t, "shop", a.PhysicalName("shop"))
}

func TestPermissions(t *testing.T) {
	t.Parallel()
	cfg := testCfg()
	cfg.AccessConf.Restrict = true
	cfg.AccessConf.Tables = []config.TablesConf{{
		Name: "items", Permissions: []string{"read"}, Fields: []string{"id"},
	}}
	a := New(cfg).(*Adapter)
	require.True(t, a.TablePermissions("shop", "shop", "items", "read", ""))
	require.False(t, a.TablePermissions("shop", "shop", "items", "write", ""))
	fields, err := a.FieldsPermissions(req("/t?_select=id,name"), "shop", "shop", "items", "read", "")
	require.NoError(t, err)
	require.Equal(t, []string{"id"}, fields)
	require.True(t, a.ScriptPermissions(context.Background(), "shop", "r", "q", "read", ""))
}

func TestFieldsPermissionsUnwrapsColumnError(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)
	_, err := a.FieldsPermissions(req("/t?_groupby=name&_select=nope:id"), "shop", "shop", "items", "read", "")
	require.Error(t, err)
	require.ErrorIs(t, err, errInvalidGroupFn)
	require.NotNil(t, errors.Unwrap(err))
	require.Contains(t, err.Error(), "error on parse columns from request")
}

func TestUpdateReturningCapturedKey(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	mock.ExpectBegin()
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint"))
	mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `status`=? FOR UPDATE").
		WithArgs("open").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(1)))
	mock.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE `status`=? LIMIT 10000 FOR UPDATE").
		WithArgs("open").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(7)))
	mock.ExpectExec("UPDATE `shop`.`items` SET `status`=? WHERE `status`=?").
		WithArgs("closed", "open").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE `id` = ?").
		WithArgs([]byte("7")).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(7)))
	mock.ExpectCommit()
	sc := a.UpdateCtx(ctx, "UPDATE `shop`.`items` SET `status`=? WHERE `status`=? RETURNING `id`", "closed", "open")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"id":7}]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdateReturningAssignsPrimaryKey(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	mock.ExpectBegin()
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint"))
	mock.ExpectRollback()
	sc := a.UpdateCtx(ctx, "UPDATE `shop`.`items` SET `id`=? WHERE `name`=? RETURNING `id`", int64(9), "bea")
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "cannot change primary key")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdateReturningNoPrimaryKey(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	mock.ExpectBegin()
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}))
	mock.ExpectQuery(statements.TableExists).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(int64(1)))
	mock.ExpectRollback()
	sc := a.UpdateCtx(ctx, "UPDATE `shop`.`items` SET `name`=? WHERE `id`=? RETURNING `id`", "bea", int64(4))
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "no primary key")
	require.False(t, errors.Is(sc.Err(), dberr.ErrRelationNotFound))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdateReturningMissingTable(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	for i := 0; i < 2; i++ {
		mock.ExpectBegin()
		mock.ExpectQuery(statements.PKColumns).
			WithArgs("shop", "missing").
			WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}))
		mock.ExpectQuery(statements.TableExists).
			WithArgs("shop", "missing").
			WillReturnRows(sqlmock.NewRows([]string{"1"}))
		mock.ExpectRollback()
		sc := a.UpdateCtx(ctx, "UPDATE `shop`.`missing` SET `name`=? WHERE `id`=? RETURNING `id`", "bea", int64(4))
		require.ErrorIs(t, sc.Err(), dberr.ErrRelationNotFound)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdateReturningNoMatch(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	mock.ExpectBegin()
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "", "bigint"))
	mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `id`=? FOR UPDATE").
		WithArgs(int64(4)).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(0)))
	mock.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE `id`=? LIMIT 10000 FOR UPDATE").
		WithArgs(int64(4)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectExec("UPDATE `shop`.`items` SET `name`=? WHERE `id`=?").
		WithArgs("bea", int64(4)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	sc := a.UpdateCtx(ctx, "UPDATE `shop`.`items` SET `name`=? WHERE `id`=? RETURNING `id`", "bea", int64(4))
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdateReturningKeyPredicates(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	mock.ExpectBegin()
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "", "bigint"))
	mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` FOR UPDATE").
		WithoutArgs().
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(2)))
	mock.ExpectQuery("SELECT `id` FROM `shop`.`items` LIMIT 10000 FOR UPDATE").
		WithoutArgs().
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)).AddRow(int64(5)))
	mock.ExpectExec("UPDATE `shop`.`items` SET `name`=?").
		WithArgs("bea").
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE `id` IN (?,?)").
		WithArgs([]byte("4"), []byte("5")).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)).AddRow(int64(5)))
	mock.ExpectCommit()
	sc := a.UpdateCtx(ctx, "UPDATE `shop`.`items` SET `name`=? RETURNING `id`", "bea")
	require.NoError(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())

	mock.ExpectBegin()
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "pair").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("a", "", "bigint").AddRow("b", "", "bigint"))
	mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`pair` WHERE `a`=? AND `b`=? FOR UPDATE").
		WithArgs(int64(1), int64(2)).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(2)))
	mock.ExpectQuery("SELECT `a`, `b` FROM `shop`.`pair` WHERE `a`=? AND `b`=? LIMIT 10000 FOR UPDATE").
		WithArgs(int64(1), int64(2)).
		WillReturnRows(sqlmock.NewRows([]string{"a", "b"}).AddRow(int64(1), int64(2)).AddRow(int64(3), int64(4)))
	mock.ExpectExec("UPDATE `shop`.`pair` SET `n`=? WHERE `a`=? AND `b`=?").
		WithArgs("x", int64(1), int64(2)).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectQuery("SELECT `a` FROM `shop`.`pair` WHERE (`a`,`b`) IN ((?,?),(?,?))").
		WithArgs([]byte("1"), []byte("2"), []byte("3"), []byte("4")).
		WillReturnRows(sqlmock.NewRows([]string{"a"}).AddRow(int64(1)).AddRow(int64(3)))
	mock.ExpectCommit()
	sc = a.UpdateCtx(ctx, "UPDATE `shop`.`pair` SET `n`=? WHERE `a`=? AND `b`=? RETURNING `a`", "x", int64(1), int64(2))
	require.NoError(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdateReturningEmptyTable(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	mock.ExpectBegin()
	mock.ExpectRollback()
	sc := a.UpdateCtx(ctx, "UPDATE SET `n`=? RETURNING `id`", 1)
	require.Error(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPrimaryKeysCacheHit(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	mock.ExpectBegin()
	tx, err := a.GetTransactionCtx(ctx)
	require.NoError(t, err)

	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnError(errors.New("boom"))
	_, err = a.primaryKeys(ctx, tx, "shop", "items")
	require.Error(t, err)

	rows := sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint")
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(rows)
	first, err := a.primaryKeys(ctx, tx, "shop", "items")
	require.NoError(t, err)
	require.Equal(t, []pkColumn{{name: "id", autoIncrement: true}}, first)

	second, err := a.primaryKeys(ctx, tx, "shop", "items")
	require.NoError(t, err)
	require.Equal(t, first, second)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuoteIdent(t *testing.T) {
	t.Parallel()
	q, err := quoteIdent("a.b")
	require.NoError(t, err)
	require.Equal(t, "`a`.`b`", q)
	_, err = quoteIdent("a b")
	require.Error(t, err)
}

func TestMySQLPaginateMaxRows(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)

	// No paging keys: the adapter still bounds the read at the configured max (10000 by default).
	page, err := a.PaginateIfPossible(req("/t"))
	require.NoError(t, err)
	require.Equal(t, "LIMIT 10000 OFFSET 0", page)

	// A normal page is formatted from the one shared parser.
	page, err = a.PaginateIfPossible(req("/t?_page=2&_page_size=10"))
	require.NoError(t, err)
	require.Equal(t, "LIMIT 10 OFFSET 10", page)

	// Non-numeric, overflowing and repeated paging keys are refused.
	for _, raw := range []string{
		"/t?_page_size=x",
		"/t?_page=9223372036854775807&_page_size=10",
		"/t?_page=1&_page=2",
	} {
		_, err := a.PaginateIfPossible(req(raw))
		require.Error(t, err, raw)
	}

	page, err = a.PaginateIfPossible(req("/t?_page=2&_page_size=12000"))
	require.NoError(t, err)
	require.Equal(t, "LIMIT 10000 OFFSET 10000", page)

	// A lower configured max narrows the default window.
	cfg := testCfg()
	cfg.HTTPMaxRows = 5
	small := New(cfg).(*Adapter)
	page, err = small.PaginateIfPossible(req("/t"))
	require.NoError(t, err)
	require.Equal(t, "LIMIT 5 OFFSET 0", page)
}

func TestMySQLQueryCtxMaxRows(t *testing.T) {
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	rowsOf := func(n int) *sqlmock.Rows {
		rows := sqlmock.NewRows([]string{"id"})
		for i := 1; i <= n; i++ {
			rows.AddRow(int64(i))
		}
		return rows
	}

	t.Run("more rows than max are truncated without error", func(t *testing.T) {
		a, mock := withMock(t)
		a.cfg.HTTPMaxRows = 3
		mock.ExpectQuery("SELECT `id` FROM `shop`.`items`").WillReturnRows(rowsOf(5))
		sc := a.QueryCtx(ctx, "SELECT `id` FROM `shop`.`items`")
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"id":1},{"id":2},{"id":3}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("exactly max rows are returned in full", func(t *testing.T) {
		a, mock := withMock(t)
		a.cfg.HTTPMaxRows = 3
		mock.ExpectQuery("SELECT `id` FROM `shop`.`items`").WillReturnRows(rowsOf(3))
		sc := a.QueryCtx(ctx, "SELECT `id` FROM `shop`.`items`")
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"id":1},{"id":2},{"id":3}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("the scan reports overflow only past max", func(t *testing.T) {
		raw, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = raw.Close() })

		// Five rows against a max of three: three are kept and the overflow is reported,
		// which is what makes QueryCtx cancel the query instead of draining it.
		mock.ExpectQuery("SELECT").WillReturnRows(rowsOf(5))
		rows, err := raw.Query("SELECT")
		require.NoError(t, err)
		buf, more, err := scanJSONArrayCharged(rows, 3, noCharge)
		require.NoError(t, rows.Close())
		require.NoError(t, err)
		require.True(t, more)
		require.JSONEq(t, `[{"id":1},{"id":2},{"id":3}]`, string(buf))

		// Exactly three rows against a max of three: no overflow, so no cancel.
		mock.ExpectQuery("SELECT").WillReturnRows(rowsOf(3))
		rows, err = raw.Query("SELECT")
		require.NoError(t, err)
		buf, more, err = scanJSONArrayCharged(rows, 3, noCharge)
		require.NoError(t, rows.Close())
		require.NoError(t, err)
		require.False(t, more)
		require.JSONEq(t, `[{"id":1},{"id":2},{"id":3}]`, string(buf))

		// A non-positive max keeps nothing and still reports pending rows (fail closed).
		mock.ExpectQuery("SELECT").WillReturnRows(rowsOf(1))
		rows, err = raw.Query("SELECT")
		require.NoError(t, err)
		buf, more, err = scanJSONArrayCharged(rows, 0, noCharge)
		require.NoError(t, rows.Close())
		require.NoError(t, err)
		require.True(t, more)
		require.Equal(t, "[]", string(buf))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func idRows(n int) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"id"})
	for i := 1; i <= n; i++ {
		rows.AddRow(int64(i))
	}
	return rows
}

// With a request budget, QueryCtx reserves before it runs the statement, sends
// the bounded shape, and refuses when the database counts more than the grant.
// Without one it keeps the v2 truncation.
func TestMySQLQueryCtxRequestBudget(t *testing.T) {
	const query = "SELECT `id` FROM `shop`.`items`"
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	t.Run("over the grant is refused with no body and released", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(3)
		expectGuardedQuery(mock, bounded(query, "")).WillReturnRows(countedRows([]string{"id"}, 3, 4))

		sc := a.QueryCtx(rowbudget.WithBudget(dbCtx, b), query)
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Empty(t, sc.Bytes())
		require.Equal(t, 3, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("within the grant spends the rows, then grant 0 refuses one row", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(3)
		ctx := rowbudget.WithBudget(dbCtx, b)

		expectGuardedQuery(mock, bounded(query, "")).WillReturnRows(countedRows([]string{"id"}, 3, 3))
		sc := a.QueryCtx(ctx, query)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"id":1},{"id":2},{"id":3}]`, string(sc.Bytes()))
		require.Equal(t, 0, b.Remaining())

		// Grant 0: an outer LIMIT 0 would hide every row and its count, so
		// the database answers only whether a row exists. One does: refused.
		expectGuardedQuery(mock, exists(query)).
			WillReturnRows(sqlmock.NewRows([]string{"EXISTS"}).AddRow(int64(1)))
		sc = a.QueryCtx(ctx, query)
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 0, b.Remaining())

		// An empty result on an exhausted budget still answers [].
		expectGuardedQuery(mock, exists(query)).
			WillReturnRows(sqlmock.NewRows([]string{"EXISTS"}).AddRow(int64(0)))
		sc = a.QueryCtx(ctx, query)
		require.NoError(t, sc.Err())
		require.Equal(t, "[]", string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("grant 0 existence check errors", func(t *testing.T) {
		a, mock := withMock(t)
		ctx := rowbudget.WithBudget(dbCtx, rowbudget.New(0))

		// A statement that cannot be a subquery gets the neutral refusal.
		expectGuardedQuery(mock, exists("SHOW TABLES")).
			WillReturnError(&mysql.MySQLError{Number: 1064, Message: "near 'SHOW TABLES'"})
		sc := a.QueryCtx(ctx, "SHOW TABLES")
		require.Equal(t, "statement cannot run as a bounded read", sc.Err().Error())

		// Other driver errors keep their mapping.
		expectGuardedQuery(mock, exists(query)).
			WillReturnError(&mysql.MySQLError{Number: 1146, Message: "Table 'shop.items' doesn't exist"})
		sc = a.QueryCtx(ctx, query)
		require.ErrorIs(t, sc.Err(), dberr.ErrRelationNotFound)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("unused grant is released", func(t *testing.T) {
		a, mock := withMock(t)
		a.cfg.HTTPMaxRows = 4
		b := rowbudget.New(10)
		expectGuardedQuery(mock, bounded(query, "")).WillReturnRows(countedRows([]string{"id"}, 1, 1))

		sc := a.QueryCtx(rowbudget.WithBudget(dbCtx, b), query)
		require.NoError(t, sc.Err())
		require.Equal(t, 9, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("without a budget the v2 truncation stays", func(t *testing.T) {
		a, mock := withMock(t)
		a.cfg.HTTPMaxRows = 3
		mock.ExpectQuery(query).WillReturnRows(idRows(5))

		sc := a.QueryCtx(dbCtx, query)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"id":1},{"id":2},{"id":3}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("driver errors release the grant", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(3)
		ctx := rowbudget.WithBudget(dbCtx, b)

		// The statement fails to run.
		expectGuardedQuery(mock, bounded(query, "")).WillReturnError(errors.New("connection reset"))
		sc := a.QueryCtx(ctx, query)
		require.Error(t, sc.Err())
		require.Equal(t, 3, b.Remaining())

		// The scan fails part way.
		expectGuardedQuery(mock, bounded(query, "")).
			WillReturnRows(countedRows([]string{"id"}, 2, 2).RowError(1, errors.New("row boom")))
		sc = a.QueryCtx(ctx, query)
		require.Error(t, sc.Err())
		require.Equal(t, 3, b.Remaining())

		// A metadata statement that fails without a MySQL error (the
		// connection) keeps that error instead of the neutral refusal.
		expectGuardedQuery(mock, bounded(query, "")).
			WillReturnError(&mysql.MySQLError{Number: 1060, Message: "Duplicate column name 'id'"})
		mock.ExpectQuery("(\n" + query + "\n) LIMIT 0").WillReturnError(mysql.ErrInvalidConn)
		sc = a.QueryCtx(ctx, query)
		require.ErrorIs(t, sc.Err(), dberr.ErrUnavailable)
		require.Equal(t, 3, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// The catalog column sinks run through QueryCtx, so they spend the same
// request budget and are refused above it.
func TestMySQLShowColumnsCtxRequestBudget(t *testing.T) {
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	t.Run("ShowColumnsCtx", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(2)
		expectGuardedQuery(mock, bounded(statements.ShowColumns+statements.ShowColumnsWhere, "")).
			WillReturnRows(countedRows([]string{"id"}, 2, 3))

		sc := a.ShowColumnsCtx(rowbudget.WithBudget(dbCtx, b))
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("ShowTableCtx", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(2)
		expectGuardedQuery(mock, bounded(statements.ShowColumns+statements.ShowTableWhere, "")).
			WithArgs("items", "shop", int64(3), int64(2)).
			WillReturnRows(countedRows([]string{"id"}, 2, 3))

		sc := a.ShowTableCtx(rowbudget.WithBudget(dbCtx, b), "shop", "items")
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// wantBounded is the exact statement a budgeted MySQL QueryCtx sends: the
// statement is a derived table limited by the first appended bind (grant+1),
// the window counts that limited set, and the outer bind (grant) caps what is
// sent. columns is the optional derived-table column list.
func wantBounded(query, columns string) string {
	return "SELECT prest_q.*, COUNT(*) OVER () FROM (SELECT * FROM (\n" + query +
		"\n) AS prest_i" + columns + " LIMIT ?) AS prest_q LIMIT ?"
}

// guardedQuery is a wrapped statement and, for the first wrap of a text, the
// bare text whose guard prepare comes before it. A column-list rewrap after
// 1060 reuses the text that was already guarded, so it has no inner.
type guardedQuery struct {
	inner string
	wrap  string
}

func bounded(query, columns string) guardedQuery {
	g := guardedQuery{wrap: wantBounded(query, columns)}
	if columns == "" {
		g.inner = query
	}
	return g
}

func exists(query string) guardedQuery {
	return guardedQuery{inner: query, wrap: "SELECT EXISTS (\n" + query + "\n)"}
}

func scriptCount(query, columns string) guardedQuery {
	g := guardedQuery{wrap: wantScriptCount(query, columns)}
	if columns == "" {
		g.inner = query
	}
	return g
}

// expectGuardedQuery expects the bare guard prepare (when the wrap has one)
// and then the wrapped query.
func expectGuardedQuery(mock sqlmock.Sqlmock, g guardedQuery) *sqlmock.ExpectedQuery {
	if g.inner != "" {
		mock.ExpectPrepare(g.inner)
	}
	return mock.ExpectQuery(g.wrap)
}

// countedRows returns rows with the given columns plus the helper count as
// the last column; each row is the values of one id.
func countedRows(cols []string, n int, count int64) *sqlmock.Rows {
	rows := sqlmock.NewRows(append(append([]string{}, cols...), "COUNT(*) OVER ()"))
	for i := 1; i <= n; i++ {
		vals := make([]driver.Value, 0, len(cols)+1)
		for range cols {
			vals = append(vals, int64(i))
		}
		rows.AddRow(append(vals, count)...)
	}
	return rows
}

// S61: the budgeted MySQL read never receives the probe row. The database
// counts the grant+1 subquery with a window and sends at most the grant.
func TestMySQLQueryCtxBudgetNeverReceivesProbeRow(t *testing.T) {
	const query = "SELECT `id` FROM `shop`.`items`"
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	a, mock := withMock(t)
	b := rowbudget.New(3)
	ctx := rowbudget.WithBudget(dbCtx, b)

	// Three rows arrive, the window says four: refused, no body, released.
	expectGuardedQuery(mock, bounded(query, "")).
		WithArgs(int64(4), int64(3)).
		WillReturnRows(countedRows([]string{"id"}, 3, 4))
	sc := a.QueryCtx(ctx, query)
	require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
	require.Empty(t, sc.Bytes())
	require.Equal(t, 3, b.Remaining())

	// Three rows with count three: the body has no helper key, rows are spent.
	expectGuardedQuery(mock, bounded(query, "")).
		WithArgs(int64(4), int64(3)).
		WillReturnRows(countedRows([]string{"id"}, 3, 3))
	sc = a.QueryCtx(ctx, query)
	require.NoError(t, sc.Err())
	require.Equal(t, `[{"id":1},{"id":2},{"id":3}]`, string(sc.Bytes()))
	require.Equal(t, 0, b.Remaining())
	require.NoError(t, mock.ExpectationsWereMet())
}

// The catalog column sinks take the same bounded shape and refuse when the
// database counts grant+1.
func TestMySQLShowColumnsCtxBudgetNeverReceivesProbeRow(t *testing.T) {
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	t.Run("ShowColumnsCtx", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(2)
		expectGuardedQuery(mock, bounded(statements.ShowColumns+statements.ShowColumnsWhere, "")).
			WithArgs(int64(3), int64(2)).
			WillReturnRows(countedRows([]string{"id"}, 2, 3))

		sc := a.ShowColumnsCtx(rowbudget.WithBudget(dbCtx, b))
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("ShowTableCtx", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(2)
		expectGuardedQuery(mock, bounded(statements.ShowColumns+statements.ShowTableWhere, "")).
			WithArgs("items", "shop", int64(3), int64(2)).
			WillReturnRows(countedRows([]string{"id"}, 2, 3))

		sc := a.ShowTableCtx(rowbudget.WithBudget(dbCtx, b), "shop", "items")
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// MySQL refuses a derived table whose select list repeats a column name
// (error 1060, e.g. _join over tables sharing id). The names then come from
// "(<query>) LIMIT 0" metadata, which sends no rows, and the statement is
// rewrapped with a derived-table column list mapped back to the names.
func TestMySQLQueryCtxDuplicateColumns(t *testing.T) {
	const query = "SELECT * FROM `shop`.`items` JOIN `shop`.`tags` ON `items`.`id` = `tags`.`id` WHERE `items`.`id` > ?"
	const columns = " (`prest_c1`, `prest_c2`, `prest_c3`)"
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	a, mock := withMock(t)
	b := rowbudget.New(3)
	ctx := rowbudget.WithBudget(dbCtx, b)
	dup := &mysql.MySQLError{Number: 1060, Message: "Duplicate column name 'id'"}

	// Under the grant: 1060, one metadata statement with no rows, the rewrap.
	expectGuardedQuery(mock, bounded(query, "")).
		WithArgs(int64(0), int64(4), int64(3)).
		WillReturnError(dup)
	mock.ExpectQuery("(\n" + query + "\n) LIMIT 0").
		WithArgs(int64(0)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "id"}))
	expectGuardedQuery(mock, bounded(query, columns)).
		WithArgs(int64(0), int64(4), int64(3)).
		WillReturnRows(sqlmock.NewRows([]string{"prest_c1", "prest_c2", "prest_c3", "COUNT(*) OVER ()"}).
			AddRow(int64(1), "a", int64(10), int64(2)).
			AddRow(int64(2), "b", int64(20), int64(2)))
	sc := a.QueryCtx(ctx, query, int64(0))
	require.NoError(t, sc.Err())
	// Original names; the later duplicate wins, as an unwrapped scan did.
	require.Equal(t, `[{"id":10,"name":"a"},{"id":20,"name":"b"}]`, string(sc.Bytes()))
	require.Equal(t, 1, b.Remaining())

	// Over the grant the count from the rewrap is enforced.
	expectGuardedQuery(mock, bounded(query, "")).
		WithArgs(int64(0), int64(2), int64(1)).
		WillReturnError(dup)
	mock.ExpectQuery("(\n" + query + "\n) LIMIT 0").
		WithArgs(int64(0)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "id"}))
	expectGuardedQuery(mock, bounded(query, columns)).
		WithArgs(int64(0), int64(2), int64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"prest_c1", "prest_c2", "prest_c3", "COUNT(*) OVER ()"}).
			AddRow(int64(1), "a", int64(10), int64(2)))
	sc = a.QueryCtx(ctx, query, int64(0))
	require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
	require.Equal(t, 1, b.Remaining())
	require.NoError(t, mock.ExpectationsWereMet())
}

// A statement that cannot be a derived table is refused with one fixed text
// that never echoes SQL or driver text, and spends nothing.
func TestMySQLUnwrappableStatementNeutralError(t *testing.T) {
	const neutral = "statement cannot run as a bounded read"
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	t.Run("SHOW TABLES parse error", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(3)
		expectGuardedQuery(mock, bounded("SHOW TABLES", "")).
			WithArgs(int64(4), int64(3)).
			WillReturnError(&mysql.MySQLError{Number: 1064, Message: "You have an error in your SQL syntax near 'SHOW TABLES'"})

		sc := a.ExecuteScriptsCtx(rowbudget.WithBudget(dbCtx, b), "GET", "SHOW TABLES", nil)
		require.Error(t, sc.Err())
		require.Equal(t, neutral, sc.Err().Error())
		require.NotContains(t, sc.Err().Error(), "SHOW")
		require.Equal(t, 3, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	for _, number := range []uint16{1248, 1235} {
		t.Run(fmt.Sprintf("derived table error %d", number), func(t *testing.T) {
			a, mock := withMock(t)
			b := rowbudget.New(3)
			expectGuardedQuery(mock, bounded("SELECT 1", "")).
				WithArgs(int64(4), int64(3)).
				WillReturnError(&mysql.MySQLError{Number: number, Message: "near 'SELECT 1'"})

			sc := a.QueryCtx(rowbudget.WithBudget(dbCtx, b), "SELECT 1")
			require.Equal(t, neutral, sc.Err().Error())
			require.Equal(t, 3, b.Remaining())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("metadata form fails", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(3)
		expectGuardedQuery(mock, bounded("SELECT 1, 1", "")).
			WithArgs(int64(4), int64(3)).
			WillReturnError(&mysql.MySQLError{Number: 1060, Message: "Duplicate column name '1'"})
		mock.ExpectQuery("(\nSELECT 1, 1\n) LIMIT 0").
			WillReturnError(&mysql.MySQLError{Number: 1064, Message: "near 'SELECT 1, 1'"})

		sc := a.QueryCtx(rowbudget.WithBudget(dbCtx, b), "SELECT 1, 1")
		require.Equal(t, neutral, sc.Err().Error())
		require.Equal(t, 3, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("metadata form returns no columns", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(3)
		expectGuardedQuery(mock, bounded("SELECT 1, 1", "")).
			WithArgs(int64(4), int64(3)).
			WillReturnError(&mysql.MySQLError{Number: 1060, Message: "Duplicate column name '1'"})
		mock.ExpectQuery("(\nSELECT 1, 1\n) LIMIT 0").
			WillReturnRows(sqlmock.NewRows([]string{}))

		sc := a.QueryCtx(rowbudget.WithBudget(dbCtx, b), "SELECT 1, 1")
		require.Equal(t, neutral, sc.Err().Error())
		require.Equal(t, 3, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("1060 after the rewrap", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(3)
		dup := &mysql.MySQLError{Number: 1060, Message: "Duplicate column name '1'"}
		expectGuardedQuery(mock, bounded("SELECT 1, 1", "")).
			WithArgs(int64(4), int64(3)).
			WillReturnError(dup)
		mock.ExpectQuery("(\nSELECT 1, 1\n) LIMIT 0").
			WillReturnRows(sqlmock.NewRows([]string{"1", "1"}))
		expectGuardedQuery(mock, bounded("SELECT 1, 1", " (`prest_c1`, `prest_c2`)")).
			WithArgs(int64(4), int64(3)).
			WillReturnError(dup)

		sc := a.QueryCtx(rowbudget.WithBudget(dbCtx, b), "SELECT 1, 1")
		require.Equal(t, neutral, sc.Err().Error())
		require.Equal(t, 3, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("other driver errors keep their mapping", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(3)
		expectGuardedQuery(mock, bounded("SELECT 1", "")).
			WithArgs(int64(4), int64(3)).
			WillReturnError(&mysql.MySQLError{Number: 1146, Message: "Table 'shop.missing' doesn't exist"})

		sc := a.QueryCtx(rowbudget.WithBudget(dbCtx, b), "SELECT 1")
		require.ErrorIs(t, sc.Err(), dberr.ErrRelationNotFound)
		require.Equal(t, 3, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// The RETURNING sink already counts inside the database: COUNT(*) ... FOR
// UPDATE runs and refuses before any row select. Unchanged code, pinned.
func TestMySQLReturningCountedInDatabase(t *testing.T) {
	a, mock := withMock(t)
	a.cfg.HTTPMaxRows = 2
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	// Three matching rows against max 2: refused after the count, before
	// the key select, the write and the RETURNING select.
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `status`=? FOR UPDATE").
		WithArgs("old").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(3)))
	mock.ExpectRollback()
	sc := a.DeleteCtx(ctx, "DELETE FROM `shop`.`items` WHERE `status`=? RETURNING `id`", "old")
	require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
	require.NoError(t, mock.ExpectationsWereMet())

	// Within max the key select is capped by LIMIT max: at most max rows.
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items` WHERE `status`=? FOR UPDATE").
		WithArgs("old").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(2)))
	mock.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE `status`=? LIMIT 2 FOR UPDATE").
		WithArgs("old").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(1)).AddRow(int64(2)))
	mock.ExpectExec("DELETE FROM `shop`.`items` WHERE `status`=?").
		WithArgs("old").
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	sc = a.DeleteCtx(ctx, "DELETE FROM `shop`.`items` WHERE `status`=? RETURNING `id`", "old")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"id":1},{"id":2}]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestMySQLCatalogFetchMaxRows(t *testing.T) {
	a, mock := withMock(t)
	a.cfg.HTTPMaxRows = 2
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	// The catalog listing SQL runs through the same QueryCtx sink, so max+1 catalog rows yield max.
	query := a.TableClause()
	mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"name", "schema", "owner"}).
		AddRow("a", "shop", "app").
		AddRow("b", "shop", "app").
		AddRow("c", "shop", "app"))
	sc := a.QueryCtx(ctx, query)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"name":"a","schema":"shop","owner":"app"},{"name":"b","schema":"shop","owner":"app"}]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

// wantScriptCount is the statement a write script is counted with: the
// script as a derived table that NO_MERGE keeps materialised, so every
// select-list expression is still evaluated and only one row comes back.
func wantScriptCount(query, columns string) string {
	return "SELECT /*+ NO_MERGE(prest_w) */ COUNT(*) FROM (\n" + query + "\n) AS prest_w" + columns
}

func scriptCountRows(n int64) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(n)
}

// A row-returning write script is counted in the database. MySQL reports 0
// rows affected for a statement that returns a result set, so the body stays
// {"rows_affected":0}; prestd reads one row instead of 5000 and runs no Exec.
func TestMySQLScriptWriteCountsInDatabase(t *testing.T) {
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	t.Run("terminator stripped and no Exec", func(t *testing.T) {
		a, mock := withMock(t)
		expectGuardedQuery(mock, scriptCount("SELECT * FROM t", "")).
			WillReturnRows(scriptCountRows(5000))

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", "SELECT * FROM t;", nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":0}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("bound values reach the count query on every write verb", func(t *testing.T) {
		for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
			a, mock := withMock(t)
			expectGuardedQuery(mock, scriptCount("SELECT * FROM t WHERE id > ?", "")).
				WithArgs(int64(3)).
				WillReturnRows(scriptCountRows(5000))

			sc := a.ExecuteScriptsCtx(dbCtx, method, "SELECT * FROM t WHERE id > ?", []any{int64(3)})
			require.NoError(t, sc.Err(), method)
			require.JSONEq(t, `{"rows_affected":0}`, string(sc.Bytes()), method)
			require.NoError(t, mock.ExpectationsWereMet(), method)
		}
	})

	t.Run("trailing comment after the terminator is cut", func(t *testing.T) {
		a, mock := withMock(t)
		expectGuardedQuery(mock, scriptCount("SELECT * FROM t", "")).
			WillReturnRows(scriptCountRows(5000))

		sc := a.ExecuteScripts("POST", "SELECT * FROM t; # note", nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":0}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// Statements that cannot be a derived table are refused while MySQL parses and
// resolves the wrap, before any row is produced, so today's Exec runs once.
// Any other error is returned and nothing runs a second time.
func TestMySQLScriptWriteFallback(t *testing.T) {
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	t.Run("1064 runs the bare statement once", func(t *testing.T) {
		a, mock := withMock(t)
		const stmt = "UPDATE `shop`.`items` SET `n` = ?"
		expectGuardedQuery(mock, scriptCount(stmt, "")).
			WithArgs(int64(1)).
			WillReturnError(&mysql.MySQLError{Number: 1064, Message: "You have an error in your SQL syntax"})
		mock.ExpectExec(stmt).
			WithArgs(int64(1)).
			WillReturnResult(sqlmock.NewResult(0, 2))

		sc := a.ExecuteScriptsCtx(dbCtx, "PUT", stmt, []any{int64(1)})
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":2}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("1060 rewraps with a column list", func(t *testing.T) {
		a, mock := withMock(t)
		const query = "SELECT * FROM `shop`.`items` JOIN `shop`.`tags` ON `items`.`id` = `tags`.`id`"
		expectGuardedQuery(mock, scriptCount(query, "")).
			WillReturnError(&mysql.MySQLError{Number: 1060, Message: "Duplicate column name 'id'"})
		mock.ExpectQuery("(\n" + query + "\n) LIMIT 0").
			WillReturnRows(sqlmock.NewRows([]string{"id", "name", "id"}))
		expectGuardedQuery(mock, scriptCount(query, " (`prest_c1`, `prest_c2`, `prest_c3`)")).
			WillReturnRows(scriptCountRows(7))

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", query, nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":0}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("1060 whose metadata fails falls back, where a SELECT is refused without Exec", func(t *testing.T) {
		a, mock := withMock(t)
		const query = "SELECT 1, 1"
		expectGuardedQuery(mock, scriptCount(query, "")).
			WillReturnError(&mysql.MySQLError{Number: 1060, Message: "Duplicate column name '1'"})
		mock.ExpectQuery("(\n" + query + "\n) LIMIT 0").
			WillReturnError(&mysql.MySQLError{Number: 1064, Message: "syntax"})

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", query, nil)
		require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("1060 whose metadata loses the connection is an error", func(t *testing.T) {
		a, mock := withMock(t)
		const query = "SELECT 1, 1"
		expectGuardedQuery(mock, scriptCount(query, "")).
			WillReturnError(&mysql.MySQLError{Number: 1060, Message: "Duplicate column name '1'"})
		mock.ExpectQuery("(\n" + query + "\n) LIMIT 0").WillReturnError(mysql.ErrInvalidConn)

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", query, nil)
		require.ErrorIs(t, sc.Err(), dberr.ErrUnavailable)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("runtime error 1365 is returned without Exec", func(t *testing.T) {
		a, mock := withMock(t)
		const query = "SELECT 1/0 FROM t"
		expectGuardedQuery(mock, scriptCount(query, "")).
			WillReturnError(&mysql.MySQLError{Number: 1365, Message: "Division by 0"})

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", query, nil)
		require.Error(t, sc.Err())
		require.Contains(t, sc.Err().Error(), "Division by 0")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	for _, code := range []uint16{3954, 1234, 1235, 1248} {
		t.Run(fmt.Sprintf("%d falls back, where SELECT INTO is refused without Exec", code), func(t *testing.T) {
			a, mock := withMock(t)
			const query = "SELECT n INTO OUTFILE '/tmp/x' FROM t"
			expectGuardedQuery(mock, scriptCount(query, "")).
				WillReturnError(&mysql.MySQLError{Number: code, Message: "refused in a derived table"})

			sc := a.ExecuteScriptsCtx(dbCtx, "POST", query, nil)
			require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
			require.NoError(t, mock.ExpectationsWereMet())
		})
		t.Run(fmt.Sprintf("%d runs an allowlisted bare statement once", code), func(t *testing.T) {
			a, mock := withMock(t)
			const query = "DELETE FROM t"
			expectGuardedQuery(mock, scriptCount(query, "")).
				WillReturnError(&mysql.MySQLError{Number: code, Message: "refused in a derived table"})
			mock.ExpectExec(query).WillReturnResult(sqlmock.NewResult(0, 11))

			sc := a.ExecuteScriptsCtx(dbCtx, "POST", query, nil)
			require.NoError(t, sc.Err())
			require.JSONEq(t, `{"rows_affected":11}`, string(sc.Bytes()))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("failed cut retries the plain trim, then falls back once", func(t *testing.T) {
		a, mock := withMock(t)
		const query = "UPDATE t SET a = 'x; # y'"
		// The cut text is an unterminated string: its guard prepare fails, so
		// its wrap is never sent.
		mock.ExpectPrepare("UPDATE t SET a = 'x").
			WillReturnError(&mysql.MySQLError{Number: 1064, Message: "syntax"})
		expectGuardedQuery(mock, scriptCount(query, "")).
			WillReturnError(&mysql.MySQLError{Number: 1064, Message: "syntax"})
		mock.ExpectExec(query).WillReturnResult(sqlmock.NewResult(0, 1))

		sc := a.ExecuteScriptsCtx(dbCtx, "PATCH", query, nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("failed cut retries the plain trim, which nests", func(t *testing.T) {
		a, mock := withMock(t)
		const query = "SELECT * FROM t WHERE a = 'x; -- y'"
		// The cut wrap prepares as a bare text in this mock but is refused when
		// nested, and the plain trim is tried next.
		expectGuardedQuery(mock, scriptCount("SELECT * FROM t WHERE a = 'x", "")).
			WillReturnError(&mysql.MySQLError{Number: 1064, Message: "syntax"})
		expectGuardedQuery(mock, scriptCount(query, "")).
			WillReturnRows(scriptCountRows(3))

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", query, nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":0}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("unknown database alias", func(t *testing.T) {
		a, mock := withMock(t)
		ctx := context.WithValue(context.Background(), pctx.DBNameKey, "other")

		sc := a.ExecuteScriptsCtx(ctx, "POST", "SELECT 1", nil)
		require.Error(t, sc.Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// CRUD writes keep their single Exec: the count wrap is for write scripts
// only, so InsertCtx, UpdateCtx and DeleteCtx never send a COUNT query.
func TestMySQLCRUDWriteNoCountWrap(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `shop`.`items`(`name`) VALUES(?)").
		WithArgs("ada").
		WillReturnResult(sqlmock.NewResult(4, 1))
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint"))
	mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id`= ? LIMIT 1").
		WithArgs(int64(4)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(4), "ada"))
	mock.ExpectCommit()
	sc := a.InsertCtx(ctx, "INSERT INTO `shop`.`items`(`name`) VALUES(?)", "ada")
	require.NoError(t, sc.Err())

	mock.ExpectExec("UPDATE `shop`.`items` SET `name`=?").
		WithArgs("bea").
		WillReturnResult(sqlmock.NewResult(0, 3))
	sc = a.UpdateCtx(ctx, "UPDATE `shop`.`items` SET `name`=?", "bea")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":3}`, string(sc.Bytes()))

	mock.ExpectExec("DELETE FROM `shop`.`items` WHERE `id`=?").
		WithArgs(int64(4)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	sc = a.DeleteCtx(ctx, "DELETE FROM `shop`.`items` WHERE `id`=?", int64(4))
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

// Every wrap of statement text (the budgeted window, its LIMIT 0 metadata and
// EXISTS probes, and the write-script count) nests text that a script renders
// from request data. Text that is not one complete statement could close the
// derived table early and drop the LIMIT. The bare text is prepared first;
// when it fails, no wrapped statement is ever sent.
func TestMySQLQueryCtxRefusesWrapBreakout(t *testing.T) {
	// Closes "(SELECT * FROM (" and prest_i, so the bound LIMITs would apply to
	// a dummy derived table instead of big.
	const dropsLimit = "SELECT * FROM big) AS a) AS prest_q CROSS JOIN (SELECT * FROM (SELECT 1"
	syntaxErr := &mysql.MySQLError{Number: 1064, Message: "You have an error in your SQL syntax near ') AS a'"}
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	t.Run("budgeted window", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(3)
		mock.ExpectPrepare(dropsLimit).WillReturnError(syntaxErr)

		sc := a.QueryCtx(rowbudget.WithBudget(dbCtx, b), dropsLimit)
		require.EqualError(t, sc.Err(), "statement cannot run as a bounded read")
		require.Equal(t, 3, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("budgeted EXISTS probe on an exhausted budget", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(0)
		mock.ExpectPrepare(dropsLimit).WillReturnError(syntaxErr)

		sc := a.QueryCtx(rowbudget.WithBudget(dbCtx, b), dropsLimit)
		require.EqualError(t, sc.Err(), "statement cannot run as a bounded read")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("other guard errors keep their mapping", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(3)
		mock.ExpectPrepare(dropsLimit).WillReturnError(mysql.ErrInvalidConn)

		sc := a.QueryCtx(rowbudget.WithBudget(dbCtx, b), dropsLimit)
		require.ErrorIs(t, sc.Err(), dberr.ErrUnavailable)
		require.Equal(t, 3, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("write-script count falls back, where the SELECT is refused without Exec", func(t *testing.T) {
		a, mock := withMock(t)
		mock.ExpectPrepare(dropsLimit).WillReturnError(syntaxErr)

		sc := a.ExecuteScriptsCtx(dbCtx, "POST", dropsLimit, nil)
		require.ErrorIs(t, sc.Err(), errUncountedWriteRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// The write-script fallback set adds 1234 and 3954 to the GET set, which
// stays as it was.
func TestMySQLScriptUnwrappableErrors(t *testing.T) {
	require.Equal(t, map[uint16]bool{1060: true, 1064: true, 1235: true, 1248: true}, unboundableErrors)
	require.Equal(t, map[uint16]bool{1060: true, 1064: true, 1234: true, 1235: true, 1248: true, 3954: true},
		scriptUnwrappableErrors)
}

// The MySQL trim knows '#' comments and the '-- ' rule (a space or control
// character after the dashes), and never cuts /*! or /*+, which MySQL runs.
func TestMySQLTrimTerminator(t *testing.T) {
	tests := []struct {
		description string
		in          string
		plain       string
		cut         string
	}{
		{"nothing to trim", "SELECT 1", "SELECT 1", "SELECT 1"},
		{"terminator and spaces", "SELECT 1;  ", "SELECT 1", "SELECT 1"},
		{"line comment after terminator", "SELECT 1; -- c", "SELECT 1; -- c", "SELECT 1"},
		{"dashes at the end are a comment", "SELECT 1; --", "SELECT 1; --", "SELECT 1"},
		{"dashes without a space are not a comment", "SELECT 1; --c", "SELECT 1; --c", "SELECT 1; --c"},
		{"block comment after terminator", "SELECT 1; /* c */\n", "SELECT 1; /* c */", "SELECT 1"},
		{"hash comment after terminator", "SELECT 1; # c", "SELECT 1; # c", "SELECT 1"},
		{"hash comments over lines", "SELECT 1; # a\n# b\n", "SELECT 1; # a\n# b", "SELECT 1"},
		{"comment before the last terminator stays", "SELECT 1 -- a; -- b", "SELECT 1 -- a; -- b", "SELECT 1 -- a"},
		{"cut inside a string", "SELECT 'a; --b'", "SELECT 'a; --b'", "SELECT 'a; --b'"},
		{"cut inside a string with a hash", "SELECT 'a; # b'", "SELECT 'a; # b'", "SELECT 'a"},
		{"executable comment is not cut", "SELECT 1; /*!80000 x */", "SELECT 1; /*!80000 x */", "SELECT 1; /*!80000 x */"},
		{"optimizer hint is not cut", "SELECT 1; /*+ x */", "SELECT 1; /*+ x */", "SELECT 1; /*+ x */"},
		{"block comments do not nest", "SELECT 1; /* a /* b */ c */", "SELECT 1; /* a /* b */ c */", "SELECT 1; /* a /* b */ c */"},
		{"unterminated block comment is not cut", "SELECT 1; /* c", "SELECT 1; /* c", "SELECT 1; /* c"},
	}
	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			plain, cut := trimTerminator(tc.in)
			require.Equal(t, tc.plain, plain)
			require.Equal(t, tc.cut, cut)
		})
	}
}
