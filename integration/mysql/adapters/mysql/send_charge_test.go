package mysql_test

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

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters/mysql"
	"github.com/prest/prest/v2/config"
)

// sendSweepMaxBytes is the largest value the sweep sends: the default
// http.max_body_bytes.
const sendSweepMaxBytes = 10 << 20

// sendHeapMetric is the bytes held by heap objects right now: it rises on
// every allocation and falls only when a cycle sweeps garbage.
const sendHeapMetric = "/memory/classes/heap/objects:bytes"

// sendLiveMetric is the heap the last collection marked live. With GOGC=1
// and stop-the-world collections, every large allocation of the driver starts
// a collection inside the allocation, while the buffer being replaced is still
// referenced, so its maximum over a call is the live peak at each growth.
const sendLiveMetric = "/gc/heap/live:bytes"

// sendStopTheWorld makes every collection stop the world and sweep before
// the program goes on, so the heap sampled between collections is live data
// plus at most the allocations since the last one. It is read at start-up
// only, so the sweep re-runs itself with it.
const sendStopTheWorld = "gcstoptheworld=2"

// sendPeaks are two figures of one call, each over the heap after a
// collection before it. live is the highest heap a collection marked live
// while the call ran: the live peak the charge must cover (the budget bounds
// memory held at once). objects is the highest heap sampled, which also
// counts a buffer the driver replaced and the next collection has not swept
// yet, so it is reported, not asserted.
type sendPeaks struct {
	live, objects int64
}

