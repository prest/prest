package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/batchvalues"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
)

func batchRequest(t *testing.T, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	require.NoError(t, err)
	return req
}

// Records with different keys: columns are the union of all keys and a missing
// key renders DEFAULT, so the column default applies (NOT NULL columns with a
// default keep working) and no value from a later record is dropped.
func TestParseBatchInsertRequest_KeyUnion(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()
	colsName, placeholders, values, err := adapter.ParseBatchInsertRequest(
		batchRequest(t, `[{"a":"x"},{"b":"y"}]`))
	require.NoError(t, err)
	require.Equal(t, `"a","b"`, colsName)
	require.Equal(t, "($1,DEFAULT),(DEFAULT,$2)", placeholders)
	require.Equal(t, []interface{}{"x", batchvalues.DefaultValue{}, batchvalues.DefaultValue{}, "y"}, values)
}

// Uniform records keep the historical output: sequential placeholders, no markers.
func TestParseBatchInsertRequest_Uniform(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()
	colsName, placeholders, values, err := adapter.ParseBatchInsertRequest(
		batchRequest(t, `[{"name":"a","tags":["t1","t2"]},{"name":"b","tags":["t3"]}]`))
	require.NoError(t, err)
	require.Equal(t, `"name","tags"`, colsName)
	require.Equal(t, "($1,$2),($3,$4)", placeholders)
	require.Equal(t, []interface{}{"a", `{"t1","t2"}`, "b", `{"t3"}`}, values)
	require.False(t, batchvalues.HasDefaults(values))
}

// A record key that is not a valid identifier is rejected before any SQL is built.
func TestParseBatchInsertRequest_InvalidIdentifier(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()
	_, _, _, err := adapter.ParseBatchInsertRequest(
		batchRequest(t, `[{"a":1},{"b\"; DROP TABLE x; --":2}]`))
	require.ErrorIs(t, err, ErrInvalidIdentifier)
}

// Empty set and malformed JSON keep returning errors.
func TestParseBatchInsertRequest_Errors(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()
	_, _, _, err := adapter.ParseBatchInsertRequest(batchRequest(t, `[]`))
	require.ErrorIs(t, err, ErrBodyEmpty)

	_, _, _, err = adapter.ParseBatchInsertRequest(batchRequest(t, `{`))
	require.Error(t, err)
}

func cappedAdapter(max int) *postgres {
	cfg := defaultTestConf()
	cfg.HTTPMaxBatchRecords = max
	return testAdapter(cfg)
}

