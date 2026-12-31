package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/prest/prest/v2/registry"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/helpers"
	"github.com/prest/prest/v2/middlewares"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/prest/prest/v2/rowbudget"
	prestscanner "github.com/prest/prest/v2/scanner"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"
	"go.uber.org/mock/gomock"
)

type mcpCountingCharger struct{ total int64 }

func (c *mcpCountingCharger) Charge(n int64) error {
	c.total += n
	return nil
}

type mcpFailingCharger struct{ calls, failAt int }

func (c *mcpFailingCharger) Charge(int64) error {
	c.calls++
	if c.calls >= c.failAt {
		return requestbudget.ErrExhausted
	}
	return nil
}

func denseFilters(size int) string {
	return `{"a":[` + strings.TrimSuffix(strings.Repeat("{},", size/3), ",") + `]}`
}

func mcpFilterCall(arguments string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.select_table","arguments":{"database":"prest-test","schema":"public","table":"users","filters":` + arguments + `}}}`
}

func chargeJSONTotal(t *testing.T, raw string) int64 {
	t.Helper()
	c := &mcpCountingCharger{}
	require.NoError(t, batchvalues.ChargeJSON([]byte(raw), c.Charge))
	return c.total
}

// MCP charges its whole JSON-RPC body before decoding any of it: a value-dense
// tools/call is refused by the budget before any adapter call, the charge
// covers what the envelope, payload and argument decodes keep, initialize is
// charged the same way, and invalid JSON still answers 400.
func TestMCPChargesDecode(t *testing.T) {
	t.Run("a value-dense tools/call over the budget gets 413 and no adapter call", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		// Mocks without EXPECT: any adapter call fails the test.
		h := NewMCPHandler(Deps{
			Catalog: mockgen.NewMockCatalogQuerier(ctrl), Executor: mockgen.NewMockQueryExecutor(ctrl),
			Perms: mockgen.NewMockPermissionsChecker(ctrl), DB: mockgen.NewMockDatabaseRegistry(ctrl),
			Dialect: pgDialect{}, PGDatabase: "prest-test",
		})
		n := negroni.New(middlewares.BodyLimit(2<<20, 4<<20, time.Second))
		n.UseHandler(h)
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(mcpFilterCall(denseFilters(1<<20)))))

		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.JSONEq(t, `{"error":"request body is too large to process"}`, rec.Body.String())
	})

	t.Run("a small tools/call is charged the walk plus three copies", func(t *testing.T) {
		t.Parallel()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.no_such_tool","arguments":{"filters":{"a":[1,2,3]}}}}`
		c := &mcpCountingCharger{}
		req := httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(body))
		rec := httptest.NewRecorder()
		NewMCPHandler(Deps{}).ServeHTTP(rec, req.WithContext(requestbudget.With(req.Context(), c)))

		require.GreaterOrEqual(t, c.total, chargeJSONTotal(t, body)+3*int64(len(body)))
	})

	t.Run("initialize with a value-dense protocolVersion is charged the same way", func(t *testing.T) {
		t.Parallel()
		body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":` + denseFilters(64<<10) + `}}`
		c := &mcpCountingCharger{}
		req := httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(body))
		rec := httptest.NewRecorder()
		NewMCPHandler(Deps{}).ServeHTTP(rec, req.WithContext(requestbudget.With(req.Context(), c)))

		require.Equal(t, http.StatusOK, rec.Code)
		require.GreaterOrEqual(t, c.total, chargeJSONTotal(t, body)+3*int64(len(body)))
	})

	t.Run("a refused charge stops before any decode", func(t *testing.T) {
		t.Parallel()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
		for failAt := 1; failAt <= 2; failAt++ {
			c := &mcpFailingCharger{failAt: failAt}
			req := httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(body))
			rec := httptest.NewRecorder()
			NewMCPHandler(Deps{}).ServeHTTP(rec, req.WithContext(requestbudget.With(req.Context(), c)))

			require.Equal(t, http.StatusServiceUnavailable, rec.Code, "failAt %d", failAt)
			require.Equal(t, failAt, c.calls)
		}
	})

	t.Run("invalid JSON still answers 400 invalid request", func(t *testing.T) {
		t.Parallel()
		c := &mcpCountingCharger{}
		req := httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(`{"jsonrpc":`))
		rec := httptest.NewRecorder()
		NewMCPHandler(Deps{}).ServeHTTP(rec, req.WithContext(requestbudget.With(req.Context(), c)))

		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "invalid request")
	})
}

// paddedRPC is a JSON-RPC request padded with whitespace to size bytes.
func paddedRPC(method, params string, size int) []byte {
	head := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":` + params
	return []byte(head + strings.Repeat(" ", size-len(head)-1) + `}`)
}

// TestHandleRPCDecoderCharged (C5, AC-12): handleRPC charges the copy of its
// body before it makes it and its decoder windows as transient marks, so a
// 4 MiB whitespace-padded JSON-RPC body is refused under a small budget before
// any tool runs, and a refused copy allocates nothing of the body's size.
func TestHandleRPCDecoderCharged(t *testing.T) {
	const size = 4 << 20

	t.Run("a 4 MiB padded tools/call under a small budget is refused with no tool call", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		// Mocks without EXPECT: any adapter call fails the test.
		h := NewMCPHandler(Deps{
			Catalog: mockgen.NewMockCatalogQuerier(ctrl), Executor: mockgen.NewMockQueryExecutor(ctrl),
			Perms: mockgen.NewMockPermissionsChecker(ctrl), DB: mockgen.NewMockDatabaseRegistry(ctrl),
			Dialect: pgDialect{}, PGDatabase: "prest-test",
		})
		n := negroni.New(middlewares.BodyLimit(5<<20, 6<<20, time.Second))
		n.UseHandler(h)
		body := paddedRPC("tools/call", `{"name":"prest.select_table","arguments":{"database":"prest-test","schema":"public","table":"users"}}`, size)
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", bytes.NewReader(body)))

		require.Contains(t, []int{http.StatusRequestEntityTooLarge, http.StatusServiceUnavailable}, rec.Code, rec.Body.String())
	})

	t.Run("the copy is charged exactly and the decoder window as a mark", func(t *testing.T) {
		body := paddedRPC("initialize", `{}`, size)
		c := &transientRecorder{}
		req := httptest.NewRequest(http.MethodPost, "/_mcp", nil)
		req.Body = lenBody{bytes.NewReader(body)}
		rec := httptest.NewRecorder()
		NewMCPHandler(Deps{}).ServeHTTP(rec, req.WithContext(requestbudget.With(req.Context(), c)))

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotEmpty(t, c.calls)
		require.Equal(t, int64(size), c.calls[0], "the first charge is the copy of the body, exactly")
		require.NotEmpty(t, c.marks, "the decoder windows are charged as transient marks")
		require.GreaterOrEqual(t, slices.Max(c.marks), int64(size), "the whitespace run is inside a charged window")
	})

	t.Run("a refused copy charge allocates nothing of the body's size", func(t *testing.T) {
		body := paddedRPC("initialize", `{}`, size)
		req := httptest.NewRequest(http.MethodPost, "/_mcp", nil)
		req.Body = lenBody{bytes.NewReader(body)}
		c := newAllocOrderCharger(1 << 20)
		rec := httptest.NewRecorder()
		NewMCPHandler(Deps{}).ServeHTTP(rec, req.WithContext(requestbudget.With(req.Context(), c)))

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.Equal(t, []int64{size}, c.charges)
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		require.Less(t, int64(ms.TotalAlloc-c.start), int64(64<<10))
	})
}

// The heap kept by handleRPC's decodes of a tools/call (envelope, tool
// payload, select arguments, all held) stays within what MCP charges for the
// body. Not parallel: MemStats is process-wide. The charge and the kept heap
// are both per body byte (per value of a dense shape), so a 256 KiB sample
// proves the same bound as a larger one and keeps the package fast.
func TestMCPChargeCoversDecodes(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	const sample = 256 << 10
	for name, arguments := range map[string]string{
		"dense objects": denseFilters(sample),
		"dense numbers": `{"a":[` + strings.TrimSuffix(strings.Repeat("1,", sample/2), ",") + `]}`,
		"dense strings": `{"a":[` + strings.TrimSuffix(strings.Repeat(`"s",`, sample/4), ",") + `]}`,
		// One-key objects pay for a map group each, the costliest shape per byte.
		"dense one-key objects": `{"a":[` + strings.TrimSuffix(strings.Repeat(`{"":0},`, sample/7), ",") + `]}`,
		"dense nested arrays":   `{"a":[` + strings.TrimSuffix(strings.Repeat(`[[1]],`, sample/6), ",") + `]}`,
		"one-key chain":         `{"a":` + strings.Repeat(`{"":`, 5000) + `0` + strings.Repeat(`}`, 5000) + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(mcpFilterCall(arguments))
			charge := chargeJSONTotal(t, string(raw)) + 3*int64(len(raw))

			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			var req mcpJSONRPCRequest
			require.NoError(t, json.NewDecoder(bytes.NewReader(raw)).Decode(&req))
			var payload struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			require.NoError(t, decodeWithNumbers(req.Params, &payload))
			var args mcpSelectArgs
			require.NoError(t, decodeWithNumbers(payload.Arguments, &args))
			runtime.GC()
			runtime.ReadMemStats(&after)
			runtime.KeepAlive(&req)
			runtime.KeepAlive(&payload)
			runtime.KeepAlive(&args)

			live := int64(after.HeapAlloc) - int64(before.HeapAlloc)
			t.Logf("body %d: charge %d, live %d", len(raw), charge, live)
			require.LessOrEqual(t, live, charge)
		})
	}
}

// mcpUnregisteredDeps answers no database as registered, so every tool stops
// right after decoding its arguments; the catalog, executor and permission
// mocks have no EXPECT, so any adapter call fails the test.
func mcpUnregisteredDeps(ctrl *gomock.Controller) Deps {
	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered(gomock.Any()).Return(false).AnyTimes()
	db.EXPECT().GetDatabase().Return("prest-test").AnyTimes()
	db.EXPECT().Aliases().Return([]string{"prest-test"}).AnyTimes()
	return Deps{
		Catalog: mockgen.NewMockCatalogQuerier(ctrl), Executor: mockgen.NewMockQueryExecutor(ctrl),
		Perms: mockgen.NewMockPermissionsChecker(ctrl), DB: db,
		Dialect: pgDialect{}, PGDatabase: "prest-test",
		Expose: config.ExposeConf{Enabled: true, DatabaseListing: true, SchemaListing: true, TableListing: true},
	}
}

func mcpToolBody(tool, arguments string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + arguments + `}}`
}

type mcpArgsShape struct {
	name string
	args func(size int) string
}

// mcpArgsShapes build select arguments of about size bytes: dense filters of
// each JSON kind, long column and order lists, one long string and escapes.
func mcpArgsShapes() []mcpArgsShape {
	const head = `{"database":"nope","schema":"public","table":"users",`
	list := func(field, open, unit, close string) func(int) string {
		return func(size int) string {
			n := max((size-len(head)-len(field)-len(open)-len(close)-4)/(len(unit)+1), 1)
			return head + `"` + field + `":` + open + strings.TrimSuffix(strings.Repeat(unit+",", n), ",") + close + `}`
		}
	}
	str := func(escaped bool) func(int) string {
		return func(size int) string {
			return head + `"columns":["` + padJSONString(max(size-len(head)-16, 1), 'C', escaped) + `"]}`
		}
	}
	return []mcpArgsShape{
		{"dense filter objects", list("filters", `{"a":[`, `{}`, `]}`)},
		{"dense one-key filter objects", list("filters", `{"a":[`, `{"":0}`, `]}`)},
		{"dense filter numbers", list("filters", `{"a":[`, `1`, `]}`)},
		{"dense nested filter arrays", list("filters", `{"a":[`, `[[1]]`, `]}`)},
		{"many filter keys", func(size int) string {
			n := max((size-len(head)-16)/12, 1)
			var b strings.Builder
			for i := range n {
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `"k%07d":0`, i)
			}
			return head + `"filters":{` + b.String() + `}}`
		}},
		{"long column list", list("columns", `[`, `"c"`, `]`)},
		{"long order_by list", list("order_by", `[`, `"o"`, `]`)},
		{"one long column name", str(false)},
		{"one escaped column name", str(true)},
	}
}

// MCP tool arguments (S98) are charged a second time, by batchvalues.ChargeJSON
// and a bound for the decoder's buffer, before they are decoded into the
// tool's typed arguments: for every tool that takes arguments the recorded
// total exceeds the first-tree charge plus three body copies by at least
// ChargeJSON(arguments); a refused second charge answers 503 with no adapter
// call; a normal select at the default limits is answered as before; and the
// sweep checks that the second charge covers everything the ChargeJSON walk
// and the typed decode of the arguments allocate. Not parallel: the sweep
// sets the process-wide GC percent.
func TestDecodeArgsChargedEmptyAndMalformed(t *testing.T) {
	t.Parallel()
	var charged int64
	charge := func(n int64) error { charged += n; return nil }

	for _, raw := range []string{"", "null"} {
		dst := map[string]any{"keep": true}
		require.NoError(t, decodeArgsCharged([]byte(raw), &dst, charge, charge), "raw %q", raw)
		require.Equal(t, map[string]any{"keep": true}, dst, "raw %q leaves the destination alone", raw)
	}
	require.Zero(t, charged, "empty arguments charge nothing")

	var dst map[string]any
	err := decodeArgsCharged([]byte(`{"a":`), &dst, charge, charge)
	require.Error(t, err)
	require.NotErrorIs(t, err, requestbudget.ErrExhausted, "a syntax error is not a budget refusal")
	require.Nil(t, dst)
}

func TestMCPArgsChargedOnce(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	tools := []struct{ tool, args string }{
		{"prest.list_schemas", `{"database":"nope"}`},
		{"prest.list_tables", `{"database":"nope","schema":"public"}`},
		{"prest.describe_table", `{"database":"nope","schema":"public","table":"users"}`},
		{"prest.select_table", `{"database":"nope","schema":"public","table":"users","columns":["id"],"filters":{"a":[1,2,3]}}`},
		{"prest.select.nope.public.users", `{"columns":["id"],"order_by":["id"],"filters":{"a":{"b":[1]}}}`},
	}
	firstCharge := func(t *testing.T, body string) int64 {
		return chargeJSONTotal(t, body) + 3*int64(len(body))
	}

	t.Run("each tool's arguments are charged once more before their decode", func(t *testing.T) {
		for _, tc := range tools {
			ctrl := gomock.NewController(t)
			body := mcpToolBody(tc.tool, tc.args)
			c := &stepCharger{}
			req := httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(body))
			rec := httptest.NewRecorder()

			NewMCPHandler(mcpUnregisteredDeps(ctrl)).ServeHTTP(rec, req.WithContext(requestbudget.With(req.Context(), c)))

			require.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", tc.tool, rec.Body.String())
			second := c.total - firstCharge(t, body)
			args := chargeJSONTotal(t, tc.args)
			require.GreaterOrEqual(t, second, args, "%s: the arguments must be charged again", tc.tool)
			// A generous linear ceiling: the arguments are not charged again and again.
			require.LessOrEqual(t, second, 3*args+16*int64(len(tc.args))+128<<10, "%s: the arguments are charged once", tc.tool)
			ctrl.Finish()
		}
	})

	t.Run("a refused second charge answers 503 with no adapter call", func(t *testing.T) {
		// Call 1 is the first-tree walk and call 2 the three body copies; the
		// arguments' charge starts at call 3, and its walk is charged from call 4.
		for _, failAt := range []int{3, 4} {
			for _, tc := range tools {
				ctrl := gomock.NewController(t)
				deps := mcpUnregisteredDeps(ctrl)
				// A registry with no EXPECT: validation after the decode would call it.
				deps.DB = mockgen.NewMockDatabaseRegistry(ctrl)
				deps.PGDatabase = "prest-test"
				body := mcpToolBody(tc.tool, tc.args)
				c := &stepCharger{failAt: failAt}
				req := httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(body))
				rec := httptest.NewRecorder()

				NewMCPHandler(deps).ServeHTTP(rec, req.WithContext(requestbudget.With(req.Context(), c)))

				require.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s failAt %d: %s", tc.tool, failAt, rec.Body.String())
				require.Contains(t, rec.Body.String(), "request budget exhausted", tc.tool)
				require.Equal(t, failAt, c.calls, tc.tool)
				ctrl.Finish()
			}
		}
	})

	t.Run("a normal select at the default limits is answered as before", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		executor, perms, db := setupSelectMocks(ctrl)
		h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
		n := negroni.New(middlewares.BodyLimit(config.DefaultHTTPMaxBodyBytes, config.DefaultHTTPMaxInflightBodyBytes, time.Second))
		n.UseHandler(h)
		body := mcpToolBody("prest.select_table", `{"database":"prest-test","schema":"public","table":"users","limit":5,"filters":{"id":1}}`)
		rec := httptest.NewRecorder()

		n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(body)))

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), `"count":1`)
	})

	t.Run("the second charge covers the walk and the decode of the arguments", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h := NewMCPHandler(mcpUnregisteredDeps(ctrl))
		// TotalAlloc counts every goroutine. The measurement is exclusive only
		// while every other goroutine is parked in package testing, so the
		// sweep asserts that before and after each point.
		// The goroutine of the subtest before this one may still be exiting,
		// so the baseline waits for it; the checks around each point do not.
		// Each look takes a 1 MiB buffer, so it waits with the collector on.
		stray, baseline := settledGoroutines()
		require.Empty(t, stray, "goroutines before the sweep")
		sweepGCOff(t)
		for _, shape := range mcpArgsShapes() {
			worst, worstCharge, minHeadroom, maxPerCJ := int64(0), int64(0), 0.0, 0.0
			// The full grid stops at 2^19 + 1: a denser point would allocate more than 64 MiB.
			for i, size := range append([]int{64}, chargeSweepSizes(6, 14, 19, 1<<19+1)...) {
				args := shape.args(size)
				body := mcpToolBody("prest.select_table", args)
				c := &stepCharger{}
				req := httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(body))
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req.WithContext(requestbudget.With(req.Context(), c)))
				require.Equal(t, http.StatusBadRequest, rec.Code, "%s %d: %s", shape.name, size, rec.Body.String())
				second := c.total - firstCharge(t, body)

				// One measured run per point, on inputs and a destination
				// built fresh for it: nothing is reused from an earlier run.
				raw := []byte(args)
				var decoded mcpSelectArgs
				var walkErr, decodeErr error
				require.Equal(t, baseline, requireOnlyParkedTestingGoroutines(t), "%s %d: goroutines before the measurement", shape.name, size)
				delta := coldAllocs(func() {
					walkErr = batchvalues.ChargeJSON(raw, func(int64) error { return nil })
					decodeErr = decodeWithNumbers(raw, &decoded)
				})
				require.Equal(t, baseline, requireOnlyParkedTestingGoroutines(t), "%s %d: goroutines after the measurement", shape.name, size)
				runtime.KeepAlive(&decoded)
				require.NoError(t, walkErr)
				require.NoError(t, decodeErr)
				if i == 0 {
					continue // warm-up: one-off lazy initialisation is not per request
				}
				t.Logf("PT|%s|%d|%d|%d|%d", shape.name, len(raw), chargeJSONTotal(t, args), delta, second)
				require.GreaterOrEqual(t, second, delta, "%s arguments %d: second charge %d, allocated %d", shape.name, len(raw), second, delta)
				if delta > worst {
					worst, worstCharge = delta, second
				}
				if headroom := float64(second) / float64(delta); minHeadroom == 0 || headroom < minHeadroom {
					minHeadroom = headroom
				}
				maxPerCJ = max(maxPerCJ, float64(delta)/float64(chargeJSONTotal(t, args)))
			}
			t.Logf("%-30s worst allocated %9d, its charge %9d, least charge/allocated %.2f, most allocated/ChargeJSON %.2f",
				shape.name, worst, worstCharge, minHeadroom, maxPerCJ)
		}
	})
}

