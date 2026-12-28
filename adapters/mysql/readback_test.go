package mysql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	mrand "math/rand/v2"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prest/prest/v2/adapters/mysql/statements"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
)

const (
	sweepAllowance = 64 << 10
	sweepTightX    = 1.5
	sweepCap       = 32 << 20
)

type sumCharger struct{ total int64 }

func (c *sumCharger) Charge(n int64) error {
	c.total += n
	return nil
}

// ChargeTransient admits the send charge, so the total is the answer charge.
func (c *sumCharger) ChargeTransient(int64) error { return nil }

// readBackGCOff stops the collector for the rest of the test so no sync.Pool
// is emptied mid-measurement, and restores it in Cleanup. Process-wide:
// callers never run in parallel.
func readBackGCOff(t *testing.T) {
	old := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(old) })
}

// leastAlloc prepares fresh input with setup, then measures only run, three
// times on a collected heap, and returns the least it allocated together with
// the charge of that run. Noise only adds, so the least is the call's own cost.
// After the collection it touches encoding/json's scanner pool once: the pool's
// per-P array (128 B x GOMAXPROCS) is rebuilt once per GC cycle for the whole
// process, not by a request.
func leastAlloc(setup func() any, run func(any, *sumCharger)) (alloc, charged int64) {
	alloc = math.MaxInt64
	for range 3 {
		in := setup()
		c := &sumCharger{}
		var before, after runtime.MemStats
		runtime.GC()
		runtime.GC()
		_ = json.Valid([]byte("1"))
		runtime.ReadMemStats(&before)
		run(in, c)
		runtime.ReadMemStats(&after)
		if got := int64(after.TotalAlloc - before.TotalAlloc); got < alloc {
			alloc, charged = got, c.total
		}
		runtime.KeepAlive(in)
		if closer, ok := in.(io.Closer); ok {
			_ = closer.Close()
		}
	}
	return alloc, charged
}

type sweepShape struct {
	name  string
	kind  string
	value func(size int) []byte
}

func sweepShapes() []sweepShape {
	binary := make([]byte, 1<<16)
	_, _ = rand.Read(binary)
	repeat := func(s string) func(int) []byte {
		return func(size int) []byte { return []byte(strings.Repeat(s, size)[:size]) }
	}
	return []sweepShape{
		{"plain", "VARCHAR", repeat("a")},
		{"lt", "VARCHAR", repeat("<")},
		{"control", "VARCHAR", repeat("\x01")},
		{"json-amp", "JSON", func(size int) []byte {
			return []byte(`{"k": "` + strings.Repeat("&", max(size-9, 0)) + `"}`)
		}},
		{"binary", "BLOB", func(size int) []byte { return binary[:size] }},
	}
}

type sweepPoint struct{ rows, size int }

// sweepGrid by default is one row at a small, a medium and a large value, and
// many rows at small and medium values plus 16 rows of the large one (the
// charge is per row and per byte, so these bound the rest, and the race
// detector's cost grows with every byte allocated); PREST_CHARGE_SWEEP=1 adds
// every power of two of rows (1..512) and of value size (64 B..64 KiB) with
// rows x size <= 32 MiB.
func sweepGrid() []sweepPoint {
	grid := []sweepPoint{
		{1, 64}, {1, 2 << 10}, {1, 32 << 10},
		{64, 64}, {64, 2 << 10}, {16, 32 << 10},
	}
	if os.Getenv("PREST_CHARGE_SWEEP") != "1" {
		return grid
	}
	for r := 1; r <= 512; r *= 2 {
		for s := 64; s <= 64<<10; s *= 2 {
			if r*s <= sweepCap {
				grid = append(grid, sweepPoint{r, s})
			}
		}
	}
	return grid
}

// sweepRows is a fresh result set and the mock database behind it. leastAlloc
// closes it after each measurement, so no run's rows stay live and every
// later collection has only the live heap of the test to scan.
type sweepRows struct {
	rows *sql.Rows
	db   *sql.DB
}

func (s *sweepRows) Close() error {
	_ = s.rows.Close()
	return s.db.Close()
}