func recordsBody(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"a":%d}`, i)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// sparseBody returns records with disjoint keys: each record is small, but the
// union of columns times the record count is what the builders allocate.
func sparseBody(records, keysPerRecord int) string {
	parts := make([]string, records)
	for r := range parts {
		keys := make([]string, keysPerRecord)
		for k := range keys {
			keys[k] = fmt.Sprintf(`"c%d_%d":1`, r, k)
		}
		parts[r] = "{" + strings.Join(keys, ",") + "}"
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func requireBatchLimit(t *testing.T, err error, kind string) {
	t.Helper()
	var limitErr *batchvalues.LimitError
	require.True(t, errors.As(err, &limitErr), "want *batchvalues.LimitError, got %v", err)
	require.Equal(t, kind, limitErr.Kind)
}

// The record cap is enforced while decoding and the cell cap before any value
// is allocated, so a batch over either limit never reaches SQL building.
func TestBatchRecordCap(t *testing.T) {
	t.Parallel()

	adapter := cappedAdapter(3)

	// Exactly the cap: three records parse as before.
	_, placeholders, values, err := adapter.ParseBatchInsertRequest(batchRequest(t, recordsBody(3)))
	require.NoError(t, err)
	require.Equal(t, "($1),($2),($3)", placeholders)
	require.Len(t, values, 3)

	// One record over the cap is refused with the typed limit error.
	_, _, values, err = adapter.ParseBatchInsertRequest(batchRequest(t, recordsBody(4)))
	requireBatchLimit(t, err, batchvalues.KindRecords)
	require.Nil(t, values)

	// A malformed 4th element still yields the limit error: it was never decoded.
	_, _, _, err = adapter.ParseBatchInsertRequest(batchRequest(t, `[{"a":1},{"a":2},{"a":3},{"a":`))
	requireBatchLimit(t, err, batchvalues.KindRecords)

	// Three sparse records of 51 keys each: 3 x 153 union columns = 459 cells > 300.
	cols, _, values, err := adapter.ParseBatchInsertRequest(batchRequest(t, sparseBody(3, 51)))
	requireBatchLimit(t, err, batchvalues.KindCells)
	require.Nil(t, values)
	require.Empty(t, cols)

	// A nil config uses the default cap of 10000 records.
	_, _, values, err = New(nil).ParseBatchInsertRequest(batchRequest(t, recordsBody(4)))
	require.NoError(t, err)
	require.Len(t, values, 4)
}

// ParseBatchInsertRequest is shared by the VALUES and COPY paths: the COPY
// header does not bypass the caps.
func TestBatchCopyRecordCap(t *testing.T) {
	t.Parallel()

	adapter := cappedAdapter(3)
	req := batchRequest(t, recordsBody(4))
	req.Header.Set("Prest-Batch-Method", "copy")
	_, _, values, err := adapter.ParseBatchInsertRequest(req)
	requireBatchLimit(t, err, batchvalues.KindRecords)
	require.Nil(t, values)

	req = batchRequest(t, sparseBody(3, 51))
	req.Header.Set("Prest-Batch-Method", "copy")
	_, _, _, err = adapter.ParseBatchInsertRequest(req)
	requireBatchLimit(t, err, batchvalues.KindCells)
}

// DEFAULT markers are SQL-only: the executor binds just the real values.
func TestBatchInsertValuesCtx_DropsDefaultMarkers(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	sql := `INSERT INTO "test"."public"."users"("a","b") VALUES($1,DEFAULT),(DEFAULT,$2)`
	ctxMock.ExpectBegin()
	ctxMock.ExpectPrepare(`INSERT INTO "test"."public"."users"`).
		ExpectQuery().
		WithArgs("x", "y").
		WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).
			AddRow(int64(2), []byte(`{"a":"x"}`)).
			AddRow(int64(2), []byte(`{"b":"y"}`)))
	ctxMock.ExpectCommit()

	sc := adapter.BatchInsertValuesCtx(ctx, sql, "x", batchvalues.DefaultValue{}, batchvalues.DefaultValue{}, "y")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"a":"x"},{"b":"y"}]`, string(sc.Bytes()))
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

// Non-context variant binds only real values too.
func TestBatchInsertValues_DropsDefaultMarkers(t *testing.T) {
	adapter, mock := withSQLMock(t)
	sql := `INSERT INTO "test"."public"."users"("a","b") VALUES($1,DEFAULT),(DEFAULT,$2)`
	mock.ExpectBegin()
	mock.ExpectPrepare(`INSERT INTO "test"."public"."users"`).
		ExpectQuery().
		WithArgs("x", "y").
		WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).
			AddRow(int64(1), []byte(`{"a":"x"}`)))
	mock.ExpectCommit()

	sc := adapter.BatchInsertValues(sql, "x", batchvalues.DefaultValue{}, batchvalues.DefaultValue{}, "y")
	require.NoError(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

// oldBatchResponse is the batch response assembly before S91: the oracle the
// linear assembly must match byte for byte.
func oldBatchResponse(rows [][]byte) []byte {
	jsonData := []byte("[")
	for _, data := range rows {
		if !bytes.Equal(jsonData, []byte("[")) {
			jsonData = []byte(fmt.Sprintf("%s,%s", jsonData, data))
			continue
		}
		jsonData = append(jsonData, data...)
	}
	return append(jsonData, ']')
}

func batchRows(n int) [][]byte {
	rows := make([][]byte, n)
	for i := range rows {
		rows[i] = []byte(fmt.Sprintf(`{"a":%d}`, i))
	}
	return rows
}

// The batch response keeps its bytes and is assembled in linear time and
// allocation: doubling the returned rows at most 2.5x the allocation.
func TestBatchResponseLinear(t *testing.T) {
	sql := `INSERT INTO "public"."t"("a") VALUES($1)`
	run := func(t *testing.T, rows [][]byte, ctxPath bool) (allocation, []byte) {
		t.Helper()
		adapter, mock := withSQLMock(t)
		result := jsonRows(rows)
		mock.ExpectBegin()
		mock.ExpectPrepare(`INSERT INTO "public"."t"`).ExpectQuery().WillReturnRows(result)
		mock.ExpectCommit()
		a, out := measure(func() interface{} {
			if ctxPath {
				return adapter.BatchInsertValuesCtx(context.Background(), sql, 1)
			}
			return adapter.BatchInsertValues(sql, 1)
		})
		sc := out.(interface {
			Err() error
			Bytes() []byte
		})
		require.NoError(t, sc.Err())
		require.NoError(t, mock.ExpectationsWereMet())
		return a, sc.Bytes()
	}
	for _, ctxPath := range []bool{true, false} {
		t.Run(fmt.Sprintf("ctx=%v", ctxPath), func(t *testing.T) {
			for _, n := range []int{1, 2, 1000} {
				rows := batchRows(n)
				_, got := run(t, rows, ctxPath)
				require.Equal(t, string(oldBatchResponse(rows)), string(got), "rows=%d", n)
			}
			const n = 2000
			one, _ := run(t, batchRows(n), ctxPath)
			two, _ := run(t, batchRows(2*n), ctxPath)
			t.Logf("alloc(%d)=%d alloc(%d)=%d ratio=%.2f", n, one.total, 2*n, two.total, float64(two.total)/float64(one.total))
			require.LessOrEqual(t, float64(two.total), decodeBoundLinearX*float64(one.total))
		})
	}
}

// COPY has no DEFAULT keyword: heterogeneous records fail fast, no transaction opened.
func TestBatchInsertCopy_RejectsDefaultMarkers(t *testing.T) {
	adapter, mock := withSQLMock(t)

	sc := adapter.BatchInsertCopy(defaultMockDB, "public", "users", []string{`"a"`, `"b"`},
		"x", batchvalues.DefaultValue{}, batchvalues.DefaultValue{}, "y")
	require.EqualError(t, sc.Err(), errCopyRequiresUniformKeys.Error())
	require.NoError(t, mock.ExpectationsWereMet())

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, defaultMockDB)
	sc = adapter.BatchInsertCopyCtx(ctx, defaultMockDB, "public", "users", []string{`"a"`, `"b"`},
		"x", batchvalues.DefaultValue{}, batchvalues.DefaultValue{}, "y")
	require.EqualError(t, sc.Err(), "copy batch requires every record to have the same keys")
	require.NoError(t, mock.ExpectationsWereMet())
}