// requireOnlyParkedTestingGoroutines fails unless every goroutine other than
// the caller is parked inside package testing (paused parallel tests, waiting
// parents, the runner): none of them can allocate, so a TotalAlloc delta
// taken now holds only the caller's allocations. A goroutine left running by
// an earlier test, or a finalizer that is running, fails the check with its
// stack. It returns the goroutine count.
func requireOnlyParkedTestingGoroutines(t *testing.T) int {
	t.Helper()
	stray, count := strayGoroutine()
	if stray != "" {
		t.Fatalf("a goroutine outside package testing can allocate during the measurement:\n%s", stray)
	}
	return count
}

// strayGoroutine returns the stack of the first goroutine, other than the
// caller, that is not parked inside package testing ("" when there is none),
// and the goroutine count.
func strayGoroutine() (string, int) {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := runtime.NumGoroutine()
	// The caller's own stack comes first; the others follow it.
	for _, g := range strings.Split(string(buf), "\n\n")[1:] {
		lines := strings.SplitN(strings.TrimSpace(g), "\n", 3)
		if len(lines) < 2 {
			continue
		}
		header, top := lines[0], strings.TrimSpace(lines[1])
		parked := !strings.Contains(header, "[running") && !strings.Contains(header, "[runnable")
		if !parked || !strings.HasPrefix(top, "testing.") {
			return g, count
		}
	}
	return "", count
}

// settledGoroutines is strayGoroutine once the goroutines that are about to
// exit have gone: package testing lets a test go on while the goroutine of the
// subtest before it is still returning. It yields a bounded number of times,
// so a goroutine that stays is still reported.
func settledGoroutines() (string, int) {
	stray, count := strayGoroutine()
	for i := 0; stray != "" && i < 1000; i++ {
		runtime.Gosched()
		stray, count = strayGoroutine()
	}
	return stray, count
}

// The sweep's exclusivity check sees a goroutine an earlier test left behind,
// whether it is parked outside package testing or still running, and passes
// once it has exited. It inspects every goroutine of the process, so it runs
// alone in a child process (measuredAlone), like the sweep it guards.
func TestStrayGoroutineDetected(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	stray, _ := settledGoroutines()
	require.Empty(t, stray, "only the test runner's goroutines exist before the leak")

	release, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		leftBehindByEarlierTest(release)
	}()
	// Wait (a bounded number of yields) until the leaked goroutine is parked
	// on release.
	for range 10000 {
		stray, _ = strayGoroutine()
		if strings.Contains(stray, "leftBehindByEarlierTest") {
			break
		}
		runtime.Gosched()
	}
	require.Contains(t, stray, "leftBehindByEarlierTest")
	stray, _ = settledGoroutines()
	require.Contains(t, stray, "leftBehindByEarlierTest", "waiting does not hide a goroutine that stays")

	// A goroutine that never parks (it could allocate at any time) is seen
	// as well, once the parked one has gone.
	busy, stopped := make(chan struct{}), make(chan struct{})
	var stop atomic.Bool
	go func() {
		defer close(stopped)
		close(busy)
		for !stop.Load() {
		}
	}()
	<-busy
	close(release)
	<-exited
	stray, _ = strayGoroutine()
	require.NotEmpty(t, stray)
	require.NotContains(t, stray, "leftBehindByEarlierTest")
	require.Contains(t, stray, "TestStrayGoroutineDetected.func", "a running goroutine is not parked")
	stop.Store(true)
	<-stopped
	stray, _ = settledGoroutines()
	require.Empty(t, stray, "a goroutine that exits is waited for")
}

//go:noinline
func leftBehindByEarlierTest(release <-chan struct{}) { <-release }

func expectShowColumns(t *testing.T, ctrl *gomock.Controller, executor *mockgen.MockQueryExecutor, body string) {
	t.Helper()

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowColumnsCtx(gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(body))
}

// Contract for S93: select_table writes body arguments into its SQL, and the
// postgres adapter keeps such SQL out of its statement cache only because the
// context it receives carries the request's charger (requestbudget.Lookup).
// This guards against an MCP change that detaches the context.
func TestMCPSelectNotCached(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)
	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1}]`))
	var queryCtx context.Context
	var querySQL string
	rows := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, sql string, _ ...interface{}) *mockgen.MockScanner {
			queryCtx, querySQL = ctx, sql
			return rows
		})
	rows.EXPECT().Err().Return(nil)
	rows.EXPECT().Bytes().Return([]byte(`[{"id":1}]`))

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	n := negroni.New(middlewares.BodyLimit(2<<20, 4<<20, time.Second))
	n.UseHandler(h)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.select_table","arguments":{"database":"prest-test","schema":"public","table":"users","limit":7,"offset":3}}}`
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(body)))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, querySQL, "LIMIT 7 OFFSET 3", "the SQL text is shaped by the body")
	require.NotNil(t, queryCtx)
	_, hasBody := requestbudget.Lookup(queryCtx)
	require.True(t, hasBody, "QueryCtx must receive the request's charger")
}

// A connection failure while running tools/call select_table answers 503 without the host:port.
func TestMCPHandler_RPC_SelectTable_Unavailable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)
	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1}]`))
	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(dialError())

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.select.prest-test.public.users"}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), "database unavailable")
	requireNoAddressLeak(t, rec.Body.String())
}

// A failing column listing during list_tables answers 503 without the host:port.
func TestMCPHandler_RPC_ListTables_ColumnsUnavailable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog, executor, db := mockgen.NewMockCatalogQuerier(ctrl), mockgen.NewMockQueryExecutor(ctrl), mockDatabaseRegistry(ctrl)
	catalog.EXPECT().TableClause().Return("SELECT table").AnyTimes()
	catalog.EXPECT().TableWhere("").Return("").AnyTimes()
	catalog.EXPECT().TableOrderBy("").Return("").AnyTimes()
	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(tableScanner).AnyTimes()
	tableScanner.EXPECT().Err().Return(nil).AnyTimes()
	tableScanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users","type":"table"}]`)).AnyTimes()
	colScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowColumnsCtx(gomock.Any()).Return(colScanner).AnyTimes()
	colScanner.EXPECT().Err().Return(dialError()).AnyTimes()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.list_tables","arguments":{"database":"prest-test"}}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), "database unavailable")
	requireNoAddressLeak(t, rec.Body.String())
}

func TestMCPHandler_GetDiscovery(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().TableClause().Return(`SELECT n.nspname as "schema", c.relname as "name" FROM pg_catalog.pg_class c`)
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(tableScanner)
	tableScanner.EXPECT().Err().Return(nil)
	tableScanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users","type":"table"}]`))

	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true).AnyTimes()
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"*"}, nil).AnyTimes()

	expectShowColumns(t, ctrl, executor, `[
		{"table_schema":"public","table_name":"users","column_name":"id","data_type":"integer","position":1},
		{"table_schema":"public","table_name":"users","column_name":"name","data_type":"text","position":2}
	]`)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/_mcp", nil)

	h.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "prest.select.prest-test.public.users")
	require.Contains(t, rec.Body.String(), "order_by")
	require.Contains(t, rec.Body.String(), "filters")
}

func TestMCPHandler_HandleRPC_InvalidJSON(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	h := NewMCPHandler(Deps{})
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", bytes.NewBufferString("{")))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid request")
}

func TestMCPHandler_HandleRPC_MissingMethod(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	h := NewMCPHandler(Deps{})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1}`)
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "missing method")
}

func TestMCPHandler_SelectTableWithFiltersAndOrder(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id", "name"}, nil)

	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[
		{"column_name":"id","data_type":"integer","position":1},
		{"column_name":"name","data_type":"text","position":2}
	]`))

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(
		gomock.Any(),
		`SELECT "id", "name" FROM "public"."users" WHERE "name" = $1 ORDER BY "id" DESC LIMIT 10 OFFSET 5`,
		"Alice",
	).Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"id":1,"name":"Alice"}]`))

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	result, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test",
		Schema:   "public",
		Table:    "users",
		Columns:  []string{"id", "name"},
		Filters:  map[string]any{"name": "Alice"},
		OrderBy:  []string{"-id"},
		Limit:    10,
		Offset:   5,
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.(mcpSelectResult).Count)
}

func TestMCPHandler_ListDatabasesUsesAliases(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().Aliases().Return([]string{"prest-test", "secondary-db"})
	db.EXPECT().PhysicalName("prest-test").Return("prest-test")
	db.EXPECT().PhysicalName("secondary-db").Return("secondary-cluster")

	h := NewMCPHandler(Deps{DB: db, PGDatabase: "prest-test"})
	rows, err := h.listDatabases(httptest.NewRequest(http.MethodGet, "/_mcp", nil))
	require.NoError(t, err)
	payload := rows.([]map[string]any)
	require.Len(t, payload, 2)
	require.Equal(t, "secondary-cluster", payload[1]["physical_name"])
}

func TestMCPHandler_AccessDeniedFiltersTools(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().TableClause().Return(`SELECT n.nspname as "schema", c.relname as "name" FROM pg_catalog.pg_class c`)
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(tableScanner)
	tableScanner.EXPECT().Err().Return(nil)
	tableScanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users","type":"table"}]`))
	expectShowColumns(t, ctrl, executor, `[{"table_schema":"public","table_name":"users","column_name":"id","data_type":"integer","position":1}]`)

	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(false).AnyTimes()

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	tools, err := h.tools(httptest.NewRequest(http.MethodGet, "/_mcp", nil))
	require.NoError(t, err)

	for _, tool := range tools {
		require.NotContains(t, tool.Name, "prest.select.prest-test.public.users")
	}
}

func TestMCPHandler_ListSchemasDoesNotLeakWhenAllFiltered(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schema", false)
	catalog.EXPECT().SchemaOrderBy("", false).Return("")
	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	schemaScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT schema ").Return(schemaScanner)
	schemaScanner.EXPECT().Err().Return(nil)
	schemaScanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public"},{"schema":"secret"}]`))

	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT table  ").Return(tableScanner)
	tableScanner.EXPECT().Err().Return(nil)
	tableScanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users","type":"table"}]`))

	expectShowColumns(t, ctrl, executor, `[{"table_schema":"public","table_name":"users","column_name":"id","data_type":"integer","position":1}]`)

	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(false)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	result, err := h.listSchemas(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpListSchemasArgs{Database: "prest-test"})
	require.NoError(t, err)
	require.Empty(t, result.([]map[string]any))
}

func TestMCPHandler_ToolsCallRejectsUnknownTool(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.drop_table"}}`)
	req := httptest.NewRequest(http.MethodPost, "/_mcp", body)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "unsupported tool")
}

func TestMCPHandler_ServeHTTP_MethodNotAllowed(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/_mcp", nil))

	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	require.Contains(t, rec.Body.String(), "method not allowed")
}

func TestMCPHandler_DispatchRPC_Initialize(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	result, err := h.dispatchRPC(httptest.NewRequest(http.MethodPost, "/_mcp", nil), "initialize", nil)
	require.NoError(t, err)
	require.NotNil(t, result)
}

func mcpInitialize(t *testing.T, body string) map[string]any {
	t.Helper()

	rec := httptest.NewRecorder()
	h := NewMCPHandler(Deps{})
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", bytes.NewBufferString(body)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp struct {
		Result map[string]any `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp.Result
}

func TestMCPHandler_Initialize_NegotiatesProtocolVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		requested string
		expected  string
	}{
		{"supported latest", `"2025-06-18"`, "2025-06-18"},
		{"supported older", `"2024-11-05"`, "2024-11-05"},
		{"unsupported", `"1999-01-01"`, mcpLatestProtocolVersion},
		{"not a string", `42`, mcpLatestProtocolVersion},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result := mcpInitialize(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":`+tc.requested+`,"capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`)
			require.Equal(t, tc.expected, result["protocolVersion"])
		})
	}

	t.Run("missing params", func(t *testing.T) {
		t.Parallel()

		result := mcpInitialize(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
		require.Equal(t, mcpLatestProtocolVersion, result["protocolVersion"])
	})
}

func TestMCPHandler_Initialize_ServerInfoReportsReleaseVersion(t *testing.T) {
	t.Parallel()

	result := mcpInitialize(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	serverInfo, ok := result["serverInfo"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, mcpServerName, serverInfo["name"])
	require.Equal(t, helpers.PrestReleaseVersion(), serverInfo["version"])
}

func TestMCPHandler_HandleRPC_AcceptsUnknownFields(t *testing.T) {
	t.Parallel()

	result := mcpInitialize(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","_meta":{"progressToken":"abc"}},"_meta":{"trace":"x"}}`)
	require.Equal(t, "2025-06-18", result["protocolVersion"])
}

func TestMCPHandler_Ping_ReturnsEmptyResult(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	rec := httptest.NewRecorder()
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":"123","method":"ping"}`)
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"jsonrpc":"2.0","id":"123","result":{}}`, rec.Body.String())
}

func TestMCPHandler_DispatchRPC_ToolsList(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(tableScanner).AnyTimes()
	tableScanner.EXPECT().Err().Return(nil).AnyTimes()
	tableScanner.EXPECT().Bytes().Return([]byte(`[]`)).AnyTimes()
	expectShowColumns(t, ctrl, executor, `[]`)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, DB: db, PGDatabase: "prest-test"})
	result, err := h.dispatchRPC(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "tools/list", nil)
	require.NoError(t, err)
	payload := result.(map[string]any)
	require.NotEmpty(t, payload["tools"])
}

func TestMCPHandler_DispatchRPC_UnsupportedMethod(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	_, err := h.dispatchRPC(httptest.NewRequest(http.MethodPost, "/_mcp", nil), "unknown/method", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported method")
}

func TestMCPHandler_RPC_ListDatabases(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().Aliases().Return([]string{"prest-test"}).AnyTimes()
	db.EXPECT().PhysicalName("prest-test").Return("prest-test")

	h := NewMCPHandler(Deps{DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.list_databases"}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "prest-test")
}

func TestMCPHandler_RPC_ListSchemas(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog, executor, perms, db := setupSchemaListMocks(ctrl)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.list_schemas","arguments":{"database":"prest-test"}}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "public")
}

func TestMCPHandler_RPC_ListTables(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog, executor, perms, db := setupTableListMocks(ctrl, "")

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.list_tables","arguments":{"database":"prest-test"}}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "users")
}

func TestMCPHandler_RPC_ListTablesWithSchema(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog, executor, perms, db := setupTableListMocks(ctrl, "public")

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.list_tables","arguments":{"database":"prest-test","schema":"public"}}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "users")
}

func TestMCPHandler_RPC_DescribeTable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	db := mockDatabaseRegistry(ctrl)

	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1}]`))

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: allowUsersID(ctrl), DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.describe_table","arguments":{"database":"prest-test","schema":"public","table":"users"}}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"name":"id"`)
}

