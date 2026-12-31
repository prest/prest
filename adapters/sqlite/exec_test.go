package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/ncruces/go-sqlite3"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters/sqlite/internal/catalog"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/prest/prest/v2/rowbudget"
	"github.com/prest/prest/v2/template"
)

// recorder is a driver that writes down what reaches it. sqlmock ignores
// sql.TxOptions and does not show how many rows were stepped.
type recorder struct {
	mu     sync.Mutex
	events []string
	rows   int
	onExec func(query string)
}

func (r *recorder) note(event string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *recorder) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func (r *recorder) Connect(context.Context) (driver.Conn, error) { return &recorderConn{r}, nil }
func (r *recorder) Driver() driver.Driver                        { return nil }

type recorderConn struct{ *recorder }

func (c *recorderConn) Prepare(query string) (driver.Stmt, error) {
	return &recorderStmt{c.recorder, query}, nil
}
func (c *recorderConn) Close() error              { c.note("close conn"); return nil }
func (c *recorderConn) Begin() (driver.Tx, error) { return nil, errors.New("BeginTx expected") }
func (c *recorderConn) IsValid() bool             { return true }
func (c *recorderConn) ResetSession(context.Context) error {
	return nil
}
func (c *recorderConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	event := "begin write"
	if opts.ReadOnly {
		event = "begin read-only"
	}
	if opts.Isolation != driver.IsolationLevel(sql.LevelDefault) {
		event += " with an isolation level"
	}
	c.note(event)
	return c, nil
}
func (c *recorderConn) Commit() error   { c.note("commit"); return nil }
func (c *recorderConn) Rollback() error { c.note("rollback"); return nil }

type recorderStmt struct {
	*recorder
	query string
}

func (s *recorderStmt) Close() error  { return nil }
func (s *recorderStmt) NumInput() int { return -1 }
func (s *recorderStmt) Exec([]driver.Value) (driver.Result, error) {
	s.note("exec " + s.query)
	if s.onExec != nil {
		s.onExec(s.query)
	}
	return driver.RowsAffected(0), nil
}
func (s *recorderStmt) Query([]driver.Value) (driver.Rows, error) {
	s.note("query")
	return &recorderRows{recorder: s.recorder, left: s.rows}, nil
}

type recorderRows struct {
	*recorder
	left int
}

func (r *recorderRows) Columns() []string { return []string{"id"} }
func (r *recorderRows) Close() error      { r.note("close rows"); return nil }
func (r *recorderRows) Next(dest []driver.Value) error {
	if r.left == 0 {
		r.note("end")
		return io.EOF
	}
	r.left--
	r.note("step")
	dest[0] = int64(1)
	return nil
}

func withRecorder(t *testing.T, rows int) (*Adapter, *recorder) {
	t.Helper()
	rec := &recorder{rows: rows}
	db := sql.OpenDB(rec)
	t.Cleanup(func() { _ = db.Close() })
	a := New(testCfg()).(*Adapter)
	require.NoError(t, a.conn.InjectDBForTest(sqlx.NewDb(db, "recorder")))
	return a, rec
}

func TestQuery_ReadOnlyAndStopsAfterOneRowTooMany(t *testing.T) {
	t.Parallel()
	a, rec := withRecorder(t, 1000)
	a.cfg.HTTPMaxRows = 2

	sc := a.Query("SELECT id FROM t")

	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"id":1},{"id":1}]`, string(sc.Bytes()))
	require.Equal(t, []string{
		"begin read-only", "query", "step", "step", "step", "close rows", "rollback",
	}, rec.seen())
}

func TestQueryCount_ReadOnly(t *testing.T) {
	t.Parallel()
	a, rec := withRecorder(t, 1)
	sc := a.QueryCount("SELECT COUNT(*) FROM t")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"count":1}`, string(sc.Bytes()))
	require.Equal(t, "begin read-only", rec.seen()[0])
	require.Equal(t, "rollback", rec.seen()[len(rec.seen())-1])
}

func TestTransactionUsesTheDefaultIsolation(t *testing.T) {
	t.Parallel()
	a, rec := withRecorder(t, 0)
	tx, err := a.GetTransactionCtx(context.Background())
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	require.Equal(t, []string{"begin write", "rollback"}, rec.seen())
}

