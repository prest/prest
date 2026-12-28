package middlewares

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/corazawaf/coraza/v3"
	"github.com/urfave/negroni/v3"

	"github.com/prest/prest/v2/config"
)

// GuardMiddleware wraps the request chain with the guard: IP policy and
// auto-bans, per-client rate limits and request payload
// inspection (Coraza with the OWASP Core Rule Set). The middleware sits after
// CORS so blocked responses keep CORS headers, and before JWT auth so the auth
// endpoint is covered by rate limits.
//
// Opt-in via [guard] config (PREST_GUARD_* env vars); DisabledByDefault means
// New() never builds a guard unless guard.enabled is true.
func GuardMiddleware(conf config.GuardConf) (negroni.Handler, error) {
	// An invalid config (e.g. a non-boolean guard.enabled) must fail closed
	// here so New() mounts invalidGuardConfigMiddleware instead of serving
	// requests without the security the operator asked for.
	if conf.Invalid != nil {
		return nil, fmt.Errorf("guard config invalid: %w", conf.Invalid)
	}
	cloud, err := newGuardCloudBlocker(conf.BlockCloudProviders, guardCloudDefaultSources, &http.Client{}, time.Now)
	if err != nil {
		return nil, fmt.Errorf("guard config invalid: %w", err)
	}

	trustedProxies, err := newTrustedProxySet(conf.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("guard config invalid: %w", err)
	}
	whitelist, err := parseGuardIPList("whitelist", conf.Whitelist)
	if err != nil {
		return nil, fmt.Errorf("guard config invalid: %w", err)
	}
	blacklist, err := parseGuardIPList("blacklist", conf.Blacklist)
	if err != nil {
		return nil, fmt.Errorf("guard config invalid: %w", err)
	}

	store, err := openGuardStore(conf)
	if err != nil {
		return nil, err
	}

	// MaxBodyBytes comes from config (default 8 KiB via parseGuardConfig),
	// but fall back to a default so a zero value never silently disables
	// the body pre-scan.
	maxBodyBytes := conf.MaxBodyBytes
	if maxBodyBytes <= 0 {
		maxBodyBytes = guardDefaultMaxBodyBytes
	}

	h := &guardHandler{
		passive:      conf.Passive,
		exclusions:   newPathExclusions(conf.ExcludePaths),
		trusted:      trustedProxies,
		whitelist:    whitelist,
		blacklist:    blacklist,
		maxBodyBytes: maxBodyBytes,
		cloud:        cloud,
	}
	if conf.RateLimit > 0 {
		h.limiter = newGuardLimiter(conf, store)
	}
	if conf.AutoBan && !conf.Passive {
		h.bans = newGuardAutoBan(store, trustedProxies)
	}
	if conf.PenetrationDetection {
		waf, err := guardCRS(conf.ExcludedRules)
		if err != nil {
			return nil, fmt.Errorf("guard waf init failed: %w", err)
		}
		h.waf = waf
	}
	return h, nil
}

type guardHandler struct {
	passive      bool
	exclusions   *pathExclusions
	trusted      *trustedProxySet
	whitelist    guardIPList
	blacklist    guardIPList
	limiter      *guardRateLimiter
	bans         *guardAutoBan
	waf          coraza.WAF
	maxBodyBytes int64
	cloud        *guardCloudBlocker
}

var guardSecurityHeaders = [][2]string{
	{"X-Content-Type-Options", "nosniff"},
	{"X-Frame-Options", "SAMEORIGIN"},
	{"X-XSS-Protection", "1; mode=block"},
	{"Referrer-Policy", "strict-origin-when-cross-origin"},
	{"Permissions-Policy", "geolocation=(), microphone=(), camera=()"},
	{"X-Permitted-Cross-Domain-Policies", "none"},
	{"X-Download-Options", "noopen"},
	{"Cross-Origin-Embedder-Policy", "require-corp"},
	{"Cross-Origin-Opener-Policy", "same-origin"},
	{"Cross-Origin-Resource-Policy", "same-origin"},
	{"Strict-Transport-Security", "max-age=31536000; includeSubDomains"},
}