const (
	answerSweepCap         = 64 << 20
	answerFixedAllowance   = 64 << 10
	answerTightFactor      = 1.5
	answerTightSlack       = 64 << 10
	answerSmallRowMax      = 1 << 10
	answerSmallRowsMin     = 1000
	answerSweepRowsMax     = 4096
	returningInsertSQL     = `INSERT INTO "public"."t"("a") VALUES($1)`
	returningInsertPattern = `INSERT INTO "public"\."t"`
	returningUpdateSQL     = `UPDATE "public"."t" SET "data"=$1 RETURNING *`
	returningUpdatePattern = `UPDATE "public"\."t"`
)

var (
	errAnswerRefused = errors.New("write answer refused")
	returningColumns = []string{"id", "score", "ok", "gone", "at", "name", "data"}
)

// sequenceCharger records every charge and refuses the refuseAt-th one
// (1-based; 0 never refuses). The driver send charge is transient: it is
// recorded in sends, kept out of charges, and refused only when refuseSend is
// set.
type sequenceCharger struct {
	charges    []int64
	refuseAt   int
	sends      []int64
	refuseSend bool
}

func (c *sequenceCharger) Charge(n int64) error {
	c.charges = append(c.charges, n)
	if c.refuseAt > 0 && len(c.charges) == c.refuseAt {
		return errAnswerRefused
	}
	return nil
}

func (c *sequenceCharger) ChargeTransient(n int64) error {
	c.sends = append(c.sends, n)
	if c.refuseSend {
		return errAnswerRefused
	}
	return nil
}

func (c *sequenceCharger) total() int64 {
	var t int64
	for _, n := range c.charges {
		t += n
	}
	return t
}

// digitRow is a row_to_json row of exactly size bytes (size >= 7): one key
// holding a number of size-6 digits, the shape a numeric 1e131000 expands to.
func digitRow(size int) []byte {
	return []byte(`{"a":` + strings.Repeat("9", size-6) + `}`)
}

func digitRows(n, size int) [][]byte {
	rows := make([][]byte, n)
	for i := range rows {
		rows[i] = digitRow(size)
	}
	return rows
}

// jsonRows are the rows of a capped insert: the inserted-row count, then the
// row object. No inserted row still answers one row, with a count of zero.
func jsonRows(rows [][]byte) *sqlmock.Rows {
	r := sqlmock.NewRows([]string{"n", "j"})
	if len(rows) == 0 {
		return r.AddRow(int64(0), nil)
	}
	for _, row := range rows {
		r.AddRow(int64(len(rows)), row)
	}
	return r
}

// countedAnswer puts the count column of a capped write before cols and rows.
func countedAnswer(cols []string, rows [][]driver.Value) ([]string, [][]driver.Value) {
	out := make([][]driver.Value, len(rows))
	for i, row := range rows {
		out[i] = append([]driver.Value{int64(len(rows))}, row...)
	}
	return append([]string{"n"}, cols...), out
}

// typedRows are update RETURNING rows of every type lib/pq hands back, with a
// data column of size digits (a jsonb or numeric value the database expanded).
func typedRows(n, size int) [][]driver.Value {
	digits := []byte(strings.Repeat("9", size))
	at := time.Date(2026, 12, 23, 4, 26, 0, 0, time.UTC)
	rows := make([][]driver.Value, n)
	for i := range rows {
		rows[i] = []driver.Value{
			int64(i), float64(i) + 0.5, i%2 == 0, nil,
			at.Add(time.Duration(i) * time.Nanosecond), []byte("name <&>  "), digits,
		}
	}
	return rows
}

