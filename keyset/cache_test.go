package keyset

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type clock struct{ at time.Time }

func (c *clock) now() time.Time          { return c.at }
func (c *clock) advance(d time.Duration) { c.at = c.at.Add(d) }

func newClock() *clock { return &clock{at: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)} }

func refOf(i int) Ref { return Ref{Database: "db", Schema: "public", Table: fmt.Sprintf("t%d", i)} }

func keyed(name string) Table {
	return Table{Key: []string{name}, Columns: plainColumns(name)}
}

func TestCache(t *testing.T) {
	t.Parallel()

	t.Run("an entry lives for its time and no longer", func(t *testing.T) {
		t.Parallel()
		at := newClock()
		cache := NewCache(at.now)
		_, ok := cache.Get(refOf(1))
		require.False(t, ok)

		cache.Put(refOf(1), keyed("id"))
		at.advance(cacheTTL - time.Nanosecond)
		got, ok := cache.Get(refOf(1))
		require.True(t, ok)
		require.Equal(t, keyed("id"), got)

		// reading does not extend it
		at.advance(time.Nanosecond)
		got, ok = cache.Get(refOf(1))
		require.False(t, ok)
		require.Zero(t, got)
	})

	t.Run("a table without a key is an entry", func(t *testing.T) {
		t.Parallel()
		cache := NewCache(newClock().now)
		cache.Put(refOf(1), Table{})
		got, ok := cache.Get(refOf(1))
		require.True(t, ok)
		require.Zero(t, got)
	})

	t.Run("database, schema and table all count", func(t *testing.T) {
		t.Parallel()
		cache := NewCache(newClock().now)
		cache.Put(Ref{"a", "b", "c"}, keyed("id"))
		for _, ref := range []Ref{{"x", "b", "c"}, {"a", "x", "c"}, {"a", "b", "x"}, {"ab", "", "c"}} {
			_, ok := cache.Get(ref)
			require.False(t, ok, ref)
		}
	})

	t.Run("put replaces and renews", func(t *testing.T) {
		t.Parallel()
		at := newClock()
		cache := NewCache(at.now)
		cache.Put(refOf(1), keyed("old"))
		at.advance(cacheTTL - time.Second)
		cache.Put(refOf(1), keyed("new"))
		at.advance(2 * time.Second)
		got, ok := cache.Get(refOf(1))
		require.True(t, ok)
		require.Equal(t, keyed("new"), got)
	})

	t.Run("drop", func(t *testing.T) {
		t.Parallel()
		cache := NewCache(newClock().now)
		cache.Put(refOf(1), keyed("id"))
		cache.Put(refOf(2), keyed("id"))
		cache.Drop(refOf(1))
		cache.Drop(refOf(3))
		_, ok := cache.Get(refOf(1))
		require.False(t, ok)
		_, ok = cache.Get(refOf(2))
		require.True(t, ok)
	})

	t.Run("full: the oldest goes", func(t *testing.T) {
		t.Parallel()
		at := newClock()
		cache := NewCache(at.now)
		for i := range cacheEntries {
			cache.Put(refOf(i), keyed("id"))
			at.advance(time.Millisecond)
		}
		cache.Put(refOf(5), keyed("again")) // renewing needs no room
		_, ok := cache.Get(refOf(0))
		require.True(t, ok)
		cache.Put(refOf(0), keyed("again")) // renewed, so 1 is now the oldest
		cache.Put(refOf(cacheEntries), keyed("id"))
		require.Len(t, cache.entries, cacheEntries)
		_, ok = cache.Get(refOf(1))
		require.False(t, ok)
		for _, i := range []int{0, 2, cacheEntries} {
			_, ok = cache.Get(refOf(i))
			require.True(t, ok, i)
		}
	})

	t.Run("full: expired entries go first", func(t *testing.T) {
		t.Parallel()
		at := newClock()
		cache := NewCache(at.now)
		for i := range cacheEntries {
			if i == cacheEntries/2 {
				at.advance(cacheTTL / 2)
			}
			cache.Put(refOf(i), keyed("id"))
		}
		at.advance(cacheTTL / 2)
		cache.Put(refOf(cacheEntries), keyed("id"))
		require.Len(t, cache.entries, cacheEntries/2+1)
		for i := cacheEntries / 2; i <= cacheEntries; i++ {
			_, ok := cache.Get(refOf(i))
			require.True(t, ok, i)
		}
	})

	t.Run("many at once", func(t *testing.T) {
		t.Parallel()
		cache := NewCache(newClock().now)
		var wg sync.WaitGroup
		for worker := range 8 {
			wg.Go(func() {
				for i := range 400 {
					ref := refOf(worker*100 + i)
					cache.Put(ref, keyed("id"))
					cache.Get(ref)
					if i%3 == 0 {
						cache.Drop(ref)
					}
				}
			})
		}
		wg.Wait()
		require.LessOrEqual(t, len(cache.entries), cacheEntries)
	})
}
