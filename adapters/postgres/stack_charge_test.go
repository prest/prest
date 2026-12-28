package postgres

import (
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/requestbudget"
)

// stackRecorder admits every charge and records the stack marks: how many
// were charged and the highest one.
type stackRecorder struct {
	mu     sync.Mutex
	stacks int
	peak   int64
}

func (c *stackRecorder) Charge(int64) error          { return nil }
func (c *stackRecorder) ChargeTransient(int64) error { return nil }

func (c *stackRecorder) ChargeStack(n int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stacks++
	c.peak = max(c.peak, n)
	return nil
}

func (c *stackRecorder) snapshot() (int, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stacks, c.peak
}

// nestedValue is a JSON value nested depth levels of arrays.
func nestedValue(depth int) string {
	return strings.Repeat("[", depth) + strings.Repeat("]", depth)
}

// The engine's body walkers charge the request's stack mark (S116): every
// body decode passes the charger in the request's context as the stack
// charger, so a body nested 100 levels records at least StackBound(100)
// before the parse returns. Parsing touches no database.
func TestBodyDecodeOptionsChargeStack(t *testing.T) {
	const depth = 100
	record := `{"c":` + nestedValue(depth-1) + `}`
	adapter := testAdapter()
	parses := map[string]struct {
		method string
		body   string
		parse  func(r *http.Request) error
	}{
		"ParseInsertRequest": {http.MethodPost, record, func(r *http.Request) error {
			_, _, _, err := adapter.ParseInsertRequest(r)
			return err
		}},
		"ParseBatchInsertRequest": {http.MethodPost, "[" + record + "]", func(r *http.Request) error {
			_, _, _, err := adapter.ParseBatchInsertRequest(r)
			return err
		}},
		"SetByRequest": {http.MethodPatch, record, func(r *http.Request) error {
			_, _, err := adapter.SetByRequest(r, 1)
			return err
		}},
	}
	for name, p := range parses {
		t.Run(name, func(t *testing.T) {
			c := &stackRecorder{}
			_ = p.parse(chargedRequest(p.method, []byte(p.body), c))
			stacks, peak := c.snapshot()
			require.Positive(t, stacks, "the walker must charge the request's stack mark")
			require.GreaterOrEqual(t, peak, batchvalues.StackBound(depth))
		})
	}

	t.Run("options forward to the request charger", func(t *testing.T) {
		c := &stackRecorder{}
		opts := bodyDecodeOptions(chargedRequest(http.MethodPost, nil, c))
		require.NotNil(t, opts.Stack)
		require.NoError(t, opts.Stack(4096))
		stacks, peak := c.snapshot()
		require.Equal(t, 1, stacks)
		require.Equal(t, int64(4096), peak)
	})

	t.Run("a charger without a stack mark admits it", func(t *testing.T) {
		opts := bodyDecodeOptions(chargedRequest(http.MethodPost, nil, requestbudget.From(t.Context())))
		require.NotNil(t, opts.Stack)
		require.NoError(t, opts.Stack(4096))
	})
}

// stackGoroutineStart is the stack a new goroutine starts with.
const stackGoroutineStart = 8 << 10

// measureStack runs fn on a fresh goroutine with the collector off and
// returns the stack that goroutine holds once fn has returned: its starting
// stack plus the growth runtime.MemStats.StackInuse records while fn runs.
// With the collector off nothing shrinks a stack, and a stack outgrown during
// fn is freed at once, so the delta is the size the deepest point of fn
// needed; anything else growing a stack meanwhile only adds to the reading.
// Copied from batchvalues/stack_test.go. Not safe to run in parallel.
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
	return max(<-done, 0) + stackGoroutineStart
}

// nestedSlice is an []any nested depth levels, as a decoded body value.
func nestedSlice(depth int) []any {
	v := []any{}
	for range depth - 1 {
		v = []any{v}
	}
	return v
}

// sliceToJSONList is the other walker that recurses over a decoded body
// value (SetByRequest's slice values; its measurer and its writer each recurse
// once per level). Its stack must stay within what the decode walker charged
// for that depth (S116): 1.5x the measured stack is at most
// batchvalues.StackBound(depth) at every sampled depth up to the deepest a
// walker admits.
func TestSliceToJSONListNestingCharged(t *testing.T) {
	for _, depth := range []int{batchvalues.StackFreeLevels + 1, 64, 256, 1024, 4096, batchvalues.MaxDepth - 2} {
		value := nestedSlice(depth)
		var err error
		measured := measureStack(func() { _, err = sliceToJSONList(value, nil) })
		require.NoError(t, err)
		bound := batchvalues.StackBound(depth)
		t.Logf("depth %5d: measured stack %8d, bound %8d, 1.5x measured / bound %.3f",
			depth, measured, bound, 1.5*float64(measured)/float64(max(bound, 1)))
		if 3*measured > 2*bound {
			t.Errorf("depth %d: 1.5 x measured stack %d exceeds StackBound %d", depth, measured, bound)
		}
	}
}
