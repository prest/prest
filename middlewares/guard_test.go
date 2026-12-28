package middlewares

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"
)

// newGuardTestStack builds the full pREST middleware stack with the given
// guard config mutation applied.
func newGuardTestStack(t *testing.T, mutate func(*config.GuardConf)) *negroni.Negroni {
	t.Helper()
	cfg := &config.Prest{}
	// Production defaults: parseGuardConfig applies these before the
	// middleware ever sees the struct, so tests start from the same state
	// and mutate on top.
	cfg.Guard.PenetrationDetection = true
	cfg.Guard.CacheFailOpen = true
	cfg.Guard.CachePrefix = "prest_guard"
	cfg.Guard.MaxBodyBytes = 8192
	if mutate != nil {
		mutate(&cfg.Guard)
	}
	return New(cfg)
}

// serveGuardRequest sends a GET against the stack and records the response.
func serveGuardRequest(n *negroni.Negroni, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	return rec
}

// newGuardOnlyStack builds a stack with just the guard handler in front of a
// stub terminal handler that answers 200 and echoes the request body, so
// tests assert guard behavior without the rest of the pREST stack.
func newGuardOnlyStack(t *testing.T, mutate func(*config.GuardConf)) *negroni.Negroni {
	t.Helper()
	conf := config.GuardConf{
		// Production defaults from parseGuardConfig (see newGuardTestStack).
		PenetrationDetection: true,
		CacheFailOpen:        true,
		CachePrefix:          "prest_guard",
		MaxBodyBytes:         8192,
	}
	if mutate != nil {
		mutate(&conf)
	}
	handler, err := GuardMiddleware(conf)
	require.NoError(t, err)
	return negroni.New(handler, negroni.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request, _ http.HandlerFunc,
	) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
}

// captureSlog redirects the default slog logger into a buffer for the
// duration of the test.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

// TestGuardDisabledByDefault verifies no engine is built unless guard.enabled
// is explicitly turned on.
func TestGuardDisabledByDefault(t *testing.T) {
	n := newGuardTestStack(t, nil)
	// With guard disabled even an obvious injection attempt must pass through
	// untouched: no engine is built and behavior is byte-identical to before.
	res := serveGuardRequest(n, "/teste?name=1%27%20OR%20%271%27%3D%271")
	require.Equal(t, http.StatusOK, res.Code)
}

// TestGuardEnabledBlocksInjection verifies query injection payloads are
// rejected with 400 while clean requests pass.
func TestGuardEnabledBlocksInjection(t *testing.T) {
	n := newGuardTestStack(t, func(g *config.GuardConf) {
		g.Enabled = true
	})

	res := serveGuardRequest(n, "/teste?name=1%27%20OR%20%271%27%3D%271")
	// Penetration detection answers 400 Bad Request for matched payloads.
	require.Equal(t, http.StatusBadRequest, res.Code)

	res = serveGuardRequest(n, "/teste?name=alice")
	require.Equal(t, http.StatusOK, res.Code)
}

// TestGuardPassiveModeLogsButDoesNotBlock verifies passive preview logs the
// block through the OnBlock hook without rejecting the request.
func TestGuardPassiveModeLogsButDoesNotBlock(t *testing.T) {
	logs := captureSlog(t)
	n := newGuardTestStack(t, func(g *config.GuardConf) {
		g.Enabled = true
		g.Passive = true
	})

	res := serveGuardRequest(n, "/teste?name=1%27%20OR%20%271%27%3D%271")
	require.Equal(t, http.StatusOK, res.Code)
	// Passive preview must actually emit "would have blocked" logs.
	require.Contains(t, logs.String(), "guard request blocked")
	require.Contains(t, logs.String(), "passive=true")
}

// TestGuardRateLimitPerClient verifies the per-client rate limit returns 429
// once the configured request count is exceeded.
func TestGuardRateLimitPerClient(t *testing.T) {
	n := newGuardTestStack(t, func(g *config.GuardConf) {
		g.Enabled = true
		g.RateLimit = 2
		g.RateLimitWindow = 60
	})

	for i := 0; i < 2; i++ {
		res := serveGuardRequest(n, "/teste")
		require.Equal(t, http.StatusOK, res.Code, "request %d within limit", i+1)
	}
	res := serveGuardRequest(n, "/teste")
	require.Equal(t, http.StatusTooManyRequests, res.Code)
}

