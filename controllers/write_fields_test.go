package controllers

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// measureChildEnv lists, comma separated, the measuring tests a child process
// of this test binary runs.
const measureChildEnv = "PREST_CONTROLLERS_MEASURE"

// measureGroups are the tests that read process-wide memory or stack
// statistics, or inspect every goroutine, one child process per group. In its
// child a test runs alone (the group's tests run one after the other), with
// its code and assertions unchanged. TestMain starts every child before any
// test runs, so they measure while the package's other tests run; the
// parent's copy of each test only waits for its child and fails when it
// fails. A child writes its output to a file, and the parent only waits for
// its exit, so the parent's own tests see no allocation from the children.
var measureGroups = [][]string{
	{"TestFilterColumnsCharged"},
	{"TestMCPChargeCoversDecodes"},
	{"TestMCPArgsChargedOnce", "TestMCPNestingStackCharged", "TestStrayGoroutineDetected"},
}

// measureRun is one child process: done closes once it has exited, with its
// exit error; its output is in the file at path.
type measureRun struct {
	done chan struct{}
	path string
	err  error
}

// measureEarly holds the children TestMain started, keyed by test name, and
// all of them in started. Each key is taken once; a later -count iteration
// starts its own child.
var measureEarly = struct {
	sync.Mutex
	runs    map[string]*measureRun
	started []*measureRun
}{runs: map[string]*measureRun{}}

// startMeasureChild runs the named tests in a child process, one after the
// other, forwarding the coverage directory and the timeout.
func startMeasureChild(names []string) *measureRun {
	run := &measureRun{done: make(chan struct{})}
	args := []string{"-test.run=^(" + strings.Join(names, "|") + ")$", "-test.count=1", "-test.v"}
	for _, a := range os.Args[1:] {
		if strings.HasPrefix(a, "-test.gocoverdir=") || strings.HasPrefix(a, "-test.timeout=") {
			args = append(args, a)
		}
	}
	out, err := os.CreateTemp("", "measure-*.log")
	if err != nil {
		run.err = err
		close(run.done)
		return run
	}
	run.path = out.Name()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), measureChildEnv+"="+strings.Join(names, ","))
	cmd.Stdout, cmd.Stderr = out, out
	run.err = cmd.Start()
	_ = out.Close()
	if run.err != nil {
		close(run.done)
		return run
	}
	go func() {
		run.err = cmd.Wait()
		close(run.done)
	}()
	return run
}

// testSelected reports whether the -test.run and -test.skip flags select the
// named top-level test.
func testSelected(name string) bool {
	matches := func(flagName string) (ok, set bool) {
		pattern := flag.Lookup(flagName).Value.String()
		if pattern == "" {
			return false, false
		}
		ok, err := regexp.MatchString(strings.Split(pattern, "/")[0], name)
		return ok, err == nil
	}
	if ok, set := matches("test.run"); set && !ok {
		return false
	}
	ok, _ := matches("test.skip")
	return !ok
}

func TestMain(m *testing.M) {
	flag.Parse()
	if os.Getenv(measureChildEnv) == "" {
		for _, group := range measureGroups {
			var selected []string
			for _, name := range group {
				if testSelected(name) {
					selected = append(selected, name)
				}
			}
			if len(selected) == 0 {
				continue
			}
			run := startMeasureChild(selected)
			measureEarly.started = append(measureEarly.started, run)
			for _, name := range selected {
				measureEarly.runs[name] = run
			}
		}
	}
	code := m.Run()
	for _, run := range measureEarly.started {
		<-run.done
		_ = os.Remove(run.path)
	}
	os.Exit(code)
}

// measuredAlone returns true in the child process that runs the calling test,
// whose body then measures alone. In the parent it waits, in parallel with the
// package's other tests, for that child, requires the test to have passed in
// it, and returns false.
func measuredAlone(t *testing.T) bool {
	t.Helper()
	if child := os.Getenv(measureChildEnv); child != "" {
		return slices.Contains(strings.Split(child, ","), t.Name())
	}
	t.Parallel()
	measureEarly.Lock()
	run := measureEarly.runs[t.Name()]
	delete(measureEarly.runs, t.Name())
	measureEarly.Unlock()
	if run == nil {
		run = startMeasureChild([]string{t.Name()})
		t.Cleanup(func() { _ = os.Remove(run.path) })
	}
	<-run.done
	out, readErr := os.ReadFile(run.path)
	t.Logf("measurement process output:\n%s", childOutput(out))
	require.NoError(t, readErr)
	require.NoError(t, run.err, "the measurement process failed")
	require.Contains(t, string(out), "--- PASS: "+t.Name()+" ", "the measurement ran and passed")
	return false
}

// childOutput is a child process's output as the parent logs it: its
// coverage lines are renamed, so go test, which reads the last coverage line
// of a package's output, reports the parent's.
func childOutput(out []byte) []byte {
	return bytes.ReplaceAll(out, []byte("coverage: "), []byte("child coverage, "))
}

