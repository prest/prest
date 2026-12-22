package middlewares

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prest/prest/v2/cache"
	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
)

// The guard opens its store through guardOpenStore. Unit tests swap it for
// fakeGuardOpen so no test depends on a registered memory backend or on a
// network store: "" and memory:// give an in-process fake, fail:// gives a
// store whose every call errors, and anything else goes to the real
// cache.Open (so unknown schemes still fail the way production does).
func init() {
	guardOpenStore = fakeGuardOpen
}

func fakeGuardOpen(rawURL, prefix string) (cache.Store, error) {
	if rawURL == "" {
		return newFakeGuardStore(prefix, time.Now), nil
	}
	u, err := url.Parse(rawURL)
	if err == nil {
		switch u.Scheme {
		case cache.MemoryScheme:
			return newFakeGuardStore(prefix, time.Now), nil
		case "fail":
			return &failingGuardStore{err: errors.New("store down")}, nil
		case "leaky":
			// An opener that echoes the URL in its error, as a real driver
			// may; the guard must not pass that text on.
			return nil, errors.New("dial " + rawURL + " refused")
		}
	}
	return cache.Open(rawURL, prefix)
}

// fakeGuardStore is a fixed-window cache.Store over a map with an injectable
// clock. It applies prefix + ":" like the real stores so tests can assert
// full keys.
type fakeGuardStore struct {
	mu      sync.Mutex
	prefix  string
	now     func() time.Time
	entries map[string]fakeGuardEntry
	ttls    map[string]time.Duration
}

type fakeGuardEntry struct {
	count   int64
	expires time.Time
}

func newFakeGuardStore(prefix string, now func() time.Time) *fakeGuardStore {
	return &fakeGuardStore{prefix: prefix, now: now, entries: map[string]fakeGuardEntry{}, ttls: map[string]time.Duration{}}
}

func (f *fakeGuardStore) full(key string) string { return f.prefix + ":" + key }

func (f *fakeGuardStore) live(key string) (fakeGuardEntry, bool) {
	e, ok := f.entries[key]
	if !ok || !f.now().Before(e.expires) {
		delete(f.entries, key)
		return fakeGuardEntry{}, false
	}
	return e, true
}

func (f *fakeGuardStore) Incr(_ context.Context, key string, ttl time.Duration) (int64, time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key = f.full(key)
	e, ok := f.live(key)
	if !ok {
		e = fakeGuardEntry{expires: f.now().Add(ttl)}
		f.ttls[key] = ttl
	}
	e.count++
	f.entries[key] = e
	return e.count, e.expires.Sub(f.now()), nil
}

func (f *fakeGuardStore) Exists(_ context.Context, key string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.live(f.full(key))
	return ok, nil
}

func (f *fakeGuardStore) Set(_ context.Context, key string, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key = f.full(key)
	f.entries[key] = fakeGuardEntry{count: 1, expires: f.now().Add(ttl)}
	f.ttls[key] = ttl
	return nil
}

func (f *fakeGuardStore) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.entries))
	for k := range f.entries {
		out = append(out, k)
	}
	return out
}

// failingGuardStore errors on every call while err is set, and counts calls.
type failingGuardStore struct {
	mu    sync.Mutex
	err   error
	calls int
}

func (f *failingGuardStore) fail() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.err
}

func (f *failingGuardStore) Incr(context.Context, string, time.Duration) (int64, time.Duration, error) {
	return 1, time.Minute, f.fail()
}

func (f *failingGuardStore) Exists(context.Context, string) (bool, error) { return false, f.fail() }

func (f *failingGuardStore) Set(context.Context, string, time.Duration) error { return f.fail() }

// TestOpenGuardStoreOnlyWhenNeeded verifies the store is opened only for rate
// limiting or active auto-ban, so a WAF-only guard never touches a backend.
func TestOpenGuardStoreOnlyWhenNeeded(t *testing.T) {
	cases := []struct {
		description string
		conf        config.GuardConf
		want        bool
	}{
		{"WAF only opens nothing", config.GuardConf{CacheURL: "fail://x"}, false},
		{"passive auto-ban opens nothing", config.GuardConf{AutoBan: true, Passive: true, CacheURL: "fail://x"}, false},
		{"rate limit opens the store", config.GuardConf{RateLimit: 1, CacheURL: "fail://x"}, true},
		{"active auto-ban opens the store", config.GuardConf{AutoBan: true, CacheURL: "fail://x"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			store, err := openGuardStore(tc.conf)
			require.NoError(t, err)
			require.Equal(t, tc.want, store != nil)
		})
	}
}