// TestMCPHandler_DescribeTable_NoPermission guards against describe_table
// exposing full table schema (column names/types) regardless of per-user
// permissions. Unlike selectTable, describeTable used to call describeColumns
// directly with no selectableColumns/TablePermissions/FieldsPermissions
// check, so it leaked schema metadata even when the user has no read access
// to the table.
func TestMCPHandler_DescribeTable_NoPermission(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	// A denied table is refused before any column lookup.
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(false)

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	_, err := h.describeTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpDescribeArgs{
		Database: "prest-test", Schema: "public", Table: "users",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "permission")
}

// TestMCPHandler_DescribeTable_FiltersColumnsByFieldPermissions guards the
// column-level half of the same gap: even when a user has table-level read
// access, describe_table must only report the columns FieldsPermissions
// actually grants, not the full schema.
func TestMCPHandler_DescribeTable_FiltersColumnsByFieldPermissions(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(
		`[{"column_name":"id","data_type":"integer","position":1},{"column_name":"ssn","data_type":"text","position":2}]`,
	))
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	result, err := h.describeTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpDescribeArgs{
		Database: "prest-test", Schema: "public", Table: "users",
	})
	require.NoError(t, err)

	payload := result.(map[string]any)
	require.Equal(t, 1, payload["count"])
	columns := payload["columns"].([]mcpColumn)
	require.Len(t, columns, 1)
	require.Equal(t, "id", columns[0].Name)
}

func TestMCPHandler_RPC_SelectTable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor, perms, db := setupSelectMocks(ctrl)

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.select_table","arguments":{"database":"prest-test","schema":"public","table":"users","limit":5}}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"count":1`)
}

func TestMCPHandler_RPC_SchemaAwareSelectTool(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor, perms, db := setupSelectMocks(ctrl)

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.select.prest-test.public.users"}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"count":1`)
}

func TestMCPHandler_RPC_SchemaAwareSelectToolWithOverrides(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor, perms, db := setupSelectMocks(ctrl)

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.select.prest-test.public.users","arguments":{"columns":["id"],"limit":10}}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"count":1`)
}

func TestMCPHandler_ListDatabasesViaCatalog(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)

	catalog.EXPECT().DatabaseClause(gomock.Any()).Return("SELECT datname", true)
	catalog.EXPECT().DatabaseWhere("").Return("WHERE true")
	catalog.EXPECT().DatabaseOrderBy("", true).Return("ORDER BY datname")

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT datname WHERE true ORDER BY datname").Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"datname":"prest-test"}]`))

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}})
	rows, err := h.listDatabases(httptest.NewRequest(http.MethodGet, "/_mcp", nil))
	require.NoError(t, err)
	require.Len(t, rows.([]map[string]any), 1)
}

func TestMCPHandler_SelectTable_NoPermission(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	// A denied table is refused before any column lookup.
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(false)

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	_, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "public", Table: "users",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "permission")
}

func TestMCPHandler_SelectTable_UnsupportedColumn(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1}]`))
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	_, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "public", Table: "users", Columns: []string{"missing"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported column")
}

func TestMCPHandler_SelectTable_LimitClampAndDuplicateColumns(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1}]`))
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), `SELECT "id" FROM "public"."users" LIMIT 100 OFFSET 0`, gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[]`))

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	result, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "public", Table: "users",
		Columns: []string{"id", "id"}, Limit: 500, Offset: -1,
	})
	require.NoError(t, err)
	require.Equal(t, 0, result.(mcpSelectResult).Count)
}

// mysqlMCPAdapter is a registry adapter with MySQL quoting and binds.
type mysqlMCPAdapter struct {
	*mockgen.MockAdapter
}

func (mysqlMCPAdapter) QuoteIdentifier(name string) (string, error) {
	return mysqlDialect{}.QuoteIdentifier(name)
}
func (mysqlMCPAdapter) Placeholder(n int) string { return mysqlDialect{}.Placeholder(n) }

func TestMCPHandler_SelectTable_UsesRegistryAdapterDialect(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// The default executor has no expectations: the alias's adapter must serve the query.
	defaultExecutor := mockgen.NewMockQueryExecutor(ctrl)
	shop := mysqlMCPAdapter{mockgen.NewMockAdapter(ctrl)}
	registry := registry.NewRegistry()
	require.NoError(t, registry.Register("prest-test", shop))

	showScanner := mockgen.NewMockScanner(ctrl)
	shop.EXPECT().ShowTableCtx(gomock.Any(), "shop", "items").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","position":1},{"column_name":"name","position":2}]`))
	shop.EXPECT().TablePermissions("prest-test", "shop", "items", "read", "").Return(true)
	shop.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "shop", "items", "read", "").Return([]string{"*"}, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	shop.EXPECT().QueryCtx(gomock.Any(),
		"SELECT `id`, `name` FROM `shop`.`items` WHERE `name` IN (?, ?) ORDER BY `id` DESC LIMIT 2 OFFSET 0",
		"ada", "bea").Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"id":1,"name":"ada"}]`))

	h := NewMCPHandler(Deps{Executor: defaultExecutor, Dialect: pgDialect{}, AdapterRegistry: registry, DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})
	result, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "shop", Table: "items",
		Filters: map[string]any{"name": []any{"ada", "bea"}}, OrderBy: []string{"-id"}, Limit: 2,
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.(mcpSelectResult).Count)
}

func TestMCPHandler_SelectTable_NoDialect(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","position":1}]`))

	h := NewMCPHandler(Deps{Executor: executor, Perms: allowUsersID(ctrl), DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})
	_, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "public", Table: "users",
	})
	require.ErrorIs(t, err, errMCPDialectMissing)
}

// allowUsersID grants read on prest-test.public.users, column id, to the
// anonymous caller.
func allowUsersID(ctrl *gomock.Controller) *mockgen.MockPermissionsChecker {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true).AnyTimes()
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil).AnyTimes()
	return perms
}

func TestMCPHandler_FilterAccessibleTables_SkipsNonQueryable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	expectShowColumns(t, ctrl, executor, `[{"table_schema":"public","table_name":"users","column_name":"id","position":1}]`)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"*"}, nil)

	h := NewMCPHandler(Deps{Executor: executor, Perms: perms, PGDatabase: "prest-test"})
	rows := []map[string]any{
		{"schema": "public", "name": "seq", "type": "sequence"},
		{"schema": "public", "name": "users", "type": "table"},
	}
	filtered, err := h.filterAccessibleTables(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test", rows)
	require.NoError(t, err)
	require.Len(t, filtered, 1)
	require.Equal(t, "users", filtered[0]["name"])
}

func TestMCPHandler_DefaultDatabaseFromRegistry(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().GetDatabase().Return("registry-db")

	h := NewMCPHandler(Deps{DB: db})
	require.Equal(t, "registry-db", h.defaultDatabase())
}

// S41 / AC-11: in registry mode an MCP call without database is served by the
// default adapter, so it queries and decides with that adapter's alias, the
// same key CRUD and AccessControl use, never pg.database.
func TestMCPDefaultDatabaseUsesServedAlias(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().GetDatabase().Return("main").AnyTimes()
	db.EXPECT().IsRegistered("main").Return(true).AnyTimes()
	db.EXPECT().PhysicalName(gomock.Any()).DoAndReturn(func(a string) string { return a }).AnyTimes()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	executor := mockgen.NewMockQueryExecutor(ctrl)
	tables := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT table  ").Return(tables)
	tables.EXPECT().Err().Return(nil)
	tables.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users","type":"table"},{"schema":"public","name":"test","type":"table"}]`))
	columns := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowColumnsCtx(gomock.Any()).Return(columns)
	columns.EXPECT().Err().Return(nil)
	columns.EXPECT().Bytes().Return([]byte(`[
		{"table_schema":"public","table_name":"users","column_name":"id","data_type":"integer","position":1},
		{"table_schema":"public","table_name":"test","column_name":"id","data_type":"integer","position":1}
	]`))

	// Strict checker: only decisions keyed on "main" are expected. A decision
	// keyed on pg.database ("prest") is an unexpected call and fails the test.
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("main", "public", "users", "read", "").Return(true)
	perms.EXPECT().TablePermissions("main", "public", "test", "read", "").Return(false)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "main", "public", "users", "read", "").Return([]string{"id"}, nil)

	h := NewMCPHandler(Deps{
		Catalog:      catalog,
		Executor:     executor,
		Dialect:      pgDialect{},
		Perms:        perms,
		DB:           db,
		PGDatabase:   "prest",
		RegistryMode: true,
	})
	require.Equal(t, "main", h.defaultDatabase())

	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.list_tables","arguments":{}}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"name":"users"`)
	require.NotContains(t, rec.Body.String(), `"name":"test"`)
	require.NotContains(t, rec.Body.String(), "not registered")
}

func TestMCPHandler_CallTool_InvalidArguments(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	_, err := h.callTool(httptest.NewRequest(http.MethodPost, "/_mcp", nil), json.RawMessage(`{"name":"prest.list_schemas","arguments":"bad"}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid list schemas arguments")
}

func TestMCPHandler_CallTool_MissingToolName(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	_, err := h.callTool(httptest.NewRequest(http.MethodPost, "/_mcp", nil), json.RawMessage(`{}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "tool name is required")
}

func setupSchemaListMocks(ctrl *gomock.Controller) (*mockgen.MockCatalogQuerier, *mockgen.MockQueryExecutor, *mockgen.MockPermissionsChecker, *mockgen.MockDatabaseRegistry) {
	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schema", false)
	catalog.EXPECT().SchemaOrderBy("", false).Return("")
	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	schemaScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT schema ").Return(schemaScanner)
	schemaScanner.EXPECT().Err().Return(nil)
	schemaScanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public"}]`))

	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT table  ").Return(tableScanner)
	tableScanner.EXPECT().Err().Return(nil)
	tableScanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users","type":"table"}]`))

	columnsScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowColumnsCtx(gomock.Any()).Return(columnsScanner)
	columnsScanner.EXPECT().Err().Return(nil)
	columnsScanner.EXPECT().Bytes().Return([]byte(`[{"table_schema":"public","table_name":"users","column_name":"id","data_type":"integer","position":1}]`))

	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)

	return catalog, executor, perms, db
}

func setupTableListMocks(ctrl *gomock.Controller, schema string) (*mockgen.MockCatalogQuerier, *mockgen.MockQueryExecutor, *mockgen.MockPermissionsChecker, *mockgen.MockDatabaseRegistry) {
	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	if schema != "" {
		catalog.EXPECT().SchemaTablesClause().Return("SELECT schema tables")
		catalog.EXPECT().SchemaTablesWhere("").Return(" WHERE schema=$2")
		catalog.EXPECT().SchemaTablesOrderBy("").Return("")
		scanner := mockgen.NewMockScanner(ctrl)
		executor.EXPECT().QueryCtx(gomock.Any(), "SELECT schema tables WHERE schema=$2", "prest-test", "public").Return(scanner)
		scanner.EXPECT().Err().Return(nil)
		scanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users","type":"table"}]`))
	} else {
		catalog.EXPECT().TableClause().Return("SELECT table")
		catalog.EXPECT().TableWhere("").Return("")
		catalog.EXPECT().TableOrderBy("").Return("")
		scanner := mockgen.NewMockScanner(ctrl)
		executor.EXPECT().QueryCtx(gomock.Any(), "SELECT table  ").Return(scanner)
		scanner.EXPECT().Err().Return(nil)
		scanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users","type":"table"}]`))
	}

	columnsScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowColumnsCtx(gomock.Any()).Return(columnsScanner)
	columnsScanner.EXPECT().Err().Return(nil)
	columnsScanner.EXPECT().Bytes().Return([]byte(`[{"table_schema":"public","table_name":"users","column_name":"id","data_type":"integer","position":1}]`))

	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)

	return catalog, executor, perms, db
}

func setupSelectMocks(ctrl *gomock.Controller) (*mockgen.MockQueryExecutor, *mockgen.MockPermissionsChecker, *mockgen.MockDatabaseRegistry) {
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1}]`))
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"id":1}]`))

	return executor, perms, db
}

func TestMCP_ParseSelectToolName(t *testing.T) {
	t.Parallel()

	args, err := parseSelectToolName("prest.select.prest-test.public.users", mcpMaxRows)
	require.NoError(t, err)
	require.Equal(t, "prest-test", args.Database)
	require.Equal(t, "public", args.Schema)
	require.Equal(t, "users", args.Table)

	_, err = parseSelectToolName("prest.select.invalid", mcpMaxRows)
	require.Error(t, err)
}

func TestMCP_DecodeJSONRows(t *testing.T) {
	t.Parallel()

	rows, err := decodeJSONRows([]byte(`[{"id":1},{"id":2}]`))
	require.NoError(t, err)
	require.Len(t, rows, 2)
}

func TestMCP_DecodeWithNumbers(t *testing.T) {
	t.Parallel()

	var out map[string]any
	err := decodeWithNumbers([]byte(`{"n":1}`), &out)
	require.NoError(t, err)
	require.Equal(t, "1", out["n"].(json.Number).String())
}

func TestMCP_BuildFilterClause(t *testing.T) {
	t.Parallel()

	columns := map[string]mcpColumn{"id": {Name: "id"}, "name": {Name: "name"}}
	clause, values, err := buildFilterClause(pgDialect{}, map[string]any{"id": float64(1), "name": "Alice"}, columns)
	require.NoError(t, err)
	require.Contains(t, clause, `"id" = $1`)
	require.Contains(t, clause, `"name" = $2`)
	require.Len(t, values, 2)

	nullClause, nullValues, err := buildFilterClause(pgDialect{}, map[string]any{"name": nil}, columns)
	require.NoError(t, err)
	require.Contains(t, nullClause, `"name" IS NULL`)
	require.Empty(t, nullValues)

	inClause, inValues, err := buildFilterClause(pgDialect{}, map[string]any{"id": []any{float64(1), float64(2)}}, columns)
	require.NoError(t, err)
	require.Contains(t, inClause, `"id" IN ($1, $2)`)
	require.Len(t, inValues, 2)

	_, _, err = buildFilterClause(pgDialect{}, map[string]any{"id": []any{}}, columns)
	require.Error(t, err)

	_, _, err = buildFilterClause(pgDialect{}, map[string]any{"unknown": 1}, columns)
	require.Error(t, err)
}

func TestMCP_BuildFilterAndOrderClauseMySQLDialect(t *testing.T) {
	t.Parallel()

	columns := map[string]mcpColumn{"meta": {Name: "meta"}, "name": {Name: "name"}, "qty": {Name: "qty"}}
	clause, values, err := buildFilterClause(mysqlDialect{}, map[string]any{"qty": []any{1, 2}, "name": "a", "meta": nil}, columns)
	require.NoError(t, err)
	require.Equal(t, "`meta` IS NULL AND `name` = ? AND `qty` IN (?, ?)", clause)
	require.Equal(t, []interface{}{"a", 1, 2}, values)

	order, err := buildOrderClause(mysqlDialect{}, []string{"-qty", "name"}, columns)
	require.NoError(t, err)
	require.Equal(t, "ORDER BY `qty` DESC, `name` ASC", order)
}

func TestMCP_BuildOrderClause(t *testing.T) {
	t.Parallel()

	columns := map[string]mcpColumn{"id": {Name: "id"}, "name": {Name: "name"}}
	clause, err := buildOrderClause(pgDialect{}, []string{"-id", "name"}, columns)
	require.NoError(t, err)
	require.Equal(t, `ORDER BY "id" DESC, "name" ASC`, clause)

	_, err = buildOrderClause(pgDialect{}, []string{"missing"}, columns)
	require.Error(t, err)
}

func TestMCPHandler_HandlerAndWriteHelpers(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	require.NotNil(t, h.Handler())

	rec := httptest.NewRecorder()
	h.writeJSON(rec, http.StatusOK, map[string]any{"ok": true})
	require.Equal(t, http.StatusOK, rec.Code)

	recErr := httptest.NewRecorder()
	h.writeRPCError(recErr, json.RawMessage("1"), http.StatusBadRequest, "boom", errors.New("x"))
	require.Equal(t, http.StatusBadRequest, recErr.Code)
	require.Contains(t, recErr.Body.String(), "boom")
}

func TestMCPHandler_RPC_InitializeViaHTTP(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"name":"prest"`)
	require.Contains(t, rec.Body.String(), `"capabilities"`)
}

func TestMCPHandler_RPC_ToolsListViaHTTP(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(tableScanner).AnyTimes()
	tableScanner.EXPECT().Err().Return(nil).AnyTimes()
	tableScanner.EXPECT().Bytes().Return([]byte(`[]`)).AnyTimes()
	expectShowColumns(t, ctrl, executor, `[]`)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"tools"`)
}

