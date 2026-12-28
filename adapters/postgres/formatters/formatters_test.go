package formatters

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/prest/prest/v2/batchvalues"
)

// goroutineStartStack is the stack a new goroutine starts with.
const goroutineStartStack = 8 << 10

// measureStack runs fn on a fresh goroutine with the collector off and returns
// the stack that goroutine holds once fn has returned: its starting stack plus
// the growth runtime.MemStats.StackInuse records while fn runs. With the
// collector off nothing shrinks a stack, and a stack outgrown during fn is
// freed at once, so the delta is the size the deepest point of fn needed.
// Anything else that grows a stack meanwhile only adds to the reading, so a
// comparison with a bound errs on the strict side. Copied from
// batchvalues/stack_test.go. Not safe to run in parallel with other tests.
func measureStack(fn func()) int64 {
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

// nestedArray is an []any nested depth levels, the shape a decoded body value
// nested that deep reaches FormatArray in.
func nestedArray(depth int) any {
	var v any = []any{}
	for range depth - 1 {
		v = []any{v}
	}
	return v
}

// FormatArray recurses once per array level of a decoded body value, so its
// stack must stay within what the walker charged for that depth (S116): at
// every sampled depth up to the deepest a walker admits, 1.5x the measured
// stack is at most batchvalues.StackBound(depth), and the output is the
// nested braces.
func TestFormatArrayNestingCharged(t *testing.T) {
	for _, depth := range []int{batchvalues.StackFreeLevels + 1, 64, 256, 1024, 4096, batchvalues.MaxDepth - 2} {
		value := nestedArray(depth)
		var got string
		measured := measureStack(func() { got = FormatArray(value) })
		if want := strings.Repeat("{", depth) + strings.Repeat("}", depth); got != want {
			t.Fatalf("depth %d: FormatArray output changed (%d bytes, want %d)", depth, len(got), len(want))
		}
		bound := batchvalues.StackBound(depth)
		t.Logf("depth %5d: measured stack %8d, bound %8d, 1.5x measured / bound %.3f",
			depth, measured, bound, 1.5*float64(measured)/float64(max(bound, 1)))
		if 3*measured > 2*bound {
			t.Errorf("depth %d: 1.5 x measured stack %d exceeds StackBound %d", depth, measured, bound)
		}
	}
}

// legacyFormatArray is the pre-change implementation, kept verbatim as the
// output oracle for the linear builder.
func legacyFormatArray(value interface{}) string {
	var aux string
	var check = func(aux string, value interface{}) (ret string) {
		if aux != "" {
			aux += ","
		}
		if value == nil {
			return aux + "NULL"
		}
		ret = aux + legacyFormatArray(value)
		return
	}
	switch value := value.(type) {
	case []fmt.Stringer:
		for _, v := range value {
			aux = check(aux, v)
		}
		return "{" + aux + "}"
	case []interface{}:
		for _, v := range value {
			aux = check(aux, v)
		}
		return "{" + aux + "}"
	case []string:
		for _, v := range value {
			aux = check(aux, v)
		}
		return "{" + aux + "}"
	case []int:
		for _, v := range value {
			aux = check(aux, v)
		}
		return "{" + aux + "}"
	case string:
		aux := value
		aux = strings.Replace(aux, `\`, `\\`, -1)
		aux = strings.Replace(aux, `"`, `\"`, -1)
		return `"` + aux + `"`
	case bool:
		return strconv.FormatBool(value)
	case int:
		return strconv.Itoa(value)
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case json.Number:
		return string(value)
	case fmt.Stringer:
		return legacyFormatArray(value.String())
	}
	return ""
}

func randomArrayValue(r *rand.Rand, depth int) interface{} {
	switch k := r.Intn(14); {
	case k == 0 && depth < 4:
		n := r.Intn(5)
		out := make([]interface{}, n)
		for i := range out {
			out[i] = randomArrayValue(r, depth+1)
		}
		return out
	case k == 1:
		return []string{`a"b`, `c\d`, ""}[:r.Intn(4)]
	case k == 2:
		return []int{1, -2, 3}[:r.Intn(4)]
	case k == 3:
		return []fmt.Stringer{str{}, nil}[:r.Intn(3)]
	case k == 4:
		return nil
	case k == 5:
		return map[string]interface{}{"x": 1}
	case k == 6:
		return r.Intn(2) == 0
	case k == 7:
		return r.Float64() * 100
	case k == 8:
		return json.Number(strconv.Itoa(r.Intn(1000)))
	case k == 9:
		return r.Intn(100)
	case k == 10:
		return str{}
	default:
		return []string{"", `"`, `\`, `\"`, "plain", "ü"}[r.Intn(6)]
	}
}

// FormatArray is linear and keeps the legacy output byte for byte, including
// the legacy quirks (an unknown element type renders empty, a leading empty
// element adds no comma, top-level nil renders "").
func TestFormatArrayLinear(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 5000; i++ {
		in := []interface{}{randomArrayValue(r, 0), randomArrayValue(r, 0), randomArrayValue(r, 0)}
		for _, v := range []interface{}{in, in[0]} {
			want := legacyFormatArray(v)
			if got := FormatArray(v); got != want {
				t.Fatalf("case %d: FormatArray(%#v) = %q, legacy %q", i, v, got, want)
			}
		}
	}

	allocFor := func(n int) uint64 {
		in := make([]interface{}, n)
		for i := range in {
			in[i] = json.Number("1")
		}
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		out := FormatArray(in)
		runtime.ReadMemStats(&after)
		if len(out) != 2*n+1 {
			t.Fatalf("unexpected output length %d", len(out))
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	small, large := allocFor(100_000), allocFor(200_000)
	t.Logf("alloc(100k)=%d alloc(200k)=%d ratio=%.2f", small, large, float64(large)/float64(small))
	if float64(large) > 2.5*float64(small) {
		t.Fatalf("FormatArray is not linear: alloc(200k)=%d > 2.5 x alloc(100k)=%d", large, small)
	}
}

type str struct{}

func (s str) String() string {
	return "test"
}

func TestFormatArray(t *testing.T) {
	testCases := []struct {
		name string
		in   interface{}
		ret  string
	}{
		{"array string", []string{"value 1", "value 2", "value 3"}, `{"value 1","value 2","value 3"}`},
		{"array int", []int{10, 20, 30}, `{10,20,30}`},
		{"empty array", []int{}, `{}`},
		{"stringer array", []fmt.Stringer{str{}, str{}, str{}}, `{"test","test","test"}`},
		{"interface array", nil, `{"value 1","value 2","value 3"}`},
		{"nil", nil, ""},
		// JSON numbers decoded with UseNumber stay unquoted and exact
		{"json number array", []interface{}{json.Number("1"), json.Number("9007199254740993")}, `{1,9007199254740993}`},
		// numbers decoded without UseNumber arrive as float64
		{"float array", []interface{}{float64(1), 2.5}, `{1,2.5}`},
		{"mixed array", []interface{}{json.Number("3"), "x"}, `{3,"x"}`},
		// JSON booleans and nulls inside an array must not be dropped
		{"bool array", []interface{}{true, false}, `{true,false}`},
		{"bool after string", []interface{}{"a", true}, `{"a",true}`},
		{"null in array", []interface{}{"a", nil, "b"}, `{"a",NULL,"b"}`},
	}

	// define interface array
	values := make([]interface{}, 3)
	values[0] = "value 1"
	values[1] = "value 2"
	values[2] = "value 3"
	testCases[4].in = values

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ret := FormatArray(tc.in)
			if ret != tc.ret {
				t.Errorf("expected %v, but got %v", tc.ret, ret)
			}
		})
	}
}
