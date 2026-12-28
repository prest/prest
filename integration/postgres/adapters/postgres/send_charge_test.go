package postgres_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters/postgres"
)

// sendSweepMaxBytes is the largest value the sweep sends: the default
// http.max_body_bytes.
const sendSweepMaxBytes = 10 << 20

// sendHeapMetric is the bytes held by heap objects right now: it rises on
// every allocation and falls only when a cycle sweeps garbage.
const sendHeapMetric = "/memory/classes/heap/objects:bytes"

// sendLivePeak runs fn with the collector made very frequent (GOGC=1, so
// garbage is swept almost as soon as it dies) and returns the highest heap
// sampled while fn ran, minus the heap after a collection before it. A sample
// taken while the driver grows a buffer sees the old and the new backing
// arrays at once. Garbage not yet swept is counted too, which can only raise
// the figure, so a bound at or above it covers the live heap. The sampler
// polls without allocating. Not safe to run in parallel: the heap is
// process-wide.
func sendLivePeak(fn func()) int64 {
	old := debug.SetGCPercent(1)
	defer debug.SetGCPercent(old)
	runtime.GC()
	sample := []metrics.Sample{{Name: sendHeapMetric}}
	metrics.Read(sample)
	base := int64(sample[0].Value.Uint64())
	var peak atomic.Int64
	peak.Store(base)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		s := []metrics.Sample{{Name: sendHeapMetric}}
		for {
			metrics.Read(s)
			if v := int64(s[0].Value.Uint64()); v > peak.Load() {
				peak.Store(v)
			}
			select {
			case <-stop:
				return
			default:
				runtime.Gosched()
			}
		}
	}()
	fn()
	close(stop)
	<-done
	return peak.Load() - base
}

// sendStopTheWorld makes every collection stop the world and sweep before
// the program goes on, so the heap sampled between collections is live data
// plus at most the allocations since the last one. It is read at start-up
// only, so the sweep re-runs itself with it.
const sendStopTheWorld = "gcstoptheworld=2"

// sendRerunStopTheWorld re-runs the calling test in a child process of the
// same test binary with GODEBUG gcstoptheworld=2, and reports whether it did.
// In the child (the setting is already there) it returns false and the test
// runs.
func sendRerunStopTheWorld(t *testing.T) bool {
	t.Helper()
	if strings.Contains(os.Getenv("GODEBUG"), sendStopTheWorld) {
		return false
	}
	args := []string{"-test.run=^" + t.Name() + "$", "-test.count=1", "-test.timeout=900s"}
	if testing.Verbose() {
		args = append(args, "-test.v")
	}
	cmd := exec.Command(os.Args[0], args...)
	godebug := sendStopTheWorld
	if prev := os.Getenv("GODEBUG"); prev != "" {
		godebug = prev + "," + godebug
	}
	cmd.Env = append(os.Environ(), "GODEBUG="+godebug)
	out, err := cmd.CombinedOutput()
	t.Log(string(out))
	require.NoError(t, err, "the stop-the-world run of %s failed", t.Name())
	return true
}

// sendTotalAlloc runs fn with the collector off and returns every byte it
// allocated.
func sendTotalAlloc(fn func()) int64 {
	old := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(old)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc - before.TotalAlloc)
}

// sendSweepSizes are 2^k-1, 2^k and 2^k+1 up to max, plus max itself.
func sendSweepSizes(max int) []int {
	var out []int
	for p := 1; p <= max; p <<= 1 {
		for _, n := range []int{p - 1, p, p + 1} {
			if n > 0 && n <= max && (len(out) == 0 || out[len(out)-1] < n) {
				out = append(out, n)
			}
		}
	}
	if out[len(out)-1] != max {
		out = append(out, max)
	}
	return out
}

// sendShape fills n bytes of content. Each call returns a fresh value, so no
// run reuses another run's memory.
type sendShape struct {
	name string
	fill func(n int) []byte
}

func repeatTo(n int, unit string) []byte {
	b := []byte(strings.Repeat(unit, n/len(unit)+1))
	return b[:n]
}

// sendShapes are the content shapes of plan Behaviour 5: plain ASCII, bytes
// every encoder escapes, multi-byte UTF-8 (cut at n bytes, so the tail may be
// a partial rune), invalid UTF-8, and arbitrary binary. Postgres refuses NUL
// and invalid UTF-8 in text, but only after the driver has built and sent the
// message, which is what is measured.
func sendShapes() []sendShape {
	return []sendShape{
		{"ascii", func(n int) []byte { return repeatTo(n, "a") }},
		{"escapable", func(n int) []byte { return repeatTo(n, "'\\\x00\n\"\r\t") }},
		{"utf8", func(n int) []byte { return repeatTo(n, "é日𝄞") }},
		{"invalid-utf8", func(n int) []byte { return repeatTo(n, "\xff\xfe") }},
		{"binary", func(n int) []byte {
			b := make([]byte, n)
			for i := range b {
				b[i] = byte(i * 131)
			}
			return b
		}},
	}
}

