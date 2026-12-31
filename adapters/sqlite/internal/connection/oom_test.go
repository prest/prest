package connection

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/stretchr/testify/require"
)

// driverText is the driver's own panic value: a string type that is an error.
type driverText string

func (e driverText) Error() string { return string(e) }

const outOfMemory = driverText("sqlite3: out of memory")

// fakeEngine behaves like the real driver after SQLite runs out of memory:
// the failing call panics, and so does the reset that follows it.
type fakeEngine struct {
	panicIn string
	value   any
	opened  int
	closed  int
	calls   []string
}

func (e *fakeEngine) call(name string) {
	e.calls = append(e.calls, name)
	reading := e.panicIn == "next" || e.panicIn == "scan"
	if e.panicIn == name || (reading && name == "close rows" && e.opened == 1) {
		panic(e.value)
	}
}

func (e *fakeEngine) Connect(context.Context) (driver.Conn, error) {
	e.opened++
	return &fakeConn{fakeEngine: e}, nil
}
func (e *fakeEngine) Driver() driver.Driver { return nil }

type fakeConn struct{ *fakeEngine }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("PrepareContext expected")
}
func (c *fakeConn) PrepareContext(context.Context, string) (driver.Stmt, error) {
	c.call("prepare")
	return &fakeStmt{c.fakeEngine}, nil
}
func (c *fakeConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	c.call("exec")
	return driver.RowsAffected(7), nil
}
func (c *fakeConn) CheckNamedValue(*driver.NamedValue) error { return nil }
func (c *fakeConn) Close() error                             { c.closed++; return nil }
func (c *fakeConn) Begin() (driver.Tx, error)                { return nil, errors.New("BeginTx expected") }
func (c *fakeConn) IsValid() bool                            { return true }
func (c *fakeConn) ResetSession(context.Context) error       { return nil }
func (c *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.call("begin")
	return c, nil
}
func (c *fakeConn) Raw() *sqlite3.Conn { return nil }
func (c *fakeConn) Commit() error      { c.call("commit"); return nil }
func (c *fakeConn) Rollback() error    { c.call("rollback"); return nil }

type fakeStmt struct{ *fakeEngine }

func (s *fakeStmt) Close() error                               { s.call("close stmt"); return nil }
func (s *fakeStmt) NumInput() int                              { return -1 }
func (s *fakeStmt) CheckNamedValue(*driver.NamedValue) error   { return nil }
func (s *fakeStmt) Exec([]driver.Value) (driver.Result, error) { return nil, errors.New("unused") }
func (s *fakeStmt) Query([]driver.Value) (driver.Rows, error)  { return nil, errors.New("unused") }
func (s *fakeStmt) ExecContext(context.Context, []driver.NamedValue) (driver.Result, error) {
	s.call("exec stmt")
	return driver.RowsAffected(8), nil
}
func (s *fakeStmt) QueryContext(context.Context, []driver.NamedValue) (driver.Rows, error) {
	s.call("query")
	return &fakeRows{fakeEngine: s.fakeEngine}, nil
}

type fakeRows struct {
	*fakeEngine
	done bool
}

func (r *fakeRows) Columns() []string                     { return []string{"n"} }
func (r *fakeRows) Close() error                          { r.call("close rows"); return nil }
func (r *fakeRows) ColumnTypeDatabaseTypeName(int) string { return "KIND" }
func (r *fakeRows) ColumnTypeNullable(int) (bool, bool)   { return true, true }
func (r *fakeRows) ColumnTypeScanType(int) reflect.Type   { return reflect.TypeFor[int64]() }
func (r *fakeRows) Next([]driver.Value) error             { return errors.New("NextRow expected") }
func (r *fakeRows) NextRow() error {
	r.call("next")
	if r.done {
		return io.EOF
	}
	r.done = true
	return nil
}
func (r *fakeRows) ScanColumn(scan driver.ScanContext, _ int, dest any) error {
	r.call("scan")
	return sql.ConvertAssign(scan, dest, int64(1))
}

func guardedPool(t *testing.T, e *fakeEngine) *sql.DB {
	t.Helper()
	db := sql.OpenDB(&connector{Connector: e})
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func readOne(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "SELECT n")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return err
		}
	}
	return rows.Err()
}

func within(t *testing.T, run func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- errors.New("panicked")
			}
		}()
		done <- run()
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the read never answers")
		return nil
	}
}

