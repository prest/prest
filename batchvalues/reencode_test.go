package batchvalues

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"testing/quick"

	"github.com/stretchr/testify/require"
)

var errRefused = errors.New("charge refused")

// fragments are the string pieces that exercise every escaping rule: HTML
// characters, quotes, backslash, the short escapes, other control bytes, DEL,
// U+2028/2029, multi-byte runes, a literal U+FFFD and invalid UTF-8.
var fragments = []string{
	"a", "Z", " ", "<", ">", "&", `"`, `\`, "\b", "\f", "\n", "\r", "\t",
	"\x00", "\x01", "\x1f", "\x7f", " ", " ", "é", "\U0001F600",
	"�", "\xff", "\xe2\x80", "\xed\xa0\x80", "\xc0\xaf",
}

var numbers = []string{
	"", "0", "-0", "1", "-1", "12.5", "1e9", "1E+9", "-2.5e-3", "0.000",
	"123456789012345678901234567890", "9223372036854775808",
}

func genString(r *rand.Rand) string {
	var b strings.Builder
	for i := r.Intn(6); i > 0; i-- {
		b.WriteString(fragments[r.Intn(len(fragments))])
	}
	return b.String()
}

func genValue(r *rand.Rand, depth int) any {
	kinds := 8
	if depth > 4 {
		kinds = 4
	}
	switch r.Intn(kinds) {
	case 0:
		return nil
	case 1:
		return r.Intn(2) == 0
	case 2:
		return genString(r)
	case 3:
		return json.Number(numbers[r.Intn(len(numbers))])
	case 4:
		m := map[string]any{}
		for i := r.Intn(5); i > 0; i-- {
			m[genString(r)] = genValue(r, depth+1)
		}
		return m
	case 5:
		s := make([]any, r.Intn(5))
		for i := range s {
			s[i] = genValue(r, depth+1)
		}
		return s
	case 6:
		return map[string]any(nil)
	default:
		return []any(nil)
	}
}

// requireMatchesMarshal asserts that EncodeJSON gives json.Marshal's output
// and error for v, that an exact-path value has the exact length n, and that
// the charge is the documented one for its path. A value the measurer refuses
// falls back to json.Marshal only without a charge (no request); with one it
// is refused with an error and nothing charged (S114).
func requireMatchesMarshal(t testing.TB, v any) (exact bool) {
	t.Helper()
	want, wantErr := json.Marshal(v)
	n, keys, ok := JSONLen(v)
	var charged []int64
	got, err := EncodeJSON(v, func(c int64) error {
		charged = append(charged, c)
		return nil
	})
	if !ok {
		require.Error(t, err, "a value the measurer refuses is refused under a charge")
		require.Empty(t, got)
		require.Empty(t, charged, "nothing is charged for a refused value")
		got, err = EncodeJSON(v, nil)
		if wantErr != nil {
			require.EqualError(t, err, wantErr.Error())
			require.Empty(t, got)
			return false
		}
		require.NoError(t, err)
		require.Equal(t, string(want), got, "without a charge the fallback is json.Marshal")
		return false
	}
	require.NoError(t, wantErr, "an exact-path value must be one json.Marshal accepts")
	require.NoError(t, err)
	require.Equal(t, string(want), got)
	require.Len(t, charged, 1)
	require.Equal(t, int64(len(want)), n, "exact length")
	wantCharge := AllocBound(n)
	if keys > 0 {
		wantCharge += AllocBound(keyHeaderBytes * keys)
	}
	require.Equal(t, wantCharge, charged[0], "exact charge")
	return true
}

func nested(depth int) any {
	var v any = []any{}
	for i := 1; i < depth; i++ {
		v = []any{v}
	}
	return v
}

// EncodeJSON is a second implementation of json.Marshal: for decoded JSON
// types it computes the exact length up front and must then write exactly
// json.Marshal's bytes; every other type falls back to json.Marshal itself,
// error included.
func TestEncodeJSONMatchesMarshal(t *testing.T) {
	t.Parallel()
	exact := map[string]any{
		"null":                nil,
		"true":                true,
		"false":               false,
		"empty string":        "",
		"html":                "<script>&amp;</script>",
		"quotes and slash":    `say "hi" \ bye`,
		"short escapes":       "\b\f\n\r\t",
		"control bytes":       "\x00\x01\x1f\x7f",
		"line separators":     "a b c",
		"multi-byte":          "héllo \U0001F600",
		"literal U+FFFD":      "�",
		"invalid UTF-8":       "a\xffb\xe2\x80c\xed\xa0\x80",
		"empty number":        json.Number(""),
		"number literal":      json.Number("-12.5e+3"),
		"huge number":         json.Number(strings.Repeat("9", 4096)),
		"empty object":        map[string]any{},
		"empty array":         []any{},
		"nil object":          map[string]any(nil),
		"nil array":           []any(nil),
		"escaped keys sorted": map[string]any{"b<": true, "a\"": nil, "\xff": "x", " ": []any{}},
		"nested":              map[string]any{"k": []any{map[string]any{"x": json.Number("1")}, "s", nil, true}},
		"nesting at the cap":  nested(MaxDepth),
	}
	for name, v := range exact {
		t.Run("exact/"+name, func(t *testing.T) {
			t.Parallel()
			require.True(t, requireMatchesMarshal(t, v), "must take the exact path")
		})
	}

	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	fallback := map[string]any{
		"int":                  1,
		"float64":              2.5,
		"Go array":             [2]int{1, 2},
		"map[string]int":       map[string]int{"<": 1, "a": 2},
		"struct":               struct{ A string }{A: "<"},
		"array of ints":        []any{1, "a"},
		"invalid number":       json.Number("01"),
		"number with space":    json.Number(" 1"),
		"exponent no digits":   json.Number("1e+"),
		"bare minus":           json.Number("-"),
		"nested invalid":       map[string]any{"n": json.Number("1.")},
		"unsupported value":    map[string]any{"bad": make(chan int)},
		"cycle":                cyclic,
		"nesting past the cap": nested(MaxDepth + 1),
		"named map type":       map[string]string{"a": "b"},
		"typed nil pointer":    (*int)(nil),
	}
	for name, v := range fallback {
		t.Run("fallback/"+name, func(t *testing.T) {
			t.Parallel()
			require.False(t, requireMatchesMarshal(t, v), "must take the fallback path")
		})
	}

	t.Run("property over decoded JSON types", func(t *testing.T) {
		t.Parallel()
		cfg := &quick.Config{MaxCount: 3000, Rand: rand.New(rand.NewSource(1))}
		require.NoError(t, quick.Check(func(seed int64) bool {
			v := genValue(rand.New(rand.NewSource(seed)), 0)
			return requireMatchesMarshal(t, v)
		}, cfg))
	})
}

// FuzzEncodeJSON checks EncodeJSON against json.Marshal on decoded documents
// (which must always take the exact path) and on raw strings and number
// literals used as values, keys and json.Number.
func FuzzEncodeJSON(f *testing.F) {
	f.Add([]byte(`{"a":[1,"<>&",null,true,{}]," ":"\""}`), "a\xffb", "0")
	f.Add([]byte(`"\u0000\u001f\b\f\n\r\t\\"`), "\x00\x1f\x7f", "")
	f.Add([]byte(`{"<k>":{"\"":[[[]]]}}`), "  ", "-1.5E+10")
	f.Add([]byte(`[`+strings.Repeat("9", 400)+`]`), `"\`, strings.Repeat("1", 400))
	f.Add([]byte(strings.Repeat("[", 200)+strings.Repeat("]", 200)), "\xed\xa0\x80\xe2\x80", "01")
	f.Add([]byte(`{}`), "�", " 1")
	f.Fuzz(func(t *testing.T, doc []byte, s string, num string) {
		dec := json.NewDecoder(bytes.NewReader(doc))
		dec.UseNumber()
		var decoded any
		if err := dec.Decode(&decoded); err == nil {
			require.True(t, requireMatchesMarshal(t, decoded), "decoded JSON must take the exact path")
		}
		requireMatchesMarshal(t, s)
		requireMatchesMarshal(t, json.Number(num))
		requireMatchesMarshal(t, map[string]any{s: s, num: json.Number(num)})
		requireMatchesMarshal(t, []any{s, json.Number(s), map[string]any{}, nil})
	})
}