// sendReport keeps the tightest bound/peak ratio seen per family of points.
type sendReport struct {
	worst map[string]float64
	at    map[string]string
}

func newSendReport() *sendReport {
	return &sendReport{worst: map[string]float64{}, at: map[string]string{}}
}

func (r *sendReport) observe(t *testing.T, family, point string, bound, peak int64) {
	t.Helper()
	if testing.Verbose() {
		t.Logf("point %s: bound=%d live-peak=%d", point, bound, peak)
	}
	require.GreaterOrEqualf(t, bound, peak,
		"%s: the send bound must cover the live heap the driver holds", point)
	if peak <= 0 {
		return
	}
	ratio := float64(bound) / float64(peak)
	if w, ok := r.worst[family]; !ok || ratio < w {
		r.worst[family], r.at[family] = ratio, point
	}
}

func (r *sendReport) log(t *testing.T) {
	t.Helper()
	for family, w := range r.worst {
		t.Logf("worst bound/live-peak %-12s %.3f at %s", family, w, r.at[family])
	}
}

// Statements that bind the swept values without touching any table: lib/pq
// builds the Bind message from the values and the parameter types the server
// describes (text, or bytea, which it hex-encodes), exactly as for an INSERT
// into a column of that type, and the shared database's catalog is left as it
// was (no temp schema, no table).
const (
	sendTextSQL  = `SELECT octet_length($1::text)`
	sendByteaSQL = `SELECT octet_length($1::bytea)`
)

// sendCopyTable is the table the COPY sweep writes to. It is created inside
// the transaction each COPY point rolls back, so it is never committed and no
// other session, catalog listing included, ever sees it.
var sendCopyTable = fmt.Sprintf("send_sweep_copy_%d", os.Getpid())

// pgSendConn pins one connection, so every statement of the sweep runs on the
// same session, and checks when the test ends that the sweep left the catalog
// unchanged: the session never created a temp schema and the COPY table does
// not exist.
func pgSendConn(t *testing.T) *sql.Conn {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dsn == "" {
		t.Skip("DATABASE_URL is not set: run inside the postgres integration stack")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	t.Cleanup(func() { requireCatalogUnchanged(t, conn) })
	return conn
}

// requireCatalogUnchanged asserts that this session owns no temp schema
// (pg_my_temp_schema is 0 until a session first creates a temp object) and
// that the COPY table was never committed.
func requireCatalogUnchanged(t *testing.T, conn *sql.Conn) {
	t.Helper()
	var tempSchema int64
	var copyTable sql.NullString
	require.NoError(t, conn.QueryRowContext(context.Background(),
		`SELECT pg_my_temp_schema()::bigint, to_regclass($1)::text`, sendCopyTable).Scan(&tempSchema, &copyTable))
	require.Zero(t, tempSchema, "the sweep must not create a temp schema in the shared database")
	require.False(t, copyTable.Valid, "the COPY table must never be committed")
}

// pgExecPeak prepares query, warms it up, and returns the live peak and the
// total allocation of one ExecContext with fresh args.
func pgExecPeak(t *testing.T, conn *sql.Conn, query string, args func() []any) (peak, total int64) {
	t.Helper()
	ctx := context.Background()
	stmt, err := conn.PrepareContext(ctx, query)
	require.NoError(t, err)
	defer stmt.Close()
	_, _ = stmt.ExecContext(ctx, args()...)
	values := args()
	peak = sendLivePeak(func() { _, _ = stmt.ExecContext(ctx, values...) })
	values = args()
	total = sendTotalAlloc(func() { _, _ = stmt.ExecContext(ctx, values...) })
	return peak, total
}

// pgCopyPeak returns the live peak of one COPY row Exec with fresh values,
// inside a transaction that creates the COPY table and is rolled back.
func pgCopyPeak(t *testing.T, conn *sql.Conn, row func() []any) int64 {
	t.Helper()
	ctx := context.Background()
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `CREATE TABLE `+pq.QuoteIdentifier(sendCopyTable)+` (v text)`)
	require.NoError(t, err)
	// The statement text lib/pq's copy helpers build, which the driver
	// recognises as COPY FROM STDIN.
	stmt, err := tx.PrepareContext(ctx, `COPY `+pq.QuoteIdentifier(sendCopyTable)+` ("v") FROM STDIN`)
	require.NoError(t, err)
	_, err = stmt.ExecContext(ctx, "warm")
	require.NoError(t, err)
	values := row()
	peak := sendLivePeak(func() { _, _ = stmt.ExecContext(ctx, values...) })
	_, _ = stmt.ExecContext(ctx)
	_ = stmt.Close()
	return peak
}

// requireLinear asserts that doubling what is sent at most about 2.5x the
// allocation (TotalAlloc is a linearity check here, not the charge).
func requireLinear(t *testing.T, point string, small, large int64) {
	t.Helper()
	if small < 64<<10 {
		return
	}
	require.LessOrEqualf(t, float64(large), 2.5*float64(small),
		"%s: doubling the values must not more than 2.5x the allocation (%d -> %d)", point, small, large)
}

