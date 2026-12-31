package cache

import (
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tidwall/buntdb"

	"github.com/prest/prest/v2/rowbudget"
)

const (
	storeFilePrefix = "prestd"
	retryInterval   = time.Minute
	sweepInterval   = time.Second
	frameStart      = "\x00"
	plainFrame      = "\x00plain\x00"
	headersFrame    = "\x00headers\x00"
	headersEnd      = "\x00"
)

var (
	now     = time.Now
	ttlUnit = time.Minute
)

type store struct {
	db        *buntdb.DB
	mu        sync.Mutex
	count     int
	total     int64
	lastSweep time.Time
	sweeps    int
}

type slot struct {
	st       *store
	err      error
	failedAt time.Time
}

var registry = struct {
	mu    sync.Mutex
	slots map[string]*slot
}{slots: map[string]*slot{}}

func (c Config) scopedKey(key string) string {
	if c.KeyScope == "" {
		return key
	}
	return c.KeyScope + "|" + key
}

func (c Config) effectiveMaxEntries() int {
	if c.MaxEntries <= 0 {
		return DefaultMaxEntries
	}
	return c.MaxEntries
}

func (c Config) effectiveMaxBytes() int64 {
	if c.MaxBytes <= 0 {
		return DefaultMaxBytes
	}
	return c.MaxBytes
}