type sweepShape struct {
	name   string
	tight  bool
	build  func(n int) any
	output func(n int) int64
}

// sweepShapes builds values whose encoded length is n for the two string
// shapes (so the builder allocation straddles 2^k), and n plus the fixed
// 4096-key framing for the map shape. Every value is a substring of one
// string built up front, so building a point allocates no string bytes.
func sweepShapes(maxN int) []sweepShape {
	const mapKeys = 4096
	mapFraming := int64(2 + mapKeys*len(`"k0000":""`) + mapKeys - 1)
	// escaped[5-r : 5+m] is r `a` (one byte each) then m `<` (six each).
	escaped := strings.Repeat("a", 5) + strings.Repeat("<", maxN/6+1)
	escapedContent := func(n int) string { return escaped[5-n%6 : 5+n/6] }
	plain := strings.Repeat("a", maxN)
	keys := make([]string, mapKeys)
	for i := range keys {
		keys[i] = fmt.Sprintf("k%04d", i)
	}
	return []sweepShape{
		{"all-< string", true,
			func(n int) any { return escapedContent(n - 2) },
			func(n int) int64 { return int64(n) }},
		{"all-a string", true,
			func(n int) any { return plain[:n-2] },
			func(n int) int64 { return int64(n) }},
		{"map of 4096 escaped strings", false,
			func(n int) any {
				m := make(map[string]any, mapKeys)
				lt := n / 6
				for i, k := range keys {
					l := lt / mapKeys
					if i < lt%mapKeys {
						l++
					}
					m[k] = escaped[5 : 5+l]
				}
				m[keys[0]] = escapedContent(6*(lt/mapKeys+min(1, lt%mapKeys)) + n%6)
				return m
			},
			func(n int) int64 { return int64(n) + mapFraming }},
	}
}

