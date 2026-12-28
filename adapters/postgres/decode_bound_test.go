package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
)

// measureChildEnv holds, in a child process of this test binary, the test and
// the group of its cases the child runs, as "<test>|<case>+<case>...".
const measureChildEnv = "PREST_POSTGRES_MEASURE"

// measuringTests read process-wide MemStats, so their cases run in child
// processes of this same test binary, one group of cases per child, alone in
// its process (the group's cases one after the other) and with their code and
// assertions unchanged. The groups take about the same time. TestMain starts
// every child before any test runs, so they measure while the package's other
// tests run; the parent's copy of each test only waits for its children and
// fails when one fails. A child writes its output to a file, and the parent
// only waits for its exit, so the parent's own tests see no allocation or
// goroutine from the children.
var measuringTests = map[string][]string{
	"TestSingleRecordDecodeBound": {
		"arrays of 1",
		"arrays of one-key objects+one big string+" + boundKeysGroup,
		"arrays of nested arrays+arrays of {}",
		"arrays of strings",
	},
	"TestSliceReencodeCharged": {
		"nested maps of json.Number",
		sliceGroupProperty + "+one large string+1e5 small strings+" + sliceGroupRefused,
	},
	"TestCreatePlaceholdersLinear": {""},
}

// measuringOrder is the order TestMain starts the children in.
var measuringOrder = []string{"TestSingleRecordDecodeBound", "TestSliceReencodeCharged", "TestCreatePlaceholdersLinear"}

const (
	boundKeysGroup     = "4097 keys"
	sliceGroupProperty = "property"
	sliceGroupRefused  = "refused charge"
)

// measureRun is one child process: done closes once it has exited, with its
// exit error; its output is in the file at path.
type measureRun struct {
	done chan struct{}
	path string
	err  error
}

// measureEarly holds the children TestMain started, keyed by "<test>|<group>",
// and all of them in started. Each key is taken once; a later -count
// iteration starts its own child.
var measureEarly = struct {
	sync.Mutex
	runs    map[string]*measureRun
	started []*measureRun
}{runs: map[string]*measureRun{}}

