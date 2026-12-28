package mysql

import (
	"net/http"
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

// The engine's body walkers charge the request's stack mark (S116): every
// body decode passes the charger in the request's context as the stack
// charger, so a body nested 100 levels records at least StackBound(100)
// before the parse returns. Parsing touches no database.
func TestBodyDecodeOptionsChargeStack(t *testing.T) {
	const depth = 100
	nested := strings.Repeat("[", depth-1) + strings.Repeat("]", depth-1)
	record := `{"c":` + nested + `}`
	a := New(testCfg()).(*Adapter)
	parses := map[string]struct {
		method string
		body   string
		parse  func(r *http.Request) error
	}{
		"ParseInsertRequest": {http.MethodPost, record, func(r *http.Request) error {
			_, _, _, err := a.ParseInsertRequest(r)
			return err
		}},
		"ParseBatchInsertRequest": {http.MethodPost, "[" + record + "]", func(r *http.Request) error {
			_, _, _, err := a.ParseBatchInsertRequest(r)
			return err
		}},
		"SetByRequest": {http.MethodPatch, record, func(r *http.Request) error {
			_, _, err := a.SetByRequest(r, 1)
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
