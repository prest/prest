package middlewares

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
)

const guardTestInjection = "/teste?name=1%27%20OR%20%271%27%3D%271"

func guardRequestFrom(target, ip string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.RemoteAddr = ip + ":1234"
	return req
}

// TestGuardAutoBan mirrors guard-core's defaults: the 10th detection from
// one client bans it for an hour (403 "IP has been banned"), and every later
// request, clean or not, answers 403 "IP address banned".
func TestGuardAutoBan(t *testing.T) {
	n := newGuardOnlyStack(t, func(g *config.GuardConf) { g.AutoBan = true })
	serve := func(target, ip string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, guardRequestFrom(target, ip))
		return rec
	}

	for i := 1; i < guardAutoBanThreshold; i++ {
		res := serve(guardTestInjection, "192.0.2.10")
		require.Equal(t, http.StatusBadRequest, res.Code, "detection %d", i)
	}
	res := serve(guardTestInjection, "192.0.2.10")
	require.Equal(t, http.StatusForbidden, res.Code)
	require.Equal(t, "IP has been banned", res.Body.String())

	// Banned: even a clean request is refused.
	res = serve("/teste?name=alice", "192.0.2.10")
	require.Equal(t, http.StatusForbidden, res.Code)
	require.Equal(t, "IP address banned", res.Body.String())

	// Another client is untouched.
	require.Equal(t, http.StatusOK, serve("/teste?name=alice", "192.0.2.11").Code)
}

// TestGuardAutoBanOffInPassiveMode verifies passive mode never bans, as in
// guard-core (EnableIPBanning = AutoBan && !Passive).
func TestGuardAutoBanOffInPassiveMode(t *testing.T) {
	_ = captureSlog(t)
	n := newGuardOnlyStack(t, func(g *config.GuardConf) {
		g.AutoBan = true
		g.Passive = true
	})
	for i := 0; i < guardAutoBanThreshold+2; i++ {
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, guardRequestFrom(guardTestInjection, "192.0.2.10"))
		require.Equal(t, http.StatusOK, rec.Code)
	}
}

// TestGuardAutoBanStoreKeys verifies detections count on
// "<prefix>:detections:<ip>" and bans live on "<prefix>:banned_ips:<ip>",
// both with the one-hour ban duration as TTL, and that the ban lifts once
// its key expires.
func TestGuardAutoBanStoreKeys(t *testing.T) {
	now := time.Unix(1000, 0)
	store := newFakeGuardStore("prest_guard", func() time.Time { return now })
	h := guardHandlerFor(t, func(g *config.GuardConf) { g.AutoBan = true })
	h.bans.store = store

	for i := 1; i < guardAutoBanThreshold; i++ {
		require.Equal(t, http.StatusBadRequest, serveGuardHandler(h, guardRequestFrom(guardTestInjection, "192.0.2.1")).Code)
	}
	require.Equal(t, time.Hour, store.ttls["prest_guard:detections:192.0.2.1"])
	require.NotContains(t, store.keys(), "prest_guard:banned_ips:192.0.2.1")

	// Ban once the detection window holds the threshold.
	now = now.Add(time.Minute)
	require.Equal(t, http.StatusForbidden, serveGuardHandler(h, guardRequestFrom(guardTestInjection, "192.0.2.1")).Code)
	require.Equal(t, time.Hour, store.ttls["prest_guard:banned_ips:192.0.2.1"])

	// Still banned just before the hour, lifted after it; the detection
	// window (opened a minute before the ban) is gone too.
	now = now.Add(time.Hour - time.Second)
	require.Equal(t, http.StatusForbidden, serveGuardHandler(h, guardRequestFrom("/teste", "192.0.2.1")).Code)
	now = now.Add(time.Second)
	require.Equal(t, http.StatusOK, serveGuardHandler(h, guardRequestFrom("/teste", "192.0.2.1")).Code)
	require.Equal(t, http.StatusBadRequest, serveGuardHandler(h, guardRequestFrom(guardTestInjection, "192.0.2.1")).Code)
}

// TestGuardAutoBanDetectionWindowExpires verifies detections older than the
// window no longer count toward a ban, so the counter cannot grow forever.
func TestGuardAutoBanDetectionWindowExpires(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	a := &guardAutoBan{store: newFakeGuardStore("p", func() time.Time { return now }), threshold: 2, duration: time.Hour}

	banned, err := a.record(ctx, "192.0.2.1")
	require.NoError(t, err)
	require.False(t, banned)
	now = now.Add(time.Hour)
	banned, err = a.record(ctx, "192.0.2.1")
	require.NoError(t, err)
	require.False(t, banned, "the first detection expired with its window")
	banned, err = a.record(ctx, "192.0.2.1")
	require.NoError(t, err)
	require.True(t, banned)
	banned, err = a.isBanned(ctx, "192.0.2.1")
	require.NoError(t, err)
	require.True(t, banned)
}

// setFailingGuardStore fails only on Set, so a detection is counted but the
// ban cannot be stored.
type setFailingGuardStore struct{ *fakeGuardStore }

func (setFailingGuardStore) Set(context.Context, string, time.Duration) error {
	return errors.New("store down")
}

