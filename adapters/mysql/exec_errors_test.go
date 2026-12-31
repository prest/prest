package mysql

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/prest/prest/v2/adapters/mysql/statements"
	"github.com/prest/prest/v2/batchvalues"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/stretchr/testify/require"
)

func TestWrapDriverAccessErrorsHideServerText(t *testing.T) {
	t.Parallel()
	for _, num := range []uint16{1142, 1044, 1049} {
		err := wrapDriver(&mysql.MySQLError{Number: num, Message: "denied for user 'prest'@'172.17.0.1'"})
		require.ErrorIs(t, err, dberr.ErrRelationNotFound, num)
		require.NotContains(t, err.Error(), "@", num)
		require.NotContains(t, err.Error(), "prest", num)
	}
	err := wrapDriver(&mysql.MySQLError{Number: 1146, Message: "Table 'shop.nope' doesn't exist"})
	require.ErrorIs(t, err, dberr.ErrRelationNotFound)
	require.Contains(t, err.Error(), "shop.nope")
}

// S34: MySQL integrity errors become a typed dberr.IntegrityError and drop the
// server text, which names the table, the constraint and the key value.
func TestWrapDriverIntegrityViolation(t *testing.T) {
	t.Parallel()
	sqlState := [5]byte{'2', '3', '0', '0', '0'}
	cases := []struct {
		number uint16
		state  [5]byte
		want   dberr.IntegrityKind
	}{
		{1216, sqlState, dberr.IntegrityForeignKey},
		{1217, sqlState, dberr.IntegrityForeignKey},
		{1451, sqlState, dberr.IntegrityForeignKey},
		{1452, sqlState, dberr.IntegrityForeignKey},
		{1062, sqlState, dberr.IntegrityUnique},
		{1022, sqlState, dberr.IntegrityUnique},
		{1557, sqlState, dberr.IntegrityUnique},
		{1586, sqlState, dberr.IntegrityUnique},
		{1761, sqlState, dberr.IntegrityUnique},
		{1762, sqlState, dberr.IntegrityUnique},
		{1169, sqlState, dberr.IntegrityUnique},
		{1048, sqlState, dberr.IntegrityNotNull},
		{1364, [5]byte{'H', 'Y', '0', '0', '0'}, dberr.IntegrityNotNull},
		{3819, [5]byte{'H', 'Y', '0', '0', '0'}, dberr.IntegrityCheck},
	}
	for _, tc := range cases {
		in := &mysql.MySQLError{
			Number:   tc.number,
			SQLState: tc.state,
			Message:  "Cannot add or update a child row: a foreign key constraint fails (`shop`.`hidden_tbl`, CONSTRAINT `fk_secret`)",
		}
		err := wrapDriver(in)
		require.Equal(t, tc.want, dberr.Integrity(err), tc.number)
		require.ErrorIs(t, err, dberr.ErrIntegrityViolation, tc.number)
		require.NotContains(t, err.Error(), "hidden_tbl", tc.number)
		require.NotContains(t, err.Error(), "fk_secret", tc.number)
	}

	// Regression: non-integrity numbers keep their existing mapping.
	other := wrapDriver(&mysql.MySQLError{Number: 1064, SQLState: [5]byte{'4', '2', '0', '0', '0'}, Message: "syntax"})
	require.Equal(t, dberr.IntegrityNone, dberr.Integrity(other))
	require.EqualError(t, other, "Error 1064 (42000): syntax")
	notFound := wrapDriver(&mysql.MySQLError{Number: 1146, SQLState: [5]byte{'4', '2', 'S', '0', '2'}, Message: "Table 'shop.nope' doesn't exist"})
	require.ErrorIs(t, notFound, dberr.ErrRelationNotFound)
	require.Equal(t, dberr.IntegrityNone, dberr.Integrity(notFound))
	denied := wrapDriver(&mysql.MySQLError{Number: 1142, Message: "denied for user 'prest'@'host'"})
	require.ErrorIs(t, denied, dberr.ErrRelationNotFound)
}