func TestOutOfMemoryIsAnErrorAndDropsTheConnection(t *testing.T) {
	t.Parallel()
	for _, call := range []string{"prepare", "begin", "query", "next", "scan", "close rows", "close stmt", "rollback"} {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			e := &fakeEngine{panicIn: call, value: outOfMemory}
			db := guardedPool(t, e)
			err := within(t, func() error { return readOne(context.Background(), db) })
			if call != "close rows" && call != "close stmt" && call != "rollback" {
				require.ErrorIs(t, err, sqlite3.NOMEM)
			}
			require.Equal(t, 1, e.closed, "the connection keeps the memory it took, so it must go")

			e.panicIn = ""
			require.NoError(t, within(t, func() error { return readOne(context.Background(), db) }))
			require.Equal(t, 2, e.opened)
		})
	}
}

func TestOutOfMemoryOnWrite(t *testing.T) {
	t.Parallel()
	for call, write := range map[string]func(db *sql.DB) error{
		"exec": func(db *sql.DB) error { _, err := db.Exec("x"); return err },
		"exec stmt": func(db *sql.DB) error {
			st, err := db.Prepare("x")
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			_, err = st.Exec()
			return err
		},
		"commit": func(db *sql.DB) error {
			tx, err := db.Begin()
			if err != nil {
				return err
			}
			return tx.Commit()
		},
	} {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			e := &fakeEngine{panicIn: call, value: outOfMemory}
			db := guardedPool(t, e)
			require.ErrorIs(t, within(t, func() error { return write(db) }), sqlite3.NOMEM)
			require.Equal(t, 1, e.closed)
			e.panicIn = ""
			require.NoError(t, within(t, func() error { return write(db) }))
		})
	}
}

func TestAnotherPanicIsNotHidden(t *testing.T) {
	t.Parallel()
	for _, value := range []any{"sqlite3: out of memory", driverText("sqlite3: assertion failed")} {
		db := guardedPool(t, &fakeEngine{panicIn: "exec", value: value})
		require.PanicsWithValue(t, value, func() { _, _ = db.Exec("x") })
	}
}

func TestGuardKeepsTheDriverAnswers(t *testing.T) {
	t.Parallel()
	e := &fakeEngine{}
	db := guardedPool(t, e)
	rows, err := db.Query("SELECT n")
	require.NoError(t, err)
	types, err := rows.ColumnTypes()
	require.NoError(t, err)
	require.Equal(t, "KIND", types[0].DatabaseTypeName())
	nullable, known := types[0].Nullable()
	require.True(t, nullable && known)
	require.Equal(t, reflect.TypeFor[int64](), types[0].ScanType())
	require.True(t, rows.Next())
	var n int
	require.NoError(t, rows.Scan(&n))
	require.Equal(t, 1, n)
	require.False(t, rows.Next())
	require.NoError(t, rows.Close())
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(inner any) error {
		_, ok := inner.(interface{ Raw() *sqlite3.Conn })
		require.True(t, ok, "the driver's own connection stays reachable")
		return nil
	}))
	require.NoError(t, conn.Close())
	res, err := db.Exec("x")
	require.NoError(t, err)
	affected, _ := res.RowsAffected()
	require.EqualValues(t, 7, affected)
	require.Equal(t, 1, e.opened, "a healthy connection is reused")
	require.Zero(t, e.closed)
}

type refusingConnector struct{ driver.Connector }

func (refusingConnector) Connect(context.Context) (driver.Conn, error) { return nil, sqlite3.CANTOPEN }

type bareConn struct{ driver.Conn }

type bareConnector struct{ driver.Connector }

func (c bareConnector) Connect(context.Context) (driver.Conn, error) {
	return bareConn{&fakeConn{&fakeEngine{}}}, nil
}

func TestConnectorFailures(t *testing.T) {
	t.Parallel()
	_, err := (&connector{Connector: refusingConnector{}}).Connect(context.Background())
	require.ErrorIs(t, err, sqlite3.CANTOPEN)

	_, err = (&connector{Connector: bareConnector{}}).Connect(context.Background())
	require.ErrorIs(t, err, errDriverShape)

	e := &fakeEngine{}
	_, err = (&connector{Connector: e, prepare: func(context.Context, driver.Conn) error { return errStep }}).Connect(context.Background())
	require.ErrorIs(t, err, errStep)
	require.Equal(t, 1, e.closed)
}