// TestOpenGuardStoreFallback verifies the per-instance fallback is opened
// once at startup only when a remote store is configured and fail-open is on.
func TestOpenGuardStoreFallback(t *testing.T) {
	store, err := openGuardStore(config.GuardConf{RateLimit: 1, CacheURL: "fail://x", CacheFailOpen: true, CachePrefix: "p"})
	require.NoError(t, err)
	require.NotNil(t, store.fallback)
	fb, ok := store.fallback.(*fakeGuardStore)
	require.True(t, ok)
	require.Equal(t, "p", fb.prefix)

	store, err = openGuardStore(config.GuardConf{RateLimit: 1, CacheURL: "fail://x", CacheFailOpen: false})
	require.NoError(t, err)
	require.Nil(t, store.fallback)

	// The default store is already per-instance memory: no second copy.
	store, err = openGuardStore(config.GuardConf{RateLimit: 1, CacheFailOpen: true})
	require.NoError(t, err)
	require.Nil(t, store.fallback)
}

// TestOpenGuardStoreErrorsHideURL verifies an unusable cache_url fails
// GuardMiddleware (so New() mounts the 500 stack) and the error never echoes
// the URL, which can carry credentials.
func TestOpenGuardStoreErrorsHideURL(t *testing.T) {
	cases := []struct {
		description string
		url         string
	}{
		{"unknown scheme", "bogus://user:s3cret@host:1/0"},
		{"unparseable URL", "://user:s3cret@host"},
		{"opener error that echoes the URL", "leaky://user:s3cret@host:1/0"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			_, err := GuardMiddleware(config.GuardConf{RateLimit: 1, CacheURL: tc.url})
			require.Error(t, err)
			require.Contains(t, err.Error(), "cache_url")
			require.NotContains(t, err.Error(), "s3cret")
			require.NotContains(t, err.Error(), "host")
		})
	}

	t.Run("fallback open failure fails closed", func(t *testing.T) {
		prev := guardOpenStore
		t.Cleanup(func() { guardOpenStore = prev })
		guardOpenStore = func(rawURL, prefix string) (cache.Store, error) {
			if rawURL == "" {
				return nil, errors.New("no memory backend")
			}
			return fakeGuardOpen(rawURL, prefix)
		}
		_, err := GuardMiddleware(config.GuardConf{RateLimit: 1, CacheURL: "fail://x", CacheFailOpen: true})
		require.ErrorContains(t, err, "cache_url")
	})
}

// TestGuardStoreFailOpenFallsBackAndLogsOncePerBurst verifies a failing
// primary with fail-open serves from the fallback, logs one warning for a
// burst of failures and one line when the primary recovers.
func TestGuardStoreFailOpenFallsBackAndLogsOncePerBurst(t *testing.T) {
	logs := captureSlog(t)
	ctx := context.Background()
	primary := &failingGuardStore{err: errors.New("store down")}
	fallback := newFakeGuardStore("p", time.Now)
	s := &guardStore{primary: primary, fallback: fallback, failOpen: true}

	for i := 0; i < 3; i++ {
		_, _, err := s.Incr(ctx, "rate_limit:192.0.2.1", time.Minute)
		require.NoError(t, err)
	}
	require.NoError(t, s.Set(ctx, "banned_ips:192.0.2.1", time.Hour))
	banned, err := s.Exists(ctx, "banned_ips:192.0.2.1")
	require.NoError(t, err)
	require.True(t, banned)
	require.Equal(t, 1, strings.Count(logs.String(), "guard cache store unavailable"))

	count, _, _ := fallback.Incr(ctx, "rate_limit:192.0.2.1", time.Minute)
	require.EqualValues(t, 4, count, "the three failed Incr calls were counted in the fallback")

	// Recovery is logged once; the next failure starts a new burst.
	primary.err = nil
	_, _, err = s.Incr(ctx, "k", time.Minute)
	require.NoError(t, err)
	_, _, _ = s.Incr(ctx, "k", time.Minute)
	require.Equal(t, 1, strings.Count(logs.String(), "guard cache store recovered"))
	primary.err = errors.New("store down again")
	_, _ = s.Exists(ctx, "k")
	require.Equal(t, 2, strings.Count(logs.String(), "guard cache store unavailable"))
}

// TestGuardStoreFailClosedReturnsErrors verifies fail-closed surfaces every
// store error (the handler turns it into 503) and still logs once per burst.
func TestGuardStoreFailClosedReturnsErrors(t *testing.T) {
	logs := captureSlog(t)
	ctx := context.Background()
	s := &guardStore{primary: &failingGuardStore{err: errors.New("store down")}}

	_, _, err := s.Incr(ctx, "k", time.Minute)
	require.ErrorContains(t, err, "store down")
	_, err = s.Exists(ctx, "k")
	require.Error(t, err)
	require.Error(t, s.Set(ctx, "k", time.Minute))
	require.Equal(t, 1, strings.Count(logs.String(), "guard cache store unavailable"))
	require.Contains(t, logs.String(), "fail_open=false")
}