// The allowlist pre-reader bounds its own decode with the same record cap: an
// over-cap batch gets 413 before the builder runs, even when the record past
// the cap is malformed (it is never decoded).
func TestBodyKeysRecordCap(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		description string
		body        string
	}{
		{"three records over a cap of two", `[{"name":"a"},{"name":"b"},{"name":"c"}]`},
		{"malformed third record is never decoded", `[{"name":"a"},{"name":"b"},{"name":`},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)

			// No EXPECT on the builder or executor: reaching them fails the test.
			h := NewCRUDHandler(Deps{
				Builder: mockgen.NewMockRequestQueryBuilder(ctrl), SQL: mockgen.NewMockSQLBuilder(ctrl),
				Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl),
				Perms:           permsFor(ctrl, []string{"name"}, []string{"name"}, true),
				MaxBatchRecords: 2,
			})
			rec := httptest.NewRecorder()
			h.BatchInsert(rec, crudRequestBody(http.MethodPost, "/prest-test/public/test", tc.body, testTableVars))

			require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
			require.JSONEq(t, `{"error":"batch exceeds the limit of 2 records"}`, rec.Body.String())
		})
	}

	t.Run("records at the cap still pass the allowlist", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`[{"name":"a"},{"name":"b"}]`))
		keys, err := bodyKeys(req, true, 2)
		require.NoError(t, err)
		require.Equal(t, []string{"name"}, keys)
	})

	t.Run("a single-record body is not capped", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"a"}`))
		keys, err := bodyKeys(req, false, 1)
		require.NoError(t, err)
		require.Equal(t, []string{"name"}, keys)
	})

	t.Run("bodyKeys returns the typed limit error", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`[{},{}]`))
		_, err := bodyKeys(req, true, 1)
		var limitErr *batchvalues.LimitError
		require.True(t, errors.As(err, &limitErr), "got %v", err)
	})
}

type countingBudget struct{ total int64 }

func (c *countingBudget) Charge(n int64) error {
	c.total += n
	return nil
}

func wideRecord(keys int) string {
	parts := make([]string, keys)
	for i := range parts {
		parts[i] = fmt.Sprintf(`"name%d":1`, i)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// The allowlist pre-reader decodes through the capped, charged decoder: more
// than 4096 key tokens in a record get 413 before the builder runs, and the
// pre-reader's copy of the body is charged to the request budget.
func TestBodyKeysKeyCap(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		description string
		body        string
		batch       bool
	}{
		{"single record with 4097 keys", wideRecord(batchvalues.MaxColumns + 1), false},
		{"batch record with 4097 keys", "[" + wideRecord(batchvalues.MaxColumns+1) + "]", true},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)

			// No EXPECT on the builder or executor: reaching them fails the test.
			h := NewCRUDHandler(Deps{
				Builder: mockgen.NewMockRequestQueryBuilder(ctrl), SQL: mockgen.NewMockSQLBuilder(ctrl),
				Executor: mockgen.NewMockQueryExecutor(ctrl), DB: mockDatabaseRegistry(ctrl),
				Perms: permsFor(ctrl, []string{"name0"}, []string{"name0"}, true),
			})
			req := crudRequestBody(http.MethodPost, "/prest-test/public/test", tc.body, testTableVars)
			rec := httptest.NewRecorder()
			if tc.batch {
				h.BatchInsert(rec, req)
			} else {
				h.Insert(rec, req)
			}

			require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
			require.JSONEq(t, fmt.Sprintf(`{"error":"record exceeds the limit of %d columns"}`, batchvalues.MaxColumns), rec.Body.String())
		})
	}

	t.Run("the pre-reader copy and decode are charged", func(t *testing.T) {
		t.Parallel()
		body := `{"name":"a","age":1}`
		budget := &countingBudget{}
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req = req.WithContext(requestbudget.With(req.Context(), budget))
		keys, err := bodyKeys(req, false, 2)
		require.NoError(t, err)
		require.Equal(t, []string{"age", "name"}, keys)
		require.GreaterOrEqual(t, budget.total, int64(len(body)+3*batchvalues.ValueCost))
	})

	t.Run("a refused charge stops the pre-reader", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"a"}`))
		req = req.WithContext(requestbudget.With(req.Context(), refusingBudget{}))
		_, err := bodyKeys(req, false, 2)
		require.ErrorIs(t, err, requestbudget.ErrExhausted)
	})
}

type refusingBudget struct{}

func (refusingBudget) Charge(int64) error { return requestbudget.ErrExhausted }

// lenBody is a request body that reports its unread length, like the body
// layer's filled body.
type lenBody struct{ *bytes.Reader }

func (lenBody) Close() error { return nil }

// allocOrderCharger records, for every charge, the amount and the bytes the
// process had allocated since start when the charge came. A positive refuseAt
// refuses every charge at or above it.
type allocOrderCharger struct {
	start    uint64
	refuseAt int64
	charges  []int64
	allocs   []int64
}

