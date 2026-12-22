package cache

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestMemory(prefix string) (*memoryStore, *fakeClock) {
	c := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	return newMemoryStore(prefix, c.Now), c
}

func TestMemoryIncrFixedWindow(t *testing.T) {
	t.Parallel()
	m, clk := newTestMemory("p")
	ctx := context.Background()
	n, exp, err := m.Incr(ctx, "k", 10*time.Second)
	if err != nil || n != 1 || exp != 10*time.Second {
		t.Fatalf("first incr = %d %v %v", n, exp, err)
	}
	clk.Advance(4 * time.Second)
	// TTL must not be extended by later increments (fixed window).
	n, exp, _ = m.Incr(ctx, "k", 10*time.Second)
	if n != 2 || exp != 6*time.Second {
		t.Fatalf("second incr = %d %v", n, exp)
	}
	clk.Advance(6 * time.Second)
	// Window elapsed: counter restarts.
	n, exp, _ = m.Incr(ctx, "k", 10*time.Second)
	if n != 1 || exp != 10*time.Second {
		t.Fatalf("after expiry = %d %v", n, exp)
	}
}

func TestMemoryExistsAndSet(t *testing.T) {
	t.Parallel()
	m, clk := newTestMemory("")
	ctx := context.Background()
	if ok, _ := m.Exists(ctx, "a"); ok {
		t.Fatal("unexpected key")
	}
	if err := m.Set(ctx, "a", time.Second); err != nil {
		t.Fatal(err)
	}
	if ok, _ := m.Exists(ctx, "a"); !ok {
		t.Fatal("key should exist")
	}
	clk.Advance(time.Second)
	if ok, _ := m.Exists(ctx, "a"); ok {
		t.Fatal("key should be expired")
	}
	if len(m.entries) != 0 {
		t.Fatal("expired key not evicted lazily")
	}
}

func TestMemoryPrefixIsolation(t *testing.T) {
	t.Parallel()
	m, _ := newTestMemory("pre")
	_ = m.Set(context.Background(), "x", time.Minute)
	if _, ok := m.entries["pre:x"]; !ok {
		t.Fatalf("expected namespaced key, got %v", m.entries)
	}
	m2, _ := newTestMemory("")
	_ = m2.Set(context.Background(), "x", time.Minute)
	if _, ok := m2.entries["x"]; !ok {
		t.Fatal("expected bare key")
	}
}

func TestMemorySweepBoundsGrowth(t *testing.T) {
	t.Parallel()
	m, clk := newTestMemory("")
	ctx := context.Background()
	for i := 0; i < 100; i++ {
		_ = m.Set(ctx, string(rune('a'+i%26))+string(rune('A'+i/26)), time.Second)
	}
	clk.Advance(2 * memorySweepInterval)
	_ = m.Set(ctx, "fresh", time.Hour)
	if len(m.entries) != 1 {
		t.Fatalf("sweep left %d entries", len(m.entries))
	}
}

func TestMemoryConcurrentIncr(t *testing.T) {
	m, _ := newTestMemory("")
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = m.Incr(context.Background(), "k", time.Hour)
		}()
	}
	wg.Wait()
	n, _, _ := m.Incr(context.Background(), "k", time.Hour)
	if n != 51 {
		t.Fatalf("count = %d", n)
	}
}

func TestMemoryRegisteredAsDefault(t *testing.T) {
	s, err := Open("", "p")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.(*memoryStore); !ok {
		t.Fatalf("got %T", s)
	}
}

func TestMemoryCapEvictsSoonestExpiry(t *testing.T) {
	t.Parallel()
	m, _ := newTestMemory("")
	m.maxEntries = 3
	ctx := context.Background()
	_ = m.Set(ctx, "ban", time.Hour)
	_, _, _ = m.Incr(ctx, "short", time.Minute)
	_, _, _ = m.Incr(ctx, "long", 2*time.Minute)

	// A fourth key at the cap evicts the entry closest to expiry.
	_, _, _ = m.Incr(ctx, "new", time.Minute)
	if len(m.entries) != 3 {
		t.Fatalf("cap not enforced: %d entries", len(m.entries))
	}
	if ok, _ := m.Exists(ctx, "short"); ok {
		t.Fatal("soonest-expiring entry was not evicted")
	}
	if ok, _ := m.Exists(ctx, "ban"); !ok {
		t.Fatal("longer-lived entry was evicted")
	}

	// Updating a key already present never evicts.
	_, _, _ = m.Incr(ctx, "new", time.Minute)
	_ = m.Set(ctx, "ban", time.Hour)
	if len(m.entries) != 3 {
		t.Fatalf("update changed size: %d entries", len(m.entries))
	}
}