// TestGuardBanStoreFailureFailsClosed verifies store errors in the ban
// check and in recording a ban answer 503 instead of skipping the check.
func TestGuardBanStoreFailureFailsClosed(t *testing.T) {
	_ = captureSlog(t)
	h := guardHandlerFor(t, func(g *config.GuardConf) { g.AutoBan = true })

	// The ban check itself fails.
	h.bans.store = &guardStore{primary: &failingGuardStore{err: errors.New("store down")}}
	rec := serveGuardHandler(h, guardRequestFrom("/teste", "192.0.2.1"))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, "Service temporarily unavailable", rec.Body.String())

	// A detection that would record a ban fails when the ban cannot be set.
	h.bans.threshold = 1
	h.bans.store = &guardStore{primary: setFailingGuardStore{newFakeGuardStore("p", time.Now)}}
	rec = serveGuardHandler(h, guardRequestFrom(guardTestInjection, "192.0.2.1"))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	// Counting the detection fails.
	h.bans.store = &guardStore{primary: &incrFailingGuardStore{newFakeGuardStore("p", time.Now)}}
	rec = serveGuardHandler(h, guardRequestFrom(guardTestInjection, "192.0.2.1"))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

// incrFailingGuardStore answers ban checks but cannot count detections.
type incrFailingGuardStore struct{ *fakeGuardStore }

func (incrFailingGuardStore) Incr(context.Context, string, time.Duration) (int64, time.Duration, error) {
	return 0, 0, errors.New("store down")
}

// TestGuardBanFailOpenKeepsBansLocal verifies fail-open bans through the
// per-instance fallback when the shared store is down.
func TestGuardBanFailOpenKeepsBansLocal(t *testing.T) {
	_ = captureSlog(t)
	h := guardHandlerFor(t, func(g *config.GuardConf) {
		g.AutoBan = true
		g.CacheURL = "fail://x"
		g.CacheFailOpen = true
	})
	for i := 1; i < guardAutoBanThreshold; i++ {
		require.Equal(t, http.StatusBadRequest, serveGuardHandler(h, guardRequestFrom(guardTestInjection, "192.0.2.1")).Code)
	}
	require.Equal(t, http.StatusForbidden, serveGuardHandler(h, guardRequestFrom(guardTestInjection, "192.0.2.1")).Code)
	rec := serveGuardHandler(h, guardRequestFrom("/teste", "192.0.2.1"))
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, "IP address banned", rec.Body.String())
}

// TestGuardAutoBanRefusesSelfDoS mirrors guard-core: loopback addresses and
// configured trusted proxies are never banned. Their attacks are still
// rejected with 400, later clean requests still pass, and a warning is logged.
func TestGuardAutoBanRefusesSelfDoS(t *testing.T) {
	cases := []struct {
		description string
		remoteAddr  string
	}{
		{"IPv4 loopback", "127.0.0.1:1234"},
		{"other IPv4 loopback address", "127.0.0.9:1234"},
		{"IPv6 loopback", "[::1]:1234"},
		{"IPv4-mapped loopback", "[::ffff:127.0.0.1]:1234"},
		{"trusted proxy peer without X-Forwarded-For", "10.0.0.5:1234"},
	}
	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			logs := captureSlog(t)
			h := guardHandlerFor(t, func(g *config.GuardConf) {
				g.AutoBan = true
				g.TrustedProxies = []string{"10.0.0.0/8"}
			})
			for i := 0; i < guardAutoBanThreshold+2; i++ {
				req := httptest.NewRequest(http.MethodGet, guardTestInjection, nil)
				req.RemoteAddr = c.remoteAddr
				rec := serveGuardHandler(h, req)
				// Every attack is still rejected, never escalated to a ban.
				require.Equal(t, http.StatusBadRequest, rec.Code, "detection %d", i+1)
				require.Equal(t, "Suspicious activity detected", rec.Body.String())
			}
			req := httptest.NewRequest(http.MethodGet, "/teste", nil)
			req.RemoteAddr = c.remoteAddr
			require.Equal(t, http.StatusOK, serveGuardHandler(h, req).Code)
			require.Contains(t, logs.String(), "would self-DoS this deployment")
		})
	}
}

// TestGuardProtocolPolicyVerdictsDoNotCountTowardBan verifies CRS protocol
// and policy rejections (here a text/plain body, CRS 920420) are answered 400
// but never feed the auto-ban counter, so a misconfigured client is not
// locked out once it sends conforming requests.
func TestGuardProtocolPolicyVerdictsDoNotCountTowardBan(t *testing.T) {
	store := newFakeGuardStore("prest_guard", time.Now)
	h := guardHandlerFor(t, func(g *config.GuardConf) { g.AutoBan = true })
	h.bans.store = store
	post := func(contentType string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/teste", strings.NewReader(`{"name":"alice"}`))
		req.Header.Set("Content-Type", contentType)
		req.RemoteAddr = "192.0.2.1:1234"
		return serveGuardHandler(h, req)
	}
	for i := 0; i < guardAutoBanThreshold+2; i++ {
		rec := post("text/plain")
		require.Equal(t, http.StatusBadRequest, rec.Code, "policy rejection %d", i+1)
		require.Equal(t, "Suspicious activity detected", rec.Body.String())
	}
	require.Empty(t, store.keys(), "no detection was counted")
	// The client fixes its Content-Type and is served.
	require.Equal(t, http.StatusOK, post("application/json").Code)
}
