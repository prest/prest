package middlewares

import (
	"context"
	"log/slog"
	"net"
	"time"

	"github.com/prest/prest/v2/cache"
)

const (
	guardAutoBanThreshold = 10
	guardAutoBanDuration  = time.Hour
	guardDetectionsKey    = "detections:"
	guardBannedKey        = "banned_ips:"
)

type guardAutoBan struct {
	store     cache.Store
	trusted   *trustedProxySet
	threshold int64
	duration  time.Duration
}

func newGuardAutoBan(store cache.Store, trusted *trustedProxySet) *guardAutoBan {
	return &guardAutoBan{store: store, trusted: trusted, threshold: guardAutoBanThreshold, duration: guardAutoBanDuration}
}

func (a *guardAutoBan) isBanned(ctx context.Context, ip string) (bool, error) {
	return a.store.Exists(ctx, guardBannedKey+ip)
}

func (a *guardAutoBan) record(ctx context.Context, ip string) (bool, error) {
	count, _, err := a.store.Incr(ctx, guardDetectionsKey+ip, a.duration)
	if err != nil {
		return false, err
	}
	if count < a.threshold {
		return false, nil
	}
	if space := a.selfDoSSpace(ip); space != "" {
		slog.Warn("Refused to ban IP: overlaps "+space+" space and would self-DoS this deployment", "client_ip", ip)
		return false, nil
	}
	if err := a.store.Set(ctx, guardBannedKey+ip, a.duration); err != nil {
		return false, err
	}
	return true, nil
}

func (a *guardAutoBan) selfDoSSpace(ip string) string {
	parsed := net.ParseIP(ip)
	switch {
	case parsed == nil:
		return ""
	case parsed.IsLoopback():
		return "loopback"
	case a.trusted.contains(parsed):
		return "a configured trusted proxy"
	}
	return ""
}
