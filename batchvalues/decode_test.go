package batchvalues

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
)

type countingCharge struct {
	total  int64
	calls  int
	failAt int
}

func (c *countingCharge) charge(n int64) error {
	c.calls++
	if c.failAt > 0 && c.calls >= c.failAt {
		return errBudgetForTest
	}
	c.total += n
	return nil
}

var errBudgetForTest = errors.New("budget exhausted for test")

func objectWithKeys(n int, key func(i int) string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%q:1`, key(i))
	}
	b.WriteByte('}')
	return b.String()
}

func distinctKey(i int) string { return fmt.Sprintf("k%d", i) }
func sameKey(int) string       { return "k" }

func decodeSeeds() []string {
	return []string{
		`null`, `true`, `false`, `0`, `-1.5e3`, `9007199254740993`, `"s"`, `"\ud800"`, "\"\xff\"",
		`{}`, `[]`, `{"a":1,"a":2}`, `{"a":{"b":[1,{"c":null}]}}`, `[1,"x",true,null,[],{}]`,
		`  {"a":1}  trailing junk {`, "\t\n [1] ]", `{"a":1}{"b":2}`, `[1 2]`, `[1,]`, `{"a":1,}`,
		`{"a"}`, `{1:2}`, `[`, `{`, ``, `   `, `]`, `}`, `1x`, `[1x]`, `{"a":1 "b":2}`, `nul`,
		strings.Repeat("[", 10000) + strings.Repeat("]", 10000),
		strings.Repeat("[", 10001) + strings.Repeat("]", 10001),
	}
}

// FuzzDecodeValue: DecodeValue builds exactly what json.Decoder.Decode with
// UseNumber builds, or both error.
func FuzzDecodeValue(f *testing.F) {
	for _, s := range decodeSeeds() {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var want interface{}
		full := json.NewDecoder(bytes.NewReader(data))
		full.UseNumber()
		wantErr := full.Decode(&want)

		got, err := DecodeValue(NewChargedDecoder(bytes.NewReader(data), nil), DecodeOptions{})
		if (wantErr == nil) != (err == nil) {
			t.Fatalf("error mismatch: Decode %v, DecodeValue %v", wantErr, err)
		}
		if wantErr == nil && !reflect.DeepEqual(want, got) {
			t.Fatalf("value mismatch: Decode %#v, DecodeValue %#v", want, got)
		}
	})
}

// FuzzChargeJSON: the discard walk charges exactly what DecodeValue charges
// over a decoder metered through the same charge, and fails exactly when it
// fails. ChargeJSON charges its stack marks to the same charge, so DecodeValue
// gets it as its Stack too.
func FuzzChargeJSON(f *testing.F) {
	for _, s := range decodeSeeds() {
		f.Add([]byte(s))
	}
	f.Add([]byte(" \r\n\t{\"jsonrpc\":\"2.0\",\"params\":{\"a\":[{},{},{}]}} \x00junk"))
	f.Add([]byte("   [1,2,3]   ]]]garbage"))
	f.Fuzz(func(t *testing.T, data []byte) {
		decodeCharge := &countingCharge{}
		_, decodeErr := DecodeValue(NewChargedDecoder(bytes.NewReader(data), increments(decodeCharge.charge)), DecodeOptions{Charge: decodeCharge.charge, Stack: decodeCharge.charge})
		walkCharge := &countingCharge{}
		walkErr := ChargeJSON(data, walkCharge.charge)
		if (decodeErr == nil) != (walkErr == nil) {
			t.Fatalf("error mismatch: DecodeValue %v, ChargeJSON %v", decodeErr, walkErr)
		}
		if decodeErr == nil && decodeCharge.total != walkCharge.total {
			t.Fatalf("charge mismatch: DecodeValue %d, ChargeJSON %d", decodeCharge.total, walkCharge.total)
		}
	})
}

// nestedShapes returns generated bodies of about size bytes covering every
// container shape: arrays of objects with 0, 1, 2, 7, 8, 9, 16, 17 and 100
// keys (around each map growth step), nested arrays, one-key object chains,
// and flat arrays of scalars.
func nestedShapes(size int) map[string][]byte {
	repeatArray := func(elem string) []byte {
		n := size/(len(elem)+1) + 1
		return []byte("[" + strings.TrimSuffix(strings.Repeat(elem+",", n), ",") + "]")
	}
	objectOf := func(keys int) string {
		parts := make([]string, keys)
		for i := range parts {
			parts[i] = fmt.Sprintf(`"%d":0`, i)
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	shapes := map[string][]byte{
		"nested arrays":     repeatArray(`[[1]]`),
		"empty arrays":      repeatArray(`[]`),
		"one-key chains":    repeatArray(`{"a":{"b":{"c":0}}}`),
		"numbers":           repeatArray(`1`),
		"strings":           repeatArray(`""`),
		"mixed one-key obj": repeatArray(`{"":[{"":0}]}`),
	}
	for _, keys := range []int{0, 1, 2, 7, 8, 9, 16, 17, 100} {
		shapes[fmt.Sprintf("objects of %d keys", keys)] = repeatArray(objectOf(keys))
	}
	return shapes
}

// The charge covers the decoded tree: with the tree held, the live heap the
// decode added stays within the bytes charged, for every generated shape.
// MemStats is process-wide, so it runs alone in a child process
// (measuredAlone).
func TestDecodeChargeCoversLiveHeap(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	for name, body := range nestedShapes(256 << 10) {
		t.Run(name, func(t *testing.T) {
			c := &countingCharge{}
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			tree, err := DecodeValue(NewChargedDecoder(bytes.NewReader(body), nil), DecodeOptions{Charge: c.charge})
			runtime.GC()
			runtime.ReadMemStats(&after)
			runtime.KeepAlive(tree)
			require.NoError(t, err)
			live := int64(after.HeapAlloc) - int64(before.HeapAlloc)
			t.Logf("body %d: charged %d, live %d (%.2f)", len(body), c.total, live, float64(live)/float64(c.total))
			require.LessOrEqual(t, live, c.total)
		})
	}
}

func requireColumnsLimit(t *testing.T, err error) {
	t.Helper()
	var limitErr *LimitError
	require.True(t, errors.As(err, &limitErr), "want *LimitError, got %v", err)
	require.Equal(t, KindColumns, limitErr.Kind)
	require.Equal(t, MaxColumns, limitErr.Max)
	require.EqualError(t, err, fmt.Sprintf("record exceeds the limit of %d columns", MaxColumns))
}

// DecodeObject caps top-level key tokens (duplicates included), caps depth,
// maps null to an empty map and refuses non-objects.
func TestDecodeObjectLimits(t *testing.T) {
	t.Parallel()
	opts := DecodeOptions{MaxKeys: MaxColumns}

	t.Run("4096 keys decode", func(t *testing.T) {
		t.Parallel()
		got, err := DecodeObject(NewChargedDecoder(strings.NewReader(objectWithKeys(MaxColumns, distinctKey)), nil), opts)
		require.NoError(t, err)
		require.Len(t, got, MaxColumns)
	})

	t.Run("4097 distinct keys are refused", func(t *testing.T) {
		t.Parallel()
		_, err := DecodeObject(NewChargedDecoder(strings.NewReader(objectWithKeys(MaxColumns+1, distinctKey)), nil), opts)
		requireColumnsLimit(t, err)
	})

	t.Run("4097 duplicates of one key are refused", func(t *testing.T) {
		t.Parallel()
		_, err := DecodeObject(NewChargedDecoder(strings.NewReader(objectWithKeys(MaxColumns+1, sameKey)), nil), opts)
		requireColumnsLimit(t, err)
	})

	t.Run("the key past the cap is never decoded", func(t *testing.T) {
		t.Parallel()
		body := strings.TrimSuffix(objectWithKeys(MaxColumns, distinctKey), "}") + `,"x":`
		_, err := DecodeObject(NewChargedDecoder(strings.NewReader(body), nil), opts)
		requireColumnsLimit(t, err)
	})

	t.Run("nested objects are not key-capped", func(t *testing.T) {
		t.Parallel()
		body := `{"doc":` + objectWithKeys(MaxColumns+10, distinctKey) + `}`
		got, err := DecodeObject(NewChargedDecoder(strings.NewReader(body), nil), opts)
		require.NoError(t, err)
		require.Len(t, got["doc"], MaxColumns+10)
	})

	t.Run("depth 10000 decodes and 10001 is refused", func(t *testing.T) {
		t.Parallel()
		ok := `{"a":` + strings.Repeat("[", MaxDepth-1) + strings.Repeat("]", MaxDepth-1) + `}`
		_, err := DecodeObject(NewChargedDecoder(strings.NewReader(ok), nil), opts)
		require.NoError(t, err)
		deep := `{"a":` + strings.Repeat("[", MaxDepth) + strings.Repeat("]", MaxDepth) + `}`
		_, err = DecodeObject(NewChargedDecoder(strings.NewReader(deep), nil), opts)
		require.ErrorContains(t, err, "exceeded max depth")
	})

	t.Run("null is an empty map", func(t *testing.T) {
		t.Parallel()
		got, err := DecodeObject(NewChargedDecoder(strings.NewReader(`null`), nil), opts)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Empty(t, got)
	})

	t.Run("non-objects are errors", func(t *testing.T) {
		t.Parallel()
		for _, body := range []string{`[]`, `"s"`, `1`, `true`, ``, `}`, `{"a":1`, `{"a":1,}`} {
			_, err := DecodeObject(NewChargedDecoder(strings.NewReader(body), nil), opts)
			require.Error(t, err, body)
		}
	})

	t.Run("values keep UseNumber and last duplicate wins", func(t *testing.T) {
		t.Parallel()
		got, err := DecodeObject(NewChargedDecoder(strings.NewReader(`{"n":9007199254740993,"n":2,"s":"x"}`), nil), DecodeOptions{})
		require.NoError(t, err)
		require.Equal(t, map[string]interface{}{"n": json.Number("2"), "s": "x"}, got)
	})

	t.Run("a zero key cap means no cap", func(t *testing.T) {
		t.Parallel()
		got, err := DecodeObject(NewChargedDecoder(strings.NewReader(objectWithKeys(MaxColumns+1, distinctKey)), nil), DecodeOptions{})
		require.NoError(t, err)
		require.Len(t, got, MaxColumns+1)
	})
}

// Every value is charged ValueCost plus its text; charges are batched at
// 32 KiB, flushed at the end, and the first failing charge stops the walk.
func TestDecodeValueCharges(t *testing.T) {
	t.Parallel()

	t.Run("small value charges once at the end", func(t *testing.T) {
		t.Parallel()
		c := &countingCharge{}
		_, err := DecodeValue(NewChargedDecoder(strings.NewReader(`{"ab":"xyz","n":12}`), nil), DecodeOptions{Charge: c.charge})
		require.NoError(t, err)
		require.Equal(t, 1, c.calls)
		require.Equal(t, int64(3*ValueCost+MapGroupCost+2*KeyCost+len("ab")+len("xyz")+len("n")+len("12")), c.total)
	})

	t.Run("large values flush in 32 KiB batches", func(t *testing.T) {
		t.Parallel()
		c := &countingCharge{}
		body := "[" + strings.TrimSuffix(strings.Repeat("1,", 4000), ",") + "]"
		_, err := DecodeValue(NewChargedDecoder(strings.NewReader(body), nil), DecodeOptions{Charge: c.charge})
		require.NoError(t, err)
		require.Equal(t, int64(ValueCost+4000*(ValueCost+1)), c.total)
		require.Greater(t, c.calls, 10)
	})

	t.Run("the first failing charge stops the walk", func(t *testing.T) {
		t.Parallel()
		c := &countingCharge{failAt: 2}
		body := "[" + strings.TrimSuffix(strings.Repeat("1,", 4000), ",") + ",oops]"
		got, err := DecodeValue(NewChargedDecoder(strings.NewReader(body), nil), DecodeOptions{Charge: c.charge})
		require.ErrorIs(t, err, errBudgetForTest)
		require.Nil(t, got)
		require.Equal(t, 2, c.calls)
	})

	t.Run("a nil charge charges nothing", func(t *testing.T) {
		t.Parallel()
		got, err := DecodeValue(NewChargedDecoder(strings.NewReader(`[1,2]`), nil), DecodeOptions{})
		require.NoError(t, err)
		require.Equal(t, []interface{}{json.Number("1"), json.Number("2")}, got)
	})

	t.Run("records of a batch share one charge stream", func(t *testing.T) {
		t.Parallel()
		c := &countingCharge{}
		_, err := DecodeArray(NewChargedDecoder(strings.NewReader(`[{"a":1},null]`), nil), 5, DecodeOptions{Charge: c.charge})
		require.NoError(t, err)
		require.Equal(t, int64(ValueCost+ValueCost+MapGroupCost+KeyCost+1+ValueCost+1+ValueCost), c.total)
	})

	t.Run("ChargeJSON refuses invalid JSON and walks only the first value", func(t *testing.T) {
		t.Parallel()
		require.Error(t, ChargeJSON([]byte(`{"a":`), nil))
		c := &countingCharge{}
		require.NoError(t, ChargeJSON([]byte(` 1 [garbage`), c.charge))
		require.Equal(t, int64(ValueCost+1)+decoderBound(int64(len(` 1 [garbage`))), c.total, "the walk plus the decoder's one window")
	})

	t.Run("ChargeCells charges 32 bytes per cell", func(t *testing.T) {
		t.Parallel()
		c := &countingCharge{}
		require.NoError(t, ChargeCells(c.charge, 3, 7))
		require.Equal(t, int64(3*7*CellCost), c.total)
		require.NoError(t, ChargeCells(nil, 3, 7))
		require.ErrorIs(t, ChargeCells((&countingCharge{failAt: 1}).charge, 1, 1), errBudgetForTest)
	})
}

// meterProbe records what a metered decode charges: the walker's cumulative
// charges and the transient high-water mark, the way requestbudget's
// ChargeTransient keeps it.
type meterProbe struct {
	walker int64
	peak   int64
	calls  int
	limit  int64
}

func (p *meterProbe) charge(n int64) error {
	p.walker += n
	return nil
}

func (p *meterProbe) transient(n int64) error {
	p.calls++
	if p.limit > 0 && n > p.limit {
		return errBudgetForTest
	}
	p.peak = max(p.peak, n)
	return nil
}

// growthSpy is the source under a metered decoder. At every Read it derives
// the decoder's read-buffer capacity, cap(p) + Buffered().Len(): both json
// builds read into buf[len:cap] with everything they hold in buf[:len], and
// the meter keeps cap(p) when it cuts p. When the capacity has changed, the
// decoder grew in refill/fetch before this Read, holding the old and the new
// buffer at once; the transient mark charged before this Read must cover
// both. The first buffer is made before any Read can charge (a constant 64
// or 512 bytes, inside meterBase) and is checked against the mark after the
// first Read instead.
type growthSpy struct {
	src     io.Reader
	dec     *json.Decoder
	probe   *meterProbe
	lastCap int
	need    float64
	short   string
}

func (s *growthSpy) Read(p []byte) (int, error) {
	held := s.dec.Buffered().(interface{ Len() int }).Len()
	capNow := cap(p) + held
	if capNow != s.lastCap {
		if s.lastCap > 0 {
			both := int64(s.lastCap + capNow)
			window := float64(s.probe.peak-meterBase) / meterFactor
			if window > 0 {
				s.need = max(s.need, float64(both-meterBase)/window)
			}
			if both > s.probe.peak && s.short == "" {
				s.short = fmt.Sprintf("growth %d -> %d (%d held) with %d charged before it", s.lastCap, capNow, held, s.probe.peak)
			}
		}
		s.lastCap = capNow
	}
	n, err := s.src.Read(p)
	if s.probe.peak < int64(capNow) && n > 0 && s.short == "" && s.probe.calls > 0 {
		s.short = fmt.Sprintf("buffer %d above the mark %d after a read", capNow, s.probe.peak)
	}
	return n, err
}

// meteredDecode decodes body with DecodeValue (or a whole-value Decode) over
// a metered decoder whose source is a growthSpy, and returns the probe, the
// spy and the bytes allocated by the decode. The source and the probe's
// funcs are made before the measured window.
func meteredDecode(body []byte, plain bool) (*meterProbe, *growthSpy, int64, error) {
	p := &meterProbe{}
	spy := &growthSpy{src: bytes.NewReader(body), probe: p}
	charge, transient := p.charge, p.transient
	var before, after runtime.MemStats
	var tree interface{}
	var err error
	runtime.ReadMemStats(&before)
	if plain {
		dec := NewChargedPlainDecoder(spy, transient)
		spy.dec = dec
		var v interface{}
		err = dec.Decode(&v)
		tree = v
	} else {
		dec := NewChargedDecoder(spy, transient)
		spy.dec = dec
		tree, err = DecodeValue(dec, DecodeOptions{Charge: charge})
	}
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(tree)
	return p, spy, int64(after.TotalAlloc - before.TotalAlloc), err
}

type meterShape struct {
	name   string
	body   func(size int) []byte
	run    func(size int) int
	plain  bool
	tokens bool
}

func frameAround(prefix, suffix string, size int, unit string) []byte {
	n := max(size-len(prefix)-len(suffix), len(unit))
	return []byte(prefix + strings.Repeat(unit, n/len(unit)) + suffix)
}

func repeatedArray(elem string, size int) []byte {
	n := max(size/(len(elem)+1), 1)
	return []byte("[" + strings.TrimSuffix(strings.Repeat(elem+",", n), ",") + "]")
}

// meterShapes are the C3 shapes: one whitespace run, one long string, one
// long number, many small values, nested arrays, escapes. run is the longest
// stretch of whitespace plus token the decoder must hold contiguously.
func meterShapes() []meterShape {
	whole := func(size int) int { return size }
	small := func(int) int { return 64 }
	return []meterShape{
		{"whitespace run", func(s int) []byte { return frameAround(`{"data":"x"`, `}`, s, " ") }, whole, false, false},
		{"one long string", func(s int) []byte { return frameAround(`{"data":"`, `"}`, s, "x") }, whole, false, false},
		{"one long number", func(s int) []byte { return frameAround(`{"data":`, `}`, s, "1") }, whole, false, false},
		{"many small values", func(s int) []byte { return repeatedArray("1", s) }, small, false, true},
		{"nested arrays", func(s int) []byte { return repeatedArray("[[1],[]]", s) }, small, false, true},
		{"escapes", func(s int) []byte { return frameAround(`{"data":"`, `"}`, s, `é\n\"`) }, whole, false, true},
		{"whole-value decode, whitespace", func(s int) []byte { return frameAround(`{"m":"x"`, `}`, s, "\t") }, whole, true, false},
		{"unicode escapes", func(s int) []byte { return frameAround(`{"data":"`, `"}`, s, `\`+`u00e9`) }, whole, false, true},
	}
}

// decoderSweepSizes returns 2^k-1 and 2^k+1 for the default exponents (they
// fit the package's 30 s under -race); PREST_CHARGE_SWEEP=1 sweeps every k up
// to 10 MiB, plus 10 MiB itself.
func decoderSweepSizes() []int {
	ks := []int{6, 12, 16}
	limit := 1<<16 + 1
	full := os.Getenv("PREST_CHARGE_SWEEP") == "1"
	if full {
		ks = ks[:0]
		for k := 4; k <= 23; k++ {
			ks = append(ks, k)
		}
		limit = 10 << 20
	}
	var sizes []int
	for _, k := range ks {
		for _, s := range []int{1<<k - 1, 1<<k + 1} {
			if s <= limit {
				sizes = append(sizes, s)
			}
		}
	}
	if full {
		sizes = append(sizes, 10<<20)
	}
	return sizes
}

// windowBound is the most the meter may charge for a body whose longest
// contiguous stretch is run: the decoder holds at most that stretch plus a
// chunk, and one read adds at most what it holds.
func windowBound(run int) int64 {
	return decoderBound(2 * (int64(run) + meterChunk))
}

// TestDecoderBufferCharged (C3): for every shape and size, under both json
// builds:
//   - every growth of the decoder's read buffer (old and new held at once,
//     made in refill/fetch before the next Read) is covered by the transient
//     mark charged before it (growthSpy);
//   - for the shapes whose memory is the decoder's buffer (a whitespace run,
//     a long string, number or escape run, a whole-value decode), what the
//     walker and the mark charge covers every byte the decode allocates,
//     TotalAlloc with the collector off, garbage of every growth included;
//   - the mark stays within decoderBound of the longest window.
//
// Shapes marked tokens (many small values, nested arrays, escaped strings)
// are logged, not held to TotalAlloc: json.Decoder.Token leaves short-lived
// garbage per token, and an escaped string a temporary unquote buffer, under
// both builds, that the walker's live-tree costs do not model (the walker is
// measured against the live heap, TestDecodeChargeCoversLiveHeap). Their
// buffer growths are still checked exactly. Measured (PREST_CHARGE_SWEEP=1,
// to 10 MiB): growth needs a factor of 3.00 (v1) and 3.32 (v2, property);
// TotalAlloc of the buffer shapes 4.00 (v1) and 4.00 (v2); escapes 5.20.
// decoderBound uses 4.25, 25% over the growth need. Fresh input per point;
// MemStats is process-wide, so it runs alone in a child process.
func TestDecoderBufferCharged(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	old := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(old) })
	worst := map[string]float64{}
	needAlloc := map[string]float64{}
	needGrowth := map[string]float64{}
	for _, shape := range meterShapes() {
		for _, size := range decoderSweepSizes() {
			runtime.GC()
			body := shape.body(size)
			p, spy, alloc, err := meteredDecode(body, shape.plain)
			require.NoError(t, err, "%s %d", shape.name, size)
			charged := p.walker + p.peak
			ratio := float64(charged) / float64(alloc)
			if w, ok := worst[shape.name]; !ok || ratio < w {
				worst[shape.name] = ratio
			}
			needAlloc[shape.name] = max(needAlloc[shape.name], neededFactor(p, alloc))
			needGrowth[shape.name] = max(needGrowth[shape.name], spy.need)
			require.Empty(t, spy.short, "%s, %d bytes", shape.name, len(body))
			if !shape.tokens {
				require.GreaterOrEqual(t, charged, alloc, "%s, %d bytes: charged %d (walker %d, transient %d) < allocated %d", shape.name, len(body), charged, p.walker, p.peak, alloc)
			}
			require.LessOrEqual(t, p.peak, windowBound(shape.run(len(body))), "%s, %d bytes: transient %d over the window bound", shape.name, len(body), p.peak)
			require.Positive(t, p.calls)
		}
	}
	for _, shape := range meterShapes() {
		t.Logf("%-32s charged/allocated %.3f; factor needed at base %d: growth %.3f, TotalAlloc %.3f (have %.2f)",
			shape.name, worst[shape.name], meterBase, needGrowth[shape.name], needAlloc[shape.name], meterFactor)
	}
}

// meterFactor is decoderBound's factor, meterFactorN / meterFactorD.
const meterFactor = float64(meterFactorN) / meterFactorD

// neededFactor is the factor a decode would have needed at meterBase for
// its transient charge alone to cover what the walker did not: the sweep's
// measurement for choosing meterFactor.
func neededFactor(p *meterProbe, alloc int64) float64 {
	window := float64(p.peak-meterBase) / meterFactor
	if window <= 0 {
		return 0
	}
	return float64(alloc-p.walker-meterBase) / window
}

// genMeterBody writes a random JSON value: whitespace runs, long and short
// strings with and without escapes, long numbers, literals and nesting.
func genMeterBody(r *rand.Rand, b *strings.Builder, depth, budget int) {
	ws := func() {
		if r.IntN(4) == 0 {
			b.WriteString(strings.Repeat([]string{" ", "\n", "\t", "\r"}[r.IntN(4)], r.IntN(6000)))
		}
	}
	ws()
	switch k := r.IntN(10); {
	case k < 2 && depth < 8:
		b.WriteByte('[')
		for i, n := 0, r.IntN(6); i < n && b.Len() < budget; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			genMeterBody(r, b, depth+1, budget)
		}
		ws()
		b.WriteByte(']')
	case k < 4 && depth < 8:
		b.WriteByte('{')
		for i, n := 0, r.IntN(6); i < n && b.Len() < budget; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			ws()
			fmt.Fprintf(b, `"k%d"`, r.IntN(1000))
			ws()
			b.WriteByte(':')
			genMeterBody(r, b, depth+1, budget)
		}
		ws()
		b.WriteByte('}')
	case k < 6:
		b.WriteByte('"')
		units := []string{"a", "é", `\n`, `\"`, `é`, `😀`}
		unit := units[r.IntN(len(units))]
		b.WriteString(strings.Repeat(unit, r.IntN(12000)/len(unit)))
		b.WriteByte('"')
	case k < 8:
		b.WriteString("-1")
		b.WriteString(strings.Repeat("7", r.IntN(3000)))
		if r.IntN(2) == 0 {
			b.WriteString(".5e10")
		}
	default:
		b.WriteString([]string{"true", "false", "null", "0"}[r.IntN(4)])
	}
	ws()
}

// longestStretch is the most bytes the decoder can hold contiguously for
// body: the longest pair of neighbouring stretches between structural bytes
// outside strings, plus the byte between them.
func longestStretch(body []byte) int {
	var stretches []int
	cur, inString, escaped := 0, false, false
	for _, c := range body {
		cur++
		switch {
		case inString && escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
		case !inString && strings.IndexByte("{}[],:", c) >= 0:
			stretches = append(stretches, cur)
			cur = 0
		}
	}
	stretches = append(stretches, cur)
	longest := stretches[0]
	for i := 1; i < len(stretches); i++ {
		longest = max(longest, stretches[i-1]+stretches[i])
	}
	return longest
}

// TestDecoderBufferChargedProperty (C3): 2000 generated bodies from a fixed
// seed hold the same inequalities as the sweep: charged covers allocated, and
// the transient mark stays within decoderBound of the longest stretch. It runs
// alone in a child process (measuredAlone).
func TestDecoderBufferChargedProperty(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	old := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(old) })
	r := rand.New(rand.NewPCG(20261223, 70))
	worst, need := 0.0, 0.0
	for i := range 2000 {
		if i%100 == 0 {
			runtime.GC()
		}
		var b strings.Builder
		genMeterBody(r, &b, 0, 48<<10)
		body := []byte(b.String())
		plain := i%5 == 0
		p, spy, alloc, err := meteredDecode(body, plain)
		var rangeErr *json.UnmarshalTypeError
		if !plain || !errors.As(err, &rangeErr) {
			// A whole-value decode without UseNumber refuses numbers past
			// float64 after reading them; the read is what is checked here.
			require.NoError(t, err, "body %d: %q", i, body[:min(len(body), 200)])
		}
		charged := p.walker + p.peak
		if ratio := float64(charged) / float64(alloc); i == 0 || ratio < worst {
			worst = ratio
		}
		need = max(need, spy.need)
		require.Empty(t, spy.short, "body %d (%d bytes)", i, len(body))
		run := longestStretch(body)
		if plain {
			// A whole-value Decode reads the whole value before it decodes.
			run = len(body)
		}
		require.LessOrEqual(t, p.peak, windowBound(run), "body %d (%d bytes): transient %d over the window bound", i, len(body), p.peak)
	}
	t.Logf("charged/allocated (TotalAlloc, token garbage included) %.3f; factor needed at base %d for growth: %.3f (have %.2f)", worst, meterBase, need, meterFactor)
}

// The meter hands the decoder at most one chunk per Read, so its charge is
// taken before the decoder can grow past it, and a refused charge stops the
// decode with the charger's error and nothing more read.
func TestChargedDecoderMeter(t *testing.T) {
	t.Parallel()

	t.Run("small windows are read one chunk at a time", func(t *testing.T) {
		t.Parallel()
		spy := &chunkSpy{r: bytes.NewReader(repeatedArray("1", 256<<10))}
		p := &meterProbe{}
		_, err := DecodeValue(NewChargedDecoder(spy, p.transient), DecodeOptions{})
		require.NoError(t, err)
		require.LessOrEqual(t, spy.largest, meterChunk)
		require.LessOrEqual(t, p.peak, windowBound(64))
	})

	// A long whitespace run or token is held whole by the decoder. Reads grow
	// with what it holds, so the decoder's rescans of a held whitespace run
	// stay linear: a few dozen reads for 4 MiB, not one per 4 KiB.
	t.Run("reads grow with the held window", func(t *testing.T) {
		t.Parallel()
		for _, plain := range []bool{false, true} {
			body := frameAround(`{"data":"x"`, `}`, 4<<20, " ")
			spy := &chunkSpy{r: bytes.NewReader(body)}
			p := &meterProbe{}
			var err error
			if plain {
				var v interface{}
				err = NewChargedPlainDecoder(spy, p.transient).Decode(&v)
			} else {
				_, err = DecodeValue(NewChargedDecoder(spy, p.transient), DecodeOptions{})
			}
			require.NoError(t, err)
			require.Less(t, spy.reads, 64, "plain=%v", plain)
			require.GreaterOrEqual(t, p.peak, decoderBound(4<<20-64))
		}
	})

	t.Run("a refused transient charge stops the decode", func(t *testing.T) {
		t.Parallel()
		for _, plain := range []bool{false, true} {
			body := frameAround(`{"data":"x"`, `}`, 1<<20, " ")
			spy := &chunkSpy{r: bytes.NewReader(body)}
			p := &meterProbe{limit: decoderBound(64 << 10)}
			var err error
			if plain {
				var v interface{}
				err = NewChargedPlainDecoder(spy, p.transient).Decode(&v)
			} else {
				_, err = DecodeValue(NewChargedDecoder(spy, p.transient), DecodeOptions{})
			}
			require.ErrorIs(t, err, errBudgetForTest)
			// A read is at most what the decoder already holds, into a
			// buffer the earlier charge covered, so reading stops within a
			// small multiple of the refused window, far short of the body.
			require.Less(t, spy.total, 256<<10, "reading stops near the refused window")
		}
	})

	t.Run("a nil transient decodes unmetered", func(t *testing.T) {
		t.Parallel()
		got, err := DecodeValue(NewChargedDecoder(strings.NewReader(`{"a":1.5}`), nil), DecodeOptions{})
		require.NoError(t, err)
		require.Equal(t, map[string]interface{}{"a": json.Number("1.5")}, got)
		var v map[string]interface{}
		require.NoError(t, NewChargedPlainDecoder(strings.NewReader(`{"a":1.5}`), nil).Decode(&v))
		require.Equal(t, map[string]interface{}{"a": 1.5}, v)
	})

	t.Run("the mark is only raised", func(t *testing.T) {
		t.Parallel()
		var seen []int64
		rec := func(n int64) error { seen = append(seen, n); return nil }
		body := []byte(`{"a":"` + strings.Repeat("x", 40<<10) + `","b":[` + strings.TrimSuffix(strings.Repeat("1,", 20<<10), ",") + `]}`)
		_, err := DecodeValue(NewChargedDecoder(bytes.NewReader(body), rec), DecodeOptions{})
		require.NoError(t, err)
		require.NotEmpty(t, seen)
		for i := 1; i < len(seen); i++ {
			require.Greater(t, seen[i], seen[i-1])
		}
	})

	t.Run("ChargeJSON meters its decoder through charge, increases only", func(t *testing.T) {
		t.Parallel()
		body := frameAround(`{"data":"`, `"}`, 256<<10, "x")
		c := &countingCharge{}
		require.NoError(t, ChargeJSON(body, c.charge))
		walk := &countingCharge{}
		_, err := DecodeValue(NewChargedDecoder(bytes.NewReader(body), nil), DecodeOptions{Charge: walk.charge})
		require.NoError(t, err)
		require.GreaterOrEqual(t, c.total-walk.total, decoderBound(int64(len(body))-16), "the string is held whole")
		require.LessOrEqual(t, c.total-walk.total, windowBound(len(body)))
	})

	t.Run("ChargeJSONMetered splits walker and decoder charges", func(t *testing.T) {
		t.Parallel()
		body := frameAround(`{"data":"`, `"}`, 256<<10, "x")
		p := &meterProbe{}
		require.NoError(t, ChargeJSONMetered(body, p.charge, p.transient, nil))
		require.Equal(t, int64(ValueCost+MapGroupCost+KeyCost+len("data")+ValueCost+len(body)-len(`{"data":""}`)), p.walker)
		require.GreaterOrEqual(t, p.peak, decoderBound(int64(len(body))-16), "the string is held whole")
		p = &meterProbe{limit: 1}
		require.ErrorIs(t, ChargeJSONMetered(body, p.charge, p.transient, nil), errBudgetForTest)
	})
}

type chunkSpy struct {
	r       io.Reader
	largest int
	total   int
	reads   int
}

func (s *chunkSpy) Read(p []byte) (int, error) {
	s.reads++
	s.largest = max(s.largest, len(p))
	n, err := s.r.Read(p)
	s.total += n
	return n, err
}

// stackEntry is one walker entry point run on a body nested depth levels,
// with r as its stack charger (r.dec is set when the entry exposes its
// decoder).
type stackEntry struct {
	name string
	body func(depth int) []byte
	run  func(body []byte, r *stackRecorder) error
}

func stackEntries() []stackEntry {
	var entries []stackEntry
	for _, s := range nestShapes() {
		entries = append(entries,
			stackEntry{"DecodeValue/" + s.name, s.body, func(body []byte, r *stackRecorder) error {
				r.dec = NewChargedDecoder(bytes.NewReader(body), nil)
				_, err := DecodeValue(r.dec, DecodeOptions{Stack: r.charge})
				return err
			}},
			stackEntry{"ChargeJSONMetered/" + s.name, s.body, func(body []byte, r *stackRecorder) error {
				return ChargeJSONMetered(body, nil, nil, r.charge)
			}})
	}
	return append(entries,
		stackEntry{"DecodeObject/objects", nestObjects, func(body []byte, r *stackRecorder) error {
			r.dec = NewChargedDecoder(bytes.NewReader(body), nil)
			_, err := DecodeObject(r.dec, DecodeOptions{Stack: r.charge})
			return err
		}},
		stackEntry{"DecodeArray/records of objects", func(depth int) []byte {
			if depth == 1 {
				return []byte("[]")
			}
			return []byte("[" + string(nestObjects(depth-1)) + "]")
		}, func(body []byte, r *stackRecorder) error {
			r.dec = NewChargedDecoder(bytes.NewReader(body), nil)
			_, err := DecodeArray(r.dec, 1, DecodeOptions{Stack: r.charge})
			return err
		}})
}

// TestNestingStackCharged (S70, AC-15): every walker entry point charges the
// stack a body's nesting grows, StackBound of the levels it is about to
// allow, before it reads below the level it has entered; at every sampled
// depth the mark covers 1.5x the stack the walkers really grow there; the free
// levels charge nothing and fit in 64 KiB (1.5x measured); a refused charge
// stops the walker at once; and on 500 generated nestings (seed 1) the charge
// precedes the deeper levels and covers every later reader of the value.
// It measures stacks, so it runs alone in a child process (measuredAlone).
// Time budget: 2 s under -race.
func TestNestingStackCharged(t *testing.T) {
	if !measuredAlone(t) {
		return
	}
	t.Run("charges precede the deeper levels and cover the depth", func(t *testing.T) {
		for _, e := range stackEntries() {
			for _, d := range append([]int{1, StackFreeLevels}, stackSampleDepths...) {
				body := e.body(d)
				r := &stackRecorder{}
				require.NoError(t, e.run(body, r), "%s at %d", e.name, d)
				requireChargesPrecede(t, body, r, d)
				if d <= StackFreeLevels {
					require.Empty(t, r.charges, "%s: no stack charge within the free levels", e.name)
					continue
				}
				require.GreaterOrEqual(t, r.mark(), StackBound(d), "%s at %d", e.name, d)
				prev := StackFreeLevels
				for k, l := range expectedStackLevels(d) {
					refused := &stackRecorder{refuseAt: k + 1}
					err := e.run(poisonBelow(body, prev), refused)
					require.ErrorIs(t, err, requestbudget.ErrExhausted, "%s at %d: charge %d must come before level %d is read", e.name, d, k+1, prev+2)
					require.Len(t, refused.charges, k+1, "%s: the walker stops at the refusal", e.name)
					prev = l
				}
			}
		}
	})

	t.Run("a refused first charge stops before level 33", func(t *testing.T) {
		for _, e := range stackEntries() {
			body := poisonBelow(e.body(MaxDepth), 31)
			r := &stackRecorder{refuseAt: 1}
			err := e.run(body, r)
			require.ErrorIs(t, err, requestbudget.ErrExhausted, e.name)
			require.Contains(t, err.Error(), "batchvalues: charge refused", e.name)
			require.Len(t, r.charges, 1, e.name)
		}
	})

	t.Run("the bound covers 1.5x the walkers' measured stack", func(t *testing.T) {
		for _, reader := range stackReaders() {
			for _, s := range nestShapes() {
				free := measureStack(t, func() { reader.read(t, s.body(StackFreeLevels)) })
				require.LessOrEqual(t, 3*free/2, int64(64<<10), "%s %s: the free levels fit in the fill segment", reader.name, s.name)
				for _, d := range stackSampleDepths {
					body := s.body(d)
					got := measureStack(t, func() { reader.read(t, body) })
					t.Logf("%-24s %-8s depth %5d: stack %8d, bound %9d, 1.5x/bound %s", reader.name, s.name, d, got, StackBound(d), stackRatio(got, StackBound(d)))
					require.LessOrEqual(t, 3*got/2, StackBound(d), "%s %s at depth %d", reader.name, s.name, d)
				}
			}
		}
	})

	t.Run("generated nestings: the charge precedes and covers every reader", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(1, 1))
		for i := 0; i < 500; i++ {
			d := logDepth(rng)
			body := randomNest(rng, d)
			r := &stackRecorder{dec: NewChargedDecoder(bytes.NewReader(body), nil)}
			v, err := DecodeValue(r.dec, DecodeOptions{Stack: r.charge})
			require.NoError(t, err, "body %d at depth %d", i, d)
			requireChargesPrecede(t, body, r, d)
			// A fixed sample of 32 bodies (every 16th) is measured; the free
			// levels need no charge to compare against.
			if i%16 != 0 || d <= StackFreeLevels {
				continue
			}
			for _, reader := range stackReaders() {
				got := measureStack(t, func() { reader.read(t, body) })
				require.LessOrEqual(t, 3*got/2, StackBound(d), "%s on body %d at depth %d", reader.name, i, d)
				require.LessOrEqual(t, 3*got/2, r.mark(), "%s on body %d: covered by the walker's mark", reader.name, i)
			}
			var encErr error
			got := measureStack(t, func() { _, encErr = EncodeJSON(v, func(int64) error { return nil }) })
			require.NoError(t, encErr)
			require.LessOrEqual(t, 3*got/2, r.mark(), "EncodeJSON on body %d: covered by the walker's mark", i)
		}
	})
}
