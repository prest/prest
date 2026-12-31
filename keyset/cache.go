package keyset

import (
	"maps"
	"sync"
	"time"
)

const (
	cacheEntries = 512
	cacheTTL     = 30 * time.Second
)

type Cache struct {
	mu      sync.Mutex
	now     func() time.Time
	puts    uint64
	entries map[Ref]cacheEntry
}

type cacheEntry struct {
	table   Table
	expires time.Time
	put     uint64
}

func NewCache(now func() time.Time) *Cache {
	return &Cache{now: now, entries: map[Ref]cacheEntry{}}
}

func (c *Cache) Get(ref Ref) (Table, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[ref]
	if !ok || entry.expired(c.now()) {
		return Table{}, false
	}
	return entry.table, true
}

func (c *Cache) Put(ref Ref, t Table) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	delete(c.entries, ref)
	if len(c.entries) >= cacheEntries {
		c.evict(now)
	}
	c.puts++
	c.entries[ref] = cacheEntry{table: t, expires: now.Add(cacheTTL), put: c.puts}
}

func (c *Cache) Drop(ref Ref) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, ref)
}

func (c *Cache) evict(now time.Time) {
	maps.DeleteFunc(c.entries, func(_ Ref, e cacheEntry) bool { return e.expired(now) })
	if len(c.entries) < cacheEntries {
		return
	}
	var oldest Ref
	first := c.puts + 1
	for ref, entry := range c.entries {
		if entry.put < first {
			oldest, first = ref, entry.put
		}
	}
	delete(c.entries, oldest)
}

func (e cacheEntry) expired(now time.Time) bool {
	return !now.Before(e.expires)
}