func TestMemoryDefaultCap(t *testing.T) {
	t.Parallel()
	m, _ := newTestMemory("")
	if m.maxEntries != memoryMaxEntries || memoryMaxEntries != 10_000 {
		t.Fatalf("cap = %d", m.maxEntries)
	}
}

func TestMemoryCapNeverEvictsLiveSetEntries(t *testing.T) {
	t.Parallel()
	m, clk := newTestMemory("")
	m.maxEntries = 3
	ctx := context.Background()
	// The ban expires first, yet it is the entry that must survive.
	_ = m.Set(ctx, "ban", 30*time.Second)
	_, _, _ = m.Incr(ctx, "a", time.Minute)
	_, _, _ = m.Incr(ctx, "b", 2*time.Minute)

	// A new counter at the cap evicts the soonest counter, never the ban.
	if _, _, err := m.Incr(ctx, "c", time.Minute); err != nil {
		t.Fatal(err)
	}
	if ok, _ := m.Exists(ctx, "ban"); !ok {
		t.Fatal("live ban was evicted by a counter")
	}
	if ok, _ := m.Exists(ctx, "a"); ok {
		t.Fatal("soonest counter was not evicted")
	}

	// A new ban at the cap also makes room by evicting a counter.
	if err := m.Set(ctx, "ban2", time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := m.Set(ctx, "ban3", time.Hour); err != nil {
		t.Fatal(err)
	}

	// Only live bans left: no silent eviction, an explicit ErrFull instead.
	if _, _, err := m.Incr(ctx, "d", time.Minute); !errors.Is(err, ErrFull) {
		t.Fatalf("Incr err = %v, want ErrFull", err)
	}
	if err := m.Set(ctx, "ban4", time.Hour); !errors.Is(err, ErrFull) {
		t.Fatalf("Set err = %v, want ErrFull", err)
	}
	for _, k := range []string{"ban", "ban2", "ban3"} {
		if ok, _ := m.Exists(ctx, k); !ok {
			t.Fatalf("%s lost", k)
		}
	}

	// Once a ban has expired its slot is reusable.
	clk.Advance(31 * time.Second)
	if _, _, err := m.Incr(ctx, "d", time.Minute); err != nil {
		t.Fatalf("expired ban slot not reused: %v", err)
	}
}

// TestMemoryCapCanEvictTheEmptyKey verifies the empty key is an eviction
// candidate like any other: with no prefix it is a valid stored key, and
// mistaking it for "no candidate" would answer ErrFull while room exists.
func TestMemoryCapCanEvictTheEmptyKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// A live counter under the empty key is the only evictable entry.
	m, _ := newTestMemory("")
	m.maxEntries = 2
	_ = m.Set(ctx, "ban", time.Hour)
	_, _, _ = m.Incr(ctx, "", time.Minute)
	if _, _, err := m.Incr(ctx, "new", time.Minute); err != nil {
		t.Fatalf("live empty-key counter not evicted: %v", err)
	}

	// An expired entry under the empty key, before the next sweep.
	m, clock := newTestMemory("")
	m.maxEntries = 2
	_ = m.Set(ctx, "ban", time.Hour)
	_ = m.Set(ctx, "", time.Second)
	clock.Advance(2 * time.Second)
	if err := m.Set(ctx, "other", time.Hour); err != nil {
		t.Fatalf("expired empty-key entry not evicted: %v", err)
	}
}

// TestMemoryRejectsNonPositiveTTL verifies a zero or negative TTL is refused
// before anything is stored, the same way the Redis backend refuses it.
func TestMemoryRejectsNonPositiveTTL(t *testing.T) {
	t.Parallel()
	m, _ := newTestMemory("p")
	ctx := context.Background()
	for _, ttl := range []time.Duration{0, -time.Second} {
		if _, _, err := m.Incr(ctx, "counter", ttl); !errors.Is(err, ErrInvalidTTL) {
			t.Fatalf("Incr ttl %v: got %v, want ErrInvalidTTL", ttl, err)
		}
		if err := m.Set(ctx, "flag", ttl); !errors.Is(err, ErrInvalidTTL) {
			t.Fatalf("Set ttl %v: got %v, want ErrInvalidTTL", ttl, err)
		}
	}
	if len(m.entries) != 0 {
		t.Fatalf("rejected calls stored %d entries", len(m.entries))
	}
}