// mockRows returns a fresh result set of p.rows rows (id, v, name) with v of
// the shape, read through database/sql as the adapter reads it.
func mockRows(t *testing.T, shape sweepShape, p sweepPoint) *sweepRows {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	value := shape.value(p.size)
	rows := sqlmock.NewRowsWithColumnDefinition(
		sqlmock.NewColumn("id").OfType("BIGINT", int64(0)),
		sqlmock.NewColumn("v").OfType(shape.kind, []byte(nil)),
		sqlmock.NewColumn("name").OfType("VARCHAR", []byte(nil)),
	)
	for i := 0; i < p.rows; i++ {
		rows.AddRow(int64(i+1000), value, []byte("row"))
	}
	mock.ExpectQuery("SELECT").WillReturnRows(rows)
	got, err := db.Query("SELECT")
	require.NoError(t, err)
	return &sweepRows{rows: got, db: db}
}

// The read-back charge covers what the scan and its encoding allocate beyond
// the driver's own row read (S96), at every cold sweep point and shape, and so
// do both fallbacks. On plain ASCII it stays within 1.5x of it plus 64 KiB,
// so normal writes are not over-charged (S99 (f), (g)).
func TestReadBackChargedSweep(t *testing.T) {
	readBackGCOff(t)
	type result struct {
		shape          string
		p              sweepPoint
		build, charged int64
	}
	var table []result
	check := func(shape string, p sweepPoint, build, charged int64) {
		table = append(table, result{shape, p, build, charged})
		if charged < build {
			t.Errorf("%s rows=%d size=%d: charge %d must cover the allocation %d", shape, p.rows, p.size, charged, build)
		}
		if limit := int64(sweepTightX*float64(build)) + sweepAllowance; shape == "plain" && charged > limit {
			t.Errorf("%s rows=%d size=%d: charge %d must stay within %d", shape, p.rows, p.size, charged, limit)
		}
	}
	for _, shape := range sweepShapes() {
		for _, p := range sweepGrid() {
			driver, _ := leastAlloc(func() any { return mockRows(t, shape, p) }, func(in any, _ *sumCharger) {
				rows := in.(*sweepRows).rows
				for rows.Next() {
				}
			})
			scan, charged := leastAlloc(func() any { return mockRows(t, shape, p) }, func(in any, c *sumCharger) {
				_, _, err := scanJSONArrayCharged(in.(*sweepRows).rows, math.MaxInt, c.Charge)
				require.NoError(t, err)
			})
			check(shape.name, p, scan-driver, charged)

			value := shape.value(p.size)
			var param any = string(value)
			if shape.kind == "BLOB" {
				param = value
			}
			cols := []string{"id", "v", "name"}
			batch, charged := leastAlloc(func() any {
				params := make([]any, 0, 3*p.rows)
				for i := 0; i < p.rows; i++ {
					params = append(params, int64(i), param, "row")
				}
				return params
			}, func(in any, c *sumCharger) {
				_, err := batchFallback(cols, in.([]any), sqlmock.NewResult(1, int64(p.rows)), 1, c.Charge)
				require.NoError(t, err)
			})
			check(shape.name+"/batchFallback", p, batch, charged)
		}
		value := shape.value(64 << 10)
		insert, charged := leastAlloc(func() any { return []any{int64(1), string(value), "row"} }, func(in any, c *sumCharger) {
			_, err := insertedFallback([]string{"id", "v", "name"}, in.([]any), sqlmock.NewResult(1, 1), c.Charge)
			require.NoError(t, err)
		})
		check(shape.name+"/insertedFallback", sweepPoint{1, 64 << 10}, insert, charged)
	}
	for _, r := range table {
		t.Logf("%-26s rows=%4d size=%6d build=%10d charged=%10d ratio=%.3f",
			r.shape, r.p.rows, r.p.size, r.build, r.charged, float64(r.charged)/float64(max(r.build, 1)))
	}
}