func totalAlloc() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.TotalAlloc
}

// The charge comes before the bytes and covers every allocation EncodeJSON
// makes. It reads process-wide MemStats, so it runs alone in a child process
// (measuredAlone).
func TestEncodeJSONCharges(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	t.Run("(a) the exact path charges before it writes", func(t *testing.T) {
		v := strings.Repeat("<", 1<<20)
		runtime.GC()
		runtime.GC()
		start := totalAlloc()
		var atCharge uint64
		got, err := EncodeJSON(v, func(int64) error {
			atCharge = totalAlloc() - start
			return nil
		})
		require.NoError(t, err)
		end := totalAlloc() - start
		require.Less(t, atCharge, uint64(4<<10), "nothing may be allocated before the charge")
		require.GreaterOrEqual(t, end, uint64(len(got)), "the output is allocated after the charge")
	})

	t.Run("(b) a refused exact charge encodes nothing", func(t *testing.T) {
		v := map[string]any{"k": strings.Repeat("<", 1<<20), "list": []any{"a", "b"}}
		runtime.GC()
		runtime.GC()
		start := totalAlloc()
		got, err := EncodeJSON(v, func(int64) error { return errRefused })
		delta := totalAlloc() - start
		require.ErrorIs(t, err, errRefused)
		require.Equal(t, errRefused, err, "the charge error is returned unchanged")
		require.Empty(t, got)
		require.LessOrEqual(t, delta, uint64(4<<10))
	})

	t.Run("(c) charged covers TotalAlloc at every sweep point", func(t *testing.T) {
		defer debug.SetGCPercent(debug.SetGCPercent(-1))
		points := 0
		for _, shape := range sweepShapes(1<<23 + 1) {
			worst := 0.0
			for k := 10; k <= 23; k++ {
				for _, n := range []int{1<<k - 1, 1 << k, 1<<k + 1} {
					v := shape.build(n)
					var charged int64
					charge := func(c int64) error {
						charged += c
						return nil
					}
					runtime.GC()
					runtime.GC()
					start := totalAlloc()
					got, err := EncodeJSON(v, charge)
					delta := totalAlloc() - start
					require.NoError(t, err)
					require.Equal(t, shape.output(n), int64(len(got)), "%s n=%d", shape.name, n)
					require.GreaterOrEqual(t, charged, int64(delta), "%s n=%d", shape.name, n)
					if shape.tight {
						require.LessOrEqual(t, float64(charged), 1.25*float64(delta)+16<<10, "%s n=%d", shape.name, n)
					}
					worst = math.Max(worst, float64(delta)/float64(charged))
					t.Logf("%s n=%d out=%d charged=%d alloc=%d ratio=%.4f",
						shape.name, n, len(got), charged, delta, float64(delta)/float64(charged))
					points++
					runtime.KeepAlive(v)
				}
			}
			t.Logf("%s: max alloc/charged = %.4f", shape.name, worst)
			require.LessOrEqual(t, worst, 1.0)
		}
		require.Equal(t, 126, points)
	})

	t.Run("(d) under a charge a value the measurer refuses is refused, not marshalled", func(t *testing.T) {
		v := make([]int, 100_000)
		for i := range v {
			v[i] = i
		}
		want, err := json.Marshal(v)
		require.NoError(t, err)

		var calls int
		got, err := EncodeJSON(v, func(int64) error {
			calls++
			return nil
		})
		var unsupported *json.UnsupportedTypeError
		require.ErrorAs(t, err, &unsupported)
		require.Empty(t, got)
		require.Zero(t, calls, "nothing is charged for a refused value")

		got, err = EncodeJSON(v, nil)
		require.NoError(t, err)
		require.Equal(t, string(want), got, "without a charge the fallback is json.Marshal")
	})
}

