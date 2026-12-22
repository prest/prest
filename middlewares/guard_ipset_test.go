package middlewares

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
)

func TestParseGuardIPList(t *testing.T) {
	list, err := parseGuardIPList("blacklist", []string{" 10.0.0.9 ", "", "192.168.0.0/16", "2001:db8::/32", "::ffff:198.51.100.7"})
	require.NoError(t, err)

	cases := []struct {
		ip   string
		want bool
	}{
		{"10.0.0.9", true},
		{"10.0.0.10", false},
		{"192.168.44.1", true},
		{"2001:db8::1", true},
		{"2001:db9::1", false},
		// An IPv4-mapped IPv6 entry matches the plain IPv4 client and back.
		{"198.51.100.7", true},
		{"::ffff:192.168.0.1", true},
	}
	for _, c := range cases {
		require.Equal(t, c.want, list.contains(netip.MustParseAddr(c.ip)), c.ip)
	}
	require.False(t, list.contains(netip.Addr{}))
	require.True(t, guardIPList{}.empty())
	require.False(t, list.empty())

	_, err = parseGuardIPList("whitelist", []string{"10.0.0.1", "10.0.0.0/33"})
	require.ErrorContains(t, err, `whitelist[1]: "10.0.0.0/33" is not an IP or CIDR`)
}

func TestParseGuardClientAddr(t *testing.T) {
	require.Equal(t, netip.MustParseAddr("192.0.2.1"), parseGuardClientAddr("192.0.2.1"))
	require.Equal(t, netip.MustParseAddr("192.0.2.1"), parseGuardClientAddr("::ffff:192.0.2.1"))
	require.False(t, parseGuardClientAddr("pipe").IsValid())
}

// TestGuardWhitelistIsAnAllowList verifies guard-core's whitelist semantics
// are kept: a non-empty whitelist denies every other client with 403, and a
// whitelisted client skips the blacklist, rate limits and payload inspection.
func TestGuardWhitelistIsAnAllowList(t *testing.T) {
	n := newGuardOnlyStack(t, func(g *config.GuardConf) {
		g.Whitelist = []string{"198.51.100.0/24"}
		g.Blacklist = []string{"198.51.100.7"}
		g.RateLimit = 1
		g.RateLimitWindow = 60
	})

	// Whitelisted client with an attack payload and over the rate limit: allowed.
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/teste?name=1%27%20OR%20%271%27%3D%271", nil)
		req.RemoteAddr = "198.51.100.7:1234"
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "request %d", i+1)
	}

	// Anyone outside the whitelist is denied with guard-core's 403 body.
	req := httptest.NewRequest(http.MethodGet, "/teste", nil)
	req.RemoteAddr = "192.0.2.1:1234"
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, "Forbidden", rec.Body.String())
}

// TestGuardBlacklistPassiveLogsOnly verifies passive mode logs a blacklisted
// client instead of rejecting it.
func TestGuardBlacklistPassiveLogsOnly(t *testing.T) {
	logs := captureSlog(t)
	n := newGuardOnlyStack(t, func(g *config.GuardConf) {
		g.Passive = true
		g.Blacklist = []string{"203.0.113.0/24"}
	})
	req := httptest.NewRequest(http.MethodGet, "/teste", nil)
	req.RemoteAddr = "203.0.113.7:54321"
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, logs.String(), "check=ip_security")
	require.Contains(t, logs.String(), "passive=true")
}