func genString(rng *mrand.Rand) string {
	pieces := []string{"a", "Z", "<", ">", "&", "\"", "\\", "\n", "\t", "\x00", "\x01", "\x1f", "\x7f",
		"\xff", "\xc3", "é", " ", " ", "\U0001F600", "�", "/", " "}
	var b strings.Builder
	for range rng.IntN(24) {
		b.WriteString(pieces[rng.IntN(len(pieces))])
	}
	return b.String()
}

func genSpace(rng *mrand.Rand) string {
	return strings.Repeat([]string{"", " ", "\t", "\n", "\r", "  \n "}[rng.IntN(6)], rng.IntN(2))
}

func genRaw(rng *mrand.Rand, depth int) string {
	ws := func() string { return genSpace(rng) }
	switch k := rng.IntN(6); {
	case k == 0 || depth > 2:
		s, _ := json.Marshal(genString(rng))
		raw := string(s)
		if rng.IntN(2) == 0 {
			raw = strings.ReplaceAll(raw, `<`, "<")
			raw = strings.ReplaceAll(raw, `&`, "&")
			raw = strings.ReplaceAll(raw, ` `, " ")
		}
		return raw
	case k == 1:
		return []string{"null", "true", "false", "-0.5e+3", "12", "0"}[rng.IntN(6)]
	case k == 2:
		var b strings.Builder
		b.WriteString("[" + ws())
		for i := range rng.IntN(4) {
			if i > 0 {
				b.WriteString(ws() + "," + ws())
			}
			b.WriteString(genRaw(rng, depth+1))
		}
		b.WriteString(ws() + "]")
		return b.String()
	default:
		var b strings.Builder
		b.WriteString("{" + ws())
		for i := range rng.IntN(4) {
			if i > 0 {
				b.WriteString(ws() + "," + ws())
			}
			key, _ := json.Marshal(genString(rng))
			b.WriteString(string(key) + ws() + ":" + ws() + genRaw(rng, depth+1))
		}
		b.WriteString(ws() + "}")
		return b.String()
	}
}

type unlistedRowValue struct {
	S string    `json:"s"`
	N int       `json:"n"`
	T time.Time `json:"t"`
}

func genValue(rng *mrand.Rand, depth int) any {
	switch rng.IntN(22) {
	case 0:
		return nil
	case 1:
		return rng.IntN(2) == 0
	case 2, 3:
		return genString(rng)
	case 4:
		return json.Number([]string{"0", "-1", "18446744073709551615", "3.25", "-1e-7", "6.02E+23", ""}[rng.IntN(7)])
	case 5:
		return json.RawMessage(genRaw(rng, 0))
	case 6:
		if rng.IntN(5) == 0 {
			return []byte(nil)
		}
		b := make([]byte, rng.IntN(40))
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		return b
	case 7:
		return int(rng.Int64())
	case 8:
		return int8(rng.Uint32())
	case 9:
		return int16(rng.Uint32())
	case 10:
		return int32(rng.Uint32())
	case 11:
		return []int64{math.MinInt64, math.MaxInt64, 0, -9, rng.Int64() - rng.Int64()}[rng.IntN(5)]
	case 12:
		return uint(rng.Uint64())
	case 13:
		return []any{uint8(rng.Uint32()), uint16(rng.Uint32()), uint32(rng.Uint32())}[rng.IntN(3)]
	case 14:
		return []uint64{math.MaxUint64, 0, rng.Uint64()}[rng.IntN(3)]
	case 15:
		for {
			f := math.Float64frombits(rng.Uint64())
			if !math.IsNaN(f) && !math.IsInf(f, 0) {
				return []float64{f, 1e21, 1e-7, 0.1, math.Copysign(0, -1), 123456789, 1e20}[rng.IntN(7)]
			}
		}
	case 16:
		for {
			f := math.Float32frombits(rng.Uint32())
			if !math.IsNaN(float64(f)) && !math.IsInf(float64(f), 0) {
				return []float32{f, 1e21, 1e-7, 0.1, 3.4e38}[rng.IntN(5)]
			}
		}
	case 17:
		return time.Unix(rng.Int64N(1<<34), rng.Int64N(1e9)).In(time.FixedZone("x", rng.IntN(48)*1800-43200))
	case 18:
		return unlistedRowValue{S: genString(rng), N: rng.IntN(1000), T: time.Unix(0, 0).UTC()}
	case 19:
		if depth > 1 {
			return nil
		}
		list := make([]any, rng.IntN(4))
		for i := range list {
			list[i] = genValue(rng, depth+1)
		}
		return list
	case 20:
		if depth > 1 {
			return int64(1)
		}
		return genRow(rng, depth+1)
	default:
		return map[string]int64{genString(rng): rng.Int64(), "rows_affected": 3}
	}
}