func newAllocOrderCharger(refuseAt int64) *allocOrderCharger {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return &allocOrderCharger{start: ms.TotalAlloc, refuseAt: refuseAt}
}

func (c *allocOrderCharger) Charge(n int64) error {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	c.charges = append(c.charges, n)
	c.allocs = append(c.allocs, int64(ms.TotalAlloc-c.start))
	if c.refuseAt > 0 && n >= c.refuseAt {
		return requestbudget.ErrExhausted
	}
	return nil
}

// TestBodyKeysReadCharged (C4, AC-12): bodyKeys charges its copy of the body
// before it allocates it, and a refused charge returns ErrExhausted having
// allocated nothing of the body's size. Not parallel: MemStats is
// process-wide.
func TestBodyKeysReadCharged(t *testing.T) {
	const size = 4 << 20
	body := []byte(`{"name":"a"` + strings.Repeat(" ", size-len(`{"name":"a"}`)) + `}`)

	t.Run("the copy is charged before it is made", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Body = lenBody{bytes.NewReader(body)}
		c := newAllocOrderCharger(0)
		req = req.WithContext(requestbudget.With(req.Context(), c))
		keys, err := bodyKeys(req, false, 2)
		require.NoError(t, err)
		require.Equal(t, []string{"name"}, keys)
		require.NotEmpty(t, c.charges)
		require.Equal(t, int64(size), c.charges[0], "the first charge is the copy, exactly")
		require.Less(t, c.allocs[0], int64(64<<10), "nothing of the body's size was allocated before it")
		replay, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.Equal(t, body, replay, "the body is replayed to the builder")
	})

	t.Run("a refused copy charge allocates nothing of the body's size", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Body = lenBody{bytes.NewReader(body)}
		c := newAllocOrderCharger(1 << 20)
		req = req.WithContext(requestbudget.With(req.Context(), c))
		_, err := bodyKeys(req, false, 2)
		require.ErrorIs(t, err, requestbudget.ErrExhausted)
		require.Equal(t, []int64{size}, c.charges)
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		require.Less(t, int64(ms.TotalAlloc-c.start), int64(64<<10))
	})
}

// transientRecorder is a request charger that keeps a transient mark: it
// records cumulative charges and transient marks apart.
type transientRecorder struct {
	recordingCharger
	marks []int64
}

func (c *transientRecorder) ChargeTransient(n int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.marks = append(c.marks, n)
	return nil
}

// Under a field allowlist the request charger is wrapped by the filter
// reserve. A send-sized transient charge passes through it to the request's
// transient mark: it is neither counted cumulatively nor topped up with the
// filter's over-reserve, and the reserve's own semantics are unchanged.
func TestFilterReserveForwardsTransient(t *testing.T) {
	t.Parallel()
	inner := &transientRecorder{}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req = req.WithContext(requestbudget.With(req.Context(), inner))
	ctx, res := reserveFilter(req.Context(), req, false)
	require.NotNil(t, res)

	require.NoError(t, requestbudget.ChargeTransient(requestbudget.From(ctx), 8<<20))
	require.NoError(t, requestbudget.ChargeTransient(requestbudget.From(ctx), 4<<20))
	calls, _, total := inner.snapshot()
	require.Empty(t, calls, "no cumulative charge")
	require.Zero(t, total)
	require.Equal(t, []int64{8 << 20, 4 << 20}, inner.marks)
	require.Zero(t, res.reserved, "a transient charge reserves nothing")

	require.NoError(t, res.Charge(10))
	require.Equal(t, filterChargeBound(10), res.reserved)

	plain := &recordingCharger{}
	req = req.WithContext(requestbudget.With(req.Context(), plain))
	ctx, _ = reserveFilter(req.Context(), req, false)
	require.NoError(t, requestbudget.ChargeTransient(requestbudget.From(ctx), 100))
	calls, _, _ = plain.snapshot()
	require.Equal(t, []int64{100}, calls, "a charger without a mark gets the cumulative fallback")
}

// stackRecorder is a request charger that keeps a stack mark: it records
// cumulative charges and stack marks apart, and can refuse stack marks.
// callsAtStack is the number of cumulative charges made before the first
// stack mark.
type stackRecorder struct {
	recordingCharger
	stack        []int64
	callsAtStack int
	refuse       error
}

func (c *stackRecorder) ChargeStack(n int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.stack) == 0 {
		c.callsAtStack = len(c.calls)
	}
	c.stack = append(c.stack, n)
	return c.refuse
}

func (c *stackRecorder) maxStack() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.stack) == 0 {
		return 0
	}
	return slices.Max(c.stack)
}

// nestedBody returns a JSON object whose "a" value is an array nested so the
// deepest container sits at the given level.
func nestedBody(levels int) string {
	return `{"a":` + strings.Repeat("[", levels-1) + strings.Repeat("]", levels-1) + `}`
}