func mockTypedRows(cols []string, rows [][]driver.Value) *sqlmock.Rows {
	cols, rows = countedAnswer(cols, rows)
	r := sqlmock.NewRows(cols)
	for _, row := range rows {
		r.AddRow(row...)
	}
	return r
}

// oldUpdateAnswer is the update RETURNING answer as queryReturning built it
// before the charge: one map per row, []byte as string, json.Marshal.
func oldUpdateAnswer(t *testing.T, cols []string, rows [][]driver.Value) string {
	t.Helper()
	var data []map[string]interface{}
	for _, row := range rows {
		m := make(map[string]interface{})
		for i, col := range cols {
			if b, ok := row[i].([]byte); ok {
				m[col] = string(b)
				continue
			}
			m[col] = row[i]
		}
		data = append(data, m)
	}
	out, err := json.Marshal(data)
	require.NoError(t, err)
	return string(out)
}

func joinedAnswer(rows [][]byte) string {
	return "[" + string(bytes.Join(rows, []byte(","))) + "]"
}

func chargedCtx(c requestbudget.Charger) context.Context {
	return requestbudget.With(context.Background(), c)
}

// expectTxWrite declares one write in the adapter-owned transaction: BEGIN, the
// statement returning rows, and COMMIT, or ROLLBACK when commit is false.
func expectTxWrite(mock sqlmock.Sqlmock, pattern string, rows *sqlmock.Rows, commit bool) {
	mock.ExpectBegin()
	mock.ExpectPrepare(pattern).WillBeClosed().ExpectQuery().WillReturnRows(rows)
	if commit {
		mock.ExpectCommit()
		return
	}
	mock.ExpectRollback()
}

// gcOff stops the collector for the rest of the test so that no sync.Pool is
// emptied in the middle of a measurement, and restores it in Cleanup. The
// setting is process-wide: callers never run in parallel.
func gcOff(t *testing.T) {
	old := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(old) })
}

// totalAlloc runs fn three times on a collected heap and returns the least it
// allocated. Noise only adds (a first call's lazy setup, a background
// goroutine of an earlier test), so the least is the call's own cost.
func totalAlloc(fn func()) int64 {
	least := int64(math.MaxInt64)
	for range 3 {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		least = min(least, int64(after.TotalAlloc-before.TotalAlloc))
	}
	return least
}

// readAllRows reads every row through database/sql in a transaction, as the
// adapter does, and keeps nothing.
func readAllRows(db *sql.DB, SQL string, typed bool) error {
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, SQL)
	if err != nil {
		return err
	}
	rows, err := stmt.QueryContext(ctx, 1)
	if err != nil {
		return err
	}
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	var raw sql.RawBytes
	vals := make([]any, len(cols))
	dest := make([]any, len(cols))
	for i := range dest {
		dest[i] = &raw
		if typed {
			dest[i] = &vals[i]
		}
	}
	for rows.Next() {
		if err = rows.Scan(dest...); err != nil {
			return err
		}
	}
	if err = rows.Close(); err != nil {
		return err
	}
	if err = stmt.Close(); err != nil {
		return err
	}
	return tx.Commit()
}

// answerConnector is an in-memory database/sql driver for the sweeps: every
// query returns the same preset rows, handed over without a copy, so what a
// run allocates is database/sql's work plus the code under test. sqlmock is
// not used here because it copies every []byte value and builds diagnostics
// whose size depends on the rows, which would swamp the measurement.
type answerConnector struct {
	cols []string
	rows [][]driver.Value
}

func (c *answerConnector) Connect(context.Context) (driver.Conn, error) { return answerConn{c}, nil }
func (c *answerConnector) Driver() driver.Driver                        { return answerDriver{c} }

type answerDriver struct{ c *answerConnector }

func (d answerDriver) Open(string) (driver.Conn, error) { return answerConn(d), nil }

type answerConn struct{ c *answerConnector }

func (cn answerConn) Prepare(string) (driver.Stmt, error) { return answerStmt(cn), nil }
func (answerConn) Close() error                           { return nil }
func (answerConn) Begin() (driver.Tx, error)              { return answerTx{}, nil }

type answerTx struct{}

func (answerTx) Commit() error   { return nil }
func (answerTx) Rollback() error { return nil }

type answerStmt struct{ c *answerConnector }

func (answerStmt) Close() error  { return nil }
func (answerStmt) NumInput() int { return -1 }
func (answerStmt) Exec([]driver.Value) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}
func (s answerStmt) Query([]driver.Value) (driver.Rows, error) { return &answerRows{c: s.c}, nil }

type answerRows struct {
	c *answerConnector
	i int
}