func TestQuery_RowBudget(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		budget, rows  int
		body          string
		tooMany       bool
		wantRemaining int
		steps         int
	}{
		"under the grant returns the rest":  {budget: 3, rows: 1, body: `[{"id":1}]`, wantRemaining: 2, steps: 1},
		"exactly the grant is served":       {budget: 2, rows: 2, body: `[{"id":1},{"id":1}]`, wantRemaining: 0, steps: 2},
		"one row over the grant is refused": {budget: 2, rows: 50, tooMany: true, wantRemaining: 2, steps: 3},
		"no grant and no row is empty":      {budget: 0, rows: 0, body: `[]`, wantRemaining: 0, steps: 0},
		"no grant and a row is refused":     {budget: 0, rows: 50, tooMany: true, wantRemaining: 0, steps: 1},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, rec := withRecorder(t, tc.rows)
			budget := rowbudget.New(tc.budget)
			sc := a.QueryCtx(rowbudget.WithBudget(context.Background(), budget), "SELECT id FROM t")
			if tc.tooMany {
				require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
			} else {
				require.NoError(t, sc.Err())
				require.JSONEq(t, tc.body, string(sc.Bytes()))
			}
			require.Equal(t, tc.wantRemaining, budget.Remaining())
			steps := 0
			for _, event := range rec.seen() {
				if event == "step" {
					steps++
				}
			}
			require.Equal(t, tc.steps, steps)
		})
	}
}

func TestQuery_ErrorReturnsTheBudget(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT 1").WillReturnError(sqlite3.BUSY)
	mock.ExpectRollback()
	budget := rowbudget.New(5)
	sc := a.QueryCtx(rowbudget.WithBudget(context.Background(), budget), "SELECT 1")
	require.ErrorIs(t, sc.Err(), dberr.ErrUnavailable)
	require.Equal(t, 5, budget.Remaining())
}

func TestQuery_ErrorsAreMapped(t *testing.T) {
	a, mock := withMock(t)

	mock.ExpectBegin()
	mock.ExpectQuery("DELETE FROM t").WillReturnError(sqlite3.READONLY)
	mock.ExpectRollback()
	var integrity *dberr.IntegrityError
	require.ErrorAs(t, a.Query("DELETE FROM t").Err(), &integrity)
	require.Equal(t, dberr.IntegrityPrivilege, integrity.Kind)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM t").WithArgs("x").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1).RowError(0, sqlite3.CORRUPT))
	mock.ExpectRollback()
	require.ErrorIs(t, a.Query("SELECT id FROM t", "x").Err(), dberr.ErrUnavailable)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COUNT(*) FROM t").WillReturnError(sqlite3.LOCKED)
	mock.ExpectRollback()
	require.ErrorIs(t, a.QueryCount("SELECT COUNT(*) FROM t").Err(), dberr.ErrUnavailable)

	mock.ExpectBegin().WillReturnError(sqlite3.IOERR)
	require.ErrorIs(t, a.Query("SELECT 1").Err(), dberr.ErrUnavailable)
}

func TestQuery_CancelledRequest(t *testing.T) {
	a, _ := withMock(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, a.QueryCtx(ctx, "SELECT 1").Err(), context.Canceled)
}

// refuseAfter allows n charges and refuses the rest.
type refuseAfter struct{ left int }

func (r *refuseAfter) Charge(int64) error {
	if r.left == 0 {
		return requestbudget.ErrExhausted
	}
	r.left--
	return nil
}

func TestQuery_RefusedSendReachesNothing(t *testing.T) {
	a, mock := withMock(t)
	ctx := requestbudget.With(context.Background(), &refuseAfter{})
	mock.ExpectBegin()
	mock.ExpectRollback()
	require.ErrorIs(t, a.QueryCtx(ctx, "SELECT 1").Err(), requestbudget.ErrExhausted)
	mock.ExpectBegin()
	mock.ExpectRollback()
	require.ErrorIs(t, a.QueryCountCtx(ctx, "SELECT 1").Err(), requestbudget.ErrExhausted)
}

