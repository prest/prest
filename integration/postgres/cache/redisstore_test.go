package cache_test

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/cache"
	_ "github.com/prest/prest/v2/cache/redisstore"
	"github.com/prest/prest/v2/integration/helpers"
)

// openRedisStore opens the Redis cache store under a prefix unique to this
// test, so parallel tests and reruns against the same Redis never see each
// other's keys.
func openRedisStore(t *testing.T) (cache.Store, string) {
	t.Helper()
	prefix := helpers.UniqueName(t, "it_cache")
	store, err := cache.Open(helpers.CacheRedisURL(t), prefix)
	require.NoError(t, err)
	return store, prefix
}

// rawRedis opens a plain go-redis client on the same Redis, as the same
// restricted user, to inspect or adjust keys behind the store's back.
func rawRedis(t *testing.T) *redis.Client {
	t.Helper()
	opts, err := redis.ParseURL(helpers.CacheRedisURL(t))
	require.NoError(t, err)
	raw := redis.NewClient(opts)
	t.Cleanup(func() { _ = raw.Close() })
	return raw
}

// The Redis user in the compose stack is denied scripting, so every call
// below proves the store works with plain commands (MULTI/EXEC, SET, INCR,
// PTTL, PEXPIRE, EXISTS) and needs no Lua permission.
func TestRedisStore_CounterCountsUpAndKeepsItsExpiry(t *testing.T) {
	t.Parallel()
	store, _ := openRedisStore(t)
	ctx := context.Background()

	// First Incr creates the counter at 1 with the requested expiry.
	count, expiresIn, err := store.Incr(ctx, "rate_limit:198.51.100.1", time.Minute)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.Greater(t, expiresIn, 50*time.Second)
	require.LessOrEqual(t, expiresIn, time.Minute)

	// Second Incr counts up and keeps the first expiry instead of extending it.
	count, again, err := store.Incr(ctx, "rate_limit:198.51.100.1", time.Hour)
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
	require.Greater(t, again, time.Duration(0))
	require.LessOrEqual(t, again, expiresIn)
}

// A counter's expiry is enforced by Redis itself: once it passes, the next
// Incr starts again from 1.
func TestRedisStore_CounterExpires(t *testing.T) {
	t.Parallel()
	store, prefix := openRedisStore(t)
	ctx := context.Background()

	key := "detections:198.51.100.2"
	raw := rawRedis(t)

	// Counter at 1, 2, then 3 under a TTL long enough that it cannot expire
	// between the calls: a live counter keeps counting.
	for want := int64(1); want <= 3; want++ {
		count, _, err := store.Incr(ctx, key, time.Minute)
		require.NoError(t, err)
		require.Equal(t, want, count)
	}

	// Shorten the expiry directly in Redis, then wait until Redis itself has
	// removed the key, without touching it through the store.
	require.NoError(t, raw.PExpire(ctx, prefix+":"+key, 200*time.Millisecond).Err())
	require.Eventually(t, func() bool {
		n, err := raw.Exists(ctx, prefix+":"+key).Result()
		return err == nil && n == 0
	}, 5*time.Second, 50*time.Millisecond)

	// The counter is gone: the next Incr starts again from 1.
	count, _, err := store.Incr(ctx, key, time.Minute)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
}

// Set marks a key for its TTL and Exists reports it; a key never set does
// not exist.
func TestRedisStore_SetAndExists(t *testing.T) {
	t.Parallel()
	store, _ := openRedisStore(t)
	ctx := context.Background()

	// Never set: expect false, not an error.
	ok, err := store.Exists(ctx, "banned_ips:198.51.100.3")
	require.NoError(t, err)
	require.False(t, ok)

	// Set with an expiry: expect Exists to report it.
	require.NoError(t, store.Set(ctx, "banned_ips:198.51.100.3", time.Minute))
	ok, err = store.Exists(ctx, "banned_ips:198.51.100.3")
	require.NoError(t, err)
	require.True(t, ok)
}

// Keys are namespaced as "<prefix>:<key>" and always carry an expiry, so the
// store never leaves keys in Redis that live forever.
func TestRedisStore_KeysArePrefixedAndExpire(t *testing.T) {
	t.Parallel()
	store, prefix := openRedisStore(t)
	ctx := context.Background()
	require.NoError(t, store.Set(ctx, "banned_ips:198.51.100.4", time.Minute))
	_, _, err := store.Incr(ctx, "rate_limit:198.51.100.4", time.Minute)
	require.NoError(t, err)

	// Read Redis directly, as the same restricted user.
	raw := rawRedis(t)

	for _, key := range []string{prefix + ":banned_ips:198.51.100.4", prefix + ":rate_limit:198.51.100.4"} {
		ttl, err := raw.PTTL(ctx, key).Result()
		require.NoError(t, err)
		// A positive TTL means the key exists and expires (-2 missing, -1 no expiry).
		require.Greater(t, ttl, time.Duration(0), key)
	}
}