// S40: MySQL write refusals outside the integrity class name the hidden view,
// its base table or the denied column; they become a typed refusal kind and
// the server text is dropped.
func TestWrapDriverWriteRefusal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		number uint16
		state  [5]byte
		want   dberr.IntegrityKind
	}{
		{1369, [5]byte{'H', 'Y', '0', '0', '0'}, dberr.IntegrityViewCheck},
		{1143, [5]byte{'4', '2', '0', '0', '0'}, dberr.IntegrityPrivilege},
		{1356, [5]byte{'H', 'Y', '0', '0', '0'}, dberr.IntegrityViewInvalid},
		{1288, [5]byte{'H', 'Y', '0', '0', '0'}, dberr.IntegrityViewNotWritable},
		{1393, [5]byte{'H', 'Y', '0', '0', '0'}, dberr.IntegrityViewNotWritable},
		{1394, [5]byte{'H', 'Y', '0', '0', '0'}, dberr.IntegrityViewNotWritable},
		{1395, [5]byte{'H', 'Y', '0', '0', '0'}, dberr.IntegrityViewNotWritable},
		{1471, [5]byte{'H', 'Y', '0', '0', '0'}, dberr.IntegrityViewNotWritable},
	}
	for _, tc := range cases {
		in := &mysql.MySQLError{
			Number:   tc.number,
			SQLState: tc.state,
			Message:  "CHECK OPTION failed 'shop.hidden_view' on column 'secret_col' of table 'hidden_base'",
		}
		err := wrapDriver(in)
		require.Equal(t, tc.want, dberr.Integrity(err), tc.number)
		require.ErrorIs(t, err, dberr.ErrIntegrityViolation, tc.number)
		for _, leak := range []string{"hidden_view", "hidden_base", "secret_col", "shop"} {
			require.NotContains(t, err.Error(), leak, tc.number)
		}
	}

	// Pin: 1142 keeps its earlier fixed mapping, a relation-not-found with no
	// server text.
	denied := wrapDriver(&mysql.MySQLError{Number: 1142, SQLState: [5]byte{'4', '2', '0', '0', '0'}, Message: "INSERT command denied to user 'prest'@'host' for table 'hidden_view'"})
	require.ErrorIs(t, denied, dberr.ErrRelationNotFound)
	require.Equal(t, dberr.IntegrityNone, dberr.Integrity(denied))
	require.EqualError(t, denied, "relation not found")

	// Pin: a SIGNAL with a non-integrity SQLSTATE passes through unchanged (S44).
	signal := &mysql.MySQLError{Number: 1644, SQLState: [5]byte{'4', '5', '0', '0', '0'}, Message: "trigger said no"}
	require.Same(t, signal, wrapDriver(signal))
	require.Equal(t, dberr.IntegrityNone, dberr.Integrity(wrapDriver(signal)))

	// Pin: a SIGNAL with an integrity SQLSTATE is masked by the class-23 fallback.
	masked := wrapDriver(&mysql.MySQLError{Number: 1644, SQLState: [5]byte{'2', '3', '0', '0', '0'}, Message: "hidden_view refused"})
	require.Equal(t, dberr.IntegrityOther, dberr.Integrity(masked))
	require.NotContains(t, masked.Error(), "hidden_view")
}

func TestWrapDriverUnavailable(t *testing.T) {
	t.Parallel()
	dial := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	for _, in := range []error{dial, fmt.Errorf("connect: %w", dial), mysql.ErrInvalidConn} {
		err := wrapDriver(in)
		require.ErrorIs(t, err, dberr.ErrUnavailable)
		require.NotContains(t, err.Error(), "dial")
		require.NotContains(t, err.Error(), "refused")
	}
	// Already-wrapped errors are not wrapped twice.
	once := wrapDriver(dial)
	require.Equal(t, once.Error(), wrapDriver(once).Error())
	require.Equal(t, errBodyEmpty, wrapDriver(errBodyEmpty))
}

