package cache

import (
	"context"
	"sync"
	"time"
)

const (
	memorySweepInterval = time.Minute
	memoryMaxEntries    = 10_000
)

type memoryEntry struct {
	count   int64
	expires time.Time
	pinned  bool
}

type memoryStore struct {
	mu         sync.Mutex
	prefix     string
	now        func() time.Time
	entries    map[string]memoryEntry
	nextSweep  time.Time
	maxEntries int
}

func init() {
	Register(MemoryScheme, func(_, prefix string) (Store, error) {
		return newMemoryStore(prefix, time.Now), nil
	})
}

func newMemoryStore(prefix string, now func() time.Time) *memoryStore {
	return &memoryStore{
		prefix:     prefix,
		now:        now,
		entries:    map[string]memoryEntry{},
		nextSweep:  now().Add(memorySweepInterval),
		maxEntries: memoryMaxEntries,
	}
}

func (m *memoryStore) key(k string) string {
	if m.prefix == "" {
		return k
	}
	return m.prefix + ":" + k
}

func (m *memoryStore) sweepLocked(now time.Time) {
	if now.Before(m.nextSweep) {
		return
	}
	for k, e := range m.entries {
		if !now.Before(e.expires) {
			delete(m.entries, k)
		}
	}
	m.nextSweep = now.Add(memorySweepInterval)
}

func (m *memoryStore) makeRoomLocked(k string, now time.Time) error {
	if _, ok := m.entries[k]; ok || len(m.entries) < m.maxEntries {
		return nil
	}
	var victim string
	var soonest time.Time
	found := false
	for key, e := range m.entries {
		if !now.Before(e.expires) {
			victim, found = key, true
			break
		}
		if !e.pinned && (!found || e.expires.Before(soonest)) {
			victim, soonest, found = key, e.expires, true
		}
	}
	if !found {
		return ErrFull
	}
	delete(m.entries, victim)
	return nil
}

func (m *memoryStore) Incr(_ context.Context, key string, ttl time.Duration) (int64, time.Duration, error) {
	if ttl <= 0 {
		return 0, 0, ErrInvalidTTL
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.sweepLocked(now)
	k := m.key(key)
	e, ok := m.entries[k]
	if !ok || !now.Before(e.expires) {
		if err := m.makeRoomLocked(k, now); err != nil {
			return 0, 0, err
		}
		e = memoryEntry{expires: now.Add(ttl)}
	}
	e.count++
	m.entries[k] = e
	return e.count, e.expires.Sub(now), nil
}

func (m *memoryStore) Exists(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.sweepLocked(now)
	k := m.key(key)
	e, ok := m.entries[k]
	if !ok {
		return false, nil
	}
	if !now.Before(e.expires) {
		delete(m.entries, k)
		return false, nil
	}
	return true, nil
}

func (m *memoryStore) Set(_ context.Context, key string, ttl time.Duration) error {
	if ttl <= 0 {
		return ErrInvalidTTL
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.sweepLocked(now)
	k := m.key(key)
	if err := m.makeRoomLocked(k, now); err != nil {
		return err
	}
	m.entries[k] = memoryEntry{count: 1, expires: now.Add(ttl), pinned: true}
	return nil
}