// sendLivePeak runs fn with the collector made very frequent (GOGC=1) and
// returns its peaks. The sampler polls without allocating. Not safe to run in
// parallel: the heap is process-wide.
func sendLivePeak(fn func()) sendPeaks {
	old := debug.SetGCPercent(1)
	defer debug.SetGCPercent(old)
	runtime.GC()
	sample := []metrics.Sample{{Name: sendLiveMetric}, {Name: sendHeapMetric}}
	metrics.Read(sample)
	baseLive := int64(sample[0].Value.Uint64())
	baseObjects := int64(sample[1].Value.Uint64())
	var live, objects atomic.Int64
	live.Store(baseLive)
	objects.Store(baseObjects)
	stop := make(chan struct{})
	done := make(chan struct{})
	poll := func(s []metrics.Sample) {
		metrics.Read(s)
		if v := int64(s[0].Value.Uint64()); v > live.Load() {
			live.Store(v)
		}
		if v := int64(s[1].Value.Uint64()); v > objects.Load() {
			objects.Store(v)
		}
	}
	go func() {
		defer close(done)
		s := []metrics.Sample{{Name: sendLiveMetric}, {Name: sendHeapMetric}}
		for {
			poll(s)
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
	poll(sample)
	return sendPeaks{live: live.Load() - baseLive, objects: objects.Load() - baseObjects}
}

// sendRerunStopTheWorld re-runs the calling test in a child process of the
// same test binary with GODEBUG gcstoptheworld=2, and reports whether it did.
// In the child (the setting is already there) it returns false and the test
// runs.
func sendRerunStopTheWorld(t *testing.T) bool {
	t.Helper()
	if strings.Contains(os.Getenv("GODEBUG"), sendStopTheWorld) {
		return false
	}
	args := []string{"-test.run=^" + t.Name() + "$", "-test.count=1", "-test.timeout=1800s"}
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

func repeatTo(n int, unit string) []byte {
	b := []byte(strings.Repeat(unit, n/len(unit)+1))
	return b[:n]
}

// sendShape fills n bytes of content. Each call returns a fresh value, so no
// run reuses another run's memory.
type sendShape struct {
	name string
	fill func(n int) []byte
}

// sendShapes: plain ASCII, bytes the interpolating driver escapes (quote,
// backslash, NUL, newline, double quote, carriage return, tab, ^Z), multi-byte
// UTF-8 (cut at n bytes), invalid UTF-8 and arbitrary binary. MySQL may refuse
// some of them in a text column, but only after the driver has built and sent
// the packet, which is what is measured.
func sendShapes() []sendShape {
	return []sendShape{
		{"ascii", func(n int) []byte { return repeatTo(n, "a") }},
		{"escapable", func(n int) []byte { return repeatTo(n, "'\\\x00\n\"\r\t\x1a") }},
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

// sendReport keeps the tightest bound/live-peak ratio seen per family of
// points, and the tightest bound/sampled-heap ratio for information.
type sendReport struct {
	worst, sampled map[string]float64
	at             map[string]string
}

func newSendReport() *sendReport {
	return &sendReport{worst: map[string]float64{}, sampled: map[string]float64{}, at: map[string]string{}}
}

func (r *sendReport) observe(t *testing.T, family, point string, bound int64, peak sendPeaks) {
	t.Helper()
	if testing.Verbose() {
		t.Logf("point %s: bound=%d live-peak=%d sampled=%d", point, bound, peak.live, peak.objects)
	}
	require.GreaterOrEqualf(t, bound, peak.live,
		"%s: the send bound must cover the live heap the driver holds", point)
	if peak.objects > 0 {
		ratio := float64(bound) / float64(peak.objects)
		if w, ok := r.sampled[family]; !ok || ratio < w {
			r.sampled[family] = ratio
		}
	}
	if peak.live <= 0 {
		return
	}
	ratio := float64(bound) / float64(peak.live)
	if w, ok := r.worst[family]; !ok || ratio < w {
		r.worst[family], r.at[family] = ratio, point
	}
}

func (r *sendReport) log(t *testing.T) {
	t.Helper()
	for family, w := range r.worst {
		t.Logf("worst bound/live-peak %-12s %.3f at %s (bound/sampled heap at worst %.3f)",
			family, w, r.at[family], r.sampled[family])
	}
}

// myConfig is the adapter configuration of the MySQL integration stack, read
// from the PREST_DB_* variables the compose file sets.
func myConfig(t *testing.T, prepare bool) *config.Prest {
	t.Helper()
	host := strings.TrimSpace(os.Getenv("PREST_DB_HOST"))
	if host == "" {
		t.Skip("PREST_DB_HOST is not set: run inside the mysql integration stack")
	}
	port, err := strconv.Atoi(os.Getenv("PREST_DB_PORT"))
	if err != nil {
		port = 3306
	}
	return &config.Prest{
		PGHost:        host,
		PGPort:        port,
		PGUser:        os.Getenv("PREST_DB_USER"),
		PGPass:        os.Getenv("PREST_DB_PASS"),
		PGDatabase:    os.Getenv("PREST_DB_DATABASE"),
		PGSSLMode:     "disable",
		PGMaxOpenConn: 4,
		PGMaxIdleConn: 4,
		MySQLPrepare:  prepare,
	}
}

// mySendConn opens the pool through the adapter's own connection code (so the
// DSN, and with it interpolateParams, is exactly what prestd uses) and pins
// one connection with a temporary table.
func mySendConn(t *testing.T, prepare bool) *sql.Conn {
	t.Helper()
	a, ok := mysql.New(myConfig(t, prepare)).(*mysql.Adapter)
	require.True(t, ok)
	require.NoError(t, a.Connect())
	db, err := a.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(context.Background(),
		"CREATE TEMPORARY TABLE IF NOT EXISTS send_sweep (v LONGTEXT, b LONGBLOB)")
	require.NoError(t, err)
	return conn
}

// stmtPrepares reads the session's count of binary-protocol prepares.
func stmtPrepares(t *testing.T, conn *sql.Conn) int64 {
	t.Helper()
	var name string
	var value int64
	require.NoError(t, conn.QueryRowContext(context.Background(),
		"SHOW SESSION STATUS LIKE 'Com_stmt_prepare'").Scan(&name, &value))
	return value
}

// requireMode asserts which protocol a statement with a bound value uses on
// this connection: interpolateParams sends one text query (no prepare), the
// prepare mode prepares the statement on the server first.
func requireMode(t *testing.T, conn *sql.Conn, prepare bool) {
	t.Helper()
	before := stmtPrepares(t, conn)
	_, err := conn.ExecContext(context.Background(), "INSERT INTO send_sweep (v) VALUES (?)", "mode")
	require.NoError(t, err)
	after := stmtPrepares(t, conn)
	if prepare {
		require.Greater(t, after, before, "prepare mode must use the binary prepare protocol")
		return
	}
	require.Equal(t, before, after, "interpolateParams mode must send a text query, no prepare")
}

// myExecPeak warms the connection's buffer up, then returns the live peak and
// the total allocation of one ExecContext with fresh args, as the adapter
// calls it (database/sql falls back to prepare, exec, close when the driver
// does not interpolate).
func myExecPeak(t *testing.T, conn *sql.Conn, query string, args func() []any) (peak sendPeaks, total int64) {
	t.Helper()
	ctx := context.Background()
	_, _ = conn.ExecContext(ctx, query, args()...)
	values := args()
	peak = sendLivePeak(func() { _, _ = conn.ExecContext(ctx, query, values...) })
	values = args()
	total = sendTotalAlloc(func() { _, _ = conn.ExecContext(ctx, query, values...) })
	_, err := conn.ExecContext(ctx, "TRUNCATE send_sweep")
	require.NoError(t, err)
	return peak, total
}

// sendCachedBuffer is the most the driver keeps per connection and reuses
// (buffer.go maxCachedBufSize): a buffer up to it allocates nothing, so near
// it some of a statement's buffers come from the cache and others do not, and
// the allocation steps. Linearity is checked where the smaller run allocated
// at least four times it.
const sendCachedBuffer = 256 << 10

// requireLinear asserts that doubling what is sent at most about 2.5x the
// allocation (TotalAlloc is a linearity check here, not the charge).
func requireLinear(t *testing.T, point string, small, large int64) {
	t.Helper()
	if small < 4*sendCachedBuffer {
		return
	}
	require.LessOrEqualf(t, float64(large), 2.5*float64(small),
		"%s: doubling the values must not more than 2.5x the allocation (%d -> %d)", point, small, large)
}

func manyValuesInsert(count int) string {
	var q strings.Builder
	q.WriteString("INSERT INTO send_sweep (v) VALUES ")
	for i := range count {
		if i > 0 {
			q.WriteByte(',')
		}
		q.WriteString("(?)")
	}
	return q.String()
}

// TestDriverSendBoundCovers measures the live heap go-sql-driver/mysql holds
// to send bound values (database/sql's argument conversion, the driver's
// cached and grown packet buffers, the interpolated query string, the
// execute packet and long data) and asserts that mysql.SendBound covers it
// for every type, size and content shape, for one large value and for many
// small ones, in both protocol modes. Each mode subtest first proves which
// protocol the adapter's own DSN selected. Not parallel: the heap is
// process-wide.
func TestDriverSendBoundCovers(t *testing.T) {
	myConfig(t, false)
	if sendRerunStopTheWorld(t) {
		return
	}
	for _, prepare := range []bool{false, true} {
		t.Run(fmt.Sprintf("prepare=%v", prepare), func(t *testing.T) {
			conn := mySendConn(t, prepare)
			requireMode(t, conn, prepare)
			sweepSendBound(t, conn, prepare)
		})
	}
}

func sweepSendBound(t *testing.T, conn *sql.Conn, prepare bool) {
	report := newSendReport()
	bound := func(query string, args []any) int64 { return mysql.SendBound(query, args, prepare) }

	// One large value per statement, every shape: a string into LONGTEXT and
	// []byte into LONGBLOB.
	targets := []struct {
		family, query string
		bytes         bool
	}{
		{"text", "INSERT INTO send_sweep (v) VALUES (?)", false},
		{"bytes", "INSERT INTO send_sweep (b) VALUES (?)", true},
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
				peak, total := myExecPeak(t, conn, target.query, args)
				report.observe(t, target.family, point, bound(target.query, args()), peak)
				if small, ok := prev[n/2]; ok && n%2 == 0 {
					requireLinear(t, point, small, total)
				}
				prev[n] = total
			}
		}
	}

	// json.Number goes through database/sql's reflection converter.
	for _, n := range sendSweepSizes(1 << 20) {
		q := "INSERT INTO send_sweep (v) VALUES (?)"
		args := func() []any { return []any{json.Number(strings.Repeat("7", n))} }
		peak, _ := myExecPeak(t, conn, q, args)
		report.observe(t, "json.Number", fmt.Sprintf("json.Number n=%d", n), bound(q, args()), peak)
	}

	// Fixed-width types at their widest.
	fixed := map[string]func() []any{
		"int64":       func() []any { return []any{int64(math.MinInt64)} },
		"float64":     func() []any { return []any{-math.SmallestNonzeroFloat64} },
		"float64-max": func() []any { return []any{-math.MaxFloat64} },
		"bool":        func() []any { return []any{false} },
		"nil":         func() []any { return []any{nil} },
		"time": func() []any {
			return []any{time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.FixedZone("x", -(13*3600+59*60+59)))}
		},
	}
	for name, args := range fixed {
		q := "INSERT INTO send_sweep (v) VALUES (?)"
		peak, _ := myExecPeak(t, conn, q, args)
		report.observe(t, "fixed", name, bound(q, args()), peak)
	}

	// Many small values in one statement, as a batch insert sends them. In
	// prepare mode, values at or above 64 MiB/(n+1) bytes go as long data.
	for _, width := range []int{1, 16, 160, 1600, 16000} {
		prev := map[int]int64{}
		for _, count := range []int{1 << 8, 1 << 9, 1 << 12, 1 << 13, 1 << 15, 65535} {
			if width*count > sendSweepMaxBytes+1<<20 {
				continue
			}
			q := manyValuesInsert(count)
			for _, shape := range sendShapes()[:4] {
				args := func() []any {
					out := make([]any, count)
					for i := range out {
						out[i] = string(shape.fill(width))
					}
					return out
				}
				point := fmt.Sprintf("many %s width=%d count=%d", shape.name, width, count)
				peak, total := myExecPeak(t, conn, q, args)
				report.observe(t, "many", point, bound(q, args()), peak)
				if small, ok := prev[count/2]; ok && shape.name == "ascii" {
					requireLinear(t, point, small, total)
				}
				if shape.name == "ascii" {
					prev[count] = total
				}
			}
		}
	}

	report.log(t)
}