func (r *answerRows) Columns() []string { return r.c.cols }
func (r *answerRows) Close() error      { return nil }
func (r *answerRows) Next(dest []driver.Value) error {
	if r.i >= len(r.c.rows) {
		return io.EOF
	}
	copy(dest, r.c.rows[r.i])
	r.i++
	return nil
}

func answerDB(t *testing.T, cols []string, rows [][]driver.Value) *sql.DB {
	t.Helper()
	db := sql.OpenDB(&answerConnector{cols: cols, rows: rows})
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.Ping())
	return db
}

func byteRows(rows [][]byte) [][]driver.Value {
	out := make([][]driver.Value, len(rows))
	for i, row := range rows {
		out[i] = []driver.Value{row}
	}
	return out
}

// answerAdapter is an adapter whose default pool is answerDB.
func answerAdapter(t *testing.T, cols []string, rows [][]driver.Value) *postgres {
	t.Helper()
	pg := New(defaultTestConf()).(*postgres)
	pg.conn.SetDatabase(defaultMockDB)
	pg.conn.InjectDBForTest(pg.conn.GetURI(defaultMockDB), sqlx.NewDb(answerDB(t, cols, rows), "sqlmock"))
	t.Cleanup(func() { pg.conn.ResetPoolForTest() })
	pg.ClearStmt()
	t.Cleanup(pg.ClearStmt)
	return pg
}

// driverAlloc is what database/sql allocates to hand the rows over in a
// transaction, including its copy of one []byte value at a time into an
// interface (the driver-side row, S96). The answer build is the adapter's
// allocation minus this.
func driverAlloc(t *testing.T, cols []string, rows [][]driver.Value, typed bool) int64 {
	t.Helper()
	db := answerDB(t, cols, rows)
	var readErr error
	n := totalAlloc(func() { readErr = readAllRows(db, "Q", typed) })
	require.NoError(t, readErr)
	return n
}

type answerPoint struct{ rows, size int }

// answerGrid is reduced unless PREST_CHARGE_SWEEP=1, which adds every power
// of two of rows (1..4096) and of row size (sizeMin..128 KiB) with
// rows x size <= 64 MiB.
func answerGrid(reduced []answerPoint, sizeMin int) []answerPoint {
	if os.Getenv("PREST_CHARGE_SWEEP") != "1" {
		return reduced
	}
	grid := append([]answerPoint(nil), reduced...)
	for r := 1; r <= answerSweepRowsMax; r *= 2 {
		for s := sizeMin; s <= 1<<17; s *= 2 {
			if r*s <= answerSweepCap {
				grid = append(grid, answerPoint{r, s})
			}
		}
	}
	return grid
}

// requireAnswerCharge checks one sweep point: the charges cover what the
// answer build allocated beyond the driver (plus a fixed 64 KiB allowance for
// the work every write does whatever its answer: about 40 KiB measured, most
// of it the table-name regexp's backtracking state, which Go caps at 32 KiB
// per match, then the SQL text, the transaction and the scanner), and for many small
// rows they stay within 1.5x of it, so normal writes are not over-charged.
func requireAnswerCharge(t *testing.T, p answerPoint, charged, build int64) {
	t.Helper()
	t.Logf("rows=%d size=%d build=%d charged=%d ratio=%.3f", p.rows, p.size, build, charged, float64(charged)/float64(max(build, 1)))
	require.GreaterOrEqual(t, charged+answerFixedAllowance, build, "rows=%d size=%d", p.rows, p.size)
	if p.rows >= answerSmallRowsMin && p.size <= answerSmallRowMax {
		require.LessOrEqual(t, float64(charged), answerTightFactor*float64(build)+answerTightSlack, "rows=%d size=%d", p.rows, p.size)
	}
}