// TestGuardBlacklistBlockedWhitelistAllowed verifies blacklisted CIDRs are
// rejected with 403.
func TestGuardBlacklistBlockedWhitelistAllowed(t *testing.T) {
	n := newGuardTestStack(t, func(g *config.GuardConf) {
		g.Enabled = true
		g.Blacklist = []string{"203.0.113.0/24"}
	})

	req := httptest.NewRequest(http.MethodGet, "/teste", nil)
	req.RemoteAddr = "203.0.113.7:54321"
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)
}

// TestGuardExcludePathsSkipsAllChecks verifies excluded paths bypass every
// guard check, including IP policy and rate limits, via the prest-side
// short-circuit.
func TestGuardExcludePathsSkipsAllChecks(t *testing.T) {
	n := newGuardTestStack(t, func(g *config.GuardConf) {
		g.Enabled = true
		g.Blacklist = []string{"203.0.113.0/24"}
		g.ExcludePaths = []string{"/health"}
	})

	// exclude_paths promises "skips guard checks": even IP policy must not
	// apply on excluded paths and their subtrees.
	for _, target := range []string{"/health", "/health/ready"} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.RemoteAddr = "203.0.113.7:54321"
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "path %s", target)
	}

	// The same blocked IP is still rejected on regular paths.
	req := httptest.NewRequest(http.MethodGet, "/teste", nil)
	req.RemoteAddr = "203.0.113.7:54321"
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)

	// Subtree matching is exact: "/healthcheck" is not "/health".
	req = httptest.NewRequest(http.MethodGet, "/healthcheck", nil)
	req.RemoteAddr = "203.0.113.7:54321"
	rec = httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)
}

// TestGuardInvalidConfigFailsClosed verifies an unusable engine config answers
// 500 on every request instead of serving unguarded.
func TestGuardInvalidConfigFailsClosed(t *testing.T) {
	n := newGuardTestStack(t, func(g *config.GuardConf) {
		g.Enabled = true
		g.BlockCloudProviders = []string{"not-a-provider"}
	})

	res := serveGuardRequest(n, "/teste")
	require.Equal(t, http.StatusInternalServerError, res.Code)
}

// TestGuardInvalidEnabledFailsClosed verifies a non-boolean guard.enabled
// carried on GuardConf.Invalid mounts the fail-closed middleware.
func TestGuardInvalidEnabledFailsClosed(t *testing.T) {
	// config.Parse cannot return errors, so a non-boolean guard.enabled is
	// carried on GuardConf.Invalid: New() must mount the 500 middleware even
	// though Enabled itself parsed as false.
	n := newGuardTestStack(t, func(g *config.GuardConf) {
		g.Invalid = errors.New(`guard.enabled: "yes" is not a valid boolean`)
	})

	res := serveGuardRequest(n, "/teste")
	require.Equal(t, http.StatusInternalServerError, res.Code)
}

// TestGuardTrustedProxyResolution covers X-Forwarded-For handling for trusted
// and untrusted peers, including the rightmost-untrusted hop rule.
func TestGuardTrustedProxyResolution(t *testing.T) {
	t.Run("untrusted peer ignores forwarded header", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) {
			g.TrustedProxies = []string{"10.0.0.9"}
			g.Blacklist = []string{"1.2.3.4/32"}
		})
		req := httptest.NewRequest(http.MethodGet, "/teste", nil)
		req.RemoteAddr = "203.0.113.7:54321"
		// Spoofed header from an untrusted peer must be ignored entirely.
		req.Header.Set("X-Forwarded-For", "1.2.3.4")
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("trusted peer resolves client from forwarded header", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) {
			g.TrustedProxies = []string{"10.0.0.9"}
			g.Blacklist = []string{"1.2.3.4/32"}
		})
		req := httptest.NewRequest(http.MethodGet, "/teste", nil)
		req.RemoteAddr = "10.0.0.9:54321"
		req.Header.Set("X-Forwarded-For", "1.2.3.4")
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("rightmost untrusted hop wins", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) {
			g.TrustedProxies = []string{"10.0.0.9", "10.0.0.8"}
			g.Blacklist = []string{"1.2.3.4/32"}
		})
		req := httptest.NewRequest(http.MethodGet, "/teste", nil)
		req.RemoteAddr = "10.0.0.9:54321"
		// 10.0.0.9 and 10.0.0.8 are trusted, so the client is 1.2.3.4.
		req.Header.Set("X-Forwarded-For", "1.2.3.4, 10.0.0.8, 10.0.0.9")
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("forwarded header split across lines joins hops", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) {
			g.TrustedProxies = []string{"10.0.0.9", "10.0.0.8"}
			g.Blacklist = []string{"1.2.3.4/32"}
		})
		req := httptest.NewRequest(http.MethodGet, "/teste", nil)
		req.RemoteAddr = "10.0.0.9:54321"
		// A proxy that appends a second X-Forwarded-For header line instead of
		// joining its hop into the existing value: the spoofable 9.9.9.9 must
		// not shadow the real client 1.2.3.4 recorded by the trusted proxy.
		req.Header["X-Forwarded-For"] = []string{"9.9.9.9", "1.2.3.4, 10.0.0.9"}
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("unlisted client behind trusted proxy is allowed", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) {
			g.TrustedProxies = []string{"10.0.0.9"}
			g.Blacklist = []string{"1.2.3.4/32"}
		})
		req := httptest.NewRequest(http.MethodGet, "/teste", nil)
		req.RemoteAddr = "10.0.0.9:54321"
		req.Header.Set("X-Forwarded-For", "198.51.100.7")
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
	})
}