func TestMCPHandler_GetDiscovery_NoTableToolsWhenNoAliases(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_mcp", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"name":"prest"`)
	require.NotContains(t, rec.Body.String(), "prest.select.")
}

func TestMCPHandler_PhysicalDatabase_NilRegistry(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	require.Equal(t, "alias-only", h.physicalDatabase("alias-only"))
}

func TestMCPHandler_DatabaseAliases_FallbackToPGDatabase(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{PGDatabase: "fallback-db"})
	require.Equal(t, []string{"fallback-db"}, h.databaseAliases())
}

// Aliases come from the registry (pg.database plus pg.allowed_databases).
func TestMCPHandler_DatabaseAliases_FromRegistry(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().Aliases().Return([]string{"main", "extra"}).AnyTimes()
	db.EXPECT().PhysicalName(gomock.Any()).DoAndReturn(func(a string) string { return a }).AnyTimes()

	h := NewMCPHandler(Deps{DB: db, PGDatabase: "main"})
	require.ElementsMatch(t, []string{"main", "extra"}, h.databaseAliases())

	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.list_databases"}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "main")
	require.Contains(t, rec.Body.String(), "extra")
}

func TestMCPHandler_DatabaseAliases_EmptyWhenNoDefault(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	require.Nil(t, h.databaseAliases())
}

func TestMCPHandler_DatabaseAliases_RegistryWithoutAliases(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().Aliases().Return(nil)
	db.EXPECT().GetDatabase().Return("registry-default")

	h := NewMCPHandler(Deps{DB: db})
	require.Equal(t, []string{"registry-default"}, h.databaseAliases())
}

func TestMCPHandler_CurrentUserName(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/_mcp", nil)
	req = req.WithContext(withUser(req.Context(), auth.User{Username: "alice"}))
	require.Equal(t, "alice", currentUserName(req))
	require.Empty(t, currentUserName(httptest.NewRequest(http.MethodGet, "/_mcp", nil)))
}

func TestMCPHandler_ValidateToolTarget_InvalidDatabase(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("missing").Return(false)

	h := NewMCPHandler(Deps{DB: db, PGDatabase: "prest-test"})
	err := h.validateToolTarget("missing", "public", "users")
	require.Error(t, err)
	require.Contains(t, err.Error(), "not registered")
}

func TestMCPHandler_ValidateToolTarget_InvalidPathSegment(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h := NewMCPHandler(Deps{DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})
	err := h.validateToolTarget("prest-test", "bad;schema", "users")
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid identifier")
}

func TestMCPHandler_ListTables_InvalidSchema(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h := NewMCPHandler(Deps{DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})
	_, err := h.listTables(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpListTablesArgs{
		Database: "prest-test",
		Schema:   "bad;schema",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid identifier")
}

func TestMCPHandler_ListTables_UnregisteredDatabase(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("unknown").Return(false)

	h := NewMCPHandler(Deps{DB: db, PGDatabase: "prest-test"})
	_, err := h.listTables(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpListTablesArgs{Database: "unknown"})
	require.Error(t, err)
}

func TestMCPHandler_ListTables_DefaultDatabase(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog, executor, perms, db := setupTableListMocks(ctrl, "")

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	result, err := h.listTables(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpListTablesArgs{})
	require.NoError(t, err)
	require.NotEmpty(t, result.([]map[string]any))
}

func TestMCPHandler_ListSchemas_DefaultDatabaseAndNilPerms(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schema", false)
	catalog.EXPECT().SchemaOrderBy("", false).Return("")
	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	schemaScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT schema ").Return(schemaScanner)
	schemaScanner.EXPECT().Err().Return(nil)
	schemaScanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public"},{"schema":""}]`))

	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT table  ").Return(tableScanner)
	tableScanner.EXPECT().Err().Return(nil)
	tableScanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users","type":"table"}]`))
	allowShowColumns(executor, `[{"table_schema":"public","table_name":"users","column_name":"id","position":1}]`)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, DB: db, PGDatabase: "prest-test"})
	result, err := h.listSchemas(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpListSchemasArgs{})
	require.NoError(t, err)
	require.Empty(t, result.([]map[string]any), "a nil checker must not list any schema")
}

func TestMCPHandler_ListSchemas_QueryError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schema", false)
	catalog.EXPECT().SchemaOrderBy("", false).Return("")

	schemaScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT schema ").Return(schemaScanner)
	schemaScanner.EXPECT().Err().Return(errors.New("query failed"))

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, DB: db, PGDatabase: "prest-test"})
	_, err := h.listSchemas(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpListSchemasArgs{Database: "prest-test"})
	require.Error(t, err)
}

func TestMCPHandler_DescribeTable_DefaultDatabaseAndErrors(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	// The lookup runs only once the table is readable, so its error is
	// reported for a readable table.
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"*"}, nil)
	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(errors.New("describe failed"))

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	_, err := h.describeTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpDescribeArgs{Schema: "public", Table: "users"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "describe table failed")
}

func TestMCPHandler_DescribeColumns_DecodeError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`not-json`))

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, PGDatabase: "prest-test"})
	_, err := h.describeColumns(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test", "public", "users")
	require.Error(t, err)
}

func TestMCPHandler_SelectTable_DefaultDatabaseAndErrors(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1}]`))
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(errors.New("select failed"))

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	_, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{Schema: "public", Table: "users"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "select table failed")
}

func TestMCPHandler_SelectTable_NoPermittedColumns(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	// No permitted field: refused before any column lookup.
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{}, nil)

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	_, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "public", Table: "users",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "permission")
}

func TestMCPHandler_SelectTable_FilterAndOrderErrors(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner).Times(2)
	showScanner.EXPECT().Err().Return(nil).Times(2)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1}]`)).Times(2)
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true).Times(2)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil).Times(2)

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	_, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "public", Table: "users",
		Filters: map[string]any{"missing": 1},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported filter column")

	_, err = h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "public", Table: "users",
		OrderBy: []string{"missing"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported order column")
}

func TestMCPHandler_SelectTable_DecodeResultError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1}]`))
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`not-json`))

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	_, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "public", Table: "users",
	})
	require.Error(t, err)
}

func TestMCPHandler_SelectableColumns_PartialFieldsAndErrors(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)

	showScanner := mockgen.NewMockScanner(ctrl)
	// Only the readable call looks the columns up; the nil checker and the
	// field ACL error refuse first.
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[
		{"column_name":"id","data_type":"integer","position":1},
		{"column_name":"name","data_type":"text","position":2}
	]`))

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, PGDatabase: "prest-test"})
	columns, err := h.selectableColumns(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test", "public", "users")
	require.NoError(t, err)
	require.Empty(t, columns, "a nil checker must not grant any column")

	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "alice").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "alice").Return([]string{"name"}, nil)
	h.perms = perms
	req := httptest.NewRequest(http.MethodGet, "/_mcp", nil)
	req = req.WithContext(withUser(req.Context(), auth.User{Username: "alice"}))
	columns, err = h.selectableColumns(req, "prest-test", "public", "users")
	require.NoError(t, err)
	require.Len(t, columns, 1)
	require.Equal(t, "name", columns[0].Name)

	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return(nil, errors.New("fields failed"))
	_, err = h.selectableColumns(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test", "public", "users")
	require.Error(t, err)
}

func TestMCPHandler_FilterAccessibleTables_SelectableError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)

	columnsScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowColumnsCtx(gomock.Any()).Return(columnsScanner)
	columnsScanner.EXPECT().Err().Return(nil)
	columnsScanner.EXPECT().Bytes().Return([]byte(`[{"table_schema":"public","table_name":"users","column_name":"id","data_type":"integer","position":1}]`))
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return(nil, errors.New("fields failed"))

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, PGDatabase: "prest-test"})
	rows := []map[string]any{{"schema": "public", "name": "users", "type": "table"}}
	_, err := h.filterAccessibleTables(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test", rows)
	require.Error(t, err)
}

// A failed column lookup refuses the listing instead of skipping the check.
func TestMCPHandler_FilterAccessibleTables_ColumnsError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ShowColumnsCtx(gomock.Any()).Return(&prestscanner.PrestScanner{Buff: &bytes.Buffer{}, Error: errors.New("columns failed")})

	h := NewMCPHandler(Deps{Executor: executor, Perms: mockgen.NewMockPermissionsChecker(ctrl), PGDatabase: "prest-test"})
	rows := []map[string]any{{"schema": "public", "name": "users", "type": "table"}}
	_, err := h.filterAccessibleTables(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test", rows)
	require.Error(t, err)
}

func TestMCPHandler_RawTableRows_QueryError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)

	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT table  ").Return(scanner)
	scanner.EXPECT().Err().Return(errors.New("query failed"))

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, PGDatabase: "prest-test"})
	_, err := h.rawTableRows(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test", "")
	require.Error(t, err)
}

func TestMCPHandler_Tools_SkipsInvalidRowsAndDuplicates(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(tableScanner)
	tableScanner.EXPECT().Err().Return(nil)
	tableScanner.EXPECT().Bytes().Return([]byte(`[
		{"schema":"","name":"users","type":"table"},
		{"schema":"public","name":"users","type":"sequence"},
		{"schema":"public","name":"users","type":"table"},
		{"schema":"public","name":"users","type":"table"}
	]`))

	expectShowColumns(t, ctrl, executor, `[{"table_schema":"public","table_name":"users","column_name":"id","data_type":"integer","position":1}]`)
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true).AnyTimes()
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil).AnyTimes()

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	tools, err := h.tools(httptest.NewRequest(http.MethodGet, "/_mcp", nil))
	require.NoError(t, err)

	selectTools := 0
	for _, tool := range tools {
		if tool.Name == "prest.select.prest-test.public.users" {
			selectTools++
		}
	}
	require.Equal(t, 1, selectTools)
}

func TestMCPHandler_Tools_BatchedColumnsBuildsTableTools(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(tableScanner)
	tableScanner.EXPECT().Err().Return(nil)
	tableScanner.EXPECT().Bytes().Return([]byte(`[
		{"schema":"public","name":"users","type":"table"},
		{"schema":"public","name":"teams","type":"table"}
	]`))
	expectShowColumns(t, ctrl, executor, `[
		{"table_schema":"public","table_name":"users","column_name":"id","data_type":"integer","position":1},
		{"table_schema":"public","table_name":"teams","column_name":"slug","data_type":"text","position":1}
	]`)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", gomock.Any(), "read", "").Return(true).Times(2)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", gomock.Any(), "read", "").Return([]string{"*"}, nil).Times(2)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	tools, err := h.tools(httptest.NewRequest(http.MethodGet, "/_mcp", nil))
	require.NoError(t, err)

	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	require.Contains(t, names, "prest.select.prest-test.public.users")
	require.Contains(t, names, "prest.select.prest-test.public.teams")
}

func TestMCPHandler_Tools_ContinuesOnRawTableError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(errors.New("catalog failed"))

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, DB: db, PGDatabase: "prest-test"})
	tools, err := h.tools(httptest.NewRequest(http.MethodGet, "/_mcp", nil))
	require.NoError(t, err)
	require.Len(t, tools, 5)
}

func TestMCPHandler_CallTool_InvalidArgumentsForEachTool(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{PGDatabase: "prest-test"})
	req := httptest.NewRequest(http.MethodPost, "/_mcp", nil)

	_, err := h.callTool(req, json.RawMessage(`{"name":"prest.list_tables","arguments":"bad"}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid list tables arguments")

	_, err = h.callTool(req, json.RawMessage(`{"name":"prest.describe_table","arguments":"bad"}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid describe arguments")

	_, err = h.callTool(req, json.RawMessage(`{"name":"prest.select_table","arguments":"bad"}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid select arguments")
}

func TestMCPHandler_CallTool_InvalidSelectToolNameAndOverride(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{PGDatabase: "prest-test"})
	req := httptest.NewRequest(http.MethodPost, "/_mcp", nil)

	_, err := h.callTool(req, json.RawMessage(`{"name":"prest.select.bad.name.only.two.parts"}`))
	require.Error(t, err)

	_, err = h.callTool(req, json.RawMessage(`{"name":"prest.select.prest-test.public.users","arguments":"bad"}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid select arguments")
}

func TestMCPHandler_CallTool_InvalidToolCallParams(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	_, err := h.callTool(httptest.NewRequest(http.MethodPost, "/_mcp", nil), json.RawMessage(`not-json`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid tool call arguments")
}

func TestMCP_ColumnNames(t *testing.T) {
	t.Parallel()

	names := columnNames([]map[string]any{
		{"column_name": "id"},
		{"name": "email"},
		{"ignored": "x"},
	})
	require.Equal(t, []string{"id", "email"}, names)
}

func TestMCP_ColumnsFromRows(t *testing.T) {
	t.Parallel()

	columns := columnsFromRows([]map[string]any{
		{"column_name": "", "position": 1},
		{"column_name": "id", "data_type": "integer", "is_nullable": "YES", "position": json.Number("2")},
		{"name": "created_at", "data_type": "timestamp with time zone", "position": 1},
	})
	require.Len(t, columns, 2)
	require.Equal(t, "created_at", columns[0].Name)
	require.True(t, columns[1].Nullable)
}

func TestMCP_FirstString(t *testing.T) {
	t.Parallel()

	row := map[string]any{
		"n": json.Number("42"),
		"s": testStringer{value: "from-stringer"},
	}
	require.Equal(t, "42", firstString(row, "n"))
	require.Equal(t, "from-stringer", firstString(row, "s"))
	require.Empty(t, firstString(row, "missing"))
}

func TestMCP_YesNoBool(t *testing.T) {
	t.Parallel()

	require.True(t, yesNoBool("YES"))
	require.True(t, yesNoBool("always"))
	require.False(t, yesNoBool("NO"))
}

func TestMCP_IntValue(t *testing.T) {
	t.Parallel()

	require.Equal(t, 7, intValue(int(7)))
	require.Equal(t, 8, intValue(int32(8)))
	require.Equal(t, 9, intValue(int64(9)))
	require.Equal(t, 10, intValue(float64(10)))
	require.Equal(t, 11, intValue(json.Number("11")))
	require.Equal(t, 12, intValue("12"))
	require.Equal(t, 0, intValue(struct{}{}))
}

func TestMCP_ValueSchemaForColumn(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"integer":                  "integer",
		"numeric":                  "number",
		"boolean":                  "boolean",
		"jsonb":                    "object",
		"date":                     "date",
		"timestamp with time zone": "date-time",
		"time without time zone":   "time",
		"text":                     "string",
		// MySQL information_schema data_type names
		"int":       "integer",
		"tinyint":   "integer",
		"mediumint": "integer",
		"double":    "number",
		"float":     "number",
		"datetime":  "string",
		"timestamp": "date-time",
		"time":      "string",
		"varchar":   "string",
	}
	for dataType, format := range cases {
		schema := valueSchemaForColumn(mcpColumn{DataType: dataType})
		if format == "date" || format == "date-time" || format == "time" {
			require.Equal(t, "string", schema["type"])
			require.Equal(t, format, schema["format"])
			continue
		}
		require.Equal(t, format, schema["type"])
		require.NotContains(t, schema, "format", dataType)
	}
}

func TestMCP_DescribeToolDescription(t *testing.T) {
	t.Parallel()

	ref := mcpTableRef{Database: "db", Schema: "public", Table: "users"}
	require.Contains(t, describeToolDescription(ref, nil), "db.public.users")

	desc := describeToolDescription(ref, []mcpColumn{
		{Name: "id", DataType: "integer"},
		{Name: "bio"},
	})
	require.Contains(t, desc, "id (integer)")
	require.Contains(t, desc, "bio")
}

func TestMCP_TableRefFromRow(t *testing.T) {
	t.Parallel()

	ref, ok := tableRefFromRow("prest-test", map[string]any{"schema": "public", "name": "users", "type": "view"})
	require.True(t, ok)
	require.Equal(t, "prest-test", ref.Database)
	require.Equal(t, "view", ref.Type)

	_, ok = tableRefFromRow("prest-test", map[string]any{"schema": "public"})
	require.False(t, ok)

	ref, ok = tableRefFromRow("prest-test", map[string]any{
		"schema": "public", "name": "users", "database": "other-db", "type": "table",
	})
	require.True(t, ok)
	require.Equal(t, "other-db", ref.Database)
}

func TestMCP_IsQueryableTableType(t *testing.T) {
	t.Parallel()

	require.True(t, isQueryableTableType(""))
	require.True(t, isQueryableTableType("materialized_view"))
	require.False(t, isQueryableTableType("sequence"))
}

func TestMCP_UniqueStrings(t *testing.T) {
	t.Parallel()

	require.Nil(t, uniqueStrings(nil))
	require.Equal(t, []string{"a", "b"}, uniqueStrings([]string{"", "a", "a", "b"}))
}

func TestMCP_ParseSelectToolName_InvalidSegments(t *testing.T) {
	t.Parallel()

	_, err := parseSelectToolName("prest.select.bad;schema.public.users", mcpMaxRows)
	require.Error(t, err)
}

func TestMCP_DecodeJSONRows_EmptyAndInvalid(t *testing.T) {
	t.Parallel()

	rows, err := decodeJSONRows(nil)
	require.NoError(t, err)
	require.Empty(t, rows)

	_, err = decodeJSONRows([]byte(`not-json`))
	require.Error(t, err)
}

func TestMCP_DecodeWithNumbers_EmptyAndNull(t *testing.T) {
	t.Parallel()

	var out map[string]any
	require.NoError(t, decodeWithNumbers(nil, &out))
	require.NoError(t, decodeWithNumbers([]byte(`null`), &out))
}

type testStringer struct {
	value string
}

func (s testStringer) String() string { return s.value }

func TestMCPHandler_DispatchRPC_ToolsListError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(errors.New("catalog failed"))

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, DB: db, PGDatabase: "prest-test"})
	_, err := h.dispatchRPC(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "tools/list", nil)
	require.NoError(t, err)
}

func TestMCPHandler_AccessibleSchemas_Error(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)

	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(errors.New("tables failed"))
	allowShowColumns(executor, `[]`)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, PGDatabase: "prest-test"})
	_, err := h.accessibleSchemas(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test")
	require.Error(t, err)
}