func TestQueryUnavailableSurfacesSentinel(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectQuery("SELECT 1").WillReturnError(mysql.ErrInvalidConn)
	sc := a.QueryCtx(context.Background(), "SELECT 1")
	require.ErrorIs(t, sc.Err(), dberr.ErrUnavailable)
}

func TestDBFromCtxConnectFailureIsUnavailable(t *testing.T) {
	restore := SetDBConnectForTest(func(string, string) (*sqlx.DB, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	})
	t.Cleanup(restore)
	a := New(testCfg()).(*Adapter)
	a.SetDatabase("shop")
	_, err := a.dbFromCtx(context.Background())
	require.ErrorIs(t, err, dberr.ErrUnavailable)
	require.NotContains(t, err.Error(), "dial")
	require.ErrorIs(t, a.Ping(context.Background()), dberr.ErrUnavailable)
}

func TestBatchInsertCopyDefaultMarkers(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `shop`.`items`(`name`,`qty`) VALUES(?,DEFAULT),(?,?)").
		WithArgs("a", "b", 2).
		WillReturnResult(sqlmock.NewResult(10, 2))
	mock.ExpectQuery("SELECT @@auto_increment_increment").
		WillReturnRows(sqlmock.NewRows([]string{"@@auto_increment_increment"}).AddRow(int64(1)))
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint"))
	mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id` IN (?,?) LIMIT 2").
		WithArgs(int64(10), int64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "qty"}).AddRow(int64(10), "a", int64(1)).AddRow(int64(11), "b", int64(2)))
	mock.ExpectCommit()
	sc := a.BatchInsertCopyCtx(ctx, "alias", "shop", "items", []string{"`name`", "`qty`"}, "a", batchvalues.DefaultValue{}, "b", 2)
	require.NoError(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestBatchInsertValuesDefaultMarkers(t *testing.T) {
	a, mock := withMock(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `shop`.`items`(`name`,`qty`) VALUES(?,DEFAULT),(?,?)").
		WithArgs("a", "b", 2).
		WillReturnResult(sqlmock.NewResult(10, 2))
	mock.ExpectQuery("SELECT @@auto_increment_increment").
		WillReturnRows(sqlmock.NewRows([]string{"@@auto_increment_increment"}).AddRow(int64(1)))
	mock.ExpectQuery(statements.PKColumns).
		WithArgs("shop", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"}).AddRow("id", "auto_increment", "bigint"))
	mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id` IN (?,?) LIMIT 2").
		WithArgs(int64(10), int64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "qty"}).AddRow(int64(10), "a", int64(1)).AddRow(int64(11), "b", int64(2)))
	mock.ExpectCommit()
	sc := a.BatchInsertValuesCtx(ctx, "INSERT INTO `shop`.`items`(`name`,`qty`) VALUES(?,DEFAULT),(?,?)", "a", batchvalues.DefaultValue{}, "b", 2)
	require.NoError(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
	require.False(t, errors.Is(sc.Err(), dberr.ErrUnavailable))
}

func TestBatchFallbackOmitsDefaultMarkers(t *testing.T) {
	// A record that left a column out must not echo the DEFAULT marker back as {}.
	buf, err := batchFallback([]string{"a", "b"}, []any{1, batchvalues.DefaultValue{}, batchvalues.DefaultValue{}, 2}, nil, 0, noCharge)
	require.NoError(t, err)
	require.JSONEq(t, `[{"a":1},{"b":2}]`, string(buf))
}

