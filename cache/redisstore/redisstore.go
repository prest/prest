package redisstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/prest/prest/v2/cache"
	"github.com/redis/go-redis/v9"
)

type client interface {
	redis.Cmdable
}

type store struct {
	rdb    client
	prefix string
}

func init() {
	cache.Register("redis", open)
	cache.Register("rediss", open)
}

func open(rawURL, prefix string) (cache.Store, error) {
	opts, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, errors.New("redisstore: invalid redis URL")
	}
	return New(redis.NewClient(opts), prefix), nil
}

func New(c client, prefix string) cache.Store {
	return &store{rdb: c, prefix: prefix}
}

func (s *store) key(k string) string {
	if s.prefix == "" {
		return k
	}
	return s.prefix + ":" + k
}

func (s *store) Incr(ctx context.Context, key string, ttl time.Duration) (int64, time.Duration, error) {
	if ttl <= 0 {
		return 0, 0, cache.ErrInvalidTTL
	}
	k := s.key(key)
	var count *redis.IntCmd
	var pttl *redis.DurationCmd
	_, err := s.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.SetNX(ctx, k, 0, ttl)
		count = p.Incr(ctx, k)
		pttl = p.PTTL(ctx, k)
		return nil
	})
	if err != nil {
		return 0, 0, fmt.Errorf("redisstore: incr: %w", err)
	}
	expiresIn := pttl.Val()
	if expiresIn == -1 {
		repaired, err := s.rdb.PExpire(ctx, k, ttl).Result()
		if err != nil {
			return 0, 0, fmt.Errorf("redisstore: incr: %w", err)
		}
		expiresIn = 0
		if repaired {
			expiresIn = ttl
		}
	}
	if expiresIn < 0 {
		expiresIn = 0
	}
	return count.Val(), expiresIn, nil
}

func (s *store) Exists(ctx context.Context, key string) (bool, error) {
	n, err := s.rdb.Exists(ctx, s.key(key)).Result()
	if err != nil {
		return false, fmt.Errorf("redisstore: exists: %w", err)
	}
	return n > 0, nil
}

func (s *store) Set(ctx context.Context, key string, ttl time.Duration) error {
	if ttl <= 0 {
		return cache.ErrInvalidTTL
	}
	if err := s.rdb.Set(ctx, s.key(key), 1, ttl).Err(); err != nil {
		return fmt.Errorf("redisstore: set: %w", err)
	}
	return nil
}