func TestMCPHandler_ListDatabasesViaCatalog_Error(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)

	catalog.EXPECT().DatabaseClause(gomock.Any()).Return("SELECT datname", true)
	catalog.EXPECT().DatabaseWhere("").Return("")
	catalog.EXPECT().DatabaseOrderBy("", true).Return("")

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(errors.New("db query failed"))

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}})
	_, err := h.listDatabases(httptest.NewRequest(http.MethodGet, "/_mcp", nil))
	require.Error(t, err)
}

func TestMCPHandler_SelectTable_ValidateTargetError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h := NewMCPHandler(Deps{DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})
	_, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "bad;schema", Table: "users",
	})
	require.Error(t, err)
}

func TestMCPHandler_DescribeTable_ValidateTargetError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h := NewMCPHandler(Deps{DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})
	_, err := h.describeTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpDescribeArgs{
		Database: "prest-test", Schema: "bad;schema", Table: "users",
	})
	require.Error(t, err)
}

func TestMCPHandler_HandleRPC_DispatchError(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"unknown/method"}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "unsupported method")
}

func TestMCPHandler_HandleRPC_NotificationAccepted(t *testing.T) {
	t.Parallel()

	h := NewMCPHandler(Deps{})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))

	require.Equal(t, http.StatusAccepted, rec.Code)
	require.Empty(t, rec.Body.String())
}

func TestMCPHandler_McpTableSelectSchema(t *testing.T) {
	t.Parallel()

	schema := mcpTableSelectSchema([]mcpColumn{
		{Name: "id", DataType: "integer"},
		{Name: "name", DataType: "text"},
	}, mcpMaxRows)
	props := schema["properties"].(map[string]any)
	filters := props["filters"].(map[string]any)
	filterProps := filters["properties"].(map[string]any)
	require.Contains(t, filterProps, "id")
	require.Contains(t, filterProps, "name")
}

func TestMCPSelectMaxRowsClamp(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1}]`))
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), `SELECT "id" FROM "public"."users" LIMIT 2 OFFSET 0`, gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[]`))

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test", MaxRows: 2})
	_, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "public", Table: "users", Limit: 50,
	})
	require.NoError(t, err)

	require.Equal(t, 2, h.selectLimit())
	require.Equal(t, mcpMaxRows, NewMCPHandler(Deps{}).selectLimit())
	require.Equal(t, mcpMaxRows, NewMCPHandler(Deps{MaxRows: 5000}).selectLimit())

	props := mcpSelectSchema(2)["properties"].(map[string]any)
	require.Equal(t, 2, props["limit"].(map[string]any)["maximum"])
	tableProps := mcpTableSelectSchema([]mcpColumn{{Name: "id", DataType: "integer"}}, 2)["properties"].(map[string]any)
	require.Equal(t, 2, tableProps["limit"].(map[string]any)["maximum"])
	args, err := parseSelectToolName("prest.select.prest-test.public.users", 2)
	require.NoError(t, err)
	require.Equal(t, 2, args.Limit)
}

func TestMCPCatalogMaxRows(t *testing.T) {
	t.Parallel()

	allowAll := func(ctrl *gomock.Controller) *mockgen.MockPermissionsChecker {
		perms := mockgen.NewMockPermissionsChecker(ctrl)
		perms.EXPECT().TablePermissions(gomock.Any(), gomock.Any(), gomock.Any(), "read", gomock.Any()).Return(true).AnyTimes()
		perms.EXPECT().FieldsPermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "read", gomock.Any()).Return([]string{"*"}, nil).AnyTimes()
		return perms
	}
	five := func(table func(i int) string) string {
		rows := make([]map[string]any, 0, 5)
		for i := 1; i <= 5; i++ {
			rows = append(rows, map[string]any{"schema": "public", "name": fmt.Sprintf("t%d", i), "table_schema": "public", "table_name": fmt.Sprintf("t%d", i), "column_name": "id", "data_type": "integer", "position": i})
		}
		raw, _ := json.Marshal(rows)
		return string(raw)
	}

	t.Run("list_tables", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		catalog := mockgen.NewMockCatalogQuerier(ctrl)
		executor := mockgen.NewMockQueryExecutor(ctrl)
		catalog.EXPECT().TableClause().Return("SELECT table")
		catalog.EXPECT().TableWhere("").Return("")
		catalog.EXPECT().TableOrderBy("").Return("")
		tables := mockgen.NewMockScanner(ctrl)
		executor.EXPECT().QueryCtx(gomock.Any(), "SELECT table  ").Return(tables)
		tables.EXPECT().Err().Return(nil)
		tables.EXPECT().Bytes().Return([]byte(five(nil)))
		expectShowColumns(t, ctrl, executor, five(nil))

		h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: allowAll(ctrl), DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test", MaxRows: 3})
		got, err := h.listTables(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpListTablesArgs{Database: "prest-test"})
		require.NoError(t, err)
		require.Len(t, got, 3)
	})

	t.Run("describe_table", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		executor := mockgen.NewMockQueryExecutor(ctrl)
		show := mockgen.NewMockScanner(ctrl)
		executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(show)
		show.EXPECT().Err().Return(nil)
		show.EXPECT().Bytes().Return([]byte(five(nil)))

		h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: allowAll(ctrl), DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test", MaxRows: 3})
		got, err := h.describeTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpDescribeArgs{Database: "prest-test", Schema: "public", Table: "users"})
		require.NoError(t, err)
		require.Equal(t, 3, got.(map[string]any)["count"])
	})

	t.Run("list_databases", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		executor := mockgen.NewMockQueryExecutor(ctrl)
		sc := mockgen.NewMockScanner(ctrl)
		executor.EXPECT().QueryCtx(gomock.Any(), "SELECT db").Return(sc)
		sc.EXPECT().Err().Return(nil)
		sc.EXPECT().Bytes().Return([]byte(five(nil)))

		h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, MaxRows: 3})
		got, err := h.queryRows(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "SELECT db", "")
		require.NoError(t, err)
		require.Len(t, got, 3)
	})
}

type mcpBudgetFixture struct {
	h    *MCPHandler
	fake *budgetFake
}

func newMCPBudgetFixture(t *testing.T, maxRows int, aliases ...string) *mcpBudgetFixture {
	t.Helper()

	ctrl := gomock.NewController(t)
	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schemas", false).AnyTimes()
	catalog.EXPECT().SchemaOrderBy("", false).Return("").AnyTimes()
	catalog.EXPECT().TableClause().Return("SELECT tables").AnyTimes()
	catalog.EXPECT().TableWhere("").Return("").AnyTimes()
	catalog.EXPECT().TableOrderBy("").Return("").AnyTimes()
	catalog.EXPECT().SchemaTablesClause().Return("SELECT schema_tables").AnyTimes()
	catalog.EXPECT().SchemaTablesWhere("").Return("").AnyTimes()
	catalog.EXPECT().SchemaTablesOrderBy("").Return("").AnyTimes()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions(gomock.Any(), gomock.Any(), gomock.Any(), "read", gomock.Any()).Return(true).AnyTimes()
	perms.EXPECT().FieldsPermissions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "read", gomock.Any()).Return([]string{"*"}, nil).AnyTimes()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().Aliases().Return(aliases).AnyTimes()
	db.EXPECT().IsRegistered(gomock.Any()).Return(true).AnyTimes()
	db.EXPECT().GetDatabase().Return(aliases[0]).AnyTimes()
	db.EXPECT().PhysicalName(gomock.Any()).DoAndReturn(func(alias string) string { return alias }).AnyTimes()

	fake := newBudgetFake(t)
	h := NewMCPHandler(Deps{Catalog: catalog, Executor: fake, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: aliases[0], MaxRows: maxRows})
	return &mcpBudgetFixture{h: h, fake: fake}
}

func mcpTableRows(n int) []map[string]any {
	rows := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, map[string]any{"schema": "s", "name": fmt.Sprintf("t%d", i), "type": "table"})
	}
	return rows
}

func mcpColumnRows(n int) []map[string]any {
	rows := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, map[string]any{
			"table_schema": "s", "table_name": fmt.Sprintf("t%d", i),
			"column_name": "c", "data_type": "integer", "position": 1,
		})
	}
	return rows
}

func mcpDescribeRows(n int) []map[string]any {
	rows := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, map[string]any{"column_name": fmt.Sprintf("c%d", i), "data_type": "integer", "position": i + 1})
	}
	return rows
}

type mcpBudgetReply struct {
	Result json.RawMessage `json:"result"`
	Error  *mcpError       `json:"error"`
}

func (f *mcpBudgetFixture) post(t *testing.T, budget int, body string) (*httptest.ResponseRecorder, mcpBudgetReply, *rowbudget.Budget) {
	t.Helper()

	req, b := withRequestBudget(httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(body)), budget)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	var reply mcpBudgetReply
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply), rec.Body.String())
	return rec, reply, b
}

func mcpToolCall(name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
}

func TestMCPCatalogRequestBudget(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		tool  string
		args  string
		setup func(f *budgetFake, n int)
		over  int
		under int
	}{
		{
			name: "list_schemas spends schemas then tables", tool: "prest.list_schemas", args: `{"database":"a1"}`,
			setup: func(f *budgetFake, n int) {
				f.queries["SELECT schemas"] = budgetRows{rows: schemaNameRows(n)}
				f.queries["SELECT tables"] = budgetRows{rows: mcpTableRows(n)}
				f.columns = budgetRows{}
			},
			over: 3, under: 2,
		},
		{
			name: "list_tables spends tables then columns", tool: "prest.list_tables", args: `{"database":"a1"}`,
			setup: func(f *budgetFake, n int) {
				f.queries["SELECT tables"] = budgetRows{rows: mcpTableRows(n)}
				f.columns = budgetRows{rows: mcpColumnRows(n)}
			},
			over: 3, under: 2,
		},
		{
			name: "describe_table spends the column lookup", tool: "prest.describe_table", args: `{"database":"a1","schema":"s","table":"t0"}`,
			setup: func(f *budgetFake, n int) {
				f.table = budgetRows{rows: mcpDescribeRows(n)}
			},
			over: 6, under: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+" over budget is a JSON-RPC error", func(t *testing.T) {
			t.Parallel()

			f := newMCPBudgetFixture(t, 1000, "a1")
			tc.setup(f.fake, tc.over)
			rec, reply, _ := f.post(t, 5, mcpToolCall(tc.tool, tc.args))

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.NotNil(t, reply.Error)
			require.Equal(t, dberr.ErrTooManyRows.Error(), reply.Error.Message)
			require.Empty(t, reply.Result)
			require.False(t, f.fake.overlapped)
			require.Empty(t, f.fake.plainCalls)
		})
		t.Run(tc.name+" inside budget succeeds", func(t *testing.T) {
			t.Parallel()

			f := newMCPBudgetFixture(t, 1000, "a1")
			tc.setup(f.fake, tc.under)
			rec, reply, budget := f.post(t, 5, mcpToolCall(tc.tool, tc.args))

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Nil(t, reply.Error)
			require.LessOrEqual(t, budget.Remaining(), 3)
			require.False(t, f.fake.overlapped)
		})
	}
}

func TestMCPToolDiscoveryRequestBudget(t *testing.T) {
	t.Parallel()

	aliases := []string{"a1", "a2", "a3"}
	setup := func(f *budgetFake, n int) {
		f.queries["SELECT tables"] = budgetRows{rows: mcpTableRows(n)}
		f.columns = budgetRows{rows: mcpColumnRows(n)}
	}
	listed := func(t *testing.T, raw []byte) []string {
		t.Helper()
		var payload struct {
			Tools []mcpTool `json:"tools"`
		}
		require.NoError(t, json.Unmarshal(raw, &payload), string(raw))
		names := make([]string, 0, len(payload.Tools))
		for _, tool := range payload.Tools {
			names = append(names, tool.Name)
		}
		return names
	}

	t.Run("GET over budget is a 400 with no partial list", func(t *testing.T) {
		t.Parallel()

		f := newMCPBudgetFixture(t, 1000, aliases...)
		setup(f.fake, 2)
		req, _ := withRequestBudget(httptest.NewRequest(http.MethodGet, "/_mcp", nil), 10)
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), dberr.ErrTooManyRows.Error())
		require.NotContains(t, rec.Body.String(), "prest.select.")
		require.False(t, f.fake.overlapped)
	})
	t.Run("tools/list over budget is a JSON-RPC error with no partial list", func(t *testing.T) {
		t.Parallel()

		f := newMCPBudgetFixture(t, 1000, aliases...)
		setup(f.fake, 2)
		rec, reply, _ := f.post(t, 10, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)

		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.NotNil(t, reply.Error)
		require.Equal(t, dberr.ErrTooManyRows.Error(), reply.Error.Message)
		require.Empty(t, reply.Result)
	})
	t.Run("GET inside budget lists every alias", func(t *testing.T) {
		t.Parallel()

		f := newMCPBudgetFixture(t, 1000, aliases...)
		setup(f.fake, 1)
		req, _ := withRequestBudget(httptest.NewRequest(http.MethodGet, "/_mcp", nil), 10)
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		names := listed(t, rec.Body.Bytes())
		for _, alias := range aliases {
			require.Contains(t, names, "prest.select."+alias+".s.t0")
		}
		require.False(t, f.fake.overlapped)
	})
	t.Run("tools/list inside budget lists every alias", func(t *testing.T) {
		t.Parallel()

		f := newMCPBudgetFixture(t, 1000, aliases...)
		setup(f.fake, 1)
		rec, reply, _ := f.post(t, 10, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		names := listed(t, reply.Result)
		for _, alias := range aliases {
			require.Contains(t, names, "prest.select."+alias+".s.t0")
		}
	})
}

func TestMCPToolDiscoverySkipsFailedAlias(t *testing.T) {
	t.Parallel()

	f := newMCPBudgetFixture(t, 1000, "a1", "a2", "a3")
	f.fake.queries["SELECT tables"] = budgetRows{rows: mcpTableRows(1)}
	f.fake.columns = budgetRows{rows: mcpColumnRows(1)}
	f.fake.perAlias["a2"] = budgetRows{err: errors.New("connection reset")}
	req, _ := withRequestBudget(httptest.NewRequest(http.MethodGet, "/_mcp", nil), 100)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.String()
	require.Contains(t, body, "prest.select.a1.s.t0")
	require.Contains(t, body, "prest.select.a3.s.t0")
	require.NotContains(t, body, "prest.select.a2.")
}

func TestMCPSelectWithinRequestBudget(t *testing.T) {
	t.Parallel()

	limitRows := func(sql string) budgetRows {
		m := regexp.MustCompile(`LIMIT (\d+) OFFSET`).FindStringSubmatch(sql)
		if m == nil {
			return budgetRows{err: errors.New("no limit in " + sql)}
		}
		n, _ := strconv.Atoi(m[1])
		rows := make([]map[string]any, 0, n)
		for i := 0; i < n; i++ {
			rows = append(rows, map[string]any{"c0": i})
		}
		return budgetRows{rows: rows}
	}
	type selected struct {
		Rows  []map[string]any `json:"rows"`
		Count int              `json:"count"`
	}

	const limit50 = `{"database":"a1","schema":"s","table":"t0","limit":50}`
	const limit500 = `{"database":"a1","schema":"s","table":"t0","limit":500}`
	cases := []struct {
		name      string
		maxRows   int
		budget    int
		args      string
		wantLimit string
		wantRows  int
	}{
		{"budget of five minus three described columns clamps to two", 1000, 5, limit50, "LIMIT 2 OFFSET 0", 2},
		{"budget spent on columns gives LIMIT 0", 1000, 3, limit50, "LIMIT 0 OFFSET 0", 0},
		{"no budget keeps the configured select cap", 40, 0, limit500, "LIMIT 40 OFFSET 0", 40},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newMCPBudgetFixture(t, tc.maxRows, "a1")
			f.fake.table = budgetRows{rows: mcpDescribeRows(3)}
			f.fake.queryFn = limitRows
			req := httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(mcpToolCall("prest.select_table", tc.args)))
			if tc.budget > 0 {
				req, _ = withRequestBudget(req, tc.budget)
			}
			rec := httptest.NewRecorder()
			f.h.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var reply mcpBudgetReply
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
			require.Nil(t, reply.Error)
			var got selected
			require.NoError(t, json.Unmarshal(reply.Result, &got))
			require.Equal(t, tc.wantRows, got.Count)
			require.Len(t, got.Rows, tc.wantRows)
			require.Contains(t, f.fake.statements()[len(f.fake.statements())-1], tc.wantLimit)
		})
	}
}

