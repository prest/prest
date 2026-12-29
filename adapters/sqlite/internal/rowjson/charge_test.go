package rowjson

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
)

type recorder struct {
	limit     int64
	used      int64
	transient int64
}

func (r *recorder) Charge(n int64) error {
	if r.used+n > r.limit {
		return requestbudget.ErrExhausted
	}
	r.used += n
	return nil
}

func (r *recorder) ChargeTransient(n int64) error {
	if n > r.limit {
		return requestbudget.ErrExhausted
	}
	r.transient += n
	return nil
}

func refuseAt(call int, calls *int) func(int64) error {
	return func(int64) error {
		*calls++
		if *calls == call {
			return requestbudget.ErrExhausted
		}
		return nil
	}
}

func TestRefusedRowStopsTheScan(t *testing.T) {
	t.Parallel()
	for _, call := range []int{1, 2, 3} {
		calls := 0
		rows := queryRows(t, typedRows("INTEGER", int64(1), int64(2), int64(3), int64(4)))
		buf, n, more, err := Array(rows, 10, refuseAt(call, &calls))
		require.ErrorIs(t, err, requestbudget.ErrExhausted)
		require.Nil(t, buf)
		require.Zero(t, n)
		require.False(t, more)
		require.Equal(t, call, calls)
		left := 0
		for rows.Next() {
			left++
		}
		require.Equal(t, min(4, 5-call), left)
	}
}

func TestRefusedOutput(t *testing.T) {
	t.Parallel()
	calls := 0
	buf, n, _, err := Array(queryRows(t, typedRows("INTEGER", int64(1))), 10, refuseAt(3, &calls))
	require.ErrorIs(t, err, requestbudget.ErrExhausted)
	require.Nil(t, buf)
	require.Zero(t, n)

	calls = 0
	buf, err = Object(queryRows(t, typedRows("INTEGER", int64(1))), refuseAt(3, &calls))
	require.ErrorIs(t, err, requestbudget.ErrExhausted)
	require.Nil(t, buf)

	calls = 0
	c := NewCollector(refuseAt(1, &calls))
	buf, err = c.Bytes()
	require.ErrorIs(t, err, requestbudget.ErrExhausted)
	require.Nil(t, buf)
}

func TestRefusedOutputIsNotAllocated(t *testing.T) {
	const size = 8 << 20
	value := []any{strings.Repeat("a", size)}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	buf, err := Marshal(value, func(int64) error { return requestbudget.ErrExhausted })
	runtime.ReadMemStats(&after)
	require.ErrorIs(t, err, requestbudget.ErrExhausted)
	require.Nil(t, buf)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(size/2))
}

func TestOutputChargeCoversOutput(t *testing.T) {
	t.Parallel()
	var total int64
	buf, err := Marshal([]any{strings.Repeat("<", 100<<10)}, func(n int64) error {
		total += n
		return nil
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, total, int64(len(buf)))
}

func TestRowChargeCoversBlobHex(t *testing.T) {
	t.Parallel()
	const size = 100 << 10
	var charges []int64
	_, err := Object(queryRows(t, typedRows("BLOB", []byte(strings.Repeat("x", size)))), func(n int64) error {
		charges = append(charges, n)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, charges, 3)
	require.GreaterOrEqual(t, charges[1], int64(5*size))
}

func TestReadBack(t *testing.T) {
	t.Parallel()
	require.NoError(t, ReadBack(context.Background())(1<<40))

	r := &recorder{limit: 10}
	charge := ReadBack(requestbudget.With(context.Background(), r))
	require.NoError(t, charge(4))
	require.Equal(t, int64(4), r.used)
	err := charge(100)
	require.ErrorIs(t, err, requestbudget.ErrExhausted)
	require.True(t, errors.Is(err, errReadBackCharge))
}

func TestChargeSend(t *testing.T) {
	t.Parallel()
	require.NoError(t, ChargeSend(context.Background(), "SELECT 1", nil))

	r := &recorder{limit: 1 << 20}
	ctx := requestbudget.With(context.Background(), r)
	params := []any{"abcd", []byte("abc"), int64(1), nil}
	require.NoError(t, ChargeSend(ctx, "SELECT ?", params))
	require.Equal(t, int64(2*8+3*7+64*4+16<<10), r.transient)
	require.Zero(t, r.used)

	err := ChargeSend(ctx, "SELECT ?", []any{strings.Repeat("a", 1<<20)})
	require.ErrorIs(t, err, requestbudget.ErrExhausted)
	require.ErrorIs(t, err, errSendCharge)
}

func TestReadAllocBound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		description string
		n, want     int64
	}{
		{"far below zero counts as empty", -4096, 16},
		{"just below zero counts as empty", -1, 16},
		{"empty", 0, 16},
		{"below a whole quarter", 3, 19},
		{"a whole quarter", 4, 21},
		{"last small size", 32 << 10, 40976},
		{"first large size", 32<<10 + 1, 40961},
		{"large size", 1 << 20, 1056768},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, readAllocBound(tc.n))
		})
	}
}

func TestValueCost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		description string
		value       any
		kind        string
		want        int64
	}{
		{"text", "abcd", "TEXT", 58},
		{"text without a declared type", "abcd", "", 58},
		{"json text is also scanned", "abcd", "JSON", 314},
		{"jsonb text is also scanned", "abcd", "JSONB", 314},
		{"empty json text is also scanned", "", "JSON", 304},
		{"last small text", strings.Repeat("a", 32<<10), "TEXT", 81968},
		{"first large text", strings.Repeat("a", 32<<10+1), "TEXT", 81938},
		{"blob and its hex", []byte("abcd"), "BLOB", 93},
		{"blob in a json column is not scanned", []byte("abcd"), "JSON", 93},
		{"empty blob", []byte{}, "BLOB", 68},
		{"integer", int64(1), "INTEGER", 64},
		{"null in a json column", nil, "JSON", 64},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, valueCost(tc.value, tc.kind))
		})
	}

	// The row itself, two columns, a JSON text and an integer.
	require.Equal(t, int64(48+2*112+314+64), rowCost([]any{"abcd", int64(1)}, []string{"JSON", "INTEGER"}))
}