func genRow(rng *mrand.Rand, depth int) map[string]any {
	row := map[string]any{}
	for range rng.IntN(9) {
		row[genString(rng)] = genValue(rng, depth)
	}
	return row
}

// marshalLen is a second reading of the values the read-back encodes, so it
// is checked against json.Marshal on generated rows full of HTML, control,
// invalid-UTF-8 and line-separator escapes, raw JSON with whitespace, every
// numeric kind, times, nil, bool and an unlisted struct (S99 F2). The length
// is exact for every type, and the bytes the charged encoder emits are
// json.Marshal's, for each row and for the rows as one array.
func TestMarshalBoundCovers(t *testing.T) {
	t.Parallel()
	rng := mrand.New(mrand.NewPCG(20261223, 99))
	rows := make([]map[string]any, 2000)
	for i := range rows {
		rows[i] = genRow(rng, 0)
		want, err := json.Marshal(rows[i])
		require.NoError(t, err, "row %d", i)
		require.Equal(t, int64(len(want)), marshalLen(rows[i]), "row %d: %s", i, want)
		got, err := chargeMarshal(rows[i], noCharge)
		require.NoError(t, err)
		require.Equal(t, string(want), string(got), "row %d", i)
	}
	want, err := json.Marshal(rows)
	require.NoError(t, err)
	require.Equal(t, int64(len(want)), marshalLen(rows))
	got, err := chargeMarshal(rows, noCharge)
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))

	for _, v := range []any{[]map[string]any(nil), []any(nil), map[string]any(nil), map[string]int64(nil),
		[]map[string]int64(nil), []map[string]int64{{"rows_affected": 2}}, json.RawMessage(nil), []any{map[string]any{}}} {
		want, err := json.Marshal(v)
		require.NoError(t, err)
		require.Equal(t, int64(len(want)), marshalLen(v), "%#v", v)
		got, err := chargeMarshal(v, noCharge)
		require.NoError(t, err)
		require.Equal(t, string(want), string(got), "%#v", v)
	}
}

// A value json.Marshal refuses keeps today's error: it is charged by what was
// measured, then handed to json.Marshal, never encoded half way.
func TestChargeMarshalInvalidValues(t *testing.T) {
	t.Parallel()
	for _, v := range []any{
		map[string]any{"f": math.NaN()},
		map[string]any{"f": float32(math.Inf(1))},
		map[string]any{"n": json.Number("12a")},
		map[string]any{"r": json.RawMessage(`{"a":`)},
		map[string]any{"c": make(chan int)},
		[]any{math.Inf(-1)},
		[]map[string]any{{"f": math.NaN()}},
	} {
		_, want := json.Marshal(v)
		require.Error(t, want)
		c := &sumCharger{}
		_, err := chargeMarshal(v, c.Charge)
		require.EqualError(t, err, want.Error())
	}
}

// A refusal from the request charger keeps its identity through the read-back
// wrapper, so the HTTP layer still maps it, and batchInsert can tell it from a
// shape error that falls back.
func TestReadBackChargeWrapsRefusal(t *testing.T) {
	t.Parallel()
	refuse := &budgetCharger{limit: 1}
	err := readBackCharge(requestbudget.With(context.Background(), refuse))(2)
	require.ErrorIs(t, err, errReadBackCharge)
	require.ErrorIs(t, err, errReadBackRefused)
	require.NoError(t, readBackCharge(context.Background())(1<<40), "no charger, no refusal")
	require.Equal(t, int64(readPageSlack+(64<<10)), readAllocBound(64<<10))
	require.Equal(t, int64(readSmallSlack), readAllocBound(-1))
}