// TestGuardStoreFailOpenWithoutFallbackReturnsError covers fail-open on the
// default memory store (no fallback): an error still surfaces.
func TestGuardStoreFailOpenWithoutFallbackReturnsError(t *testing.T) {
	_ = captureSlog(t)
	s := &guardStore{primary: &failingGuardStore{err: errors.New("boom")}, failOpen: true}
	_, err := s.Exists(context.Background(), "k")
	require.Error(t, err)
}

// TestGuardStoreFailureStatusCodes drives every store-backed check through
// the handler with a failing store: fail-closed answers 503 with the
// guard-core body; fail-open keeps serving from the fallback.
func TestGuardStoreFailureStatusCodes(t *testing.T) {
	_ = captureSlog(t)
	t.Run("fail closed answers 503 for rate limit and ban checks", func(t *testing.T) {
		for _, mutate := range []func(*config.GuardConf){
			func(g *config.GuardConf) { g.RateLimit = 5 },
			func(g *config.GuardConf) { g.AutoBan = true },
		} {
			h := guardHandlerFor(t, func(g *config.GuardConf) {
				mutate(g)
				g.CacheURL = "fail://x"
				g.CacheFailOpen = false
			})
			rec := serveGuardHandler(h, guardRequestFrom("/teste", "192.0.2.1"))
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Equal(t, "Service temporarily unavailable", rec.Body.String())
		}
	})

	t.Run("fail open keeps serving", func(t *testing.T) {
		h := guardHandlerFor(t, func(g *config.GuardConf) {
			g.RateLimit = 1
			g.AutoBan = true
			g.CacheURL = "fail://x"
			g.CacheFailOpen = true
		})
		require.Equal(t, http.StatusOK, serveGuardHandler(h, guardRequestFrom("/teste", "192.0.2.1")).Code)
		// The fallback still enforces the limit on its own.
		require.Equal(t, http.StatusTooManyRequests, serveGuardHandler(h, guardRequestFrom("/teste", "192.0.2.1")).Code)
	})
}

func TestGuardStoreOpenErrorMessage(t *testing.T) {
	require.Equal(t, `guard config invalid: cache_url: cannot open "redis" store`, guardStoreOpenError("redis://u:p@h:1").Error())
	require.Equal(t, "guard config invalid: cache_url: not a valid store URL", guardStoreOpenError("://u:p@h").Error())
	require.Equal(t, "guard config invalid: cache_url: not a valid store URL", guardStoreOpenError("no-scheme").Error())
	require.Equal(t, `guard config invalid: cache_url: cannot open "memory" store`, guardStoreOpenError("").Error())
}

// Compile-time check: the guard's wrapper is itself a cache.Store, so the
// rate limiter and auto-ban depend only on the port.
var _ cache.Store = (*guardStore)(nil)

// TestGuardStoreExistsKeepsFallbackBanAfterRecovery verifies a ban written to
// the per-instance fallback during an outage still holds once the primary
// answers again without it, and only for the ban's remaining lifetime.
func TestGuardStoreExistsKeepsFallbackBanAfterRecovery(t *testing.T) {
	_ = captureSlog(t)
	ctx := context.Background()
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }
	primary := &recoverableGuardStore{fakeGuardStore: newFakeGuardStore("p", clock), err: errors.New("store down")}
	fallback := newFakeGuardStore("p", clock)
	s := &guardStore{primary: primary, fallback: fallback, failOpen: true}

	// Outage: the ban lands in the fallback only.
	require.NoError(t, s.Set(ctx, "banned_ips:192.0.2.1", time.Hour))

	// Recovery: the primary answers "not banned", the fallback ban still wins.
	primary.err = nil
	banned, err := s.Exists(ctx, "banned_ips:192.0.2.1")
	require.NoError(t, err)
	require.True(t, banned)

	// An IP never banned anywhere stays unbanned.
	banned, err = s.Exists(ctx, "banned_ips:192.0.2.2")
	require.NoError(t, err)
	require.False(t, banned)

	// The fallback ban lifts when its own TTL runs out.
	now = now.Add(time.Hour)
	banned, err = s.Exists(ctx, "banned_ips:192.0.2.1")
	require.NoError(t, err)
	require.False(t, banned)
}