func (c Config) storePath() string {
	p := filepath.Join(c.StoragePath, storeFilePrefix+c.SufixFile)
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func (c Config) acquire() (*store, error) {
	p := c.storePath()
	registry.mu.Lock()
	defer registry.mu.Unlock()
	sl := registry.slots[p]
	if sl == nil {
		sl = &slot{}
		registry.slots[p] = sl
	}
	if sl.st != nil {
		return sl.st, nil
	}
	if sl.err != nil && now().Before(sl.failedAt.Add(retryInterval)) {
		return nil, sl.err
	}
	st, err := openStore(p)
	if err != nil {
		sl.err, sl.failedAt = err, now()
		slog.Error("cache store unavailable", "path", p, "err", err)
		return nil, err
	}
	sl.st, sl.err = st, nil
	return st, nil
}

func openStore(p string) (*store, error) {
	db, err := buntdb.Open(p)
	if err != nil {
		return nil, err
	}
	st := &store{db: db}
	err = db.View(func(tx *buntdb.Tx) error {
		st.count, st.total = liveTotals(tx)
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return st, nil
}

func liveTotals(tx *buntdb.Tx) (int, int64) {
	var n int
	var size int64
	_ = tx.Ascend("", func(k, v string) bool {
		n++
		size += int64(len(k) + len(v))
		return true
	})
	return n, size
}

func (c Config) release(st *store) {
	p := c.storePath()
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if sl := registry.slots[p]; sl != nil && sl.st == st {
		delete(registry.slots, p)
	}
}

func (c Config) withStore(fn func(*store) error) error {
	for range 2 {
		st, err := c.acquire()
		if err != nil {
			return err
		}
		err = fn(st)
		if !errors.Is(err, buntdb.ErrDatabaseClosed) {
			return err
		}
		c.release(st)
	}
	return buntdb.ErrDatabaseClosed
}

func (c Config) Close() error {
	p := c.storePath()
	registry.mu.Lock()
	sl := registry.slots[p]
	delete(registry.slots, p)
	registry.mu.Unlock()
	if sl == nil || sl.st == nil {
		return nil
	}
	if err := sl.st.db.Close(); err != nil && !errors.Is(err, buntdb.ErrDatabaseClosed) {
		return err
	}
	return nil
}

func (c *Config) BuntConnect(_ string) (*buntdb.DB, error) {
	var db *buntdb.DB
	err := c.withStore(func(st *store) error {
		db = st.db
		return db.View(func(*buntdb.Tx) error { return nil })
	})
	if err != nil {
		return nil, err
	}
	return db, nil
}

func (c Config) BuntGet(key string, w http.ResponseWriter) bool {
	key = c.scopedKey(key)
	var val string
	found := false
	err := c.withStore(func(st *store) error {
		return st.db.View(func(tx *buntdb.Tx) error {
			v, err := tx.Get(key)
			if err == nil {
				val, found = v, true
			}
			return nil
		})
	})
	if err != nil || !found {
		return false
	}
	header, body, ok := unframe(val)
	if !ok {
		return false
	}
	w.Header().Set("Cache-Server", "prestd")
	for name, values := range header {
		w.Header()[name] = values
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
	return true
}

func (c Config) BuntSetHeaders(key, value string, header http.Header) {
	c.put(key, value, func() (string, bool) {
		kept := replayable(header)
		meta, err := json.Marshal(kept)
		if err != nil || !validUTF8(kept) {
			return "", false
		}
		return headersFrame + string(meta) + headersEnd, true
	})
}

func (c Config) BuntSet(key, value string) {
	c.put(key, value, func() (string, bool) {
		if strings.HasPrefix(value, frameStart) {
			return plainFrame, true
		}
		return "", true
	})
}

func replayable(header http.Header) http.Header {
	kept := http.Header{}
	for _, name := range [...]string{"Link", rowbudget.TruncatedHeader} {
		if values := header.Values(name); len(values) > 0 {
			kept[name] = values
		}
	}
	return kept
}

func validUTF8(header http.Header) bool {
	for _, values := range header {
		for _, value := range values {
			if !utf8.ValidString(value) {
				return false
			}
		}
	}
	return true
}

func unframe(stored string) (http.Header, string, bool) {
	if !strings.HasPrefix(stored, frameStart) {
		return nil, stored, true
	}
	if body, ok := strings.CutPrefix(stored, plainFrame); ok {
		return nil, body, true
	}
	rest, ok := strings.CutPrefix(stored, headersFrame)
	if !ok {
		return nil, "", false
	}
	meta, body, ok := strings.Cut(rest, headersEnd)
	if !ok {
		return nil, "", false
	}
	var header http.Header
	if err := json.Unmarshal([]byte(meta), &header); err != nil || header == nil {
		return nil, "", false
	}
	return replayable(header), body, true
}

func (c Config) put(key, value string, frame func() (string, bool)) {
	uri := strings.Split(key, "?")
	cacheRule, cacheTime := c.EndpointRules(uri[0])
	if !c.Enabled || !cacheRule {
		return
	}
	if cacheTime <= 0 {
		return
	}
	prefix, ok := frame()
	if !ok {
		return
	}
	key = c.scopedKey(key)
	size := int64(len(key) + len(prefix) + len(value))
	maxBytes := c.effectiveMaxBytes()
	if size > maxBytes {
		return
	}
	lim := limits{entries: c.effectiveMaxEntries(), bytes: maxBytes}
	ttl := clampedTTL(cacheTime)
	_ = c.withStore(func(st *store) error {
		return st.set(key, prefix+value, size, ttl, lim)
	})
}

func clampedTTL(units int) time.Duration {
	n := int64(units)
	if limit := math.MaxInt64 / int64(ttlUnit); n > limit {
		n = limit
	}
	return time.Duration(n) * ttlUnit
}

type limits struct {
	entries int
	bytes   int64
}

type setResult struct {
	stored  bool
	swept   bool
	count   int
	total   int64
	sweptAt time.Time
}

func (r setResult) fits(size int64, lim limits) bool {
	return r.count < lim.entries && r.total+size <= lim.bytes
}

func (st *store) set(key, value string, size int64, ttl time.Duration, lim limits) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	var r setResult
	err := st.db.Update(func(tx *buntdb.Tx) error {
		r = setResult{count: st.count, total: st.total}
		if _, err := tx.Get(key); err == nil {
			return nil
		}
		if !r.fits(size, lim) {
			t := now()
			if t.Sub(st.lastSweep) < sweepInterval {
				return nil
			}
			r.swept, r.sweptAt = true, t
			r.count, r.total = liveTotals(tx)
			if !r.fits(size, lim) {
				return nil
			}
		}
		if _, _, err := tx.Set(key, value, &buntdb.SetOptions{Expires: true, TTL: ttl}); err != nil {
			return err
		}
		r.stored = true
		return nil
	})
	if err != nil {
		return err
	}
	if r.swept {
		st.lastSweep = r.sweptAt
		st.sweeps++
	}
	st.count, st.total = r.count, r.total
	if r.stored {
		st.total += size
		st.count++
	}
	return nil
}
