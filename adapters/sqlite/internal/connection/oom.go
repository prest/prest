package connection

import (
	"context"
	"database/sql/driver"
	"errors"

	"github.com/ncruces/go-sqlite3"
)

var errDriverShape = errors.New("sqlite driver lacks a method the pool needs")

type (
	driverConn interface {
		driver.Conn
		driver.ConnBeginTx
		driver.ConnPrepareContext
		driver.ExecerContext
		driver.NamedValueChecker
		driver.Validator
		driver.SessionResetter
		Raw() *sqlite3.Conn
	}
	driverStmt interface {
		driver.Stmt
		driver.StmtExecContext
		driver.StmtQueryContext
		driver.NamedValueChecker
	}
	driverRows interface {
		driver.RowsColumnScanner
		driver.RowsColumnTypeScanType
		driver.RowsColumnTypeDatabaseTypeName
		driver.RowsColumnTypeNullable
	}
)

type connector struct {
	driver.Connector
	prepare func(context.Context, driver.Conn) error
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	opened, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	inner, err := as[driverConn](opened)
	if err == nil && c.prepare != nil {
		err = c.prepare(ctx, opened)
	}
	if err != nil {
		_ = opened.Close()
		return nil, err
	}
	return &guardedConn{driverConn: inner}, nil
}

type guardedConn struct {
	driverConn
	exhausted bool
}

func (c *guardedConn) guard(err *error) {
	thrown := recover()
	if thrown == nil {
		return
	}
	if cause, ok := thrown.(error); !ok || cause.Error() != sqlite3.NOMEM.Error() {
		panic(thrown)
	}
	c.exhausted = true
	*err = sqlite3.NOMEM
}

func (c *guardedConn) IsValid() bool { return !c.exhausted && c.driverConn.IsValid() }

func (c *guardedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (tx driver.Tx, err error) {
	defer c.guard(&err)
	inner, err := c.driverConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &guardedTx{Tx: inner, conn: c}, nil
}

func (c *guardedConn) PrepareContext(ctx context.Context, query string) (stmt driver.Stmt, err error) {
	defer c.guard(&err)
	prepared, err := c.driverConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	inner, err := as[driverStmt](prepared)
	if err != nil {
		return nil, err
	}
	return &guardedStmt{driverStmt: inner, conn: c}, nil
}

func (c *guardedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (res driver.Result, err error) {
	defer c.guard(&err)
	return c.driverConn.ExecContext(ctx, query, args)
}

type guardedTx struct {
	driver.Tx
	conn *guardedConn
}

func (t *guardedTx) Commit() (err error) {
	defer t.conn.guard(&err)
	return t.Tx.Commit()
}

func (t *guardedTx) Rollback() (err error) {
	defer t.conn.guard(&err)
	return t.Tx.Rollback()
}

type guardedStmt struct {
	driverStmt
	conn *guardedConn
}

func (s *guardedStmt) Close() (err error) {
	defer s.conn.guard(&err)
	return s.driverStmt.Close()
}

func (s *guardedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (res driver.Result, err error) {
	defer s.conn.guard(&err)
	return s.driverStmt.ExecContext(ctx, args)
}

func (s *guardedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (rows driver.Rows, err error) {
	defer s.conn.guard(&err)
	opened, err := s.driverStmt.QueryContext(ctx, args)
	if err != nil {
		return nil, err
	}
	inner, err := as[driverRows](opened)
	if err != nil {
		return nil, err
	}
	return &guardedRows{driverRows: inner, conn: s.conn}, nil
}

type guardedRows struct {
	driverRows
	conn *guardedConn
}

func (r *guardedRows) NextRow() (err error) {
	defer r.conn.guard(&err)
	return r.driverRows.NextRow()
}

func (r *guardedRows) ScanColumn(scan driver.ScanContext, index int, dest any) (err error) {
	defer r.conn.guard(&err)
	return r.driverRows.ScanColumn(scan, index, dest)
}

func (r *guardedRows) Close() (err error) {
	defer r.conn.guard(&err)
	return r.driverRows.Close()
}

func as[T any](value any) (T, error) {
	typed, ok := value.(T)
	if !ok {
		return typed, errDriverShape
	}
	return typed, nil
}