func (h *guardHandler) ServeHTTP(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	if h.exclusions.matches(r.URL.Path) {
		next(w, r)
		return
	}

	for _, header := range guardSecurityHeaders {
		w.Header().Set(header[0], header[1])
	}

	applyTrustedProxy(r, h.trusted)
	clientIP := requestClientHost(r)
	addr := parseGuardClientAddr(clientIP)
	if addr.IsValid() {
		clientIP = addr.String()
	}
	ctx := r.Context()

	if h.bans != nil {
		banned, err := h.bans.isBanned(ctx, clientIP)
		if err != nil {
			writeGuardResponse(w, http.StatusServiceUnavailable, guardMsgUnavailable)
			return
		}
		if banned {
			logGuardRequestBlock(r, false, "ip_security", "Banned IP attempted access", "")
			writeGuardResponse(w, http.StatusForbidden, guardMsgIPBanned)
			return
		}
	}

	whitelisted := false
	if !h.whitelist.empty() {
		whitelisted = h.whitelist.contains(addr)
		if !whitelisted && h.block(w, r, "ip_security", "IP not in whitelist", "", http.StatusForbidden, guardMsgForbidden) {
			return
		}
	} else if h.blacklist.contains(addr) && h.block(w, r, "ip_security", "IP in blacklist", "", http.StatusForbidden, guardMsgForbidden) {
		return
	}
	if whitelisted {
		next(w, r)
		return
	}

	if h.cloud != nil {
		if provider, ok := h.cloud.blocked(addr); ok && h.block(w, r, "cloud_provider", "Blocked cloud provider IP", provider, http.StatusForbidden, guardMsgCloudBlocked) {
			return
		}
	}

	if h.limiter != nil {
		res, err := h.limiter.check(ctx, clientIP)
		if err != nil && !h.passive {
			writeGuardResponse(w, http.StatusServiceUnavailable, guardMsgUnavailable)
			return
		}
		if err == nil && res.exceeded {
			if !h.passive {
				w.Header().Set("Retry-After", guardRetryAfter(res.retryAfter))
			}
			if h.block(w, r, "rate_limit", fmt.Sprintf("Rate limit exceeded (%d requests)", res.limit), "", http.StatusTooManyRequests, guardMsgTooManyRequests) {
				return
			}
		}
	}

	if h.waf != nil {
		verdict, err := h.inspect(r)
		switch {
		case errors.As(err, new(*guardBodyError)):
			slog.Error("guard request inspection failed, body unreadable, refusing", "passive", h.passive, "err", err)
			status, message := guardBodyRefusal(err)
			writeGuardResponse(w, status, message)
			return
		case err != nil && h.passive:
			slog.Error("guard request inspection failed", "passive", true, "err", err)
		case err != nil:
			slog.Error("guard request inspection failed, failing closed", "passive", false, "err", err)
			writeGuardResponse(w, http.StatusInternalServerError, guardMsgCheckFailed)
			return
		case verdict.rules == "":
		case h.passive:
			logGuardRequestBlock(r, true, "suspicious_activity", "Suspicious activity detected", verdict.rules)
		default:
			h.rejectSuspicious(w, r, clientIP, verdict)
			return
		}
	}

	next(w, r)
}

func (h *guardHandler) block(w http.ResponseWriter, r *http.Request, check, reason, trigger string, status int, message string) bool {
	logGuardRequestBlock(r, h.passive, check, reason, trigger)
	if h.passive {
		return false
	}
	writeGuardResponse(w, status, message)
	return true
}

func (h *guardHandler) rejectSuspicious(w http.ResponseWriter, r *http.Request, clientIP string, verdict guardVerdict) {
	logGuardRequestBlock(r, false, "suspicious_activity", "Suspicious activity detected", verdict.rules)
	if h.bans != nil && verdict.attack {
		banned, err := h.bans.record(r.Context(), clientIP)
		if err != nil {
			writeGuardResponse(w, http.StatusServiceUnavailable, guardMsgUnavailable)
			return
		}
		if banned {
			writeGuardResponse(w, http.StatusForbidden, guardMsgIPBannedNow)
			return
		}
	}
	writeGuardResponse(w, http.StatusBadRequest, guardMsgSuspicious)
}

func writeGuardResponse(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(message))
}

// invalidGuardConfigMiddleware responds 500 to every request when the guard
// was explicitly enabled but its config is unusable: a security layer the
// operator asked for must never silently degrade to absent.
func invalidGuardConfigMiddleware(err error) negroni.Handler {
	return negroni.HandlerFunc(func(w http.ResponseWriter, _ *http.Request, _ http.HandlerFunc) {
		// The detail can echo config values (PREST_GUARD_ENABLED=yes, say) and
		// this response reaches unauthenticated clients, so it only goes to
		// the server log.
		slog.Error("guard config invalid, failing closed", "err", err)
		payload := []byte(`{"error":"guard configuration invalid"}`)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(payload)
	})
}

func logGuardRequestBlock(r *http.Request, passive bool, check, reason, trigger string) {
	logGuardBlockEvent(passive, check, reason, trigger, requestClientHost(r), r.Method, r.URL.Path)
}