// Inside a caller's transaction the adapter neither commits nor rolls back: a
// refused read-back is returned to the caller, who owns the transaction.
func TestReadBackRefusedInCallerTx(t *testing.T) {
	a, mock := withFlex(t)
	ctx := chargedCtx(&budgetCharger{limit: 1 << 10})
	mock.ExpectBegin()
	tx, err := a.GetTransactionCtx(ctx)
	require.NoError(t, err)

	mock.ExpectExec("INSERT INTO `shop`.`items`(`name`) VALUES(?)").WillReturnResult(sqlmock.NewResult(4, 1))
	mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("id"))
	mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id`= ?").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(4), []byte(strings.Repeat("<", 4<<10))))
	sc := a.insert(ctx, tx, "INSERT INTO `shop`.`items`(`name`) VALUES(?)", "x")
	require.ErrorIs(t, sc.Err(), errReadBackRefused)

	expectMatchCount(mock)
	mock.ExpectQuery("FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)))
	mock.ExpectExec("UPDATE `shop`.`items` SET").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT `id`, `meta` FROM").
		WillReturnRows(sqlmock.NewRows([]string{"id", "meta"}).AddRow(int64(4), []byte(strings.Repeat("<", 4<<10))))
	sc = a.update(ctx, tx, updateReturningSQL, int64(1), int64(0))
	require.ErrorIs(t, sc.Err(), errReadBackRefused)
	require.NoError(t, mock.ExpectationsWereMet(), "no commit or rollback by the adapter")

	mock.ExpectRollback()
	require.NoError(t, tx.Rollback())
	require.NoError(t, mock.ExpectationsWereMet())
}

// A read-back that fails part way (a row error, as a cancelled context gives)
// rolls the adapter's own transaction back; a batch whose read-back fails for
// a reason other than the charge keeps today's fallback answer.
func TestReadBackScanErrorRollsBack(t *testing.T) {
	a, mock := withFlex(t)
	rows := sqlmock.NewRows([]string{"id", "meta"}).AddRow(int64(1), []byte("a")).AddRow(int64(2), []byte("b")).
		RowError(1, context.Canceled)
	expectUpdateReadBack(mock, 2, rows)
	mock.ExpectRollback()
	sc := a.UpdateCtx(chargedCtx(&budgetCharger{}), updateReturningSQL, int64(1), int64(0))
	require.ErrorIs(t, sc.Err(), context.Canceled)
	require.NoError(t, mock.ExpectationsWereMet())

	a, mock = withFlex(t)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `shop`.`items`").WillReturnResult(sqlmock.NewResult(1, 2))
	mock.ExpectQuery("SELECT @@auto_increment_increment").
		WillReturnRows(sqlmock.NewRows([]string{"@@auto_increment_increment"}).AddRow(int64(1)))
	mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("id"))
	mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id` IN (").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(1), []byte("a")).RowError(0, fmt.Errorf("shape")))
	mock.ExpectCommit()
	sc = a.BatchInsertValuesCtx(chargedCtx(&budgetCharger{}), batchInsertSQL("`name`", 2, 1), "a", "b")
	require.NoError(t, sc.Err())
	require.Equal(t, `[{"last_insert_id":1,"name":"a"},{"last_insert_id":2,"name":"b"}]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

// intLen must equal the decimal length of every int64, including both ends
// of the range and each power-of-ten boundary on the negative side, where an
// off-by-one would under-charge a read-back answer.
func TestIntLenBoundaries(t *testing.T) {
	t.Parallel()
	values := []int64{math.MinInt64, math.MinInt64 + 1, math.MaxInt64, 0, 1, -1, 9, -9, 10, -10, 99, -99, 100, -100}
	for p := int64(1); p <= math.MaxInt64/10; p *= 10 {
		values = append(values, p-1, p, p+1, -(p - 1), -p, -(p + 1))
	}
	for _, v := range values {
		require.Equal(t, int64(len(strconv.FormatInt(v, 10))), intLen(v), "intLen(%d)", v)
	}
}
