package rowbudget

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/prest/prest/v2/dberr"
)

type ctxKey struct{}

type Budget struct {
	max       int64
	remaining atomic.Int64
}

func New(max int) *Budget {
	if max < 0 {
		max = 0
	}
	b := &Budget{max: int64(max)}
	b.remaining.Store(int64(max))
	return b
}

func WithBudget(ctx context.Context, b *Budget) context.Context {
	return context.WithValue(ctx, ctxKey{}, b)
}

func FromContext(ctx context.Context) (*Budget, bool) {
	b, ok := ctx.Value(ctxKey{}).(*Budget)
	if !ok || b == nil {
		return nil, false
	}
	return b, true
}

func (b *Budget) Reserve(n int) (granted int, err error) {
	if b == nil {
		return n, nil
	}
	if n < 0 {
		return 0, fmt.Errorf("negative reservation %d: %w", n, dberr.ErrTooManyRows)
	}
	for {
		cur := b.remaining.Load()
		take := int64(n)
		if take > cur {
			take = cur
		}
		if b.remaining.CompareAndSwap(cur, cur-take) {
			return int(take), nil
		}
	}
}

func (b *Budget) Settle(granted, used int) error {
	if b == nil {
		return nil
	}
	if granted < 0 || used < 0 {
		if granted > 0 {
			b.release(int64(granted))
		}
		return fmt.Errorf("negative settlement: %w", dberr.ErrTooManyRows)
	}
	if used > granted {
		b.release(int64(granted))
		return dberr.ErrTooManyRows
	}
	b.release(int64(granted - used))
	return nil
}

func (b *Budget) Remaining() int {
	if b == nil {
		return 0
	}
	return int(b.remaining.Load())
}

func (b *Budget) release(n int64) {
	if n > 0 {
		b.remaining.Add(n)
	}
}