// The insert and batch answers hold what RETURNING row_to_json gives back,
// which the database may have expanded far beyond the body (a numeric
// 1e131000 is 131,001 digits). Each row is charged to the request's in-flight
// budget before it is kept and the final answer is charged exactly, inside a
// transaction the adapter owns, so a refused charge rolls the write back. The
// answer bytes stay those of before.
func TestReturningCharged(t *testing.T) {
	ops := []struct {
		name   string
		single bool
		run    func(a *postgres, ctx context.Context) adapters.Scanner
	}{
		{"insert", true, func(a *postgres, ctx context.Context) adapters.Scanner {
			return a.InsertCtx(ctx, returningInsertSQL, 1)
		}},
		{"batch", false, func(a *postgres, ctx context.Context) adapters.Scanner {
			return a.BatchInsertValuesCtx(ctx, returningInsertSQL, 1)
		}},
	}
	want := func(single bool, rows [][]byte) string {
		if single {
			return string(rows[0])
		}
		return joinedAnswer(rows)
	}

	// (a) Answers of 1, 2 and 1000 rows: same bytes as before, every row
	// charged at least its length, the batch's final answer charged at least
	// AllocBound of its length, and the write committed.
	t.Run("answers", func(t *testing.T) {
		for _, op := range ops {
			for _, p := range []answerPoint{{1, 128 << 10}, {2, 128 << 10}, {1000, 256}} {
				if op.single && p.rows > 1 {
					continue
				}
				rows := digitRows(p.rows, p.size)
				adapter, mock := withSQLMock(t)
				mock.MatchExpectationsInOrder(false)
				expectTxWrite(mock, returningInsertPattern, jsonRows(rows), true)
				c := &sequenceCharger{}
				sc := op.run(adapter, chargedCtx(c))
				require.NoError(t, sc.Err())
				answer := want(op.single, rows)
				require.Equal(t, answer, string(sc.Bytes()), "%s rows=%d", op.name, p.rows)

				held := int64(p.rows * p.size)
				minCharges := p.rows
				if !op.single {
					held += batchvalues.AllocBound(int64(len(answer)))
					minCharges++
				}
				require.GreaterOrEqual(t, len(c.charges), minCharges, "%s rows=%d", op.name, p.rows)
				require.GreaterOrEqual(t, c.total(), held, "%s rows=%d", op.name, p.rows)
				if !op.single {
					require.GreaterOrEqual(t, c.charges[len(c.charges)-1], batchvalues.AllocBound(int64(len(answer))))
				}
				require.NoError(t, mock.ExpectationsWereMet(), "%s rows=%d: BEGIN and COMMIT", op.name, p.rows)
			}
		}
	})

	// (b) A budget that refuses any one of the charges: the refusal comes back
	// through the scanner with no answer, and the write is rolled back.
	t.Run("refusal rolls back", func(t *testing.T) {
		for _, op := range ops {
			rows := digitRows(3, 1<<10)
			if op.single {
				rows = rows[:1]
			}
			adapter, mock := withSQLMock(t)
			expectTxWrite(mock, returningInsertPattern, jsonRows(rows), true)
			free := &sequenceCharger{}
			require.NoError(t, op.run(adapter, chargedCtx(free)).Err())
			require.NoError(t, mock.ExpectationsWereMet())
			require.NotEmpty(t, free.charges, op.name)
			for k := 1; k <= len(free.charges); k++ {
				adapter, mock := withSQLMock(t)
				expectTxWrite(mock, returningInsertPattern, jsonRows(rows), false)
				sc := op.run(adapter, chargedCtx(&sequenceCharger{refuseAt: k}))
				require.ErrorIs(t, sc.Err(), errAnswerRefused, "%s refuse at %d", op.name, k)
				require.Empty(t, sc.Bytes())
				require.NoError(t, mock.ExpectationsWereMet(), "%s refuse at %d", op.name, k)
			}

			// The send charge comes before the statement: refusing it rolls
			// the transaction back with no statement sent and no answer charge.
			adapter, mock = withSQLMock(t)
			mock.ExpectBegin()
			mock.ExpectPrepare(returningInsertPattern).WillBeClosed()
			mock.ExpectRollback()
			refused := &sequenceCharger{refuseSend: true}
			sc := op.run(adapter, chargedCtx(refused))
			require.ErrorIs(t, sc.Err(), errAnswerRefused, "%s send refused", op.name)
			require.Empty(t, sc.Bytes())
			require.Len(t, refused.sends, 1, op.name)
			require.Empty(t, refused.charges, op.name)
			require.NoError(t, mock.ExpectationsWereMet(), "%s send refused", op.name)
		}
	})

	// (c) Sweep: at every point the charges cover the answer build's total
	// allocation, and 10,000 small rows are charged close to what they cost.
	t.Run("sweep", func(t *testing.T) {
		gcOff(t)
		reduced := []answerPoint{{1, 1 << 17}, {2, 1 << 12}, {1000, 1 << 8}, {10000, 32}}
		for _, op := range ops {
			for _, p := range answerGrid(reduced, 1<<8) {
				if op.single && p.rows > 1 {
					continue
				}
				cols, rows := countedAnswer([]string{"j"}, byteRows(digitRows(p.rows, p.size)))
				base := driverAlloc(t, cols, rows, false)
				adapter := answerAdapter(t, cols, rows)
				c := &countingCharger{}
				ctx := chargedCtx(c)
				var sc adapters.Scanner
				got := totalAlloc(func() { c.total = 0; sc = op.run(adapter, ctx) })
				require.NoError(t, sc.Err())
				t.Logf("%s:", op.name)
				requireAnswerCharge(t, p, c.total, got-base)
			}
		}
	})
}