// TestGuardBodyScan covers the bounded body pre-scan: enforcing mode rejects
// body-only attack payloads with 400, clean bodies pass through intact, and
// passive mode logs the threat without rejecting.
func TestGuardBodyScan(t *testing.T) {
	t.Run("enforcing blocks threat in body", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) {})
		req := httptest.NewRequest(http.MethodPost, "/teste",
			strings.NewReader(`{"name": "1' OR '1'='1"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "198.51.100.7:54321"
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Equal(t, "Suspicious activity detected", rec.Body.String())
	})

	t.Run("enforcing passes clean body through intact", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) {
			// Tiny cap so the echo handler proves bytes beyond the scan cap
			// are restored for downstream handlers.
			g.MaxBodyBytes = 8
		})
		payload := `abcdefgh-"harmless"`
		req := httptest.NewRequest(http.MethodPost, "/teste", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "198.51.100.7:54321"
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, payload, rec.Body.String())
	})

	t.Run("passive logs and passes threat in body", func(t *testing.T) {
		logs := captureSlog(t)
		n := newGuardOnlyStack(t, func(g *config.GuardConf) {
			g.Passive = true
		})
		req := httptest.NewRequest(http.MethodPost, "/teste",
			strings.NewReader(`{"name": "1' OR '1'='1"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "198.51.100.7:54321"
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, logs.String(), "guard request blocked")
		require.Contains(t, logs.String(), "check=suspicious_activity")
	})

	t.Run("whitelisted client skips body scan", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) {
			g.Whitelist = []string{"198.51.100.7"}
		})
		req := httptest.NewRequest(http.MethodPost, "/teste",
			strings.NewReader(`{"name": "1' OR '1'='1"}`))
		req.RemoteAddr = "198.51.100.7:54321"
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, `{"name": "1' OR '1'='1"}`, rec.Body.String())
	})

	t.Run("non-whitelisted client denied by engine before body scan", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) {
			g.Whitelist = []string{"198.51.100.7"}
		})
		req := httptest.NewRequest(http.MethodPost, "/teste",
			strings.NewReader(`{"name": "1' OR '1'='1"}`))
		req.RemoteAddr = "198.51.100.8:54321"
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		// With a whitelist configured the engine denies everyone else outright,
		// so the body scan's 400 must not preempt the engine's 403.
		require.Equal(t, http.StatusForbidden, rec.Code)
	})
}

// TestGuardInvalidConfigBodyIsValidJSON proves the 500 body of an invalid
// guard config is one valid JSON document even when the underlying error
// carries quotes from echoed config input.
func TestGuardInvalidConfigBodyIsValidJSON(t *testing.T) {
	// The fail-closed middleware mounts through New(), not GuardMiddleware
	// (which returns the error), so the full stack is the unit under test.
	logs := captureSlog(t)
	n := newGuardTestStack(t, func(g *config.GuardConf) {
		g.Invalid = errors.New(`guard.enabled: "yes" is not a valid boolean`)
	})
	req := httptest.NewRequest(http.MethodGet, "/teste", nil)
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	var parsed map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &parsed))
	require.Equal(t, "guard configuration invalid", parsed["error"])
	require.NotContains(t, rec.Body.String(), "yes")
	require.NotContains(t, rec.Body.String(), "not a valid boolean")
	require.Contains(t, logs.String(), "not a valid boolean")
}