// startMeasureChild runs one group of a test's cases alone in a child
// process, forwarding the coverage directory and the timeout.
func startMeasureChild(key string) *measureRun {
	run := &measureRun{done: make(chan struct{})}
	name, _, _ := strings.Cut(key, "|")
	args := []string{"-test.run=^" + name + "$", "-test.count=1", "-test.v"}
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
	cmd.Env = append(os.Environ(), measureChildEnv+"="+key)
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
		for _, name := range measuringOrder {
			if !testSelected(name) {
				continue
			}
			for _, group := range measuringTests[name] {
				run := startMeasureChild(name + "|" + group)
				measureEarly.runs[name+"|"+group] = run
				measureEarly.started = append(measureEarly.started, run)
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

// measuredAlone returns the cases to run and true in a child process of the
// calling test. In the parent it waits, in parallel with the package's other
// tests, for one child per group, requires each to have passed, and returns
// false.
func measuredAlone(t *testing.T) ([]string, bool) {
	t.Helper()
	if name, group, ok := strings.Cut(os.Getenv(measureChildEnv), "|"); ok && name == t.Name() {
		return strings.Split(group, "+"), true
	}
	t.Parallel()
	groups := measuringTests[t.Name()]
	runs := make([]*measureRun, len(groups))
	for i, group := range groups {
		key := t.Name() + "|" + group
		measureEarly.Lock()
		runs[i] = measureEarly.runs[key]
		delete(measureEarly.runs, key)
		measureEarly.Unlock()
		if runs[i] == nil {
			run := startMeasureChild(key)
			runs[i] = run
			t.Cleanup(func() { _ = os.Remove(run.path) })
		}
	}
	for i, group := range groups {
		run := runs[i]
		<-run.done
		out, readErr := os.ReadFile(run.path)
		t.Logf("measurement process for %q:\n%s", group, bytes.ReplaceAll(out, []byte("coverage: "), []byte("child coverage, ")))
		require.NoError(t, readErr)
		require.NoError(t, run.err, "the measurement process for %q failed", group)
		require.Contains(t, string(out), "--- PASS: "+t.Name()+" ", "the measurement for %q ran and passed", group)
	}
	return nil, false
}

const (
	decodeBoundKeys      = batchvalues.MaxColumns
	decodeBoundAllocX    = 100
	decodeBoundLinearX   = 2.5
	decodeBoundRefuseMax = 2 << 20
)

type countingCharger struct{ total int64 }

func (c *countingCharger) Charge(n int64) error {
	c.total += n
	return nil
}

// boundShapes returns body builders of about size bytes: 4096 keys whose
// values are arrays of 1, arrays of {}, arrays of short strings, and one key
// holding one big string. These are the densest values per body byte.
func boundShapes() map[string]func(size int) []byte {
	arrays := func(elem string) func(size int) []byte {
		return func(size int) []byte {
			perKey := size/decodeBoundKeys/(len(elem)+1) + 1
			list := "[" + strings.TrimSuffix(strings.Repeat(elem+",", perKey), ",") + "]"
			var b bytes.Buffer
			b.WriteByte('{')
			for i := 0; i < decodeBoundKeys; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `"k%d":%s`, i, list)
			}
			b.WriteByte('}')
			return b.Bytes()
		}
	}
	return map[string]func(size int) []byte{
		"arrays of 1":               arrays(`1`),
		"arrays of {}":              arrays(`{}`),
		"arrays of strings":         arrays(`"a"`),
		"arrays of one-key objects": arrays(`{"":0}`),
		"arrays of nested arrays":   arrays(`[[1]]`),
		"one big string": func(size int) []byte {
			return []byte(`{"k":"` + strings.Repeat("x", size) + `"}`)
		},
	}
}

func chargedRequest(method string, body []byte, c requestbudget.Charger) *http.Request {
	req, _ := http.NewRequest(method, "/", bytes.NewReader(body))
	return req.WithContext(requestbudget.With(context.Background(), c))
}

type allocation struct {
	total uint64
	live  int64
}

// measure runs fn and reports its total allocation and the heap it leaves
// live while hold keeps its result reachable. Not parallel: MemStats is
// process-wide.
func measure(fn func() interface{}) (allocation, interface{}) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	result := fn()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(result)
	return allocation{
		total: after.TotalAlloc - before.TotalAlloc,
		live:  int64(after.HeapAlloc) - int64(before.HeapAlloc),
	}, result
}