func TestMCPHandler_PermissionRequestStripsQuery(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/_mcp?token=secret", nil)
	cloned := permissionRequest(req)
	require.Empty(t, cloned.URL.RawQuery)
	require.NotSame(t, req.URL, cloned.URL)
}

func TestMCPHandler_ContainsString(t *testing.T) {
	t.Parallel()

	require.True(t, containsString([]string{"a", "b"}, "b"))
	require.False(t, containsString([]string{"a"}, "c"))
}

func TestMCPHandler_ListSchemas_UnregisteredDatabase(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("missing").Return(false)

	h := NewMCPHandler(Deps{DB: db, PGDatabase: "prest-test"})
	_, err := h.listSchemas(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpListSchemasArgs{Database: "missing"})
	require.Error(t, err)
}

func TestMCPHandler_SelectableColumns_TableDenied(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)

	// A denied table is refused before any column lookup.
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(false)

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, PGDatabase: "prest-test"})
	columns, err := h.selectableColumns(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test", "public", "users")
	require.NoError(t, err)
	require.Nil(t, columns)
}

func TestMCPHandler_Tools_SkipsWhenNoSelectableColumns(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).Return(tableScanner)
	tableScanner.EXPECT().Err().Return(nil)
	tableScanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users","type":"table"}]`))

	expectShowColumns(t, ctrl, executor, `[{"table_schema":"public","table_name":"users","column_name":"id","data_type":"integer","position":1}]`)
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(false)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	tools, err := h.tools(httptest.NewRequest(http.MethodGet, "/_mcp", nil))
	require.NoError(t, err)
	for _, tool := range tools {
		require.NotEqual(t, "prest.select.prest-test.public.users", tool.Name)
	}
}

func TestMCPHandler_RPC_SelectTableAccessDenied(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	db := mockDatabaseRegistry(ctrl)

	// A denied table is refused before any column lookup.
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(false)

	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.select_table","arguments":{"database":"prest-test","schema":"public","table":"users"}}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestMCPHandler_ContextWithTimeout(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/_mcp", nil)
	req = req.WithContext(context.WithValue(req.Context(), pctx.HTTPTimeoutKey, 30))
	ctx, cancel := requestContext(req, "prest-test")
	defer cancel()
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	require.False(t, deadline.IsZero())
}

func TestMCPHandler_TableRows_WithPermissionsFetchesColumns(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog, executor, perms, db := setupTableListMocks(ctrl, "")
	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: db, PGDatabase: "prest-test"})

	rows, err := h.tableRows(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test", "")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "users", firstString(rows[0], "name"))
}

// Without a PermissionsChecker the table listing fails closed: the rows are
// fetched but none is kept.
func TestMCPHandler_TableRows_WithoutPermissionsListsNothing(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT table  ").Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public","name":"users","type":"table"}]`))
	allowShowColumns(executor, `[{"table_schema":"public","table_name":"users","column_name":"id","position":1}]`)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, DB: db, PGDatabase: "prest-test"})
	rows, err := h.tableRows(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test", "")
	require.NoError(t, err)
	require.Empty(t, rows)
}

// allowShowColumns lets the batched column lookup run (or not, when a
// concurrent lookup fails first) without fixing its call count.
func allowShowColumns(executor *mockgen.MockQueryExecutor, body string) {
	executor.EXPECT().ShowColumnsCtx(gomock.Any()).DoAndReturn(func(context.Context) adapters.Scanner {
		return jsonScanner(body)
	}).AnyTimes()
}

func TestMCPHandler_ListSchemas_AccessibleSchemasError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	db := mockDatabaseRegistry(ctrl)

	catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schema", false)
	catalog.EXPECT().SchemaOrderBy("", false).Return("")
	catalog.EXPECT().TableClause().Return("SELECT table")
	catalog.EXPECT().TableWhere("").Return("")
	catalog.EXPECT().TableOrderBy("").Return("")

	schemaScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT schema ").Return(schemaScanner)
	schemaScanner.EXPECT().Err().Return(nil)
	schemaScanner.EXPECT().Bytes().Return([]byte(`[{"schema":"public"}]`))

	tableScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), "SELECT table  ").Return(tableScanner)
	tableScanner.EXPECT().Err().Return(errors.New("tables failed"))
	allowShowColumns(executor, `[]`)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, DB: db, PGDatabase: "prest-test"})
	_, err := h.listSchemas(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpListSchemasArgs{Database: "prest-test"})
	require.Error(t, err)
}

// hiddenCatalogExpose is the configuration of an operator who enabled [expose]
// specifically to hide catalog discovery while still allowing known tables to
// be queried directly.
var hiddenCatalogExpose = config.ExposeConf{Enabled: true}

// The /_mcp endpoint used to bypass ExposureMiddleware entirely: it is not one
// of the three literal prefixes (/databases, /tables, /schemas) that middleware
// gates, and the MCP catalog tools never consulted [expose]. A caller denied at
// GET /databases could therefore read the whole catalog through the MCP tools.
func TestMCPHandler_ListToolsRespectExposeConf(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// No catalog/executor expectations: enforcement must reject before any
	// query reaches the database.
	h := NewMCPHandler(Deps{DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test", Expose: hiddenCatalogExpose})

	var testCases = []struct {
		description string
		call        func() (any, error)
	}{
		{"prest.list_databases is denied when expose.databases=false", func() (any, error) {
			return h.listDatabases(httptest.NewRequest(http.MethodPost, "/_mcp", nil))
		}},
		{"prest.list_schemas is denied when expose.schemas=false", func() (any, error) {
			return h.listSchemas(httptest.NewRequest(http.MethodPost, "/_mcp", nil), mcpListSchemasArgs{Database: "prest-test"})
		}},
		{"prest.list_tables is denied when expose.tables=false", func() (any, error) {
			return h.listTables(httptest.NewRequest(http.MethodPost, "/_mcp", nil), mcpListTablesArgs{Database: "prest-test"})
		}},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		result, err := tc.call()
		require.Nil(t, result)
		require.ErrorIs(t, err, errUnauthorizedListing)
	}
}

// A bare GET /_mcp returns the tool catalog, whose per-table tool names carry
// database.schema.table and whose descriptions carry column names — the exact
// data [expose] was set to hide, disclosed with no tools/call at all.
func TestMCPHandler_GetDiscovery_RespectsExposeConf(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h := NewMCPHandler(Deps{DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test", Expose: hiddenCatalogExpose})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_mcp", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	// No catalog names leak, and the listing tools are not advertised at all.
	require.NotContains(t, body, "prest.select.prest-test.public.users")
	require.NotContains(t, body, "prest.list_databases")
	require.NotContains(t, body, "prest.list_schemas")
	require.NotContains(t, body, "prest.list_tables")
	// Direct access to an already-known table stays available: [expose] governs
	// discovery, [access] governs reads.
	require.Contains(t, body, "prest.select_table")
	require.Contains(t, body, "prest.describe_table")
}

// S9/S35: describe_table returns a table's column structure, which is what
// GET /show refuses with expose.tables=false. It must refuse the same way,
// before any lookup, so existing and missing tables look alike.
func TestMCPDescribeTableRefusedWhenTablesHidden(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// Strict mocks with no expectations: any catalog query or permission
	// check fails the test.
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test", Expose: hiddenCatalogExpose})

	for _, table := range []string{"users", "nosuch_zz"} {
		result, err := h.describeTable(httptest.NewRequest(http.MethodPost, "/_mcp", nil), mcpDescribeArgs{
			Database: "prest-test", Schema: "public", Table: table,
		})
		require.Nil(t, result, table)
		require.ErrorIs(t, err, errUnauthorizedListing, table)
	}

	// The RPC answer carries the same message as /show.
	body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.describe_table","arguments":{"schema":"public","table":"users"}}}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))
	require.Contains(t, rec.Body.String(), "unauthorized listing")
	require.NotContains(t, rec.Body.String(), `"columns"`)

	// With the catalog exposed, the read decision still comes before any
	// column lookup: a table the caller cannot read and a missing name both
	// answer the permission text with no executor call.
	for _, tc := range mcpDecideCases() {
		t.Run(tc.description, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			executor, perms := mcpDecideMocks(ctrl, tc)
			h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})

			result, err := h.describeTable(httptest.NewRequest(http.MethodPost, "/_mcp", nil), mcpDescribeArgs{
				Database: "prest-test", Schema: "public", Table: tc.table,
			})
			require.Nil(t, result)
			require.EqualError(t, err, tc.wantErr)
		})
	}
}

// mcpPermissionText is the refusal MCP gives for a table the caller cannot read.
const mcpPermissionText = "you don't have permission for this action, please check the permitted fields for this table"

// mcpDecideCase is one read decision on prest-test.public.<table>. lookups is
// the number of ShowTableCtx calls the strict executor mock allows.
type mcpDecideCase struct {
	description string
	table       string
	readable    bool
	fields      []string
	fieldsErr   error
	lookups     int
	wantErr     string
}

func mcpDecideCases() []mcpDecideCase {
	return []mcpDecideCase{
		// (a) The table ACL denies the table: no lookup runs.
		{"a: table denied, no lookup", "users", false, nil, nil, 0, mcpPermissionText},
		// (b) The table is readable but no field is: no lookup runs.
		{"b: no permitted field, no lookup", "users", true, []string{}, nil, 0, mcpPermissionText},
		// (c) The field ACL fails: its error is returned before any lookup.
		{"c: field ACL error, no lookup", "users", true, nil, errors.New("acl down"), 0, "acl down"},
		// (d) restrict=true: a missing name is denied like an existing one.
		{"d: restrict=true missing name, no lookup", "nosuch_zz", false, nil, nil, 0, mcpPermissionText},
		// (e) restrict=false: a reserved name is denied, so it skips the lookup
		// (residual S56: an unreserved missing name still runs it, see f).
		{"e: restrict=false reserved name, no lookup", "prest_users", false, nil, nil, 0, mcpPermissionText},
		// (f) restrict=false: a missing name passes the ACL, runs exactly one
		// lookup that finds no column, and answers the permission text.
		{"f: restrict=false missing name, one lookup", "nosuch_zz", true, []string{"*"}, nil, 1, mcpPermissionText},
	}
}

// mcpDecideMocks builds strict mocks for one decision: any executor call
// beyond tc.lookups ShowTableCtx calls fails the test.
func mcpDecideMocks(ctrl *gomock.Controller, tc mcpDecideCase) (*mockgen.MockQueryExecutor, *mockgen.MockPermissionsChecker) {
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", tc.table, "read", "").Return(tc.readable)
	if tc.readable {
		perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", tc.table, "read", "").Return(tc.fields, tc.fieldsErr)
	}
	if tc.lookups > 0 {
		scanner := mockgen.NewMockScanner(ctrl)
		executor.EXPECT().ShowTableCtx(gomock.Any(), "public", tc.table).Return(scanner).Times(tc.lookups)
		scanner.EXPECT().Err().Return(nil).Times(tc.lookups)
		scanner.EXPECT().Bytes().Return([]byte(`[]`)).Times(tc.lookups)
	}
	return executor, perms
}

// selectMocksWithRows wires a select_table call on public.users whose query
// returns rows.
func selectMocksWithRows(ctrl *gomock.Controller, rows string) (*mockgen.MockQueryExecutor, *mockgen.MockPermissionsChecker) {
	executor := mockgen.NewMockQueryExecutor(ctrl)
	perms := mockgen.NewMockPermissionsChecker(ctrl)

	showScanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","data_type":"integer","position":1},{"column_name":"name","data_type":"text","position":2}]`))
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"*"}, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), gomock.Any()).Return(scanner)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(rows))
	return executor, perms
}

// S10/S35: with expose.tables=false select_table must not list the table's
// columns; it returns rows only, as CRUD GET does.
func TestMCPSelectTableOmitsColumnsWhenTablesHidden(t *testing.T) {
	t.Parallel()

	cases := []struct {
		description string
		expose      config.ExposeConf
		rows        string
		count       int
		columns     bool
	}{
		{"hidden tables, empty result: no columns key", hiddenCatalogExpose, `[]`, 0, false},
		{"hidden tables, two rows: no columns key", hiddenCatalogExpose, `[{"id":1,"name":"a"},{"id":2,"name":"b"}]`, 2, false},
		{"exposure allowed: columns stay", config.ExposeConf{Enabled: false}, `[{"id":1,"name":"a"}]`, 1, true},
	}
	for _, tc := range cases {
		ctrl := gomock.NewController(t)
		executor, perms := selectMocksWithRows(ctrl, tc.rows)
		h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test", Expose: tc.expose})

		result, err := h.selectTable(httptest.NewRequest(http.MethodPost, "/_mcp", nil), mcpSelectArgs{
			Database: "prest-test", Schema: "public", Table: "users",
		})
		require.NoError(t, err, tc.description)
		raw, err := json.Marshal(result)
		require.NoError(t, err, tc.description)
		var payload map[string]any
		require.NoError(t, json.Unmarshal(raw, &payload), tc.description)

		_, hasColumns := payload["columns"]
		require.Equal(t, tc.columns, hasColumns, tc.description)
		require.EqualValues(t, tc.count, payload["count"], tc.description)
		require.Len(t, payload["rows"], tc.count, tc.description)
		ctrl.Finish()
	}

	// select_table and the per-table tool, without and with override
	// arguments, decide before any column lookup: cases a, b and d make no
	// executor call and answer the same permission text.
	entries := []struct {
		name string
		call func(h *MCPHandler, table string) (any, error)
	}{
		{"select_table", func(h *MCPHandler, table string) (any, error) {
			return h.selectTable(httptest.NewRequest(http.MethodPost, "/_mcp", nil), mcpSelectArgs{
				Database: "prest-test", Schema: "public", Table: table,
			})
		}},
		{"per-table tool", func(h *MCPHandler, table string) (any, error) {
			return h.callTool(httptest.NewRequest(http.MethodPost, "/_mcp", nil),
				json.RawMessage(`{"name":"prest.select.prest-test.public.`+table+`"}`))
		}},
		{"per-table tool with overrides", func(h *MCPHandler, table string) (any, error) {
			return h.callTool(httptest.NewRequest(http.MethodPost, "/_mcp", nil),
				json.RawMessage(`{"name":"prest.select.prest-test.public.`+table+`","arguments":{"columns":["id"],"limit":10}}`))
		}},
	}
	for _, tc := range mcpDecideCases() {
		if tc.lookups > 0 || tc.fieldsErr != nil || tc.table == "prest_users" {
			continue
		}
		for _, entry := range entries {
			t.Run(entry.name+" "+tc.description, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				executor, perms := mcpDecideMocks(ctrl, tc)
				h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})

				result, err := entry.call(h, tc.table)
				require.Nil(t, result)
				require.EqualError(t, err, mcpPermissionText)
			})
		}
	}
}

// A column default that names a relation (a sequence behind serial) must not
// leave describe_table or the tools/list column cache. A numeric default is
// shown as redacted, not dropped, and a relation-free default is kept.
func TestMCPDescribeRedactsDefaultNamingUnreadableRelation(t *testing.T) {
	t.Parallel()

	const columns = `{"column_name":"id","data_type":"integer","position":1,"default_value":"nextval('test_id_seq'::regclass)"},` +
		`{"column_name":"created","data_type":"timestamp","position":2,"default_value":"now()"},` +
		`{"column_name":"qty","data_type":"integer","position":3,"default_value":0},` +
		`{"column_name":"note","data_type":"text","position":4,"default_value":null}`
	want := map[string]string{"id": redactedDefault, "created": "now()", "qty": redactedDefault, "note": ""}

	t.Run("describe_table", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		executor := mockgen.NewMockQueryExecutor(ctrl)
		scanner := mockgen.NewMockScanner(ctrl)
		executor.EXPECT().ShowTableCtx(gomock.Any(), "public", "test").Return(scanner)
		scanner.EXPECT().Err().Return(nil)
		scanner.EXPECT().Bytes().Return([]byte(`[` + columns + `]`))
		perms := mockgen.NewMockPermissionsChecker(ctrl)
		perms.EXPECT().TablePermissions("prest-test", "public", "test", "read", "").Return(true)
		perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "test", "read", "").Return([]string{"*"}, nil)
		h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, Perms: perms, DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})

		// The RPC answer is what an MCP client sees: no sequence name in it.
		body := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.describe_table","arguments":{"schema":"public","table":"test"}}}`)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mcp", body))
		require.Equal(t, http.StatusOK, rec.Code)
		require.NotContains(t, rec.Body.String(), "test_id_seq")
		require.NotContains(t, rec.Body.String(), "nextval")
		require.Contains(t, rec.Body.String(), "now()")
		require.Contains(t, rec.Body.String(), redactedDefault)
	})

	t.Run("tools/list column cache", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		executor := mockgen.NewMockQueryExecutor(ctrl)
		withTable := strings.ReplaceAll(columns, `{"column_name"`, `{"table_schema":"public","table_name":"test","column_name"`)
		expectShowColumns(t, ctrl, executor, `[`+withTable+`]`)
		h := NewMCPHandler(Deps{Executor: executor, Dialect: pgDialect{}, DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})

		byTable, err := h.columnsByTable(httptest.NewRequest(http.MethodPost, "/_mcp", nil), "prest-test")
		require.NoError(t, err)
		got := map[string]string{}
		for _, col := range byTable[tableColumnsKey("public", "test")] {
			got[col.Name] = col.DefaultValue
		}
		require.Equal(t, want, got)
	})
}