// A value the column cannot take is marked, so a cursor can be refused for it.
// The text and every other class stay as they were.
func TestWrapDriverValueErrors(t *testing.T) {
	t.Parallel()
	for number, message := range map[uint16]string{
		1267: "Illegal mix of collations (latin1_swedish_ci,IMPLICIT) and (utf8mb4_0900_ai_ci,COERCIBLE) for operation '>'",
		1292: "Incorrect datetime value: 'x' for column 'at' at row 1",
		1525: "Incorrect DATE value: 'x'",
		3854: "Cannot convert string 'forged...' from utf8mb4 to latin1",
		3988: "Conversion from collation utf8mb4_0900_ai_ci into latin1_swedish_ci impossible for parameter",
	} {
		in := &mysql.MySQLError{Number: number, SQLState: [5]byte{'H', 'Y', '0', '0', '0'}, Message: message}
		for _, err := range []error{wrapDriver(in), wrapDriver(wrapDriver(in)), wrapDriver(fmt.Errorf("read: %w", in))} {
			require.ErrorIs(t, err, dberr.ErrValue, number)
			require.ErrorIs(t, err, in, number)
			require.Contains(t, err.Error(), in.Error(), number)
			require.Equal(t, number, mysqlErrorNumber(err))
			require.Equal(t, dberr.IntegrityNone, dberr.Integrity(err), number)
			require.NotErrorIs(t, err, dberr.ErrUnavailable, number)
			require.NotErrorIs(t, err, dberr.ErrRelationNotFound, number)
		}
		require.EqualError(t, wrapDriver(in), in.Error())
		once := wrapDriver(in)
		require.Same(t, once, wrapDriver(once), "marked once, not twice")
	}
	for _, number := range []uint16{1038, 1054, 1062, 1064, 1143, 1146, 1205, 1213, 1317, 3024, 1040} {
		require.NotErrorIs(t, wrapDriver(&mysql.MySQLError{Number: number}), dberr.ErrValue, number)
	}
	integrity := wrapDriver(&mysql.MySQLError{Number: 1292, SQLState: [5]byte{'2', '3', '0', '0', '0'}})
	require.Equal(t, dberr.IntegrityOther, dberr.Integrity(integrity))
	require.NotErrorIs(t, integrity, dberr.ErrValue)
}

// A read the server gave up on is marked; its text and other classes stay.
func TestWrapDriverTimeouts(t *testing.T) {
	t.Parallel()
	for number, message := range map[uint16]string{
		1205: "Lock wait timeout exceeded; try restarting transaction",
		1317: "Query execution was interrupted",
		3024: "Query execution was interrupted, maximum statement execution time exceeded",
		3572: "Statement aborted because lock(s) could not be acquired immediately and NOWAIT is set.",
	} {
		in := &mysql.MySQLError{Number: number, SQLState: [5]byte{'H', 'Y', '0', '0', '0'}, Message: message}
		for _, err := range []error{wrapDriver(in), wrapDriver(wrapDriver(in)), wrapDriver(fmt.Errorf("read: %w", in))} {
			require.ErrorIs(t, err, dberr.ErrTimeout, number)
			require.ErrorIs(t, err, in, number)
			require.Contains(t, err.Error(), in.Error(), number)
			require.Equal(t, number, mysqlErrorNumber(err))
			require.Equal(t, dberr.IntegrityNone, dberr.Integrity(err), number)
			require.NotErrorIs(t, err, dberr.ErrValue, number)
			require.NotErrorIs(t, err, dberr.ErrUnavailable, number)
			require.NotErrorIs(t, err, dberr.ErrRelationNotFound, number)
			require.False(t, dberr.IsUnavailable(err), number)
		}
		require.EqualError(t, wrapDriver(in), in.Error())
		once := wrapDriver(in)
		require.Same(t, once, wrapDriver(once), "marked once, not twice")
	}
	for _, number := range []uint16{1038, 1040, 1054, 1062, 1064, 1143, 1146, 1213, 1267, 1292, 1525, 3988} {
		require.NotErrorIs(t, wrapDriver(&mysql.MySQLError{Number: number}), dberr.ErrTimeout, number)
	}
}