// The allowlist pre-reader decodes the body with the request's stack charger
// (S113, C6): a 100-level body records a stack mark covering StackBound(100)
// and adds nothing to the cumulative charge for it; a refused stack mark stops
// the decode with the budget error. Under a field allowlist the filter reserve
// forwards stack charges unchanged. Time budget: well under 0.1 s.
func TestBodyKeysStackCharged(t *testing.T) {
	t.Parallel()
	body := nestedBody(100)

	run := func(t *testing.T, c requestbudget.Charger) ([]string, error) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		return bodyKeys(req.WithContext(requestbudget.With(req.Context(), c)), false, 10)
	}

	t.Run("a deep body charges its stack", func(t *testing.T) {
		t.Parallel()
		rec := &stackRecorder{}
		keys, err := run(t, rec)
		require.NoError(t, err)
		require.Equal(t, []string{"a"}, keys)
		require.NotEmpty(t, rec.stack)
		require.GreaterOrEqual(t, slices.Max(rec.stack), batchvalues.StackBound(100))
	})

	t.Run("a refused stack charge stops the decode", func(t *testing.T) {
		t.Parallel()
		rec := &stackRecorder{refuse: requestbudget.ErrExhausted}
		_, err := run(t, rec)
		require.ErrorIs(t, err, requestbudget.ErrExhausted)
		require.Len(t, rec.stack, 1, "nothing deeper is read after the refusal")
	})

	t.Run("a flat body charges no stack", func(t *testing.T) {
		t.Parallel()
		rec := &stackRecorder{}
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1,"b":[2]}`))
		_, err := bodyKeys(req.WithContext(requestbudget.With(req.Context(), rec)), false, 10)
		require.NoError(t, err)
		require.Empty(t, rec.stack)
	})

	t.Run("the filter reserve forwards stack charges", func(t *testing.T) {
		t.Parallel()
		inner := &stackRecorder{}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req = req.WithContext(requestbudget.With(req.Context(), inner))
		ctx, res := reserveFilter(req.Context(), req, false)
		require.NotNil(t, res)
		require.NoError(t, requestbudget.ChargeStack(requestbudget.From(ctx), 1<<20))
		calls, _, total := inner.snapshot()
		require.Empty(t, calls, "no cumulative charge")
		require.Zero(t, total)
		require.Equal(t, []int64{1 << 20}, inner.stack)
		require.Zero(t, res.reserved, "a stack charge reserves nothing")
	})
}

// A zero or negative cap in Deps falls back to the default record cap.
func TestNewCRUDHandlerDefaultRecordCap(t *testing.T) {
	t.Parallel()
	require.Equal(t, config.DefaultHTTPMaxBatchRecords, NewCRUDHandler(Deps{}).maxBatchRecords)
	require.Equal(t, config.DefaultHTTPMaxBatchRecords, NewCRUDHandler(Deps{MaxBatchRecords: -1}).maxBatchRecords)
	require.Equal(t, 7, NewCRUDHandler(Deps{MaxBatchRecords: 7}).maxBatchRecords)
}

func TestBodyKeys(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		description string
		body        string
		batch       bool
		keys        []string
		wantErr     bool
	}{
		{"object keys come back sorted", `{"b":1,"a":2}`, false, []string{"a", "b"}, false},
		{"batch keys are the union of every record", `[{"a":1},{"b":2,"a":3}]`, true, []string{"a", "b"}, false},
		// The builders decode only the first JSON value, so the gate must too:
		// a key in a trailing value never reaches SQL and must not be required.
		{"trailing value is ignored like the builders do", `{"a":1} {"role":2}`, false, []string{"a"}, false},
		{"duplicate keys collapse", `{"a":1,"a":2}`, false, []string{"a"}, false},
		{"keys are case-sensitive", `{"Name":1,"name":2}`, false, []string{"Name", "name"}, false},
		{"null body has no keys", `null`, false, nil, false},
		{"truncated object is an error", `{`, false, nil, true},
		{"empty body is an error", ``, false, nil, true},
		{"batch rejects an object body", `{"a":1}`, true, nil, true},
		{"object rejects an array body", `[{"a":1}]`, false, nil, true},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))

			keys, err := bodyKeys(req, tc.batch, config.DefaultHTTPMaxBatchRecords)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.keys, keys)

			// The builder decodes r.Body after the gate, so it must see the
			// exact bytes the client sent.
			rest, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, tc.body, string(rest))
		})
	}
}

func TestFilterColumns(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		description string
		body        string
		columns     []string
		want        string
		wantErr     error
		anyErr      bool
	}{
		{"object drops unreadable columns and keeps order",
			`{"id":1,"role":"admin","name":"x"}`, []string{"name", "id"}, `{"id":1,"name":"x"}`, nil, false},
		{"array filters every row",
			`[{"id":1,"role":"a"},{"id":2,"role":"b"}]`, []string{"id"}, `[{"id":1},{"id":2}]`, nil, false},
		{"no readable column leaves an empty object",
			`{"id":1,"role":"admin"}`, nil, `{}`, nil, false},
		{"no readable column leaves empty rows",
			`[{"id":1},{"id":2}]`, nil, `[{},{}]`, nil, false},
		{"empty array stays empty", `[]`, []string{"id"}, `[]`, nil, false},
		{"null passes through", `null`, []string{"id"}, `null`, nil, false},
		{"empty body passes through", ``, []string{"id"}, ``, nil, false},
		{"whitespace body passes through", " \n", []string{"id"}, " \n", nil, false},
		// Values are copied byte for byte, never re-encoded through float64.
		{"large integers keep every digit",
			`{"id":12345678901234567890,"role":1}`, []string{"id"}, `{"id":12345678901234567890}`, nil, false},
		{"nested JSON values are kept verbatim",
			`{"name":{"x":[1, 2]},"role":"a"}`, []string{"name"}, `{"name":{"x":[1, 2]}}`, nil, false},
		{"keys needing escapes round-trip",
			`{"a\"b":1,"role":2}`, []string{`a"b`}, `{"a\"b":1}`, nil, false},
		{"top-level number is rejected", `1`, []string{"id"}, "", errUnexpectedResponseShape, false},
		{"top-level string is rejected", `"x"`, []string{"id"}, "", errUnexpectedResponseShape, false},
		{"array of scalars is rejected", `[1]`, []string{"id"}, "", errUnexpectedResponseShape, false},
		{"trailing data is rejected", `{} {}`, []string{"id"}, "", nil, true},
		{"invalid JSON is rejected", `{"id":`, []string{"id"}, "", nil, true},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()

			got, err := filterColumns([]byte(tc.body), tc.columns)
			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
				return
			case tc.anyErr:
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, string(got))
			if strings.TrimSpace(tc.want) != "" {
				require.True(t, json.Valid(got), "filtered body is not valid JSON: %s", got)
			}
		})
	}
}

// filterShape builds a write answer of at least size bytes and names the
// columns the filter keeps.
type filterShape struct {
	name string
	keep []string
	body func(size int) []byte
}

// repeatRows joins copies of row into a JSON array of at least size bytes.
func repeatRows(row string, size int) []byte {
	var b bytes.Buffer
	b.WriteByte('[')
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(row)
	}
	b.WriteByte(']')
	return b.Bytes()
}

func filterShapes() []filterShape {
	return []filterShape{
		{"one row, huge kept value", []string{"id", "name"}, func(size int) []byte {
			return []byte(`[{"id":1,"name":"` + strings.Repeat("x", size) + `","role":"a"}]`)
		}},
		{"one row, huge dropped value", []string{"id", "name"}, func(size int) []byte {
			return []byte(`[{"id":1,"name":"a","role":"` + strings.Repeat("x", size) + `"}]`)
		}},
		{"many small rows", []string{"id", "name"}, func(size int) []byte {
			return repeatRows(`{"id":1,"name":"x","role":"a"}`, size)
		}},
		// Escaped keys are unescaped by the decoder and re-escaped by the
		// filter; "<" comes back longer (<) than it went in.
		{"escaped keys", []string{`a"b`, "<k>", "é\n"}, func(size int) []byte {
			return repeatRows(`{"a\"b":1,"<k>":"A","é\n":2,"r\\o":3}`, size)
		}},
		{"nested JSON values", []string{"name"}, func(size int) []byte {
			return repeatRows(`{"id":1,"name":{"x":[1,2,{"y":"z"}],"w":null},"role":[{"a":[true]}]}`, size)
		}},
		{"one row, many dropped members", []string{"id"}, func(size int) []byte {
			var b bytes.Buffer
			b.WriteString(`[{"id":1`)
			for i := 0; b.Len() < size; i++ {
				fmt.Fprintf(&b, `,"c%d":%d`, i, i)
			}
			b.WriteString(`}]`)
			return b.Bytes()
		}},
	}
}