// With [expose] disabled the flags carry no meaning, so nothing changes for the
// default configuration.
func TestMCPHandler_ExposeDisabledKeepsListing(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().Aliases().Return([]string{"prest-test"}).AnyTimes()
	db.EXPECT().PhysicalName("prest-test").Return("prest-test")

	h := NewMCPHandler(Deps{DB: db, PGDatabase: "prest-test", Expose: config.ExposeConf{Enabled: false}})
	result, err := h.listDatabases(httptest.NewRequest(http.MethodPost, "/_mcp", nil))
	require.NoError(t, err)
	require.NotNil(t, result)
}

// A registry adapter without the optional Dialect port falls back to the
// handler's dialect instead of leaving the backend without one.
func TestMCPHandler_Backend_RegistryAdapterWithoutDialectUsesDefault(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	shop := mockgen.NewMockAdapter(ctrl)
	registry := registry.NewRegistry()
	require.NoError(t, registry.Register("prest-test", shop))

	h := NewMCPHandler(Deps{Dialect: pgDialect{}, AdapterRegistry: registry})
	b := h.backend("prest-test")
	require.Equal(t, shop, b.catalog)
	require.Equal(t, shop, b.executor)
	require.Equal(t, pgDialect{}, b.dialect)
}

// With neither the registry adapter nor Deps providing a Dialect, select_table
// reports errMCPDialectMissing rather than building unquoted SQL.
func TestMCPHandler_SelectTable_RegistryAdapterWithoutDialect(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	shop := mockgen.NewMockAdapter(ctrl)
	registry := registry.NewRegistry()
	require.NoError(t, registry.Register("prest-test", shop))

	showScanner := mockgen.NewMockScanner(ctrl)
	shop.EXPECT().ShowTableCtx(gomock.Any(), "public", "users").Return(showScanner)
	showScanner.EXPECT().Err().Return(nil)
	showScanner.EXPECT().Bytes().Return([]byte(`[{"column_name":"id","position":1}]`))
	shop.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	shop.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"id"}, nil)

	h := NewMCPHandler(Deps{AdapterRegistry: registry, DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})
	_, err := h.selectTable(httptest.NewRequest(http.MethodGet, "/_mcp", nil), mcpSelectArgs{
		Database: "prest-test", Schema: "public", Table: "users",
	})
	require.ErrorIs(t, err, errMCPDialectMissing)
}

func jsonScanner(body string) *prestscanner.PrestScanner {
	return &prestscanner.PrestScanner{Buff: bytes.NewBufferString(body)}
}

// catalogExecutorAnswers makes a catalog querier and executor that answer
// every catalog lookup MCP runs, so a test sees only the permission outcome.
func catalogExecutorAnswers(catalog *mockgen.MockCatalogQuerier, executor *mockgen.MockQueryExecutor, tables, columns string) {
	catalog.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schema", false).AnyTimes()
	catalog.EXPECT().SchemaOrderBy("", false).Return("").AnyTimes()
	catalog.EXPECT().TableClause().Return("SELECT table").AnyTimes()
	catalog.EXPECT().TableWhere("").Return("").AnyTimes()
	catalog.EXPECT().TableOrderBy("").Return("").AnyTimes()
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, sql string, _ ...interface{}) adapters.Scanner {
			if strings.HasPrefix(sql, "SELECT schema") {
				return jsonScanner(`[{"schema":"public"}]`)
			}
			return jsonScanner(tables)
		}).AnyTimes()
	executor.EXPECT().ShowColumnsCtx(gomock.Any()).DoAndReturn(func(context.Context) adapters.Scanner {
		return jsonScanner(columns)
	}).AnyTimes()
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", gomock.Any()).DoAndReturn(
		func(context.Context, string, string) adapters.Scanner {
			return jsonScanner(`[{"column_name":"id","data_type":"integer","position":1}]`)
		}).AnyTimes()
}

// S12 / AC-5: without a PermissionsChecker and without a registry, MCP lists,
// describes and enumerates nothing.
func TestMCPListTablesFailsClosedWithoutChecker(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	catalog := mockgen.NewMockCatalogQuerier(ctrl)
	executor := mockgen.NewMockQueryExecutor(ctrl)
	catalogExecutorAnswers(catalog, executor,
		`[{"schema":"public","name":"users","type":"table"}]`,
		`[{"table_schema":"public","table_name":"users","column_name":"id","data_type":"integer","position":1}]`)

	h := NewMCPHandler(Deps{Catalog: catalog, Executor: executor, Dialect: pgDialect{}, DB: mockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})
	req := httptest.NewRequest(http.MethodGet, "/_mcp", nil)

	tables, err := h.listTables(req, mcpListTablesArgs{Database: "prest-test"})
	require.NoError(t, err)
	require.Empty(t, tables)

	schemas, err := h.listSchemas(req, mcpListSchemasArgs{Database: "prest-test"})
	require.NoError(t, err)
	require.Empty(t, schemas)

	_, err = h.describeTable(req, mcpDescribeArgs{Database: "prest-test", Schema: "public", Table: "users"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "permission")

	tools, err := h.tools(req)
	require.NoError(t, err)
	for _, tool := range tools {
		require.False(t, strings.HasPrefix(tool.Name, mcpSelectPrefix), "unexpected table tool %s", tool.Name)
	}
}

// S17 / B2 / AC-1: a registry alias is decided by that alias's adapter, keyed
// on the alias, never on the physical name the row carries; Deps.Perms is
// never consulted.
func TestMCPListTablesFiltersByRequestAlias(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	alias := mockgen.NewMockAdapter(ctrl)
	aliasCatalog := mockgen.NewMockCatalogQuerier(ctrl)
	aliasExecutor := mockgen.NewMockQueryExecutor(ctrl)
	catalogExecutorAnswers(aliasCatalog, aliasExecutor,
		`[{"database":"physical-db","schema":"public","name":"orders","type":"table"},
		  {"database":"physical-db","schema":"public","name":"secrets","type":"table"}]`,
		`[{"table_schema":"public","table_name":"orders","column_name":"id","data_type":"integer","position":1},
		  {"table_schema":"public","table_name":"secrets","column_name":"token","data_type":"text","position":1}]`)
	alias.EXPECT().TableClause().DoAndReturn(aliasCatalog.TableClause).AnyTimes()
	alias.EXPECT().TableWhere(gomock.Any()).DoAndReturn(aliasCatalog.TableWhere).AnyTimes()
	alias.EXPECT().TableOrderBy(gomock.Any()).DoAndReturn(aliasCatalog.TableOrderBy).AnyTimes()
	alias.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, sql string, _ ...interface{}) adapters.Scanner {
			return aliasExecutor.QueryCtx(ctx, sql)
		}).AnyTimes()
	alias.EXPECT().ShowColumnsCtx(gomock.Any()).DoAndReturn(aliasExecutor.ShowColumnsCtx).AnyTimes()
	alias.EXPECT().ShowTableCtx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(aliasExecutor.ShowTableCtx).AnyTimes()
	alias.EXPECT().PhysicalName("alias-db").Return("physical-db").AnyTimes()
	alias.EXPECT().TablePermissions("alias-db", "public", "orders", "read", "bob").Return(true).MinTimes(1)
	alias.EXPECT().TablePermissions("alias-db", "public", "secrets", "read", "bob").Return(false).MinTimes(1)
	alias.EXPECT().FieldsPermissions(gomock.Any(), "alias-db", "public", "orders", "read", "bob").Return([]string{"*"}, nil).MinTimes(1)

	reg := registry.NewRegistry()
	require.NoError(t, reg.Register("alias-db", alias))
	strict := mockgen.NewMockPermissionsChecker(ctrl)

	h := NewMCPHandler(Deps{
		Catalog:         mockgen.NewMockCatalogQuerier(ctrl),
		Executor:        mockgen.NewMockQueryExecutor(ctrl),
		Dialect:         pgDialect{},
		Perms:           strict,
		AdapterRegistry: reg,
		DB:              mockDatabaseRegistry(ctrl),
		PGDatabase:      "prest-test",
	})
	req := httptest.NewRequest(http.MethodGet, "/_mcp", nil)
	req = req.WithContext(withUser(req.Context(), auth.User{Username: "bob"}))

	result, err := h.listTables(req, mcpListTablesArgs{Database: "alias-db"})
	require.NoError(t, err)
	rows := result.([]map[string]any)
	require.Len(t, rows, 1)
	require.Equal(t, "orders", rows[0]["name"])

	described, err := h.describeTable(req, mcpDescribeArgs{Database: "alias-db", Schema: "public", Table: "orders"})
	require.NoError(t, err)
	require.Equal(t, "orders", described.(map[string]any)["table"])

	_, err = h.describeTable(req, mcpDescribeArgs{Database: "alias-db", Schema: "public", Table: "secrets"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "permission")
}

// mysqlListingHandler is MySQL without a registry serving shop and other: one
// adapter registered under both names, whose PhysicalName is the alias, whose
// schema scope is schema == database, and whose catalog lists the rows of both
// databases with a database column. Deps.Perms is a strict mock, so a decision
// that skips the registry adapter fails the test.
func mysqlListingHandler(t *testing.T) *MCPHandler {
	t.Helper()
	ctrl := gomock.NewController(t)
	a := scopedAdapter{MockAdapter: mockgen.NewMockAdapter(ctrl), onlyDB: true}
	a.EXPECT().PhysicalName(gomock.Any()).DoAndReturn(func(alias string) string { return alias }).AnyTimes()
	a.EXPECT().TableClause().Return("SELECT table").AnyTimes()
	a.EXPECT().TableWhere(gomock.Any()).Return("").AnyTimes()
	a.EXPECT().TableOrderBy(gomock.Any()).Return("").AnyTimes()
	a.EXPECT().SchemaClause(gomock.Any()).Return("SELECT schema", false).AnyTimes()
	a.EXPECT().SchemaOrderBy(gomock.Any(), gomock.Any()).Return("").AnyTimes()
	a.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, sql string, _ ...interface{}) adapters.Scanner {
			if strings.HasPrefix(sql, "SELECT schema") {
				return jsonScanner(`[{"schema_name":"other"},{"schema_name":"shop"}]`)
			}
			return jsonScanner(`[
				{"schema":"shop","name":"items","type":"table","database":"shop"},
				{"schema":"other","name":"tags","type":"table","database":"other"}
			]`)
		}).AnyTimes()
	a.EXPECT().ShowColumnsCtx(gomock.Any()).DoAndReturn(func(context.Context) adapters.Scanner {
		return jsonScanner(`[
			{"table_schema":"shop","table_name":"items","column_name":"id","data_type":"int","position":1},
			{"table_schema":"other","table_name":"tags","column_name":"name","data_type":"text","position":1}
		]`)
	}).AnyTimes()
	a.EXPECT().TablePermissions("shop", "shop", "items", "read", "bob").Return(true).AnyTimes()
	a.EXPECT().FieldsPermissions(gomock.Any(), "shop", "shop", "items", "read", "bob").Return([]string{"*"}, nil).AnyTimes()
	a.EXPECT().TablePermissions("other", "other", "tags", "read", "bob").Return(false).AnyTimes()

	reg := registry.NewRegistry()
	require.NoError(t, reg.Register("shop", a))
	require.NoError(t, reg.Register("other", a))

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().Aliases().Return([]string{"shop", "other"}).AnyTimes()
	db.EXPECT().IsRegistered(gomock.Any()).DoAndReturn(func(name string) bool { return name == "shop" || name == "other" }).AnyTimes()
	db.EXPECT().GetDatabase().Return("shop").AnyTimes()
	db.EXPECT().PhysicalName(gomock.Any()).DoAndReturn(func(alias string) string { return alias }).AnyTimes()

	return NewMCPHandler(Deps{
		Catalog:         mockgen.NewMockCatalogQuerier(ctrl),
		Executor:        mockgen.NewMockQueryExecutor(ctrl),
		Dialect:         pgDialect{},
		Perms:           mockgen.NewMockPermissionsChecker(ctrl),
		AdapterRegistry: reg,
		DB:              db,
		PGDatabase:      "shop",
	})
}

func rowNames(rows any) []string {
	out := []string{}
	for _, row := range rows.([]map[string]any) {
		name, _ := row["name"].(string)
		if name == "" {
			name, _ = row["schema_name"].(string)
		}
		out = append(out, name)
	}
	return out
}

func toolNames(tools []mcpTool) []string {
	out := make([]string, 0, len(tools))
	for _, tool := range tools {
		out = append(out, tool.Name)
	}
	return out
}

// S52 / AC-19: MCP decides each listing row under its own database with that
// database's adapter, whatever alias it loops over. The denied other.tags is
// absent from list_tables, list_schemas, tools/list and GET /_mcp; no tool is
// named after the wrong database; and the permission mocks are never asked
// about (shop, other, tags) or (other, shop, items).
func TestMCPMySQLListingDecidesUnderRowDatabase(t *testing.T) {
	t.Parallel()

	h := mysqlListingHandler(t)
	req := httptest.NewRequest(http.MethodGet, "/_mcp", nil)
	req = req.WithContext(withUser(req.Context(), auth.User{Username: "bob"}))

	for _, args := range []mcpListTablesArgs{{}, {Database: "shop"}, {Database: "other"}} {
		rows, err := h.listTables(req, args)
		require.NoError(t, err, args.Database)
		require.Equal(t, []string{"items"}, rowNames(rows), "list_tables %q", args.Database)
	}

	schemas, err := h.listSchemas(req, mcpListSchemasArgs{Database: "shop"})
	require.NoError(t, err)
	require.Equal(t, []string{"shop"}, rowNames(schemas))

	tools, err := h.tools(req)
	require.NoError(t, err)
	payload, err := h.discover(req)
	require.NoError(t, err)
	discovered := toolNames(payload.Tools)
	for _, names := range [][]string{toolNames(tools), discovered} {
		require.Contains(t, names, "prest.select.shop.shop.items")
		require.NotContains(t, names, "prest.select.shop.other.tags")
		require.NotContains(t, names, "prest.select.other.other.tags")
		require.NotContains(t, names, "prest.select.other.shop.items")
	}
}

// S41 / S52: without a registry adapter for the alias, MCP maps a row's
// physical database name back to the alias through Deps.DB, decides under the
// alias, and drops a row naming a database Deps.DB does not serve.
func TestMCPListingMapsPhysicalNameWithoutRegistry(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", "users", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", "users", "read", "").Return([]string{"*"}, nil)
	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().PhysicalName("prest-test").Return("physical").AnyTimes()
	db.EXPECT().IsRegistered("elsewhere").Return(false)

	h := NewMCPHandler(Deps{Perms: perms, DB: db, PGDatabase: "prest-test"})
	rows := []map[string]any{
		{"database": "physical", "schema": "public", "name": "users", "type": "table"},
		{"database": "elsewhere", "schema": "public", "name": "users", "type": "table"},
	}
	columns := map[string][]mcpColumn{"public.users": {{Name: "id"}}}

	kept, err := h.filterAccessibleTablesWithColumns(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "prest-test", rows, columns)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{rows[0]}, kept)
}

// QA r1 loop-back: without a registry adapter, MCP scopes listing rows with
// Deps.DB, the same source REST uses, so a row naming a served database whose
// scoper refuses the row's schema is dropped before any permission call.
func TestMCPListingScopesWithDBWithoutRegistry(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("other", "other", "tags", "read", "").Return(true)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "other", "other", "tags", "read", "").Return([]string{"*"}, nil)

	h := NewMCPHandler(Deps{Perms: perms, DB: newListingRegistry(sameNameScope), PGDatabase: "shop"})
	rows := []map[string]any{
		{"database": "other", "schema": "shop", "name": "items", "type": "table"},
		{"schema": "other", "name": "tags", "type": "table"},
		{"database": "other", "schema": "other", "name": "tags", "type": "table"},
	}
	columns := map[string][]mcpColumn{"shop.items": {{Name: "id"}}, "other.tags": {{Name: "name"}}}

	kept, err := h.filterAccessibleTablesWithColumns(httptest.NewRequest(http.MethodGet, "/_mcp", nil), "shop", rows, columns)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{rows[2]}, kept)
}

// parityProbe is one read request, expressed once and sent through both CRUD
// GET and MCP select. Filters use the MCP form; CRUD gets them as query
// parameters.
type parityProbe struct {
	table   string
	columns []string
	orderBy []string
	filters map[string]any
}

// parityTableColumns is the real column set of test_empty_table, the only
// table that exists in the modelled database.
var parityTableColumns = map[string]string{"id": "integer", "data": "text"}

// parityIdentifiers are the catalog names an answer could leak.
var parityIdentifiers = []string{"test_empty_table", "id", "data"}

