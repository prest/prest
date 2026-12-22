package middlewares

import (
	"context"
	"strconv"
	"time"

	"github.com/prest/prest/v2/cache"
	"github.com/prest/prest/v2/config"
)

const guardRateLimitKey = "rate_limit:"

type guardRateLimiter struct {
	store  cache.Store
	limit  int64
	window time.Duration
}

type guardRateLimitResult struct {
	limit      int64
	exceeded   bool
	retryAfter time.Duration
}

func newGuardLimiter(conf config.GuardConf, store cache.Store) *guardRateLimiter {
	window := time.Duration(conf.RateLimitWindow) * time.Second
	if window <= 0 {
		window = time.Minute
	}
	return &guardRateLimiter{store: store, limit: int64(conf.RateLimit), window: window}
}

func (l *guardRateLimiter) check(ctx context.Context, ip string) (guardRateLimitResult, error) {
	count, expiresIn, err := l.store.Incr(ctx, guardRateLimitKey+ip, l.window)
	if err != nil {
		return guardRateLimitResult{}, err
	}
	return guardRateLimitResult{limit: l.limit, exceeded: count > l.limit, retryAfter: expiresIn}, nil
}

func guardRetryAfter(expiresIn time.Duration) string {
	seconds := int64(expiresIn / time.Second)
	if expiresIn > 0 && expiresIn%time.Second != 0 {
		seconds++
	}
	if seconds < 1 {
		seconds = 1
	}
	return strconv.FormatInt(seconds, 10)
}