// The update answer with RETURNING holds the returned rows, typed as lib/pq
// gives them. Each row is charged before its map is built, the encoding is
// charged exactly, the write is rolled back on a refusal, and the answer
// bytes stay those of json.Marshal of the old maps.
func TestUpdateReturningCharged(t *testing.T) {
	run := func(a *postgres, ctx context.Context) adapters.Scanner {
		return a.UpdateCtx(ctx, returningUpdateSQL, 1)
	}

	// (a) Answers of 1, 2 and 1000 typed rows: same bytes as before, at least
	// one charge per row, each row's text and json values charged at least
	// their length, the encoding charged at least AllocBound of the answer in
	// one charge, and its copy into the answer buffer charged too.
	t.Run("answers", func(t *testing.T) {
		for _, p := range []answerPoint{{1, 128 << 10}, {2, 4 << 10}, {1000, 64}} {
			rows := typedRows(p.rows, p.size)
			adapter, mock := withSQLMock(t)
			mock.MatchExpectationsInOrder(false)
			expectTxWrite(mock, returningUpdatePattern, mockTypedRows(returningColumns, rows), true)
			c := &sequenceCharger{}
			sc := run(adapter, chargedCtx(c))
			require.NoError(t, sc.Err())
			answer := oldUpdateAnswer(t, returningColumns, rows)
			require.Equal(t, answer, string(sc.Bytes()), "rows=%d", p.rows)

			var text int64
			for _, row := range rows {
				for _, v := range row {
					if b, ok := v.([]byte); ok {
						text += int64(len(b))
					}
				}
			}
			final := batchvalues.AllocBound(int64(len(answer)))
			require.GreaterOrEqual(t, len(c.charges), p.rows+1, "rows=%d", p.rows)
			require.GreaterOrEqual(t, slices.Max(c.charges), final, "rows=%d: the encoding in one charge", p.rows)
			require.GreaterOrEqual(t, c.total(), text+final+int64(len(answer)), "rows=%d: values, encoding and answer copy", p.rows)
			require.NoError(t, mock.ExpectationsWereMet(), "rows=%d: BEGIN and COMMIT", p.rows)
		}
	})

	// (b) A budget that refuses any one of the charges: the refusal comes back
	// through the scanner with no answer, and the update is rolled back.
	t.Run("refusal rolls back", func(t *testing.T) {
		rows := typedRows(3, 1<<10)
		adapter, mock := withSQLMock(t)
		expectTxWrite(mock, returningUpdatePattern, mockTypedRows(returningColumns, rows), true)
		free := &sequenceCharger{}
		require.NoError(t, run(adapter, chargedCtx(free)).Err())
		require.NoError(t, mock.ExpectationsWereMet())
		require.NotEmpty(t, free.charges)
		for k := 1; k <= len(free.charges); k++ {
			adapter, mock := withSQLMock(t)
			expectTxWrite(mock, returningUpdatePattern, mockTypedRows(returningColumns, rows), false)
			sc := run(adapter, chargedCtx(&sequenceCharger{refuseAt: k}))
			require.ErrorIs(t, sc.Err(), errAnswerRefused, "refuse at %d", k)
			require.Empty(t, sc.Bytes())
			require.NoError(t, mock.ExpectationsWereMet(), "refuse at %d", k)
		}

		// A refused send charge rolls the update back with no statement sent.
		adapter, mock = withSQLMock(t)
		mock.ExpectBegin()
		mock.ExpectPrepare(returningUpdatePattern).WillBeClosed()
		mock.ExpectRollback()
		refused := &sequenceCharger{refuseSend: true}
		sc := run(adapter, chargedCtx(refused))
		require.ErrorIs(t, sc.Err(), errAnswerRefused)
		require.Empty(t, sc.Bytes())
		require.Len(t, refused.sends, 1)
		require.Empty(t, refused.charges)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	// (c) Sweep over rows and data sizes: the charges cover the answer build's
	// total allocation, and 1000 small rows are charged close to their cost.
	t.Run("sweep", func(t *testing.T) {
		gcOff(t)
		reduced := []answerPoint{{1, 1 << 17}, {2, 1 << 12}, {1000, 1 << 6}}
		for _, p := range answerGrid(reduced, 1<<6) {
			cols, rows := countedAnswer(returningColumns, typedRows(p.rows, p.size))
			base := driverAlloc(t, cols, rows, true)
			adapter := answerAdapter(t, cols, rows)
			c := &countingCharger{}
			ctx := chargedCtx(c)
			var sc adapters.Scanner
			got := totalAlloc(func() { c.total = 0; sc = run(adapter, ctx) })
			require.NoError(t, sc.Err())
			requireAnswerCharge(t, p, c.total, got-base)
		}
	})

	// (d) Wide rows of one type each, the costliest per column: numeric text,
	// timestamps, floats and integers. The charges still cover the build.
	t.Run("wide rows", func(t *testing.T) {
		gcOff(t)
		at := time.Date(2026, 12, 23, 4, 26, 0, 123456789, time.FixedZone("x", -3*3600))
		numericRows, wideRows := 2, 16
		if os.Getenv("PREST_CHARGE_SWEEP") == "1" {
			numericRows, wideRows = 64, 256
		}
		shapes := []struct {
			name        string
			cols, nrows int
			value       func(i int) driver.Value
		}{
			{"numeric", batchvalues.MaxColumns, numericRows, func(i int) driver.Value { return []byte("12345.678") }},
			{"timestamptz", 512, wideRows, func(i int) driver.Value { return at.Add(time.Duration(i)) }},
			{"float8", 512, wideRows, func(i int) driver.Value { return float64(i) / 3 }},
			{"int8", 512, wideRows, func(i int) driver.Value { return int64(i) << 40 }},
		}
		for _, s := range shapes {
			cols := make([]string, s.cols)
			for i := range cols {
				cols[i] = fmt.Sprintf("c%d", i)
			}
			rows := make([][]driver.Value, s.nrows)
			for r := range rows {
				rows[r] = make([]driver.Value, s.cols)
				for i := range rows[r] {
					rows[r][i] = s.value(r*s.cols + i)
				}
			}
			cols, rows = countedAnswer(cols, rows)
			base := driverAlloc(t, cols, rows, true)
			adapter := answerAdapter(t, cols, rows)
			c := &countingCharger{}
			ctx := chargedCtx(c)
			var sc adapters.Scanner
			got := totalAlloc(func() { c.total = 0; sc = run(adapter, ctx) })
			require.NoError(t, sc.Err())
			t.Logf("%s: cols=%d", s.name, s.cols)
			requireAnswerCharge(t, answerPoint{s.nrows, s.cols}, c.total, got-base)
		}
	})
}

// genReturningValue is a random value of a type lib/pq returns, biased to
// the encodings that differ: floats at exponent boundaries, times with zones
// and nanoseconds, text with HTML, separators, controls and invalid UTF-8.
func genReturningValue(r *rand.Rand) driver.Value {
	switch r.Intn(8) {
	case 0:
		return nil
	case 1:
		return r.Intn(2) == 0
	case 2:
		return []int64{0, -1, math.MaxInt64, math.MinInt64, r.Int63() - r.Int63()}[r.Intn(5)]
	case 3:
		for {
			f := []float64{0, math.Copysign(0, -1), 1e21, 1e20, 1e-6, 1e-7, 0.1, -123.456, math.MaxFloat64, math.SmallestNonzeroFloat64,
				math.Float64frombits(r.Uint64())}[r.Intn(11)]
			if !math.IsNaN(f) && !math.IsInf(f, 0) {
				return f
			}
		}
	case 4:
		zones := []*time.Location{time.UTC, time.FixedZone("x", -9*3600-30*60), time.FixedZone("y", 14*3600)}
		return time.Unix(r.Int63n(253402300799), r.Int63n(1e9)).In(zones[r.Intn(len(zones))])
	case 5:
		return `{"k":[1,2.5e10,"<&>"]}`
	default:
		pieces := []string{"a", "<", ">", "&", " ", " ", "\x00", "\x1f", "\"", "\\", "\xff", "é", "\U0001F600", " ", "\t"}
		var b strings.Builder
		for n := r.Intn(12); n > 0; n-- {
			b.WriteString(pieces[r.Intn(len(pieces))])
		}
		return []byte(b.String())
	}
}

// F2: the charged update answer is a second encoding path, so on generated
// typed rows (column names with escapes and duplicates included) its bytes
// must equal json.Marshal of the maps queryReturning built before.
func TestReturningEncodingIdentical(t *testing.T) {
	r := rand.New(rand.NewSource(20261223))
	names := []string{"id", "a<b", "é", " ", "dup", "dup", "x\"y", "_"}
	for i := 0; i < 300; i++ {
		cols := make([]string, 1+r.Intn(len(names)))
		for j := range cols {
			cols[j] = names[r.Intn(len(names))]
		}
		rows := make([][]driver.Value, r.Intn(5))
		for j := range rows {
			rows[j] = make([]driver.Value, len(cols))
			for k := range cols {
				rows[j][k] = genReturningValue(r)
			}
		}
		adapter, mock := withSQLMock(t)
		mock.ExpectBegin()
		mock.ExpectPrepare(regexp.QuoteMeta(returningUpdateSQL)).ExpectQuery().WillReturnRows(mockTypedRows(cols, rows))
		mock.ExpectCommit()
		sc := adapter.UpdateCtx(chargedCtx(&countingCharger{}), returningUpdateSQL, 1)
		require.NoError(t, sc.Err(), "case %d", i)
		require.Equal(t, oldUpdateAnswer(t, cols, rows), string(sc.Bytes()), "case %d", i)
		require.NoError(t, mock.ExpectationsWereMet(), "case %d", i)
	}
}
