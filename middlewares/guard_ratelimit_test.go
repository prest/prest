package middlewares

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
)

// guardHandlerFor builds the guard handler itself so tests can swap its
// stores for in-memory fakes.
func guardHandlerFor(t *testing.T, mutate func(*config.GuardConf)) *guardHandler {
	t.Helper()
	conf := config.GuardConf{PenetrationDetection: true, CacheFailOpen: true, CachePrefix: "prest_guard", MaxBodyBytes: 8192}
	if mutate != nil {
		mutate(&conf)
	}
	h, err := GuardMiddleware(conf)
	require.NoError(t, err)
	return h.(*guardHandler)
}

// serveGuardHandler runs one request through h in front of a 200 handler.
func serveGuardHandler(h *guardHandler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return rec
}

// TestGuardRateLimitResponseShape verifies the 429 mirrors guard-core: the
// "Too many requests" body plus a Retry-After header in seconds.
func TestGuardRateLimitResponseShape(t *testing.T) {
	n := newGuardOnlyStack(t, func(g *config.GuardConf) {
		g.RateLimit = 1
		g.RateLimitWindow = 30
	})
	require.Equal(t, http.StatusOK, serveGuardRequest(n, "/teste").Code)

	res := serveGuardRequest(n, "/teste")
	require.Equal(t, http.StatusTooManyRequests, res.Code)
	require.Equal(t, "Too many requests", res.Body.String())
	retry, err := strconv.Atoi(res.Header().Get("Retry-After"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, retry, 1)
	require.LessOrEqual(t, retry, 30)
}

// TestGuardRateLimitIsPerClient verifies one client's budget does not
// throttle another client.
func TestGuardRateLimitIsPerClient(t *testing.T) {
	n := newGuardOnlyStack(t, func(g *config.GuardConf) {
		g.RateLimit = 1
		g.RateLimitWindow = 60
	})
	for _, ip := range []string{"192.0.2.1", "192.0.2.2"} {
		req := httptest.NewRequest(http.MethodGet, "/teste", nil)
		req.RemoteAddr = ip + ":1234"
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, ip)
	}
}

// TestGuardRateLimitPassiveLogsOnly verifies passive mode logs an exceeded
// rate limit and lets the request through.
func TestGuardRateLimitPassiveLogsOnly(t *testing.T) {
	logs := captureSlog(t)
	n := newGuardOnlyStack(t, func(g *config.GuardConf) {
		g.Passive = true
		g.RateLimit = 1
		g.RateLimitWindow = 60
	})
	require.Equal(t, http.StatusOK, serveGuardRequest(n, "/teste").Code)
	res := serveGuardRequest(n, "/teste")
	require.Equal(t, http.StatusOK, res.Code)
	require.Empty(t, res.Header().Get("Retry-After"))
	require.Contains(t, logs.String(), "check=rate_limit")
	require.Contains(t, logs.String(), "passive=true")
}

// TestGuardRateLimitStoreKeysAndWindow verifies the limiter counts on
// "<prefix>:rate_limit:<ip>" with the configured window as TTL, and that a
// new window starts once the key expires.
func TestGuardRateLimitStoreKeysAndWindow(t *testing.T) {
	now := time.Unix(1000, 0)
	store := newFakeGuardStore("prest_guard", func() time.Time { return now })
	h := guardHandlerFor(t, func(g *config.GuardConf) {
		g.RateLimit = 2
		g.RateLimitWindow = 30
	})
	h.limiter.store = store

	// Two requests fit the budget, the third is throttled with the time
	// left in the window as Retry-After.
	for i := 0; i < 2; i++ {
		require.Equal(t, http.StatusOK, serveGuardHandler(h, guardRequestFrom("/teste", "192.0.2.1")).Code)
	}
	now = now.Add(10*time.Second + 200*time.Millisecond)
	rec := serveGuardHandler(h, guardRequestFrom("/teste", "192.0.2.1"))
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, "20", rec.Header().Get("Retry-After"), "19.8s left rounds up")
	require.Equal(t, []string{"prest_guard:rate_limit:192.0.2.1"}, store.keys())
	require.Equal(t, 30*time.Second, store.ttls["prest_guard:rate_limit:192.0.2.1"])

	// After the window the client starts over.
	now = now.Add(20 * time.Second)
	require.Equal(t, http.StatusOK, serveGuardHandler(h, guardRequestFrom("/teste", "192.0.2.1")).Code)
}

// TestGuardRateLimitDefaultWindow verifies a missing window falls back to
// one minute, as before the store port.
func TestGuardRateLimitDefaultWindow(t *testing.T) {
	h := guardHandlerFor(t, func(g *config.GuardConf) { g.RateLimit = 1 })
	require.Equal(t, time.Minute, h.limiter.window)
	require.EqualValues(t, 1, h.limiter.limit)
}

// TestGuardRateLimitCheck covers the limiter in isolation: under, at and
// over the limit.
func TestGuardRateLimitCheck(t *testing.T) {
	ctx := context.Background()
	l := &guardRateLimiter{store: newFakeGuardStore("p", time.Now), limit: 2, window: time.Minute}
	for i := 1; i <= 3; i++ {
		res, err := l.check(ctx, "192.0.2.1")
		require.NoError(t, err)
		require.Equal(t, i > 2, res.exceeded, "request %d", i)
		require.EqualValues(t, 2, res.limit)
	}
}

func TestGuardRetryAfter(t *testing.T) {
	require.Equal(t, "30", guardRetryAfter(30*time.Second))
	require.Equal(t, "30", guardRetryAfter(29*time.Second+time.Millisecond))
	// An expiry already reached, or unknown, still asks for one second.
	require.Equal(t, "1", guardRetryAfter(0))
	require.Equal(t, "1", guardRetryAfter(-time.Second))
	require.Equal(t, "1", guardRetryAfter(time.Millisecond))
	// Rounding up must not overflow near the largest duration.
	require.Equal(t, "9223372037", guardRetryAfter(time.Duration(math.MaxInt64)))
}