// filterSweepGrid is 4 sizes x 3 shapes by default (the worst measured
// shapes); PREST_CHARGE_SWEEP=1 checks every power of two from 2^8 to 2^22 on
// every shape.
func filterSweepGrid() ([]int, []filterShape) {
	shapes := filterShapes()
	if os.Getenv("PREST_CHARGE_SWEEP") == "1" {
		var sizes []int
		for k := 8; k <= 22; k++ {
			sizes = append(sizes, 1<<k)
		}
		return sizes, shapes
	}
	return []int{1 << 8, 1 << 12, 1 << 17, 1 << 22}, []filterShape{shapes[0], shapes[2], shapes[3]}
}

// S101: the filter's copy of a write answer is covered by the reserve taken
// inside the write, by a bound in len(body); writeFiltered itself never
// charges or refuses, because the write has committed (S102 on a shortfall).
func TestFilterColumnsCharged(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	const (
		answer   = `[{"id":1,"name":"x","role":"admin"},{"id":2,"name":"y","role":"root"}]`
		filtered = `[{"name":"x"},{"name":"y"}]`
	)
	columns := []string{"name"}
	bound := filterChargeBound(int64(len(answer)))

	t.Run("(a) a covering reserve filters with no further charge", func(t *testing.T) {
		rc := &recordingCharger{}
		res := &filterReserve{inner: rc, reserved: bound}
		rec := httptest.NewRecorder()
		writeFiltered(rec, http.StatusCreated, []byte(answer), columns, false, res)

		require.Equal(t, http.StatusCreated, rec.Code)
		require.Equal(t, filtered, rec.Body.String())
		calls, _, _ := rc.snapshot()
		require.Empty(t, calls)
	})

	// The shortfall path (S102): the write committed, so it is filtered as
	// today and never refused, whatever the request budget says.
	for _, tc := range []struct {
		description string
		res         *filterReserve
	}{
		{"(b) no reserve", nil},
		{"(b) a reserve short of the bound", &filterReserve{inner: refusingBudget{}, reserved: bound - 1}},
		{"(b) an empty reserve", &filterReserve{inner: refusingBudget{}}},
	} {
		t.Run(tc.description, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeFiltered(rec, http.StatusOK, []byte(answer), columns, false, tc.res)

			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, filtered, rec.Body.String())
		})
	}

	t.Run("(b) the existing 500 for an unfilterable answer stays", func(t *testing.T) {
		rec := httptest.NewRecorder()
		writeFiltered(rec, http.StatusOK, []byte(`1`), columns, false, &filterReserve{inner: refusingBudget{}, reserved: bound})

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		require.JSONEq(t, `{"error":"could not filter response columns"}`, rec.Body.String())
	})

	t.Run("(b) no filtering passes the answer through", func(t *testing.T) {
		rec := httptest.NewRecorder()
		writeFiltered(rec, http.StatusOK, []byte(answer), nil, true, nil)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, answer, rec.Body.String())
	})

	// Kept members are copied from the answer byte for byte, keys included;
	// whitespace between members is dropped and malformed members still fail.
	t.Run("(e) members are copied verbatim", func(t *testing.T) {
		for _, tc := range []struct {
			body, want string
			keep       []string
		}{
			{`{ "id" : 1 , "role":"a" , "name" : "x" }`, `{"id":1,"name":"x"}`, []string{"id", "name"}},
			{"[ {\"id\":1} ,\n\t{ \"id\" : 2 } ]", `[{"id":1},{"id":2}]`, []string{"id"}},
			{`{"name": {"x" : [1 , 2]} , "role":[{"a":[true]}]}`, `{"name":{"x" : [1 , 2]}}`, []string{"name"}},
			{`{"id":-1.5e3,"b":true,"c":null,"s":"a\"b\\"}`, `{"id":-1.5e3,"b":true,"c":null,"s":"a\"b\\"}`, []string{"id", "b", "c", "s"}},
			// Keys keep the answer's own spelling: the filter no longer re-escapes them.
			{`{"<k>":1,"r":2}`, `{"<k>":1}`, []string{"<k>"}},
			{`{"` + string('\\') + "u0069" + `d":1,"r":2}`, `{"` + string('\\') + "u0069" + `d":1}`, []string{"id"}},
			{`{"r":[1,{"x":2}],"id":3}`, `{"id":3}`, []string{"id"}},
			{`{"r":"a\"}],[{\\","id":3}`, `{"id":3}`, []string{"id"}},
			{`[{"id":1,"r":{"s":"}"}},{"id":2}]`, `[{"id":1},{"id":2}]`, []string{"id"}},
		} {
			got, err := filterColumns([]byte(tc.body), tc.keep)
			require.NoError(t, err, tc.body)
			require.Equal(t, tc.want, string(got), tc.body)
			require.True(t, json.Valid(got))
		}
		for _, bad := range []string{`{"id":}`, `{"id":1,}`, `{"id" 1}`, `{"id":[1}`, `[{"id":1},]`} {
			_, err := filterColumns([]byte(bad), []string{"id"})
			require.Error(t, err, bad)
		}
	})

	// The reserve is taken once per answer: it tracks the largest single
	// charge (the adapters' final answer buffer), topping up only when a
	// larger one comes, so row charges add nothing on top of it.
	t.Run("the reserve is taken once, for the largest charge", func(t *testing.T) {
		b10, b20, b30 := filterChargeBound(10), filterChargeBound(20), filterChargeBound(30)
		rc := &recordingCharger{limit: 10 + b10 + 5 + 20 + (b20 - b10) + 3}
		res := &filterReserve{inner: rc}

		require.NoError(t, res.Charge(10))
		require.Equal(t, b10, res.reserved)
		require.NoError(t, res.Charge(0))
		require.NoError(t, res.Charge(5))
		require.Equal(t, b10, res.reserved, "a smaller charge reserves nothing more")
		require.NoError(t, res.Charge(20))
		require.Equal(t, b20, res.reserved, "a larger charge tops the reserve up to its own bound")
		require.NoError(t, res.Charge(3))
		require.ErrorIs(t, res.Charge(30), requestbudget.ErrExhausted)
		require.Equal(t, b20, res.reserved, "a refused charge reserves nothing")
		require.Equal(t, int64(20), res.largest)

		calls, _, _ := rc.snapshot()
		require.Equal(t, []int64{10 + b10, 0, 5, 20 + b20 - b10, 3, 30 + b30 - b20}, calls)
	})

	// A postgres-shaped answer: one charge per row, list growth, then the
	// final buffer. Only the final buffer's bound is reserved.
	t.Run("row charges are not multiplied", func(t *testing.T) {
		rc := &recordingCharger{}
		res := &filterReserve{inner: rc}
		const rows, row = 10000, 100
		var adapter int64
		for i := 0; i < rows; i++ {
			require.NoError(t, res.Charge(row+row/4+16))
			adapter += row + row/4 + 16
		}
		require.NoError(t, res.Charge(rows*row))
		adapter += rows * row
		_, _, total := rc.snapshot()
		require.Equal(t, adapter+filterChargeBound(rows*row), total)
		require.True(t, res.covers(rows*row))
		require.False(t, res.covers(rows*row+1))
	})

	t.Run("the bound is ceil(5n/4) plus the slack, saturating", func(t *testing.T) {
		require.Equal(t, filterChargeSlack, filterChargeBound(0), "an empty answer still covers the fixed cost")
		require.Equal(t, filterChargeSlack, filterChargeBound(-1))
		for n, want := range []int64{0, 2, 3, 4, 5, 7, 8, 9, 10} {
			if n > 0 {
				require.Equal(t, want+filterChargeSlack, filterChargeBound(int64(n)), "n=%d", n)
			}
		}
		prev := filterChargeBound(0)
		for n := int64(1); n < 5000; n++ {
			b := filterChargeBound(n)
			require.GreaterOrEqual(t, b, prev, "monotone at %d", n)
			require.GreaterOrEqual(t, (b-filterChargeSlack)*4, 5*n, "at least 5n/4 at %d", n)
			prev = b
		}
		require.Equal(t, int64(math.MaxInt64), filterChargeBound(math.MaxInt64))

		rc := &recordingCharger{}
		res := &filterReserve{inner: rc}
		require.NoError(t, res.Charge(math.MaxInt64/2))
		calls, _, _ := rc.snapshot()
		require.Equal(t, []int64{math.MaxInt64}, calls)
	})

	// (c) The output buffer is sized once and kept members are copied from the
	// input, so keeping every member costs no more allocations than dropping
	// every member, however many members there are.
	t.Run("(c) the output is sized once", func(t *testing.T) {
		sweepGCOff(t)
		extra := func(members int) float64 {
			parts := make([]string, members)
			keys := make([]string, members)
			for i := range parts {
				keys[i] = fmt.Sprintf("k%d", i)
				parts[i] = fmt.Sprintf(`"k%d":"%s"`, i, strings.Repeat("v", 1024))
			}
			body := []byte("{" + strings.Join(parts, ",") + "}")
			run := func(keep []string) float64 {
				return testing.AllocsPerRun(25, func() {
					if _, err := filterColumns(body, keep); err != nil {
						t.Fatal(err)
					}
				})
			}
			return run(keys) - run(nil)
		}
		small, large := extra(4), extra(128)
		require.LessOrEqual(t, small, 2.0, "keeping 4 members allocates %v more than dropping them", small)
		require.LessOrEqual(t, large, 2.0, "keeping 128 members allocates %v more than dropping them", large)
	})

	// (d) At every cold point, the bound in len(body) covers everything
	// filterColumns allocates.
	t.Run("(d) the bound covers the filter's allocations", func(t *testing.T) {
		sweepGCOff(t)
		sizes, shapes := filterSweepGrid()
		for _, shape := range shapes {
			for _, size := range sizes {
				body := shape.body(size)
				var err error
				delta := coldAllocs(func() { _, err = filterColumns(body, shape.keep) })
				require.NoError(t, err)
				b := filterChargeBound(int64(len(body)))
				t.Logf("%-28s len=%-8d alloc=%-9d bound=%-9d ratio=%.2f", shape.name, len(body), delta, b, float64(delta)/float64(len(body)))
				require.LessOrEqual(t, delta, b, "%s at len %d", shape.name, len(body))
			}
		}
	})
}