func keyTokens(n int, key func(int) string) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%q:1`, key(i))
	}
	b.WriteByte('}')
	return b.Bytes()
}

// The hard-coded child-process groups name every bound shape, the key caps,
// every sweep shape, the property and the refused charge exactly once, so a
// case added later fails here instead of being skipped by every child; and
// TestMain starts every measuring test.
func TestMeasuringGroupsCoverEveryCase(t *testing.T) {
	t.Parallel()
	want := map[string]map[string]int{
		"TestSingleRecordDecodeBound":  {boundKeysGroup: 1},
		"TestSliceReencodeCharged":     {sliceGroupProperty: 1, sliceGroupRefused: 1},
		"TestCreatePlaceholdersLinear": {"": 1},
	}
	for name := range boundShapes() {
		want["TestSingleRecordDecodeBound"][name] = 1
	}
	for name := range sliceSweepShapes() {
		want["TestSliceReencodeCharged"][name] = 1
	}
	var tests []string
	for test, groups := range measuringTests {
		tests = append(tests, test)
		got := map[string]int{}
		for _, group := range groups {
			for _, name := range strings.Split(group, "+") {
				got[name]++
			}
		}
		require.Equal(t, want[test], got, "%s: every case in exactly one group", test)
	}
	require.ElementsMatch(t, slices.Sorted(maps.Keys(want)), tests, "every measuring test has groups")
	require.ElementsMatch(t, tests, measuringOrder, "TestMain starts every measuring test")
}

// Single-record decoding is linear and charged: on every dense shape the heap
// kept (the decoded tree, and the builder's result) stays within the bytes
// charged, total allocation stays within 100x the body, doubling the body at
// most 2.5x the allocation, and more than 4096 key tokens are refused early.
// Each shape, and the key caps, runs alone in a child process
// (measuredAlone), because MemStats is process-wide.
func TestSingleRecordDecodeBound(t *testing.T) {
	cases, ok := measuredAlone(t)
	if !ok {
		return
	}
	for _, name := range cases {
		_, known := boundShapes()[name]
		require.True(t, known || name == boundKeysGroup, "unknown case %q", name)
	}
	adapter := testAdapter()
	calls := map[string]func(body []byte, c requestbudget.Charger) (interface{}, error){
		"ParseInsertRequest": func(body []byte, c requestbudget.Charger) (interface{}, error) {
			cols, ph, values, err := adapter.ParseInsertRequest(chargedRequest(http.MethodPost, body, c))
			return []interface{}{cols, ph, values}, err
		},
		"SetByRequest": func(body []byte, c requestbudget.Charger) (interface{}, error) {
			set, values, err := adapter.SetByRequest(chargedRequest(http.MethodPatch, body, c), 1)
			return []interface{}{set, values}, err
		},
		"decoded tree": func(body []byte, c requestbudget.Charger) (interface{}, error) {
			return batchvalues.DecodeObject(batchvalues.NewChargedDecoder(bytes.NewReader(body), nil),
				batchvalues.DecodeOptions{MaxKeys: batchvalues.MaxColumns, Charge: c.Charge})
		},
	}
	for callName, call := range calls {
		for shapeName, shape := range boundShapes() {
			if !slices.Contains(cases, shapeName) {
				continue
			}
			t.Run(callName+"/"+shapeName, func(t *testing.T) {
				run := func(size int) (allocation, int64, int) {
					body := shape(size)
					c := &countingCharger{}
					var err error
					a, _ := measure(func() interface{} {
						var out interface{}
						out, err = call(body, c)
						return out
					})
					require.NoError(t, err)
					return a, c.total, len(body)
				}
				one, charged, size := run(1 << 19)
				t.Logf("body %d: charged %d, live %d, total %d (%.1fx)",
					size, charged, one.live, one.total, float64(one.total)/float64(size))
				require.LessOrEqual(t, one.live, charged, "live heap must stay within the charge")
				require.LessOrEqual(t, one.total, uint64(decodeBoundAllocX*size))
				// The shared decoder is measured at twice the size once per
				// shape; the builders' own linearity has dedicated tests (C13,
				// C14). The bounds are per body byte, so a 512 KiB sample
				// proves the same properties as a larger one.
				if callName == "decoded tree" {
					two, _, sizeTwo := run(1 << 20)
					t.Logf("body %d: total %d (%.2fx of 512 KiB)", sizeTwo, two.total, float64(two.total)/float64(one.total))
					require.LessOrEqual(t, float64(two.total), decodeBoundLinearX*float64(one.total))
				}
			})
		}
	}

	if !slices.Contains(cases, boundKeysGroup) {
		return
	}
	for callName, call := range calls {
		for keyName, key := range map[string]func(int) string{
			"4097 distinct keys":  func(i int) string { return fmt.Sprintf("k%d", i) },
			"4097 duplicate keys": func(int) string { return "k" },
		} {
			t.Run(callName+"/"+keyName, func(t *testing.T) {
				body := keyTokens(batchvalues.MaxColumns+1, key)
				var err error
				a, _ := measure(func() interface{} {
					_, err = call(body, &countingCharger{})
					return nil
				})
				var limitErr *batchvalues.LimitError
				require.True(t, errors.As(err, &limitErr), "want *LimitError, got %v", err)
				require.Equal(t, batchvalues.KindColumns, limitErr.Kind)
				require.LessOrEqual(t, a.total, uint64(decodeBoundRefuseMax))
			})
		}
	}
}

// createPlaceholders keeps its output and is linear in the placeholder count.
// It runs alone in a child process (measuredAlone).
func TestCreatePlaceholdersLinear(t *testing.T) {
	if _, ok := measuredAlone(t); !ok {
		return
	}
	adapter := testAdapter()
	require.Equal(t, "($1,$2,$3)", adapter.createPlaceholders(1, 3))
	require.Equal(t, "($4,$5)", adapter.createPlaceholders(4, 5))
	require.Equal(t, "()", adapter.createPlaceholders(3, 2))

	allocFor := func(n int) uint64 {
		a, out := measure(func() interface{} { return adapter.createPlaceholders(1, n) })
		require.True(t, strings.HasSuffix(out.(string), fmt.Sprintf("$%d)", n)))
		return a.total
	}
	small, large := allocFor(100_000), allocFor(200_000)
	t.Logf("alloc(100k)=%d alloc(200k)=%d ratio=%.2f", small, large, float64(large)/float64(small))
	require.LessOrEqual(t, float64(large), decodeBoundLinearX*float64(small))
}

var errReencodeRefused = errors.New("re-encode refused")

// recordingCharger keeps every charge and refuses, with errReencodeRefused,
// any single charge of refuseFrom bytes or more (0 never refuses).
type recordingCharger struct {
	charges    []int64
	refuseFrom int64
}

func (c *recordingCharger) Charge(n int64) error {
	c.charges = append(c.charges, n)
	if c.refuseFrom > 0 && n >= c.refuseFrom {
		return errReencodeRefused
	}
	return nil
}

func (c *recordingCharger) max() int64 {
	var m int64
	for _, n := range c.charges {
		m = max(m, n)
	}
	return m
}

func (c *recordingCharger) total() int64 {
	var t int64
	for _, n := range c.charges {
		t += n
	}
	return t
}

// A map value of a PATCH body is re-encoded as JSON. HTML escaping turns each
// '<' into six bytes, so the re-encoding is charged at that size before it is
// built, its bytes stay those of json.Marshal, and a refused charge is
// returned with no set clause.
func TestReencodeCharged(t *testing.T) {
	t.Parallel()
	const n = 64 << 10
	lt := strings.Repeat("<", n)
	body := []byte(`{"data":{"k":"` + lt + `","q":"\"& "}}`)
	want, err := json.Marshal(map[string]any{"k": lt, "q": "\"& "})
	require.NoError(t, err)

	c := &recordingCharger{}
	set, values, err := testAdapter().SetByRequest(chargedRequest(http.MethodPatch, body, c), 1)
	require.NoError(t, err)
	require.Equal(t, `"data"=$1`, set)
	require.Equal(t, []interface{}{string(want)}, values)
	require.GreaterOrEqual(t, c.max(), batchvalues.AllocBound(6*n), "the escaped size must be charged in one charge")

	// The same body when the budget refuses the re-encoding charge.
	// Expected: the refusal comes back unchanged and nothing is bound, so the
	// caller builds no SQL.
	adapter, mock := withSQLMock(t)
	refusing := &recordingCharger{refuseFrom: batchvalues.AllocBound(6 * n)}
	set, values, err = adapter.SetByRequest(chargedRequest(http.MethodPatch, body, refusing), 1)
	require.ErrorIs(t, err, errReencodeRefused)
	require.Empty(t, set)
	require.Nil(t, values)
	require.NoError(t, mock.ExpectationsWereMet())
}

// oldSliceToJSONList is sliceToJSONList as it was before the charge: the
// oracle the rewrite must match byte for byte, quirks included.
func oldSliceToJSONList(ifaceSlice interface{}) (string, error) {
	v := reflect.ValueOf(ifaceSlice)
	if v.Kind() == reflect.Invalid {
		return "[]", ErrEmptyOrInvalidSlice
	}
	value := make([]string, 0)
	for i := 0; i < v.Len(); i++ {
		val := v.Index(i).Interface()
		switch val.(type) {
		case int, float64:
			value = append(value, fmt.Sprint(val))
		default:
			value = append(value, fmt.Sprintf(`"%s"`, val))
		}
	}
	return fmt.Sprintf(`[%v]`, strings.Join(value, ", ")), nil
}

// genSliceValue builds a random value of the types a decoded body holds,
// plus int and float64, nested up to depth.
func genSliceValue(r *rand.Rand, depth int) any {
	strs := []string{"", "a", "<>&", `"q"`, `back\slash`, " ", "\xff", "ç", "%s", "map[x:y]", "line\nbreak"}
	kind := r.Intn(9)
	if depth <= 0 && kind >= 7 {
		kind = r.Intn(7)
	}
	switch kind {
	case 0:
		return strs[r.Intn(len(strs))]
	case 1:
		return json.Number([]string{"0", "-1", "3.25", "1e400", "123456789012345678901234567890"}[r.Intn(5)])
	case 2:
		return r.Intn(2) == 0
	case 3:
		return nil
	case 4:
		return r.Intn(2000) - 1000
	case 5:
		return []float64{1.5, -0.25, 1e21, 3, 1e-7}[r.Intn(5)]
	case 6:
		return strings.Repeat("x", r.Intn(40))
	case 7:
		m := map[string]any{}
		for i := r.Intn(5); i > 0; i-- {
			m[strs[r.Intn(len(strs))]+fmt.Sprint(r.Intn(3))] = genSliceValue(r, depth-1)
		}
		return m
	default:
		s := make([]any, r.Intn(5))
		for i := range s {
			s[i] = genSliceValue(r, depth-1)
		}
		return s
	}
}

// coldMeasure is measure with fmt's print-buffer pool emptied first: the
// pool keeps buffers across one GC in its victim cache, so two are needed.
func coldMeasure(fn func() interface{}) (allocation, interface{}) {
	runtime.GC()
	return measure(fn)
}

// A slice value of a PATCH body is re-encoded in Go's %s syntax. The rewrite
// keeps today's bytes, charges an upper bound of its output before it writes,
// and that charge covers what it allocates; a refused charge builds nothing.
// The property, each sweep shape and the refused charge run in child
// processes (measuredAlone), because MemStats is process-wide.
func TestSliceReencodeCharged(t *testing.T) {
	cases, ok := measuredAlone(t)
	if !ok {
		return
	}
	for _, name := range cases {
		shape, sweep := sliceSweepShapes()[name]
		switch {
		case name == sliceGroupProperty:
			sliceReencodeProperty(t)
		case name == sliceGroupRefused:
			sliceReencodeRefused(t)
		case sweep:
			sliceReencodeSweep(t, name, shape)
		default:
			t.Fatalf("unknown case %q", name)
		}
	}
}

// (a) Property: on generated nested slices the bound is at least the output,
// the output equals the oracle, and the bound is what is charged.
func sliceReencodeProperty(t *testing.T) {
	r := rand.New(rand.NewSource(85))
	for i := 0; i < 3000; i++ {
		s := make([]any, r.Intn(6))
		for j := range s {
			s[j] = genSliceValue(r, 3)
		}
		want, wantErr := oldSliceToJSONList(s)
		c := &recordingCharger{}
		got, err := sliceToJSONList(s, c.Charge)
		require.Equal(t, wantErr, err)
		require.Equal(t, want, got, "value %#v", s)
		bound, _, _ := sliceJSONListBound(s)
		require.GreaterOrEqual(t, bound, int64(len(got)), "value %#v", s)
		require.Len(t, c.charges, 1)
		require.GreaterOrEqual(t, c.charges[0], batchvalues.AllocBound(bound))
	}
	got, err := sliceToJSONList(nil, nil)
	require.ErrorIs(t, err, ErrEmptyOrInvalidSlice)
	require.Equal(t, "[]", got)
	got, err = sliceToJSONList([]string{"a", "b"}, nil)
	require.NoError(t, err)
	require.Equal(t, `["a", "b"]`, got)
	// A type no decoder produces, whose Go form outgrows the scalar bound,
	// fails closed instead of writing past what was charged.
	got, err = sliceToJSONList([]any{struct{ S string }{strings.Repeat("s", 100)}}, nil)
	require.ErrorIs(t, err, errSliceBound)
	require.Empty(t, got)
}

// (b) Sweep shapes: one large string, 10^5 small strings and nested maps of
// json.Number.
func sliceSweepShapes() map[string]func(size int) []any {
	return map[string]func(size int) []any{
		"one large string": func(size int) []any { return []any{strings.Repeat("<", size)} },
		"1e5 small strings": func(size int) []any {
			s := make([]any, 100_000)
			elem := strings.Repeat("s", max(1, size/100_000))
			for i := range s {
				s[i] = elem
			}
			return s
		},
		"nested maps of json.Number": func(size int) []any {
			outer := map[string]any{}
			for i := 0; i < max(1, size/200); i++ {
				inner := map[string]any{}
				for j := 0; j < 16; j++ {
					inner[fmt.Sprintf("n%d", j)] = json.Number("12345")
				}
				outer[fmt.Sprintf("k%d", i)] = inner
			}
			return []any{outer, []any{json.Number("1"), outer}}
		},
	}
}

// (b) Sweep: on a cold pool the charge covers the total allocation of one
// shape at every size from 2^10 to 2^22.
func sliceReencodeSweep(t *testing.T, name string, shape func(size int) []any) {
	for k := 10; k <= 22; k++ {
		v := shape(1 << k)
		var c *recordingCharger
		var out string
		var err error
		var a allocation
		// The runtime's own allocations can land inside a measurement on a busy
		// machine. They only ever add to it, so a point over its charge is
		// measured again: a charge that is really too low fails every attempt.
		for attempt := 0; attempt < 5; attempt++ {
			c = &recordingCharger{}
			runtime.GC() // with coldMeasure's own GC, empties sync.Pool's victim cache
			a, _ = coldMeasure(func() interface{} {
				out, err = sliceToJSONList(v, c.Charge)
				return out
			})
			if uint64(c.total()) >= a.total {
				break
			}
		}
		require.NoError(t, err)
		t.Logf("%s 2^%d: output %d, charged %d, total alloc %d (%.2fx)",
			name, k, len(out), c.total(), a.total, float64(c.total())/float64(max(a.total, 1)))
		require.GreaterOrEqual(t, uint64(c.total()), a.total, "%s 2^%d", name, k)
	}
}

// (c) A refused charge is returned before anything is built.
func sliceReencodeRefused(t *testing.T) {
	big := sliceSweepShapes()["one large string"](4 << 20)
	refusing := &recordingCharger{refuseFrom: 1}
	var got string
	var err error
	a, _ := coldMeasure(func() interface{} {
		got, err = sliceToJSONList(big, refusing.Charge)
		return got
	})
	require.ErrorIs(t, err, errReencodeRefused)
	require.Empty(t, got)
	require.Less(t, a.total, uint64(64<<10), "nothing may be built before the charge")

	// Through SetByRequest: the slice charge is refused, the error returned
	// and nothing bound.
	const n = 64 << 10
	body := []byte(`{"data":["` + strings.Repeat("x", n) + `"]}`)
	refusing = &recordingCharger{refuseFrom: batchvalues.AllocBound(n)}
	set, values, err := testAdapter().SetByRequest(chargedRequest(http.MethodPatch, body, refusing), 1)
	require.ErrorIs(t, err, errReencodeRefused)
	require.Empty(t, set)
	require.Nil(t, values)
}
