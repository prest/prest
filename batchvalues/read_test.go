package batchvalues

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// readEvent is one call a ReadAllCharged makes, in order: a charge, a
// transient charge, or a Read of the source with the heap allocated so far.
type readEvent struct {
	kind string
	n    int64
}

type readLog struct {
	events    []readEvent
	refuseAt  string
	refuseMin int64
}

func (l *readLog) record(kind string, n int64) error {
	l.events = append(l.events, readEvent{kind, n})
	if l.refuseAt == kind && n >= l.refuseMin {
		return errBudgetForTest
	}
	return nil
}

func (l *readLog) charge(n int64) error    { return l.record("charge", n) }
func (l *readLog) transient(n int64) error { return l.record("transient", n) }

// hiddenLen hides the source's Len, forcing the growth path.
type hiddenLen struct{ r io.Reader }

func (h hiddenLen) Read(p []byte) (int, error) { return h.r.Read(p) }

// lyingLen reports a Len that differs from what it then returns.
type lyingLen struct {
	r   io.Reader
	len int
}

func (l *lyingLen) Read(p []byte) (int, error) { return l.r.Read(p) }
func (l *lyingLen) Len() int                   { return l.len }

func allocsOf(fn func()) int64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc - before.TotalAlloc)
}

// With Len on the source, ReadAllCharged charges exactly Len before it
// allocates, makes exactly that, and confirms the source is at its end.
func TestReadAllChargedExact(t *testing.T) {
	body := bytes.Repeat([]byte("abc"), 400000)

	t.Run("charges Len then allocates exactly", func(t *testing.T) {
		log := &readLog{}
		got, err := ReadAllCharged(bytes.NewReader(body), log.charge, log.transient)
		require.NoError(t, err)
		require.Equal(t, body, got)
		require.Equal(t, len(body), cap(got))
		require.Equal(t, []readEvent{{"charge", int64(len(body))}}, log.events)
	})

	t.Run("a refused charge allocates nothing of the body's size", func(t *testing.T) {
		big := bytes.NewReader(bytes.Repeat([]byte(" "), 4<<20))
		var err error
		alloc := allocsOf(func() {
			_, err = ReadAllCharged(big, (&readLog{refuseAt: "charge"}).charge, nil)
		})
		require.ErrorIs(t, err, errBudgetForTest)
		require.Less(t, alloc, int64(64<<10))
		require.Equal(t, 4<<20, big.Len(), "nothing was read")
	})

	t.Run("an empty source charges nothing", func(t *testing.T) {
		log := &readLog{}
		got, err := ReadAllCharged(bytes.NewReader(nil), log.charge, log.transient)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("a source longer than its Len is refused", func(t *testing.T) {
		_, err := ReadAllCharged(&lyingLen{r: bytes.NewReader(body), len: 10}, (&readLog{}).charge, nil)
		require.ErrorIs(t, err, ErrLongerThanLen)
	})

	t.Run("a source shorter than its Len is an unexpected EOF", func(t *testing.T) {
		_, err := ReadAllCharged(&lyingLen{r: bytes.NewReader(body[:5]), len: 10}, (&readLog{}).charge, nil)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	})

	t.Run("a read error after the body is returned", func(t *testing.T) {
		src := &lyingLen{r: io.MultiReader(bytes.NewReader(body[:10]), iotestErr{}), len: 10}
		_, err := ReadAllCharged(src, (&readLog{}).charge, nil)
		require.ErrorIs(t, err, errReadForTest)
	})
}

var errReadForTest = errors.New("read failed for test")

type iotestErr struct{}

func (iotestErr) Read([]byte) (int, error) { return 0, errReadForTest }

// Without Len, each growth step charges the old and the new capacity as
// transient before it makes the new buffer, and the final capacity is
// charged when the read ends.
func TestReadAllChargedGrowth(t *testing.T) {
	t.Run("transient before each make, the final capacity at the end", func(t *testing.T) {
		body := []byte(strings.Repeat("xyz", 100000))
		log := &readLog{}
		got, err := ReadAllCharged(hiddenLen{bytes.NewReader(body)}, log.charge, log.transient)
		require.NoError(t, err)
		require.Equal(t, body, got)
		require.NotEmpty(t, log.events)
		last := log.events[len(log.events)-1]
		require.Equal(t, readEvent{"charge", int64(cap(got))}, last)
		var prevCap int64
		for _, ev := range log.events[:len(log.events)-1] {
			require.Equal(t, "transient", ev.kind)
			require.Greater(t, ev.n, prevCap, "each step charges old plus new")
			newCap := ev.n - prevCap
			require.GreaterOrEqual(t, newCap, 2*prevCap)
			prevCap = newCap
		}
		require.Equal(t, int64(cap(got)), prevCap)
	})

	t.Run("allocation stays within the transient charge", func(t *testing.T) {
		body := bytes.Repeat([]byte("q"), 3<<20+7)
		log := &readLog{}
		var got []byte
		alloc := allocsOf(func() {
			got, _ = ReadAllCharged(hiddenLen{bytes.NewReader(body)}, log.charge, log.transient)
		})
		require.Equal(t, body, got)
		var peak int64
		for _, ev := range log.events {
			if ev.kind == "transient" {
				peak = max(peak, ev.n)
			}
		}
		var steps int64
		for _, ev := range log.events {
			if ev.kind == "transient" {
				steps += ev.n
			}
		}
		require.LessOrEqual(t, alloc, steps, "every buffer made was charged first")
		require.GreaterOrEqual(t, peak, int64(len(body)))
	})

	t.Run("a refused growth stops the read before the make", func(t *testing.T) {
		big := bytes.NewReader(bytes.Repeat([]byte("q"), 8<<20))
		log := &readLog{refuseAt: "transient", refuseMin: 1 << 20}
		var err error
		alloc := allocsOf(func() {
			_, err = ReadAllCharged(hiddenLen{big}, log.charge, log.transient)
		})
		require.ErrorIs(t, err, errBudgetForTest)
		var accepted int64
		for _, ev := range log.events[:len(log.events)-1] {
			accepted += ev.n
		}
		require.LessOrEqual(t, alloc, accepted, "the refused buffer was never made")
		require.Less(t, alloc, int64(2<<20))
	})

	t.Run("a refused final charge returns the error", func(t *testing.T) {
		log := &readLog{refuseAt: "charge"}
		_, err := ReadAllCharged(hiddenLen{strings.NewReader("abc")}, log.charge, log.transient)
		require.ErrorIs(t, err, errBudgetForTest)
	})

	t.Run("a read error is returned", func(t *testing.T) {
		_, err := ReadAllCharged(hiddenLen{io.MultiReader(strings.NewReader("abc"), iotestErr{})}, (&readLog{}).charge, nil)
		require.ErrorIs(t, err, errReadForTest)
	})
}