// TestGuardEngineRunsBeforeBodyScan verifies the engine's verdicts take
// precedence over the body scan: over-limit clients get the engine's 429 and
// blacklisted peers get the engine's 403 even when the body also carries an
// attack payload.
func TestGuardEngineRunsBeforeBodyScan(t *testing.T) {
	n := newGuardOnlyStack(t, func(g *config.GuardConf) {
		g.RateLimit = 1
		g.RateLimitWindow = 60
	})

	// The first request consumes the single-request rate limit budget.
	res := serveGuardRequest(n, "/teste")
	require.Equal(t, http.StatusOK, res.Code)

	// The next request carries a body-only payload: the engine's 429 must win
	// over the body scan's 400.
	req := httptest.NewRequest(http.MethodPost, "/teste",
		strings.NewReader(`{"name": "1' OR '1'='1"}`))
	req.RemoteAddr = "192.0.2.1:1234"
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)

	// A blacklisted peer with an attack body gets the engine's 403, not the
	// body scan's 400.
	n = newGuardOnlyStack(t, func(g *config.GuardConf) {
		g.Blacklist = []string{"198.51.100.0/24"}
	})
	req = httptest.NewRequest(http.MethodPost, "/teste",
		strings.NewReader(`{"name": "1' OR '1'='1"}`))
	req.RemoteAddr = "198.51.100.7:54321"
	rec = httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestGuardMiddlewareRejectsUnusableConfig(t *testing.T) {
	t.Run("carried invalid error", func(t *testing.T) {
		_, err := GuardMiddleware(config.GuardConf{Invalid: errors.New("boom")})
		require.ErrorContains(t, err, "guard config invalid")
		require.ErrorContains(t, err, "boom")
	})
	t.Run("bad trusted proxy entry", func(t *testing.T) {
		_, err := GuardMiddleware(config.GuardConf{TrustedProxies: []string{"not-an-ip"}})
		require.ErrorContains(t, err, "trusted_proxies[0]")
	})
	t.Run("unknown cloud provider", func(t *testing.T) {
		_, err := GuardMiddleware(config.GuardConf{BlockCloudProviders: []string{"not-a-provider"}})
		require.ErrorContains(t, err, "guard config invalid")
		require.ErrorContains(t, err, "not-a-provider")
	})
	t.Run("known cloud provider builds without network access", func(t *testing.T) {
		// Ranges load lazily on the first request, so building the guard
		// never waits on or fails because of the providers' endpoints.
		_, err := GuardMiddleware(config.GuardConf{BlockCloudProviders: []string{"AWS", "GCP:!us-central1"}})
		require.NoError(t, err)
	})
	t.Run("bad whitelist entry", func(t *testing.T) {
		_, err := GuardMiddleware(config.GuardConf{Whitelist: []string{"10.0.0.1", "nope"}})
		require.ErrorContains(t, err, `whitelist[1]: "nope" is not an IP or CIDR`)
	})
	t.Run("bad blacklist entry", func(t *testing.T) {
		_, err := GuardMiddleware(config.GuardConf{Blacklist: []string{"300.1.1.1"}})
		require.ErrorContains(t, err, `blacklist[0]: "300.1.1.1" is not an IP or CIDR`)
	})
	t.Run("cache url with no registered store", func(t *testing.T) {
		_, err := GuardMiddleware(config.GuardConf{RateLimit: 1, RateLimitWindow: 60, CacheURL: "http://not-a-store"})
		require.ErrorContains(t, err, "cache_url")
		require.NotContains(t, err.Error(), "not-a-store")
	})
}