// The filter decides on each key as encoding/json decodes it: escapes,
// surrogate pairs, lone surrogates and invalid UTF-8 (both U+FFFD).
func TestFilterKeyDecodingMatchesJSON(t *testing.T) {
	t.Parallel()
	// esc spells JSON \u escapes at run time, one per 4-digit hex argument.
	esc := func(hexes ...string) string {
		var b strings.Builder
		for _, h := range hexes {
			b.WriteByte('\\')
			b.WriteString("u" + h)
		}
		return b.String()
	}
	q := func(s string) string { return `"` + s + `"` }
	keys := []string{
		q("plain"), q(""), q(`a\"b`), q(`\\`), q(`\/`), q(`\b\f\n\r\t`), q(esc("00e9")), q(esc("00E9") + "x"),
		q(esc("D83D", "DE00")), q(esc("d83d", "de00")), q(esc("d83d")), q(esc("d83d") + "x"), q(esc("d83d", "0041")),
		q(esc("de00", "d83d")), q(esc("d83d", "d83d", "de00")), q(esc("2028")), q(esc("0000")), q(esc("FFFD")),
		"\"\xff\"", "\"a\xc3\"", "\"\xed\xa0\x80\"", q("é<>&"),
	}
	// The same keys spelled with literal characters, and lone surrogates.
	literalKeys := []string{`"é"`, `"éx"`,
		`"😀"`, `"\ud83d"`, `"\ud83dx"`, `"\ud83dA"`, `"\ude00\ud83d"`, `"\ud83d😀"`,
		"\"\xff\"", "\"a\xc3\"", "\"\xed\xa0\x80\"", `"é<>&"`, `" "`, `"\u0000"`,
	}
	fragments := []string{"a", "Z", "é", "😀", "<", `\"`, `\\`, `\/`, `\n`, `\t`, `é`, `é`,
		`\ud83d`, `\ude00`, `😀`, `A`, "\xff", "\xe2\x80", "\xc3", " "}
	keys = append(keys, literalKeys...)
	fragments = append(fragments, esc("00e9"), esc("00E9"), esc("D83D", "DE00"), esc("0041"), esc("2028"))
	rng := rand.New(rand.NewPCG(1, 2))
	for range 3000 {
		var b strings.Builder
		for range rng.IntN(6) + 1 {
			b.WriteString(fragments[rng.IntN(len(fragments))])
		}
		keys = append(keys, `"`+b.String()+`"`)
	}
	require.Equal(t, rune(0xABCD), hex4([]byte("ABCD")))
	require.Equal(t, rune(0xabcd), hex4([]byte("abcd")))
	require.Equal(t, rune(0x0129), hex4([]byte("0129")))
	require.Equal(t, "é", string(appendUnquoted(nil, []byte(esc("00E9")))))
	var scratch []byte
	for _, raw := range keys {
		var want string
		require.NoError(t, json.Unmarshal([]byte(raw), &want), raw)
		require.Equal(t, want, string(appendUnquoted(nil, []byte(raw[1:len(raw)-1]))), "%q", raw)
		require.True(t, keyListed([]byte(raw), []string{"other", want}, &scratch), "%q", raw)
		require.False(t, keyListed([]byte(raw), []string{want + "x"}, &scratch), "%q", raw)
	}
}