// logGuardBlockEvent emits one structured log line for a blocked (or, in
// passive preview mode, would-have-blocked) request.
func logGuardBlockEvent(passive bool, check, reason, trigger, clientIP, method, path string) {
	slog.Warn("guard request blocked",
		"passive", passive,
		"check", check,
		"reason", reason,
		"trigger", trigger,
		"client_ip", clientIP,
		"method", method,
		"path", path,
	)
}

// trustedProxySet holds pre-parsed trusted proxy IPs and CIDRs.
type trustedProxySet struct {
	ips  map[string]bool
	nets []*net.IPNet
}

// newTrustedProxySet parses guard.trusted_proxies entries. Any entry that is
// neither an IP nor a CIDR is a config error so the guard fails closed at
// startup rather than mis-resolving clients at request time.
func newTrustedProxySet(entries []string) (*trustedProxySet, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	set := &trustedProxySet{ips: make(map[string]bool, len(entries))}
	for i, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if ip := net.ParseIP(entry); ip != nil {
			set.ips[ip.String()] = true
			continue
		}
		_, cidr, err := net.ParseCIDR(entry)
		if err != nil {
			return nil, fmt.Errorf("trusted_proxies[%d]: %q is not an IP or CIDR", i, entry)
		}
		set.nets = append(set.nets, cidr)
	}
	return set, nil
}

// contains reports whether ip belongs to the trusted set.
func (t *trustedProxySet) contains(ip net.IP) bool {
	if t == nil || ip == nil {
		return false
	}
	if t.ips[ip.String()] {
		return true
	}
	for _, n := range t.nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// applyTrustedProxy rewrites r.RemoteAddr to the real client IP when the
// direct peer is a trusted proxy and X-Forwarded-For is present. Resolution
// walks the hop list from right to left and picks the rightmost entry that is
// not itself a trusted proxy (standard rightmost-untrusted rule); when every
// hop is trusted the leftmost entry is used. When the peer is not trusted the
// forwarded header is attacker-controlled and ignored entirely, leaving
// RemoteAddr untouched. The rewritten address keeps a :port suffix
// (net.JoinHostPort) so downstream net.SplitHostPort keeps working.
func applyTrustedProxy(r *http.Request, trusted *trustedProxySet) {
	if trusted == nil {
		return
	}
	peer := net.ParseIP(requestClientHost(r))
	if !trusted.contains(peer) {
		return
	}
	// Header.Values joins every X-Forwarded-For line: some proxies append a
	// new header line instead of joining their hop into the existing value,
	// and taking only the first line would trust client-supplied data.
	xff := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
	if strings.TrimSpace(xff) == "" {
		return
	}
	hops := strings.Split(xff, ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop := parseForwardedHop(hops[i])
		if hop == nil {
			// Malformed hop: the chain cannot be trusted, keep the peer.
			return
		}
		if trusted.contains(hop) {
			continue
		}
		r.RemoteAddr = net.JoinHostPort(hop.String(), "0")
		return
	}
	// All hops are trusted proxies: fall back to the leftmost entry.
	leftmost := parseForwardedHop(hops[0])
	if leftmost == nil {
		return
	}
	r.RemoteAddr = net.JoinHostPort(leftmost.String(), "0")
}

// parseForwardedHop parses one X-Forwarded-For entry. Some proxies (Azure
// Application Gateway, for one) append the client port, as 203.0.113.7:51234
// or [2001:db8::1]:51234, so an entry that is not a bare IP is retried as
// host:port before it counts as malformed.
func parseForwardedHop(hop string) net.IP {
	hop = strings.TrimSpace(hop)
	if ip := net.ParseIP(hop); ip != nil {
		return ip
	}
	if host, _, err := net.SplitHostPort(hop); err == nil {
		return net.ParseIP(host)
	}
	return nil
}

// requestClientHost extracts the bare host from RemoteAddr, tolerating
// addresses without a port.
func requestClientHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// pathExclusions holds normalized exclude_paths entries.
type pathExclusions struct {
	entries []string
}

// newPathExclusions drops empty entries and keeps the rest as-is.
func newPathExclusions(entries []string) *pathExclusions {
	kept := make([]string, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		kept = append(kept, entry)
	}
	return &pathExclusions{entries: kept}
}

// matches reports whether path falls inside one of the exclusion subtrees,
// using subtree-or-equal semantics: an entry "/health" covers "/health" and
// anything under "/health/".
func (p *pathExclusions) matches(path string) bool {
	for _, entry := range p.entries {
		if entry == "/" || path == entry || strings.HasPrefix(path, entry+"/") {
			return true
		}
	}
	return false
}
