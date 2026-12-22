package middlewares

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/prest/prest/v2/cache"
	"github.com/prest/prest/v2/config"
)

var guardOpenStore = cache.Open

type guardStore struct {
	primary  cache.Store
	fallback cache.Store
	failOpen bool
	degraded atomic.Bool
}

func openGuardStore(conf config.GuardConf) (*guardStore, error) {
	if conf.RateLimit <= 0 && (!conf.AutoBan || conf.Passive) {
		return nil, nil
	}
	conf = guardLegacyCacheConf(conf)
	primary, err := guardOpenStore(conf.CacheURL, conf.CachePrefix)
	if err != nil {
		return nil, guardStoreOpenError(conf.CacheURL)
	}
	s := &guardStore{primary: primary, failOpen: conf.CacheFailOpen}
	if conf.CacheFailOpen && conf.CacheURL != "" {
		fallback, err := guardOpenStore("", conf.CachePrefix)
		if err != nil {
			return nil, guardStoreOpenError("")
		}
		s.fallback = fallback
	}
	return s, nil
}

func guardLegacyCacheConf(conf config.GuardConf) config.GuardConf {
	if conf.CacheURL == "" && conf.RedisURL != "" {
		conf.CacheURL = conf.RedisURL
		conf.CacheFailOpen = conf.RedisFailOpen
	}
	if conf.CachePrefix == "" {
		conf.CachePrefix = conf.RedisPrefix
	}
	return conf
}

func guardStoreOpenError(rawURL string) error {
	scheme := cache.MemoryScheme
	if rawURL != "" {
		u, err := url.Parse(rawURL)
		if err != nil || u.Scheme == "" {
			return errors.New("guard config invalid: cache_url: not a valid store URL")
		}
		scheme = u.Scheme
	}
	return fmt.Errorf("guard config invalid: cache_url: cannot open %q store", scheme)
}

func (s *guardStore) Incr(ctx context.Context, key string, ttl time.Duration) (int64, time.Duration, error) {
	count, expiresIn, err := s.primary.Incr(ctx, key, ttl)
	if s.fallbackNeeded(err) {
		return s.fallback.Incr(ctx, key, ttl)
	}
	return count, expiresIn, err
}

func (s *guardStore) Exists(ctx context.Context, key string) (bool, error) {
	ok, err := s.primary.Exists(ctx, key)
	if s.fallbackNeeded(err) || (err == nil && !ok && s.fallback != nil) {
		return s.fallback.Exists(ctx, key)
	}
	return ok, err
}

func (s *guardStore) Set(ctx context.Context, key string, ttl time.Duration) error {
	err := s.primary.Set(ctx, key, ttl)
	if s.fallbackNeeded(err) || (err == nil && s.fallback != nil) {
		return s.fallback.Set(ctx, key, ttl)
	}
	return err
}

func (s *guardStore) fallbackNeeded(err error) bool {
	if err == nil {
		if s.degraded.CompareAndSwap(true, false) {
			slog.Info("guard cache store recovered")
		}
		return false
	}
	if s.degraded.CompareAndSwap(false, true) {
		slog.Warn("guard cache store unavailable", "fail_open", s.failOpen, "fallback", s.failOpen && s.fallback != nil, "err", err)
	}
	return s.failOpen && s.fallback != nil
}