// answer is what PostgreSQL returns for the probe: a missing relation (42P01),
// an undefined column (42703), a failed integer cast (22P02) or the empty
// table's rows.
func (p parityProbe) answer() (string, error) {
	if p.table != "test_empty_table" {
		return "", pqRefusal{"42P01", fmt.Sprintf(`pq: relation "public.%s" does not exist`, p.table)}
	}
	referenced := append(append([]string{}, p.columns...), p.orderBy...)
	for key := range p.filters {
		referenced = append(referenced, key)
	}
	for _, col := range referenced {
		if _, ok := parityTableColumns[col]; !ok {
			return "", pqRefusal{"42703", fmt.Sprintf(`pq: column "%s" does not exist`, col)}
		}
	}
	if v, ok := p.filters["id"].(string); ok {
		return "", pqRefusal{"22P02", fmt.Sprintf(`pq: invalid input syntax for type integer: "%s"`, v)}
	}
	return "[]", nil
}

// supplied lists every name and value the probe itself carries.
func (p parityProbe) supplied() []string {
	out := []string{p.table}
	out = append(out, p.columns...)
	out = append(out, p.orderBy...)
	for key, value := range p.filters {
		out = append(out, key, fmt.Sprint(value))
	}
	return out
}

func (p parityProbe) crudRequest() *http.Request {
	q := url.Values{}
	if len(p.columns) > 0 {
		q.Set("_select", strings.Join(p.columns, ","))
	}
	if len(p.orderBy) > 0 {
		q.Set("_order", strings.Join(p.orderBy, ","))
	}
	for key, value := range p.filters {
		q.Set(key, fmt.Sprint(value))
	}
	path := "/prest-test/public/" + p.table + "?" + q.Encode()
	return crudRequest(http.MethodGet, path, map[string]string{"database": "prest-test", "schema": "public", "table": p.table})
}

func (p parityProbe) mcpArguments() map[string]any {
	args := map[string]any{}
	if len(p.columns) > 0 {
		args["columns"] = p.columns
	}
	if len(p.orderBy) > 0 {
		args["order_by"] = p.orderBy
	}
	if len(p.filters) > 0 {
		args["filters"] = p.filters
	}
	return args
}

type parityOutcome struct {
	ok   bool
	text string
}

// class is the outcome with every probe-supplied name removed, so two probes
// that differ only in the name they supply compare equal.
func (o parityOutcome) class(p parityProbe) parityOutcome {
	text := o.text
	for _, s := range p.supplied() {
		text = strings.ReplaceAll(text, s, "")
	}
	return parityOutcome{ok: o.ok, text: text}
}

func parityScanner(body string, err error) adapters.Scanner {
	return &prestscanner.PrestScanner{Buff: bytes.NewBufferString(body), Error: err}
}

// parityExecutor answers every statement for the probe from the model, and
// describes a table with its real columns only when it exists.
func parityExecutor(ctrl *gomock.Controller, p parityProbe) *mockgen.MockQueryExecutor {
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, string, ...interface{}) adapters.Scanner {
			return parityScanner(p.answer())
		}).AnyTimes()
	executor.EXPECT().QueryCountCtx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, string, ...interface{}) adapters.Scanner {
			return parityScanner(p.answer())
		}).AnyTimes()
	executor.EXPECT().ShowTableCtx(gomock.Any(), "public", gomock.Any()).DoAndReturn(
		func(_ context.Context, _, table string) adapters.Scanner {
			if table != "test_empty_table" {
				return parityScanner("[]", nil)
			}
			return parityScanner(`[{"column_name":"id","data_type":"integer","position":1},{"column_name":"data","data_type":"text","position":2}]`, nil)
		}).AnyTimes()
	return executor
}

func parityPerms(ctrl *gomock.Controller) *mockgen.MockPermissionsChecker {
	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().TablePermissions("prest-test", "public", gomock.Any(), "read", gomock.Any()).Return(true).AnyTimes()
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", gomock.Any(), "read", gomock.Any()).Return([]string{"*"}, nil).AnyTimes()
	return perms
}

func parityCRUD(t *testing.T, ctrl *gomock.Controller, p parityProbe) parityOutcome {
	t.Helper()
	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields(gomock.Any()).Return("*", nil).AnyTimes()
	sqlBuilder.EXPECT().SelectSQL(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("SELECT * FROM t").AnyTimes()
	builder := mockgen.NewMockRequestQueryBuilder(ctrl)
	builder.EXPECT().DistinctClause(gomock.Any()).Return("", nil).AnyTimes()
	builder.EXPECT().CountByRequest(gomock.Any()).Return("", nil).AnyTimes()
	builder.EXPECT().JoinByRequest(gomock.Any()).Return(nil, nil).AnyTimes()
	builder.EXPECT().WhereByRequest(gomock.Any(), 1).Return("", nil, nil).AnyTimes()
	builder.EXPECT().GroupByClause(gomock.Any()).Return("").AnyTimes()
	builder.EXPECT().TimeBucketClause(gomock.Any()).Return("", nil).AnyTimes()
	builder.EXPECT().OrderByRequest(gomock.Any()).Return("", nil).AnyTimes()
	builder.EXPECT().PaginateIfPossible(gomock.Any()).Return("", nil).AnyTimes()

	h := NewCRUDHandler(Deps{
		Builder:  builder,
		SQL:      sqlBuilder,
		Executor: parityExecutor(ctrl, p),
		Perms:    parityPerms(ctrl),
		DB:       mockDatabaseRegistry(ctrl),
	})
	rec := httptest.NewRecorder()
	h.Select(rec, p.crudRequest())
	if rec.Code >= 200 && rec.Code < 300 {
		return parityOutcome{ok: true}
	}
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return parityOutcome{text: fmt.Sprintf("%d %s", rec.Code, body.Error)}
}

func parityMCP(t *testing.T, ctrl *gomock.Controller, p parityProbe, tool string) parityOutcome {
	t.Helper()
	h := NewMCPHandler(Deps{
		Executor:   parityExecutor(ctrl, p),
		Dialect:    pgDialect{},
		Perms:      parityPerms(ctrl),
		DB:         mockDatabaseRegistry(ctrl),
		PGDatabase: "prest-test",
		Expose:     config.ExposeConf{Enabled: true, TableListing: false},
	})
	args := p.mcpArguments()
	if tool == "prest.select_table" {
		args["database"] = "prest-test"
		args["schema"] = "public"
		args["table"] = p.table
	}
	params, err := json.Marshal(map[string]any{"name": tool, "arguments": args})
	require.NoError(t, err)
	result, err := h.callTool(httptest.NewRequest(http.MethodPost, "/_mcp", nil), params)
	if err != nil {
		return parityOutcome{text: err.Error()}
	}
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(encoded, &fields))
	require.NotContains(t, fields, "columns", "a hidden-exposure MCP result must not carry columns: %s", encoded)
	return parityOutcome{ok: true}
}

var parityWord = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// S42 / AC-13 (pin): with expose.tables=false, MCP select reveals nothing
// beyond CRUD GET of the same table. Each probe pair differs only in one
// supplied name; wherever CRUD cannot tell the two apart, MCP cannot either,
// no MCP error names a catalog identifier the probe did not supply, no MCP
// success carries columns, and the per-table tool answers exactly as
// prest.select_table does.
func TestMCPSelectTableExposureParityWithCRUD(t *testing.T) {
	t.Parallel()

	const existing, missing = "test_empty_table", "nosuch_zz"
	pairs := []struct {
		name string
		a, b parityProbe
	}{
		{"existing vs missing table", parityProbe{table: existing}, parityProbe{table: missing}},
		{"existing vs missing column in columns", parityProbe{table: existing, columns: []string{"id"}}, parityProbe{table: existing, columns: []string{"nope_zz"}}},
		{"existing vs missing column in order_by", parityProbe{table: existing, orderBy: []string{"id"}}, parityProbe{table: existing, orderBy: []string{"nope_zz"}}},
		{"existing vs missing column in filters", parityProbe{table: existing, filters: map[string]any{"id": 1}}, parityProbe{table: existing, filters: map[string]any{"nope_zz": 1}}},
		{"wrongly typed filter on existing vs missing column", parityProbe{table: existing, filters: map[string]any{"id": "abc"}}, parityProbe{table: existing, filters: map[string]any{"nope_zz": "abc"}}},
		{"wrongly vs correctly typed filter", parityProbe{table: existing, filters: map[string]any{"id": "abc"}}, parityProbe{table: existing, filters: map[string]any{"id": 1}}},
		{"missing table, existing vs missing column in columns", parityProbe{table: missing, columns: []string{"id"}}, parityProbe{table: missing, columns: []string{"nope_zz"}}},
		{"missing table, existing vs missing column in order_by", parityProbe{table: missing, orderBy: []string{"id"}}, parityProbe{table: missing, orderBy: []string{"nope_zz"}}},
		{"missing table, existing vs missing column in filters", parityProbe{table: missing, filters: map[string]any{"id": 1}}, parityProbe{table: missing, filters: map[string]any{"nope_zz": 1}}},
		{"missing table, wrongly typed filter", parityProbe{table: missing, filters: map[string]any{"id": "abc"}}, parityProbe{table: missing, filters: map[string]any{"nope_zz": "abc"}}},
	}
	for _, pair := range pairs {
		t.Run(pair.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)

			mcpOutcome := func(p parityProbe) parityOutcome {
				generic := parityMCP(t, ctrl, p, "prest.select_table")
				perTable := parityMCP(t, ctrl, p, "prest.select.prest-test.public."+p.table)
				require.Equal(t, generic, perTable, "the per-table tool must answer as prest.select_table for %+v", p)
				if !generic.ok {
					allowed := p.supplied()
					for _, word := range parityWord.FindAllString(generic.text, -1) {
						if slices.Contains(parityIdentifiers, word) {
							require.Contains(t, allowed, word, "MCP error %q names %q, which the probe did not supply", generic.text, word)
						}
					}
				}
				return generic
			}

			crudA, crudB := parityCRUD(t, ctrl, pair.a).class(pair.a), parityCRUD(t, ctrl, pair.b).class(pair.b)
			mcpA, mcpB := mcpOutcome(pair.a).class(pair.a), mcpOutcome(pair.b).class(pair.b)
			if crudA == crudB {
				require.Equal(t, mcpA, mcpB, "CRUD cannot tell %+v from %+v (%+v), so MCP must not either", pair.a, pair.b, crudA)
			}
		})
	}
}

// mcpMeasureStack runs fn on a fresh goroutine with the collector off and
// returns the stack that goroutine holds once fn has returned (a copy of the
// batchvalues test helper: its start stack plus the StackInuse growth). With
// the collector off nothing shrinks a stack and an outgrown stack is freed at
// once, so the reading is the size the deepest point of fn needed. Callers
// never run in parallel with other tests.
func mcpMeasureStack(t *testing.T, fn func()) int64 {
	t.Helper()
	runtime.GC()
	old := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(old)
	done := make(chan int64)
	go func() {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		done <- int64(after.StackInuse) - int64(before.StackInuse)
	}()
	return max(<-done, 0) + 8<<10
}

// mcpNest returns a JSON value nested depth levels: arrays, or objects with
// one key each.
func mcpNest(depth int, objects bool) string {
	if objects {
		return strings.Repeat(`{"a":`, depth-1) + "{}" + strings.Repeat("}", depth-1)
	}
	return strings.Repeat("[", depth) + strings.Repeat("]", depth)
}

// The MCP endpoint charges the stack its decoders grow for a deeply nested
// body (S113, C4). The envelope walk charges StackBound of the body's depth to
// the request's stack mark before the first stdlib decode, for tools/call
// arguments and for initialize params alike; a refused stack mark answers 503
// "request budget exhausted" without reaching any tool; and 1.5x the stack the
// stdlib decodes grow (the envelope, arguments into any and into each tool's
// typed arguments) is within StackBound of the depth at every sampled depth.
// Not parallel: the stack sweep sets the process-wide GC percent. Time budget:
// 2 s under -race.
func TestMCPNestingStackCharged(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	depth := batchvalues.MaxDepth - 4
	bodies := []struct{ name, body string }{
		// tools/call nests the arguments' filters: envelope, params, arguments
		// and filters are four levels above the nested value.
		{"tools/call arguments", mcpToolBody("prest.select_table",
			`{"database":"nope","schema":"public","table":"users","filters":{"a":`+mcpNest(depth-4, false)+`}}`)},
		// initialize nests its params: envelope and params are two levels.
		{"initialize params", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":` +
			mcpNest(depth-2, true) + `}}`},
	}

	for _, b := range bodies {
		t.Run(b.name+": the stack mark covers the depth before any decode", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			c := &stackRecorder{}
			req := httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(b.body))
			rec := httptest.NewRecorder()

			NewMCPHandler(mcpUnregisteredDeps(ctrl)).ServeHTTP(rec, req.WithContext(requestbudget.With(req.Context(), c)))

			require.NotEqual(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			require.GreaterOrEqual(t, c.maxStack(), batchvalues.StackBound(depth))
			calls, _, _ := c.snapshot()
			require.Less(t, c.callsAtStack, len(calls), "cumulative charges follow the first stack mark")
			require.NotContains(t, calls[:c.callsAtStack], 3*int64(len(b.body)),
				"the stack mark precedes the three-copies charge made just before the envelope decode")
		})

		t.Run(b.name+": a refused stack mark answers 503 and calls no tool", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			// The registry has no EXPECT: any tool reaching it fails the test.
			deps := mcpUnregisteredDeps(ctrl)
			deps.DB = mockgen.NewMockDatabaseRegistry(ctrl)
			c := &stackRecorder{refuse: requestbudget.ErrExhausted}
			req := httptest.NewRequest(http.MethodPost, "/_mcp", strings.NewReader(b.body))
			rec := httptest.NewRecorder()

			NewMCPHandler(deps).ServeHTTP(rec, req.WithContext(requestbudget.With(req.Context(), c)))

			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "request budget exhausted")
			require.Len(t, c.stack, 1, "nothing deeper is read after the refusal")
		})
	}

	t.Run("decodeArgsCharged charges the stack of its arguments", func(t *testing.T) {
		raw := []byte(`{"filters":{"a":` + mcpNest(998, false) + `}}`)
		var stack []int64
		var args mcpSelectArgs
		require.NoError(t, decodeArgsCharged(raw, &args, func(int64) error { return nil }, func(n int64) error {
			stack = append(stack, n)
			return nil
		}))
		require.GreaterOrEqual(t, slices.Max(stack), batchvalues.StackBound(1000))

		err := decodeArgsCharged(raw, &args, func(int64) error { return nil }, func(int64) error { return requestbudget.ErrExhausted })
		require.ErrorIs(t, err, requestbudget.ErrExhausted)
	})

	t.Run("1.5x the stdlib decode stack is within StackBound", func(t *testing.T) {
		decodes := []struct {
			name   string
			raw    func(d int, objects bool) string
			decode func(raw []byte) error
		}{
			{"envelope", func(d int, objects bool) string {
				return `{"jsonrpc":"2.0","id":1,"method":"m","params":` + mcpNest(d-1, objects) + `}`
			}, func(raw []byte) error {
				var req mcpJSONRPCRequest
				return batchvalues.NewChargedPlainDecoder(bytes.NewReader(raw), func(int64) error { return nil }).Decode(&req)
			}},
			{"any", mcpNest, func(raw []byte) error {
				var v any
				return decodeWithNumbers(raw, &v)
			}},
			{"select args", func(d int, objects bool) string {
				return `{"filters":{"a":` + mcpNest(d-2, objects) + `}}`
			}, func(raw []byte) error {
				var v mcpSelectArgs
				return decodeWithNumbers(raw, &v)
			}},
			{"describe args", func(d int, objects bool) string {
				return `{"database":"x","x":` + mcpNest(d-1, objects) + `}`
			}, func(raw []byte) error {
				var v mcpDescribeArgs
				return decodeWithNumbers(raw, &v)
			}},
			{"list schemas args", func(d int, objects bool) string {
				return `{"database":"x","x":` + mcpNest(d-1, objects) + `}`
			}, func(raw []byte) error {
				var v mcpListSchemasArgs
				return decodeWithNumbers(raw, &v)
			}},
			{"list tables args", func(d int, objects bool) string {
				return `{"database":"x","x":` + mcpNest(d-1, objects) + `}`
			}, func(raw []byte) error {
				var v mcpListTablesArgs
				return decodeWithNumbers(raw, &v)
			}},
		}
		for _, dc := range decodes {
			for _, objects := range []bool{false, true} {
				for _, d := range []int{batchvalues.StackFreeLevels + 1, 64, 256, 1024, 4096, batchvalues.MaxDepth} {
					raw := []byte(dc.raw(d, objects))
					var err error
					got := mcpMeasureStack(t, func() { err = dc.decode(raw) })
					require.NoError(t, err, "%s depth %d", dc.name, d)
					bound := batchvalues.StackBound(d)
					t.Logf("%-17s objects=%-5v depth %5d: stack %8d, bound %9d, 1.5x/bound %.3f", dc.name, objects, d, got, bound, 1.5*float64(got)/float64(bound))
					require.LessOrEqual(t, 3*got/2, bound, "%s objects=%v depth %d", dc.name, objects, d)
				}
			}
		}
	})
}