// TestGuardStoreExistsPrimaryHitSkipsFallback verifies a positive primary
// answer is returned without consulting the fallback, and a store with no
// fallback returns the primary's negative answer as-is.
func TestGuardStoreExistsPrimaryHitSkipsFallback(t *testing.T) {
	ctx := context.Background()
	primary := newFakeGuardStore("p", time.Now)
	require.NoError(t, primary.Set(ctx, "banned_ips:192.0.2.1", time.Hour))
	fallback := &failingGuardStore{err: errors.New("must not be called")}
	s := &guardStore{primary: primary, fallback: fallback, failOpen: true}
	banned, err := s.Exists(ctx, "banned_ips:192.0.2.1")
	require.NoError(t, err)
	require.True(t, banned)
	require.Zero(t, fallback.calls)

	s = &guardStore{primary: primary}
	banned, err = s.Exists(ctx, "banned_ips:192.0.2.9")
	require.NoError(t, err)
	require.False(t, banned)
}

// recoverableGuardStore fails every call while err is set and otherwise
// behaves like the in-memory fake, so a test can model an outage followed by
// recovery of the same primary.
type recoverableGuardStore struct {
	*fakeGuardStore
	err error
}

func (r *recoverableGuardStore) Incr(ctx context.Context, key string, ttl time.Duration) (int64, time.Duration, error) {
	if r.err != nil {
		return 0, 0, r.err
	}
	return r.fakeGuardStore.Incr(ctx, key, ttl)
}

func (r *recoverableGuardStore) Exists(ctx context.Context, key string) (bool, error) {
	if r.err != nil {
		return false, r.err
	}
	return r.fakeGuardStore.Exists(ctx, key)
}

func (r *recoverableGuardStore) Set(ctx context.Context, key string, ttl time.Duration) error {
	if r.err != nil {
		return r.err
	}
	return r.fakeGuardStore.Set(ctx, key, ttl)
}

// TestGuardStoreSetMirrorsBanToFallback verifies a ban written to a healthy
// primary is also kept in the per-instance fallback, so the replica that
// wrote it still enforces it if the primary then goes down.
func TestGuardStoreSetMirrorsBanToFallback(t *testing.T) {
	_ = captureSlog(t)
	ctx := context.Background()
	primary := &recoverableGuardStore{fakeGuardStore: newFakeGuardStore("p", time.Now)}
	s := &guardStore{primary: primary, fallback: newFakeGuardStore("p", time.Now), failOpen: true}

	// Healthy primary: the ban is written there and mirrored locally.
	require.NoError(t, s.Set(ctx, "banned_ips:192.0.2.1", time.Hour))

	// Outage: the primary errors, the local copy keeps the ban.
	primary.err = errors.New("store down")
	banned, err := s.Exists(ctx, "banned_ips:192.0.2.1")
	require.NoError(t, err)
	require.True(t, banned)

	// Without a fallback there is nothing to mirror into, and no panic.
	primary.err = nil
	require.NoError(t, (&guardStore{primary: primary}).Set(ctx, "banned_ips:192.0.2.2", time.Hour))
}

// TestOpenGuardStoreLegacyRedisFields verifies a GuardConf built directly with
// only the Redis* fields still selects that store, prefix and outage policy,
// and that a set Cache* field always wins over its Redis* alias (the config
// parser fills RedisPrefix with its default even when cache_prefix is set).
func TestOpenGuardStoreLegacyRedisFields(t *testing.T) {
	store, err := openGuardStore(config.GuardConf{RateLimit: 1, RedisURL: "fail://x", RedisPrefix: "rp", RedisFailOpen: true})
	require.NoError(t, err)
	_, isFailing := store.primary.(*failingGuardStore)
	require.True(t, isFailing, "RedisURL must select the store")
	require.True(t, store.failOpen)
	fb, ok := store.fallback.(*fakeGuardStore)
	require.True(t, ok)
	require.Equal(t, "rp", fb.prefix)

	// RedisFailOpen false keeps the outage policy fail-closed.
	store, err = openGuardStore(config.GuardConf{RateLimit: 1, RedisURL: "fail://x", RedisFailOpen: false, CacheFailOpen: true})
	require.NoError(t, err)
	require.False(t, store.failOpen)
	require.Nil(t, store.fallback)

	// Both set: the Cache* values win, including the outage policy.
	store, err = openGuardStore(config.GuardConf{
		RateLimit: 1, CacheURL: "fail://a", CachePrefix: "it", CacheFailOpen: true,
		RedisURL: "memory://", RedisPrefix: "prest_guard", RedisFailOpen: false,
	})
	require.NoError(t, err)
	_, isFailing = store.primary.(*failingGuardStore)
	require.True(t, isFailing, "CacheURL must win over RedisURL")
	require.True(t, store.failOpen)
	fb, ok = store.fallback.(*fakeGuardStore)
	require.True(t, ok)
	require.Equal(t, "it", fb.prefix)
}
