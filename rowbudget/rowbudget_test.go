package rowbudget

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/dberr"
)

func TestBudgetReserveSettle(t *testing.T) {
	t.Parallel()

	b := New(10)
	granted, err := b.Reserve(10)
	require.NoError(t, err)
	assert.Equal(t, 10, granted)
	assert.Equal(t, 0, b.Remaining())

	require.NoError(t, b.Settle(10, 4))
	assert.Equal(t, 6, b.Remaining())

	granted, err = b.Reserve(10)
	require.NoError(t, err)
	assert.Equal(t, 6, granted)

	err = b.Settle(6, 7)
	require.ErrorIs(t, err, dberr.ErrTooManyRows)
	assert.Equal(t, 6, b.Remaining())

	granted, err = b.Reserve(-1)
	require.ErrorIs(t, err, dberr.ErrTooManyRows)
	assert.Equal(t, 0, granted)
	assert.Equal(t, 6, b.Remaining())
}

func TestBudgetSettleNegative(t *testing.T) {
	t.Parallel()

	b := New(10)
	granted, err := b.Reserve(5)
	require.NoError(t, err)
	require.ErrorIs(t, b.Settle(granted, -1), dberr.ErrTooManyRows)
	assert.Equal(t, 10, b.Remaining())

	require.ErrorIs(t, b.Settle(-1, 0), dberr.ErrTooManyRows)
	assert.Equal(t, 10, b.Remaining())
}

func TestBudgetZeroGrant(t *testing.T) {
	t.Parallel()

	b := New(0)
	granted, err := b.Reserve(5)
	require.NoError(t, err)
	assert.Equal(t, 0, granted)
	require.NoError(t, b.Settle(0, 0))
	require.ErrorIs(t, b.Settle(0, 1), dberr.ErrTooManyRows)
	assert.Equal(t, 0, b.Remaining())

	neg := New(-3)
	granted, err = neg.Reserve(5)
	require.NoError(t, err)
	assert.Equal(t, 0, granted)
	assert.Equal(t, 0, neg.Remaining())
}

func TestFromContextNil(t *testing.T) {
	t.Parallel()

	_, ok := FromContext(context.Background())
	assert.False(t, ok)

	var nilBudget *Budget
	_, ok = FromContext(WithBudget(context.Background(), nilBudget))
	assert.False(t, ok)

	assert.Equal(t, 0, nilBudget.Remaining())
	granted, err := nilBudget.Reserve(7)
	require.NoError(t, err)
	assert.Equal(t, 7, granted)
	assert.NoError(t, nilBudget.Settle(7, 100))

	real := New(3)
	got, ok := FromContext(WithBudget(context.Background(), real))
	require.True(t, ok)
	assert.Same(t, real, got)
}

func TestBudgetConcurrentReserveSettle(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, used int, wantOK int64, wantRemaining int) {
		b := New(50)
		var ok, refused atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 100; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				g, err := b.Reserve(1)
				if err != nil {
					t.Error(err)
					return
				}
				if err := b.Settle(g, used); err != nil {
					refused.Add(1)
					return
				}
				ok.Add(1)
			}()
		}
		close(start)
		wg.Wait()
		assert.Equal(t, wantOK, ok.Load())
		assert.Equal(t, 100-wantOK, refused.Load())
		assert.Equal(t, wantRemaining, b.Remaining())
	}

	t.Run("each statement keeps a row", func(t *testing.T) {
		run(t, 1, 50, 0)
	})
	t.Run("no statement keeps a row", func(t *testing.T) {
		run(t, 0, 100, 50)
	})
}