// Differential check against encoding/json: for generated answers (compact and
// indented, with escaped keys and nested values), the filtered answer holds
// exactly the listed members of each row, is valid JSON, and is never longer
// than the answer.
func TestFilterColumnsMatchesReference(t *testing.T) {
	t.Parallel()
	keyPool := []string{"id", "name", "role", "<k>", `a"b`, "é", " ", "data", "x y"}
	rng := rand.New(rand.NewPCG(3, 4))
	var value func(depth int) any
	value = func(depth int) any {
		switch rng.IntN(7) {
		case 0:
			return rng.Float64() * 1e6
		case 1:
			return rng.IntN(2) == 0
		case 2:
			return nil
		case 3:
			if depth < 3 {
				return []any{value(depth + 1), value(depth + 1)}
			}
		case 4:
			if depth < 3 {
				return map[string]any{keyPool[rng.IntN(len(keyPool))]: value(depth + 1)}
			}
		}
		return strings.Repeat(`a"\<é`, rng.IntN(4))
	}
	for range 500 {
		rows := make([]map[string]any, rng.IntN(4))
		for i := range rows {
			rows[i] = map[string]any{}
			for range rng.IntN(len(keyPool)) {
				rows[i][keyPool[rng.IntN(len(keyPool))]] = value(0)
			}
		}
		var keep []string
		for _, k := range keyPool {
			if rng.IntN(2) == 0 {
				keep = append(keep, k)
			}
		}
		compact, err := json.Marshal(rows)
		require.NoError(t, err)
		var indented bytes.Buffer
		require.NoError(t, json.Indent(&indented, compact, " ", "\t "))
		for _, body := range [][]byte{compact, indented.Bytes()} {
			got, err := filterColumns(body, keep)
			require.NoError(t, err, "%s", body)
			require.True(t, json.Valid(got), "%s", got)
			require.LessOrEqual(t, len(got), len(body))

			var want, have []map[string]any
			require.NoError(t, json.Unmarshal(body, &want))
			for _, row := range want {
				for k := range row {
					if !containsString(keep, k) {
						delete(row, k)
					}
				}
			}
			require.NoError(t, json.Unmarshal(got, &have))
			require.Equal(t, want, have, "%s", body)
		}
	}
}