// TestEncodeFallbackCharged (S114, AC-16): with a charge, EncodeJSON never
// hands a value it cannot measure to json.Marshal. Each such value returns
// json.Marshal's kind of error, the charge is never called, and under 1 KiB is
// allocated. It reads process-wide MemStats, so it runs alone in a child
// process (measuredAlone). Time budget: 0.5 s.
func TestEncodeFallbackCharged(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	deep := nested(MaxDepth + 1)
	for _, tc := range []struct {
		name  string
		value any
		check func(t *testing.T, err error)
	}{
		{"nesting past MaxDepth", deep, func(t *testing.T, err error) { require.ErrorIs(t, err, ErrMaxDepth) }},
		{"struct", struct{ A string }{A: strings.Repeat("<", 1<<20)}, func(t *testing.T, err error) {
			var unsupported *json.UnsupportedTypeError
			require.ErrorAs(t, err, &unsupported)
		}},
		{"map[string]int", map[string]int{"<": 1, "a": 2}, func(t *testing.T, err error) {
			var unsupported *json.UnsupportedTypeError
			require.ErrorAs(t, err, &unsupported)
		}},
		{"invalid number literal", json.Number("01"), func(t *testing.T, err error) {
			require.EqualError(t, err, `json: invalid number literal "01"`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			charge := func(int64) error {
				calls++
				return nil
			}
			var got string
			var err error
			least := uint64(math.MaxUint64)
			for range 3 {
				runtime.GC()
				start := totalAlloc()
				got, err = EncodeJSON(tc.value, charge)
				least = min(least, totalAlloc()-start)
			}
			tc.check(t, err)
			require.Empty(t, got)
			require.Zero(t, calls, "the charge is never called for a value the measurer refuses")
			require.Less(t, least, uint64(1<<10), "a refused value allocates under 1 KiB")
		})
	}
	runtime.KeepAlive(deep)
}

// TestEncodeStackCharged (S113, AC-15): EncodeJSON reads a decoded value as
// deep as the body the walker charged for, and 1.5x the stack it grows is
// within StackBound of the depth and within the walker's recorded mark for the
// same body, at every sampled depth. It measures stacks, so it runs alone in a
// child process (measuredAlone). Time budget: 1 s under -race.
func TestEncodeStackCharged(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	for _, s := range nestShapes() {
		for _, d := range stackSampleDepths {
			body := s.body(d)
			r := &stackRecorder{}
			v, err := DecodeValue(NewChargedDecoder(bytes.NewReader(body), nil), DecodeOptions{Stack: r.charge})
			require.NoError(t, err)
			var encErr error
			got := measureStack(t, func() { _, encErr = EncodeJSON(v, func(int64) error { return nil }) })
			require.NoError(t, encErr)
			t.Logf("EncodeJSON %-8s depth %5d: stack %8d, bound %9d, 1.5x/bound %s", s.name, d, got, StackBound(d), stackRatio(got, StackBound(d)))
			require.LessOrEqual(t, 3*got/2, StackBound(d), "%s at depth %d", s.name, d)
			require.LessOrEqual(t, 3*got/2, r.mark(), "%s at depth %d: within the walker's mark", s.name, d)
		}
	}
}

func TestEncodeJSONNilChargeAndAllocBound(t *testing.T) {
	t.Parallel()
	got, err := EncodeJSON(map[string]any{"a": "<"}, nil)
	require.NoError(t, err)
	require.Equal(t, `{"a":"`+"\\u003c"+`"}`, got)
	got, err = EncodeJSON([2]int{1, 2}, nil)
	require.NoError(t, err)
	require.Equal(t, `[1,2]`, got)

	require.Equal(t, int64(8192), AllocBound(0))
	require.Equal(t, int64(8192), AllocBound(-5))
	require.Equal(t, int64(1000+125+8192), AllocBound(1000))
	require.Equal(t, int64(math.MaxInt64), AllocBound(math.MaxInt64))
	require.Equal(t, int64(math.MaxInt64), AllocBound(math.MaxInt64/9*8))
}
