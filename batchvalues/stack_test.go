package batchvalues

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
)

// measureChildEnv lists, comma separated, the measuring tests a child process
// of this test binary runs.
const measureChildEnv = "PREST_BATCHVALUES_MEASURE"

// measureGroups are the tests that read process-wide memory or stack
// statistics, one child process per group. In its child a test runs alone
// (the group's tests run one after the other), with its code and assertions
// unchanged. TestMain starts every child before any test runs, so they
// measure while the package's other tests run; the parent's copy of each test
// only waits for its child and fails when it fails. A child writes its output
// to a file, and the parent only waits for its exit, so the parent's own
// tests see no allocation or goroutine from the children.
var measureGroups = [][]string{
	{"TestEncodeJSONCharges"},
	{"TestNestingStackCharged"},
	{"TestDecodeChargeCoversLiveHeap", "TestEncodeStackCharged", "TestEncodeFallbackCharged"},
	{"TestDecoderBufferChargedProperty", "TestDecoderBufferCharged"},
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
// other. It forwards the coverage directory, so the child's counters count
// towards the package, and the timeout.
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

// goroutineStartStack is the stack a new goroutine starts with.
const goroutineStartStack = 8 << 10

// stackSampleDepths are the nesting depths every stack test samples.
var stackSampleDepths = []int{StackFreeLevels + 1, 64, 256, 1024, 4096, MaxDepth}

// measureStack runs fn on a fresh goroutine with the collector off and returns
// the stack that goroutine holds once fn has returned: its starting stack plus
// the growth runtime.MemStats.StackInuse records while fn runs. With the
// collector off nothing shrinks a stack, and a stack outgrown during fn is
// freed at once, so the delta is the size the deepest point of fn needed.
// Anything else that grows a stack meanwhile only adds to the reading, so the
// tests that compare it with a bound err on the strict side. Callers never run
// in parallel with other tests.
func measureStack(t testing.TB, fn func()) int64 {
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
	return max(<-done, 0) + goroutineStartStack
}

// nestShape builds a JSON body nested depth levels.
type nestShape struct {
	name string
	body func(depth int) []byte
}

func nestArrays(depth int) []byte {
	return []byte(strings.Repeat("[", depth) + strings.Repeat("]", depth))
}

func nestObjects(depth int) []byte {
	return []byte(strings.Repeat(`{"a":`, depth-1) + "{}" + strings.Repeat("}", depth-1))
}

// nestMixed alternates objects and arrays, a string and a number at the
// innermost level.
func nestMixed(depth int) []byte {
	var open, close strings.Builder
	for i := 0; i < depth; i++ {
		if i%2 == 0 {
			open.WriteString(`{"k":`)
		} else {
			open.WriteString(`[1,`)
		}
	}
	for i := depth - 1; i >= 0; i-- {
		if i%2 == 0 {
			close.WriteString(`}`)
		} else {
			close.WriteString(`]`)
		}
	}
	return []byte(open.String() + `"s"` + close.String())
}

func nestShapes() []nestShape {
	return []nestShape{{"arrays", nestArrays}, {"objects", nestObjects}, {"mixed", nestMixed}}
}

// openings returns the offset of every opening bracket of body, in order: the
// k-th entry (from 0) opens level k+1. The bodies here have no brackets inside
// strings.
func openings(body []byte) []int64 {
	var out []int64
	for i, c := range body {
		if c == '{' || c == '[' {
			out = append(out, int64(i))
		}
	}
	return out
}

// stackReader is one recursive reader of a body value.
type stackReader struct {
	name string
	read func(t testing.TB, body []byte)
}

func decodedValue(t testing.TB, body []byte) any {
	t.Helper()
	v, err := DecodeValue(NewChargedDecoder(bytes.NewReader(body), nil), DecodeOptions{})
	require.NoError(t, err)
	return v
}

func stackReaders() []stackReader {
	return []stackReader{
		{"walker build", func(t testing.TB, body []byte) {
			_, err := DecodeValue(NewChargedDecoder(bytes.NewReader(body), nil), DecodeOptions{})
			require.NoError(t, err)
		}},
		{"walker charge-only", func(t testing.TB, body []byte) {
			require.NoError(t, ChargeJSONMetered(body, nil, nil, nil))
		}},
		{"stdlib decode into any", func(t testing.TB, body []byte) {
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.UseNumber()
			var v any
			require.NoError(t, dec.Decode(&v))
		}},
	}
}

// encodeReader measures EncodeJSON on the value decoded from the body; the
// decode runs before the measurement starts.
func measureEncode(t testing.TB, body []byte) int64 {
	t.Helper()
	v := decodedValue(t, body)
	var err error
	got := measureStack(t, func() { _, err = EncodeJSON(v, func(int64) error { return nil }) })
	require.NoError(t, err)
	return got
}

// TestStackSweep (PREST_STACK_SWEEP=1 only) measures every reader at depths
// from 64 to MaxDepth in steps of 1/64 of the depth and logs, per reader and shape,
// the bytes per level at the last depth before each stack doubling: there the
// used stack is at most the allocated size, so size/depth bounds the bytes per
// level from above. StackPerLevel is the largest of these over the readers,
// in each build, with 25% headroom.
func TestStackSweep(t *testing.T) {
	if os.Getenv("PREST_STACK_SWEEP") != "1" {
		t.Skip("set PREST_STACK_SWEEP=1 to measure the stack per level")
	}
	readers := stackReaders()
	readers = append(readers, stackReader{"EncodeJSON", nil})
	worst := 0.0
	for _, r := range readers {
		for _, s := range nestShapes() {
			var prev int64
			prevDepth := 0
			perLevel := 0.0
			for d := 64; d <= MaxDepth; d += max(4, d/64) {
				body := s.body(d)
				var got int64
				if r.read == nil {
					got = measureEncode(t, body)
				} else {
					got = measureStack(t, func() { r.read(t, body) })
				}
				if prev > 0 && got > prev+prev/2 && prev-goroutineStartStack >= 64<<10 {
					perLevel = max(perLevel, float64(prev-goroutineStartStack)/float64(prevDepth))
				}
				prev, prevDepth = got, d
			}
			t.Logf("%-24s %-8s bytes per level %.1f (last %d at depth %d)", r.name, s.name, perLevel, prev, prevDepth)
			worst = max(worst, perLevel)
		}
	}
	t.Logf("worst bytes per level %.1f; with 25%% headroom %.0f", worst, 1.25*worst)
}

func stackRatio(measured, bound int64) string {
	return fmt.Sprintf("%.3f", 1.5*float64(measured)/float64(bound))
}

// expectedStackLevels is the walker's charge schedule for a body nested depth
// levels: entering level L+1 past the charged L charges up to
// min(2L, MaxDepth), starting from the free levels.
func expectedStackLevels(depth int) []int {
	var out []int
	for l := StackFreeLevels; l < depth; {
		l = min(2*l, MaxDepth)
		out = append(out, l)
	}
	return out
}

// stackRecorder records every stack charge with the decoder's input offset
// at that moment, and refuses the charge numbered refuseAt (from 1; 0 never).
type stackRecorder struct {
	dec      *json.Decoder
	charges  []int64
	offsets  []int64
	refuseAt int
}

func (r *stackRecorder) charge(n int64) error {
	r.charges = append(r.charges, n)
	if r.dec != nil {
		r.offsets = append(r.offsets, r.dec.InputOffset())
	}
	if r.refuseAt > 0 && len(r.charges) >= r.refuseAt {
		return errStackRefused
	}
	return nil
}

func (r *stackRecorder) mark() int64 {
	var m int64
	for _, c := range r.charges {
		m = max(m, c)
	}
	return m
}

var errStackRefused = fmt.Errorf("stack refused: %w", requestbudget.ErrExhausted)

// requireChargesPrecede checks the recorded schedule against the expected one
// and, with offsets, that each charge came after the walker entered the level
// past the charged ones and before it read the level below that.
func requireChargesPrecede(t testing.TB, body []byte, r *stackRecorder, depth int) {
	t.Helper()
	levels := expectedStackLevels(depth)
	want := make([]int64, len(levels))
	for i, l := range levels {
		want[i] = StackBound(l)
	}
	if len(want) == 0 {
		require.Empty(t, r.charges, "no stack charge at depth %d", depth)
	} else {
		require.Equal(t, want, r.charges, "stack charges at depth %d", depth)
	}
	if r.dec == nil {
		return
	}
	opens := openings(body)
	prev := StackFreeLevels
	for i, l := range levels {
		entered := opens[prev]
		require.Greater(t, r.offsets[i], entered, "charge %d before level %d was entered", i, prev+1)
		if prev+1 < len(opens) {
			require.LessOrEqual(t, r.offsets[i], opens[prev+1], "charge %d after level %d was read", i, prev+2)
		}
		prev = l
	}
}

// poisonBelow returns body with the byte after the opening bracket of level
// level+1 replaced by an invalid one, so a walker that reads below that level
// before its charge is refused fails with a syntax error instead.
func poisonBelow(body []byte, level int) []byte {
	out := bytes.Clone(body)
	out[openings(body)[level]+1] = '?'
	return out
}

// randomNest is a body nested depth levels whose every level is an object or
// an array at random, with a scalar inside.
func randomNest(rng *rand.Rand, depth int) []byte {
	var open, close strings.Builder
	kinds := make([]bool, depth)
	for i := range kinds {
		kinds[i] = rng.IntN(2) == 0
		if kinds[i] {
			open.WriteString(`{"k":`)
		} else {
			open.WriteString(`[`)
		}
	}
	for i := depth - 1; i >= 0; i-- {
		if kinds[i] {
			close.WriteString(`}`)
		} else {
			close.WriteString(`]`)
		}
	}
	return []byte(open.String() + "1" + close.String())
}

// logDepth draws a depth from 1 to MaxDepth, uniform in its logarithm.
func logDepth(rng *rand.Rand) int {
	return min(int(math.Exp(rng.Float64()*math.Log(MaxDepth)))+1, MaxDepth)
}
