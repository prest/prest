package cache

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

type Store interface {
	Incr(ctx context.Context, key string, ttl time.Duration) (count int64, expiresIn time.Duration, err error)
	Exists(ctx context.Context, key string) (bool, error)
	Set(ctx context.Context, key string, ttl time.Duration) error
}

type Opener func(rawURL, prefix string) (Store, error)

const MemoryScheme = "memory"

var ErrFull = errors.New("cache: store is full")

var ErrInvalidTTL = errors.New("cache: ttl must be positive")

var (
	openersMu sync.RWMutex
	openers   = map[string]Opener{}
)

func Register(scheme string, open Opener) {
	scheme = strings.ToLower(scheme)
	if scheme == "" || open == nil {
		panic("cache: Register requires a scheme and an opener")
	}
	openersMu.Lock()
	defer openersMu.Unlock()
	if _, dup := openers[scheme]; dup {
		panic("cache: Register called twice for scheme " + scheme)
	}
	openers[scheme] = open
}

func Open(rawURL, prefix string) (Store, error) {
	scheme := MemoryScheme
	if rawURL != "" {
		u, err := url.Parse(rawURL)
		if err != nil || u.Scheme == "" {
			return nil, errors.New("cache: store URL must have the form scheme://host")
		}
		scheme = strings.ToLower(u.Scheme)
	}
	openersMu.RLock()
	open, ok := openers[scheme]
	openersMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("cache: no store registered for scheme %q", scheme)
	}
	return open(rawURL, prefix)
}