func TestGuardZeroMaxBodyBytesStillScansBody(t *testing.T) {
	n := newGuardOnlyStack(t, func(g *config.GuardConf) { g.MaxBodyBytes = 0 })
	req := httptest.NewRequest(http.MethodPost, "/teste",
		strings.NewReader(`{"name": "1' OR '1'='1"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.1:1234"
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestTrustedProxySetParsing(t *testing.T) {
	require.Nil(t, mustTrustedSet(t, nil))

	set := mustTrustedSet(t, []string{" 10.0.0.9 ", "", "192.168.0.0/16", "::1"})
	require.True(t, set.contains(net.ParseIP("10.0.0.9")))
	require.True(t, set.contains(net.ParseIP("192.168.5.5")))
	require.True(t, set.contains(net.ParseIP("::1")))
	require.False(t, set.contains(net.ParseIP("10.0.0.10")))
	require.False(t, set.contains(nil))
	require.False(t, (*trustedProxySet)(nil).contains(net.ParseIP("10.0.0.9")))

	_, err := newTrustedProxySet([]string{"10.0.0.1", "300.0.0.0/8"})
	require.ErrorContains(t, err, `trusted_proxies[1]: "300.0.0.0/8" is not an IP or CIDR`)
}

func mustTrustedSet(t *testing.T, entries []string) *trustedProxySet {
	t.Helper()
	set, err := newTrustedProxySet(entries)
	require.NoError(t, err)
	return set
}

func TestApplyTrustedProxyEdgeCases(t *testing.T) {
	trusted := mustTrustedSet(t, []string{"10.0.0.0/8"})
	cases := []struct {
		name       string
		trusted    *trustedProxySet
		remoteAddr string
		xff        []string
		want       string
	}{
		{"no trusted set", nil, "10.0.0.1:1", []string{"1.2.3.4"}, "10.0.0.1:1"},
		{"empty forwarded header", trusted, "10.0.0.1:1", []string{"  "}, "10.0.0.1:1"},
		{"malformed hop keeps peer", trusted, "10.0.0.1:1", []string{"1.2.3.4, garbage"}, "10.0.0.1:1"},
		{"all hops trusted uses leftmost", trusted, "10.0.0.1:1", []string{"10.0.0.5, 10.0.0.6"}, "10.0.0.5:0"},
		{"peer without port", trusted, "10.0.0.1", []string{"1.2.3.4"}, "1.2.3.4:0"},
		{"untrusted peer ignored", trusted, "9.9.9.9:1", []string{"1.2.3.4"}, "9.9.9.9:1"},
		{"hop with port", trusted, "10.0.0.1:1", []string{"1.2.3.4:51234"}, "1.2.3.4:0"},
		{"ipv6 hop with port", trusted, "10.0.0.1:1", []string{"[2001:db8::1]:51234"}, "[2001:db8::1]:0"},
		{"trusted hop with port is skipped", trusted, "10.0.0.1:1", []string{"1.2.3.4, 10.0.0.7:443"}, "1.2.3.4:0"},
		{"bare ipv6 hop", trusted, "10.0.0.1:1", []string{"2001:db8::1"}, "[2001:db8::1]:0"},
		{"untrusted hop with port stays untrusted", trusted, "10.0.0.1:1", []string{"1.2.3.4, 9.9.9.9:80"}, "9.9.9.9:0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = c.remoteAddr
			for _, h := range c.xff {
				req.Header.Add("X-Forwarded-For", h)
			}
			applyTrustedProxy(req, c.trusted)
			require.Equal(t, c.want, req.RemoteAddr)
		})
	}
}

func TestPathExclusionsNormalizeAndMatch(t *testing.T) {
	ex := newPathExclusions([]string{" /health ", "", "  "})
	require.Equal(t, []string{"/health"}, ex.entries)
	require.True(t, ex.matches("/health/ready"))
	require.False(t, ex.matches("/healthcheck"))
	require.True(t, newPathExclusions([]string{"/"}).matches("/anything"))
	require.False(t, newPathExclusions(nil).matches("/health"))
}

func TestLogGuardBlockEventWritesMetadataOnly(t *testing.T) {
	logs := captureSlog(t)
	// The guard logs only metadata it chose itself: request headers, query
	// strings and bodies never reach the log line.
	req := httptest.NewRequest(http.MethodGet, "/x?secret=hunter2", nil)
	req.RemoteAddr = "192.0.2.1:1234"
	logGuardRequestBlock(req, true, "rate_limit", "too many", "t")
	out := logs.String()
	for _, want := range []string{"passive=true", "check=rate_limit", "client_ip=192.0.2.1", "path=/x", "method=GET"} {
		require.Contains(t, out, want)
	}
	require.NotContains(t, out, "hunter2")
}

// TestGuardPassiveModeNeverBlocksOnFailures verifies passive preview mode
// logs store failures but still forwards the request, while active mode keeps
// rejecting them. An unreadable body is the exception: both modes refuse it.
func TestGuardPassiveModeNeverBlocksOnFailures(t *testing.T) {
	t.Run("rate limit store failure", func(t *testing.T) {
		logs := captureSlog(t)
		for _, passive := range []bool{true, false} {
			h := guardHandlerFor(t, func(g *config.GuardConf) {
				g.Passive = passive
				g.RateLimit = 5
				g.CacheURL = "fail://x"
				g.CacheFailOpen = false
			})
			rec := serveGuardHandler(h, guardRequestFrom("/teste", "192.0.2.1"))
			if passive {
				// Passive: the failing store is logged, the request is served.
				require.Equal(t, http.StatusOK, rec.Code)
				require.Contains(t, logs.String(), "guard cache store unavailable")
			} else {
				// Active: fail closed with 503 as before.
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			}
		}
	})

	t.Run("inspection failure", func(t *testing.T) {
		logs := captureSlog(t)
		for _, passive := range []bool{true, false} {
			h := guardHandlerFor(t, func(g *config.GuardConf) { g.Passive = passive })
			req := guardRequestFrom("/teste", "192.0.2.1")
			req.Method = http.MethodPost
			req.Body = failingBody{}
			req.ContentLength = 10
			rec := serveGuardHandler(h, req)
			// An unreadable body fails closed in both modes (ADVISORY F3):
			// passive mode logs it and refuses too, so no handler runs on a
			// body the guard could not read.
			require.Equal(t, http.StatusInternalServerError, rec.Code, "passive %t", passive)
			require.Equal(t, "Security check failed", rec.Body.String())
			require.Contains(t, logs.String(), "guard request inspection failed")
			if passive {
				require.Contains(t, logs.String(), "passive=true")
			}
		}
	})
}

// TestGuardSecurityHeaders verifies guard-core's default security header set
// is written on pass-through and guard-generated responses, and that excluded
// paths are left untouched as before.
func TestGuardSecurityHeaders(t *testing.T) {
	want := map[string]string{
		"X-Content-Type-Options":            "nosniff",
		"X-Frame-Options":                   "SAMEORIGIN",
		"X-XSS-Protection":                  "1; mode=block",
		"Referrer-Policy":                   "strict-origin-when-cross-origin",
		"Permissions-Policy":                "geolocation=(), microphone=(), camera=()",
		"X-Permitted-Cross-Domain-Policies": "none",
		"X-Download-Options":                "noopen",
		"Cross-Origin-Embedder-Policy":      "require-corp",
		"Cross-Origin-Opener-Policy":        "same-origin",
		"Cross-Origin-Resource-Policy":      "same-origin",
		"Strict-Transport-Security":         "max-age=31536000; includeSubDomains",
	}
	requireHeaders := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		for name, value := range want {
			require.Equal(t, value, rec.Header().Get(name), name)
		}
	}

	t.Run("pass-through response", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) { g.Enabled = true })
		rec := serveGuardRequest(n, "/teste?name=alice")
		require.Equal(t, http.StatusOK, rec.Code)
		requireHeaders(t, rec)
	})
	t.Run("blocked response", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) { g.Enabled = true })
		rec := serveGuardRequest(n, "/teste?name=1%27%20OR%20%271%27%3D%271")
		require.Equal(t, http.StatusBadRequest, rec.Code)
		requireHeaders(t, rec)
	})
	t.Run("passive response", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) { g.Enabled = true; g.Passive = true })
		rec := serveGuardRequest(n, "/teste?name=1%27%20OR%20%271%27%3D%271")
		require.Equal(t, http.StatusOK, rec.Code)
		requireHeaders(t, rec)
	})
	t.Run("excluded path is untouched", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) { g.Enabled = true; g.ExcludePaths = []string{"/health"} })
		rec := serveGuardRequest(n, "/health")
		require.Equal(t, http.StatusOK, rec.Code)
		for name := range want {
			require.Empty(t, rec.Header().Get(name), name)
		}
	})
}

// newGuardCloudStack builds a guard-only stack that blocks AWS and preloads
// the AWS ranges, so the requests below never reach the real AWS endpoint.
// 203.0.113.0/24 stands in for an AWS range in us-east-1 and
// 198.51.100.0/24 for one in eu-west-1.
func newGuardCloudStack(t *testing.T, mutate func(*config.GuardConf)) *negroni.Negroni {
	t.Helper()
	conf := config.GuardConf{
		BlockCloudProviders: []string{"AWS"},
		CacheFailOpen:       true,
		CachePrefix:         "prest_guard",
		MaxBodyBytes:        8192,
	}
	if mutate != nil {
		mutate(&conf)
	}
	handler, err := GuardMiddleware(conf)
	require.NoError(t, err)
	h, ok := handler.(*guardHandler)
	require.True(t, ok)
	require.NotNil(t, h.cloud)
	h.cloud.install("AWS", map[netip.Prefix]string{
		netip.MustParsePrefix("203.0.113.0/24"):  "us-east-1",
		netip.MustParsePrefix("198.51.100.0/24"): "eu-west-1",
	})
	return negroni.New(handler, negroni.HandlerFunc(func(w http.ResponseWriter, _ *http.Request, _ http.HandlerFunc) {
		w.WriteHeader(http.StatusOK)
	}))
}

func serveGuardFrom(n http.Handler, remoteAddr, target string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.RemoteAddr = remoteAddr
	for name, values := range header {
		req.Header[name] = values
	}
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	return rec
}

// TestGuardBlocksCloudProviderIPs covers block_cloud_providers end to end
// inside the guard: clients in a blocked provider's ranges get 403, other
// clients pass, and the usual guard exemptions still apply.
func TestGuardBlocksCloudProviderIPs(t *testing.T) {
	t.Run("client in a blocked provider range is rejected", func(t *testing.T) {
		logs := captureSlog(t)
		n := newGuardCloudStack(t, nil)
		rec := serveGuardFrom(n, "203.0.113.9:4000", "/teste", nil)
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.Equal(t, "Cloud provider IP not allowed", rec.Body.String())
		// The block is logged with the provider that matched.
		require.Contains(t, logs.String(), "check=cloud_provider")
		require.Contains(t, logs.String(), "trigger=AWS")
	})
	t.Run("client outside every blocked range passes", func(t *testing.T) {
		n := newGuardCloudStack(t, nil)
		require.Equal(t, http.StatusOK, serveGuardFrom(n, "192.0.2.10:4000", "/teste", nil).Code)
	})
	t.Run("real client behind a trusted proxy is the one checked", func(t *testing.T) {
		n := newGuardCloudStack(t, func(g *config.GuardConf) { g.TrustedProxies = []string{"10.0.0.0/8"} })
		// The proxy itself is not a cloud address, the forwarded client is.
		rec := serveGuardFrom(n, "10.0.0.2:4000", "/teste", http.Header{"X-Forwarded-For": {"203.0.113.9"}})
		require.Equal(t, http.StatusForbidden, rec.Code)
	})
	t.Run("region carve-out lets that region through", func(t *testing.T) {
		n := newGuardCloudStack(t, func(g *config.GuardConf) { g.BlockCloudProviders = []string{"AWS:!eu-west-1"} })
		// eu-west-1 is carved out, us-east-1 is still blocked.
		require.Equal(t, http.StatusOK, serveGuardFrom(n, "198.51.100.9:4000", "/teste", nil).Code)
		require.Equal(t, http.StatusForbidden, serveGuardFrom(n, "203.0.113.9:4000", "/teste", nil).Code)
	})
	t.Run("whitelisted client is never cloud-blocked", func(t *testing.T) {
		n := newGuardCloudStack(t, func(g *config.GuardConf) { g.Whitelist = []string{"203.0.113.9"} })
		require.Equal(t, http.StatusOK, serveGuardFrom(n, "203.0.113.9:4000", "/teste", nil).Code)
	})
	t.Run("excluded paths skip the check", func(t *testing.T) {
		n := newGuardCloudStack(t, func(g *config.GuardConf) { g.ExcludePaths = []string{"/health"} })
		require.Equal(t, http.StatusOK, serveGuardFrom(n, "203.0.113.9:4000", "/health", nil).Code)
	})
	t.Run("passive mode only logs", func(t *testing.T) {
		logs := captureSlog(t)
		n := newGuardCloudStack(t, func(g *config.GuardConf) { g.Passive = true })
		require.Equal(t, http.StatusOK, serveGuardFrom(n, "203.0.113.9:4000", "/teste", nil).Code)
		require.Contains(t, logs.String(), "check=cloud_provider")
		require.Contains(t, logs.String(), "passive=true")
	})
}
