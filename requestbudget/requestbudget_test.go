package requestbudget

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type recordingCharger struct {
	total int64
	err   error
}

func (c *recordingCharger) Charge(n int64) error {
	if c.err != nil {
		return c.err
	}
	c.total += n
	return nil
}

// From returns the charger installed by With, and a no-op charger otherwise.
func TestWithAndFrom(t *testing.T) {
	t.Parallel()

	require.NoError(t, From(context.Background()).Charge(1<<40))

	rec := &recordingCharger{}
	ctx := With(context.Background(), rec)
	require.NoError(t, From(ctx).Charge(7))
	require.NoError(t, From(ctx).Charge(5))
	require.Equal(t, int64(12), rec.total)

	failing := &recordingCharger{err: ErrExhausted}
	require.True(t, errors.Is(From(With(ctx, failing)).Charge(1), ErrExhausted))

	require.NoError(t, From(With(context.Background(), nil)).Charge(1))
}

type reservingCharger struct {
	recordingCharger
	reserved int64
}

func (c *reservingCharger) ReserveAfterBody(n int64)  { c.reserved += n }
func (c *reservingCharger) ReleaseReserve(keep int64) { c.reserved = min(c.reserved, keep) }

// Lookup reports whether a charger was installed, so a bodiless request
// (no charger) can be told apart from a charged one.
func TestLookup(t *testing.T) {
	t.Parallel()

	c, ok := Lookup(context.Background())
	require.False(t, ok)
	require.Nil(t, c)

	c, ok = Lookup(With(context.Background(), nil))
	require.False(t, ok, "a nil charger is no charger")
	require.Nil(t, c)

	rec := &reservingCharger{}
	c, ok = Lookup(With(context.Background(), rec))
	require.True(t, ok)
	require.Same(t, rec, c)

	r, isReserver := c.(Reserver)
	require.True(t, isReserver)
	r.ReserveAfterBody(8)
	r.ReleaseReserve(3)
	require.Equal(t, int64(3), rec.reserved)

	_, plain := Charger(&recordingCharger{}).(Reserver)
	require.False(t, plain)
}

type markingCharger struct {
	recordingCharger
	marks []int64
	err   error
}

func (c *markingCharger) ChargeTransient(n int64) error {
	c.marks = append(c.marks, n)
	return c.err
}

// ChargeTransient goes to a charger's transient mark when it keeps one, and
// falls back to a cumulative Charge otherwise; TransientFunc binds either.
func TestChargeTransient(t *testing.T) {
	t.Parallel()

	marking := &markingCharger{}
	require.NoError(t, ChargeTransient(marking, 7))
	require.NoError(t, TransientFunc(marking)(9))
	require.Equal(t, []int64{7, 9}, marking.marks)
	require.Zero(t, marking.total, "a transient mark is not a cumulative charge")

	refusing := &markingCharger{err: ErrExhausted}
	require.ErrorIs(t, TransientFunc(refusing)(1), ErrExhausted)

	plain := &recordingCharger{}
	require.NoError(t, ChargeTransient(plain, 5))
	require.NoError(t, TransientFunc(plain)(6))
	require.Equal(t, int64(11), plain.total, "without a mark every transient charge is cumulative")

	failing := &recordingCharger{err: errors.New("refused")}
	require.EqualError(t, TransientFunc(failing)(1), "refused")
}

type stackCharger struct {
	markingCharger
	stack []int64
	err   error
}

func (c *stackCharger) ChargeStack(n int64) error {
	c.stack = append(c.stack, n)
	return c.err
}

// ChargeStack (S113, C6) goes to a charger's stack mark when it keeps one,
// never to its transient mark or its cumulative charge, and falls back to a
// cumulative Charge otherwise; StackFunc binds either, and the charger From
// returns without a budget accepts every stack charge.
func TestChargeStack(t *testing.T) {
	t.Parallel()

	stacking := &stackCharger{}
	require.NoError(t, ChargeStack(stacking, 7))
	require.NoError(t, StackFunc(stacking)(9))
	require.Equal(t, []int64{7, 9}, stacking.stack)
	require.Empty(t, stacking.marks, "a stack charge is not a transient mark")
	require.Zero(t, stacking.total, "a stack charge is not a cumulative charge")

	refusing := &stackCharger{err: ErrExhausted}
	require.ErrorIs(t, StackFunc(refusing)(1), ErrExhausted)

	plain := &recordingCharger{}
	require.NoError(t, ChargeStack(plain, 5))
	require.NoError(t, StackFunc(plain)(6))
	require.Equal(t, int64(11), plain.total, "without a stack mark every stack charge is cumulative")

	failing := &recordingCharger{err: errors.New("refused")}
	require.EqualError(t, StackFunc(failing)(1), "refused")

	require.NoError(t, StackFunc(From(context.Background()))(1<<40), "no budget accepts any stack charge")
}