// manyValuesSelect binds count text values as rows of a VALUES list, the
// shape of a batch insert's bound values, without writing any table.
func manyValuesSelect(count int) string {
	var q strings.Builder
	q.WriteString(`SELECT count(*) FROM (VALUES `)
	for i := range count {
		if i > 0 {
			q.WriteByte(',')
		}
		q.WriteString("($" + strconv.Itoa(i+1) + "::text)")
	}
	q.WriteString(`) AS v(x)`)
	return q.String()
}

// TestDriverSendBoundCovers measures the live heap lib/pq holds to send bound
// values (database/sql's argument conversion, encode's copy and hex form, and
// the protocol buffer's old and new backing arrays while it grows) and
// asserts that postgres.SendBound covers it for every type, size and content
// shape, for one large value and for many small ones, and that
// postgres.CopyRowBound covers a COPY row. Not parallel: the heap is
// process-wide.
func TestDriverSendBoundCovers(t *testing.T) {
	conn := pgSendConn(t)
	if sendRerunStopTheWorld(t) {
		return
	}
	report := newSendReport()

	// One large value per statement, every shape: text into text, text into
	// bytea (lib/pq hex-encodes it), and []byte into bytea.
	targets := []struct {
		family, query string
		bytes         bool
	}{
		{"text", sendTextSQL, false},
		{"text-bytea", sendByteaSQL, false},
		{"bytea", sendByteaSQL, true},
	}
	for _, shape := range sendShapes() {
		for _, target := range targets {
			prev := map[int]int64{}
			for _, n := range sendSweepSizes(sendSweepMaxBytes) {
				args := func() []any {
					if target.bytes {
						return []any{shape.fill(n)}
					}
					return []any{string(shape.fill(n))}
				}
				point := fmt.Sprintf("%s %s n=%d", target.family, shape.name, n)
				peak, total := pgExecPeak(t, conn, target.query, args)
				report.observe(t, target.family, point, postgres.SendBound(args()), peak)
				if small, ok := prev[n/2]; ok && n%2 == 0 {
					requireLinear(t, point, small, total)
				}
				prev[n] = total
			}
		}
	}

	// json.Number goes through database/sql's reflection converter.
	for _, n := range sendSweepSizes(1 << 20) {
		args := func() []any { return []any{json.Number(strings.Repeat("7", n))} }
		peak, _ := pgExecPeak(t, conn, sendTextSQL, args)
		report.observe(t, "json.Number", fmt.Sprintf("json.Number n=%d", n), postgres.SendBound(args()), peak)
	}

	// Fixed-width types at their widest.
	fixed := map[string]func() []any{
		"int64":       func() []any { return []any{int64(math.MinInt64)} },
		"float64":     func() []any { return []any{-math.SmallestNonzeroFloat64} },
		"float64-max": func() []any { return []any{-math.MaxFloat64} },
		"bool":        func() []any { return []any{false} },
		"nil":         func() []any { return []any{nil} },
		"time": func() []any {
			return []any{time.Date(-4000, 12, 31, 23, 59, 59, 999999999, time.FixedZone("x", -(13*3600+59*60+59)))}
		},
	}
	for name, args := range fixed {
		peak, _ := pgExecPeak(t, conn, sendTextSQL, args)
		report.observe(t, "fixed", name, postgres.SendBound(args()), peak)
	}

	// Many small values in one statement, as a batch insert sends them: the
	// protocol buffer grows by small appends, 1.25x at a time.
	for _, width := range []int{1, 16, 160, 1600, 16000} {
		prev := map[int]int64{}
		for _, count := range []int{1 << 8, 1 << 9, 1 << 12, 1 << 13, 1 << 15, 65535} {
			if width*count > sendSweepMaxBytes+1<<20 {
				continue
			}
			for _, shape := range sendShapes()[:4] {
				args := func() []any {
					out := make([]any, count)
					for i := range out {
						out[i] = string(shape.fill(width))
					}
					return out
				}
				point := fmt.Sprintf("many %s width=%d count=%d", shape.name, width, count)
				peak, total := pgExecPeak(t, conn, manyValuesSelect(count), args)
				report.observe(t, "many", point, postgres.SendBound(args()), peak)
				if small, ok := prev[count/2]; ok && shape.name == "ascii" {
					requireLinear(t, point, small, total)
				}
				if shape.name == "ascii" {
					prev[count] = total
				}
			}
		}
	}

	// COPY rows: one large value per row, every text shape (COPY escapes
	// backslash, newline, carriage return and tab byte by byte).
	for _, shape := range sendShapes()[:4] {
		for _, n := range sendSweepSizes(sendSweepMaxBytes) {
			row := func() []any { return []any{string(shape.fill(n))} }
			point := fmt.Sprintf("copy %s n=%d", shape.name, n)
			report.observe(t, "copy", point, postgres.CopyRowBound(row()), pgCopyPeak(t, conn, row))
		}
	}

	report.log(t)
}