func TestShowTable(t *testing.T) {
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectQuery(catalog.ShowTable).WithArgs("items", "main").
		WillReturnRows(sqlmock.NewRows([]string{"column_name"}).AddRow("id"))
	mock.ExpectRollback()
	sc := a.ShowTable("main", "items")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"column_name":"id"}]`, string(sc.Bytes()))

	// Unlike the listing, one named table does not hide its error.
	mock.ExpectBegin()
	mock.ExpectQuery(catalog.ShowTable).WithArgs("stale", "main").WillReturnError(sqlite3.ERROR)
	mock.ExpectRollback()
	require.Error(t, a.ShowTable("main", "stale").Err())
}

func expectTables(mock sqlmock.Sqlmock, names ...string) {
	rows := sqlmock.NewRows([]string{"name"})
	for _, name := range names {
		rows.AddRow(name)
	}
	mock.ExpectBegin()
	mock.ExpectQuery(catalog.TableNames).WillReturnRows(rows)
}

func expectColumns(mock sqlmock.Sqlmock, table string, columns ...string) {
	rows := sqlmock.NewRows([]string{"table_name", "column_name"})
	for _, column := range columns {
		rows.AddRow(table, column)
	}
	mock.ExpectQuery(catalog.ShowTable).WithArgs(table, "main").WillReturnRows(rows)
}

func TestShowColumns_SkipsAStaleView(t *testing.T) {
	a, mock := withMock(t)
	expectTables(mock, "a", "stale", "late", "empty", "b")
	expectColumns(mock, "a", "x", "y")
	mock.ExpectQuery(catalog.ShowTable).WithArgs("stale", "main").WillReturnError(sqlite3.ERROR)
	mock.ExpectQuery(catalog.ShowTable).WithArgs("late", "main").
		WillReturnRows(sqlmock.NewRows([]string{"column_name"}).AddRow("z").RowError(0, sqlite3.ERROR))
	expectColumns(mock, "empty")
	expectColumns(mock, "b", "x")
	mock.ExpectRollback()

	sc := a.ShowColumnsCtx(context.Background())

	require.NoError(t, sc.Err())
	require.Equal(t,
		`[{"column_name":"x","table_name":"a"},{"column_name":"y","table_name":"a"},{"column_name":"x","table_name":"b"}]`,
		string(sc.Bytes()))
}

func TestShowColumns_FailsOnAnyOtherError(t *testing.T) {
	a, mock := withMock(t)
	expectTables(mock, "a", "b")
	expectColumns(mock, "a", "x")
	mock.ExpectQuery(catalog.ShowTable).WithArgs("b", "main").WillReturnError(sqlite3.BUSY)
	mock.ExpectRollback()
	require.ErrorIs(t, a.ShowColumnsCtx(context.Background()).Err(), dberr.ErrUnavailable)

	mock.ExpectBegin()
	mock.ExpectQuery(catalog.TableNames).WillReturnError(sqlite3.BUSY)
	mock.ExpectRollback()
	require.ErrorIs(t, a.ShowColumnsCtx(context.Background()).Err(), dberr.ErrUnavailable)

	mock.ExpectBegin()
	mock.ExpectQuery(catalog.TableNames).
		WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("a").RowError(0, sqlite3.IOERR))
	mock.ExpectRollback()
	require.ErrorIs(t, a.ShowColumnsCtx(context.Background()).Err(), dberr.ErrUnavailable)

	mock.ExpectBegin()
	mock.ExpectQuery(catalog.TableNames).WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow(nil))
	mock.ExpectRollback()
	require.Error(t, a.ShowColumnsCtx(context.Background()).Err())
}

func TestShowColumns_NoTables(t *testing.T) {
	a, mock := withMock(t)
	expectTables(mock)
	mock.ExpectRollback()
	sc := a.ShowColumnsCtx(context.Background())
	require.NoError(t, sc.Err())
	require.Equal(t, "[]", string(sc.Bytes()))
}

func TestShowColumns_RowLimitCoversAllTables(t *testing.T) {
	a, mock := withMock(t)
	a.cfg.HTTPMaxRows = 3
	expectTables(mock, "a", "b", "never")
	expectColumns(mock, "a", "x", "y")
	expectColumns(mock, "b", "x", "y")
	mock.ExpectRollback()
	sc := a.ShowColumnsCtx(context.Background())
	require.NoError(t, sc.Err())
	require.Equal(t,
		`[{"column_name":"x","table_name":"a"},{"column_name":"y","table_name":"a"},{"column_name":"x","table_name":"b"}]`,
		string(sc.Bytes()))

	expectTables(mock, "a", "b", "never")
	expectColumns(mock, "a", "x", "y")
	expectColumns(mock, "b", "x", "y")
	mock.ExpectRollback()
	budget := rowbudget.New(3)
	ctx := rowbudget.WithBudget(context.Background(), budget)
	require.ErrorIs(t, a.ShowColumnsCtx(ctx).Err(), dberr.ErrTooManyRows)
	require.Equal(t, 3, budget.Remaining())
}

func truncatedCtx(budget int) (context.Context, *rowbudget.Budget, *rowbudget.Truncation) {
	b := rowbudget.New(budget)
	truncation := rowbudget.NewTruncation(2, "LIMIT 2 OFFSET 0")
	return rowbudget.WithTruncation(rowbudget.WithBudget(context.Background(), b), truncation), b, truncation
}

func TestQuery_Truncation(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		budget, rows  int
		body          string
		tooMany       bool
		hit           bool
		wantRemaining int
	}{
		"one row more than the limit is cut to the limit": {budget: 2, rows: 3, body: `[{"id":1},{"id":1}]`, hit: true},
		"exactly the limit is not a cut":                  {budget: 2, rows: 2, body: `[{"id":1},{"id":1}]`},
		"a partly spent budget still refuses":             {budget: 1, rows: 3, tooMany: true, wantRemaining: 1},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, _ := withRecorder(t, tc.rows)
			a.cfg.HTTPMaxRows = 2
			ctx, budget, truncation := truncatedCtx(tc.budget)

			sc := a.QueryCtx(ctx, "SELECT id FROM t LIMIT 2 OFFSET 0")

			if tc.tooMany {
				require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
			} else {
				require.NoError(t, sc.Err())
				require.JSONEq(t, tc.body, string(sc.Bytes()))
			}
			require.Equal(t, tc.hit, truncation.Hit())
			require.True(t, truncation.Probed())
			require.Equal(t, tc.wantRemaining, budget.Remaining())
		})
	}
}

func TestQuery_TruncationSQLAndErrors(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	a.cfg.HTTPMaxRows = 2
	ctx, budget, truncation := truncatedCtx(2)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM t LIMIT 3 OFFSET 0").WillReturnError(sqlite3.BUSY)
	mock.ExpectRollback()
	require.ErrorIs(t, a.QueryCtx(ctx, "SELECT id FROM t LIMIT 2 OFFSET 0").Err(), dberr.ErrUnavailable)
	require.False(t, truncation.Hit())
	require.Equal(t, 2, budget.Remaining())

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM t LIMIT 2 OFFSET 0").WillReturnRows(probeRows())
	mock.ExpectRollback()
	plain := rowbudget.WithBudget(context.Background(), rowbudget.New(2))
	require.NoError(t, a.QueryCtx(plain, "SELECT id FROM t LIMIT 2 OFFSET 0").Err())

	unlooked := rowbudget.NewTruncation(2, "LIMIT 2 OFFSET 0")
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM t LIMIT 2 OFFSET 0").WillReturnRows(probeRows())
	mock.ExpectRollback()
	require.NoError(t, a.QueryCtx(rowbudget.WithTruncation(context.Background(), unlooked), "SELECT id FROM t LIMIT 2 OFFSET 0").Err())
	require.False(t, unlooked.Probed())
}

func TestShowColumns_TruncationStillRefuses(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	a.cfg.HTTPMaxRows = 2
	ctx, budget, truncation := truncatedCtx(2)
	expectTables(mock, "a")
	expectColumns(mock, "a", "x", "y", "z")
	mock.ExpectRollback()

	require.ErrorIs(t, a.ShowColumnsCtx(ctx).Err(), dberr.ErrTooManyRows)
	require.False(t, truncation.Hit())
	require.Equal(t, 2, budget.Remaining())
}

func TestShowTable_TruncationStillRefuses(t *testing.T) {
	t.Parallel()
	a, _ := withRecorder(t, 3)
	a.cfg.HTTPMaxRows = 2
	ctx, budget, truncation := truncatedCtx(2)

	require.ErrorIs(t, a.ShowTableCtx(ctx, "main", "t").Err(), dberr.ErrTooManyRows)
	require.False(t, truncation.Hit())
	require.Equal(t, 2, budget.Remaining())
}

func TestPaginateIfPossible_CapsOversizePage(t *testing.T) {
	t.Parallel()
	a, _ := withMock(t)
	req, err := http.NewRequest(http.MethodGet, "/t?_page=2&_page_size=12000", nil)
	require.NoError(t, err)

	page, err := a.PaginateIfPossible(req)
	require.NoError(t, err)
	require.Equal(t, "LIMIT 10000 OFFSET 10000", page)
}

func TestParseScriptTemplate_RecordsCappedPage(t *testing.T) {
	t.Parallel()
	a, _ := withMock(t)
	a.cfg.HTTPMaxRows = 5
	cuts := &template.PageCuts{}

	sql, _, err := a.ParseScriptTemplate("q", `SELECT 1 {{limitOffset "2" "6"}}`, map[string]any{template.PageCutsKey: cuts})
	require.NoError(t, err)
	require.Equal(t, "SELECT 1 LIMIT 5 OFFSET 5", sql)
	require.Equal(t, []string{"LIMIT 5 OFFSET 5"}, cuts.Clauses())
}
