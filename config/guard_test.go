package config

import (
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestGuardRawHelpers(t *testing.T) {
	t.Run("bool", func(t *testing.T) {
		cases := []struct {
			name    string
			set     any
			want    bool
			ok      bool
			invalid string
		}{
			{"unset", nil, false, true, ""},
			{"native bool", true, true, true, ""},
			{"string true", " true ", true, true, ""},
			{"bad string", "yes", false, false, `guard.k: "yes" is not a valid boolean`},
			{"unsupported type", 3, false, false, "guard.k: unsupported value 3"},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				v := viper.New()
				if c.set != nil {
					v.Set("guard.k", c.set)
				}
				g := &GuardConf{}
				got, ok := guardRawBool(v, "guard.k", g)
				require.Equal(t, c.want, got)
				require.Equal(t, c.ok, ok)
				if c.invalid == "" {
					require.NoError(t, g.Invalid)
				} else {
					require.EqualError(t, g.Invalid, c.invalid)
				}
			})
		}
	})

	t.Run("int", func(t *testing.T) {
		type intCase struct {
			name    string
			set     any
			want    int
			isSet   bool
			ok      bool
			invalid string
		}
		cases := []intCase{
			{"unset", nil, 0, false, true, ""},
			{"int", 7, 7, true, true, ""},
			{"int64", int64(8), 8, true, true, ""},
			{"whole float", float64(9), 9, true, true, ""},
			{"fractional float", 1.5, 0, true, false, "guard.k: 1.5 is not an integer"},
			{"nan float", math.NaN(), 0, true, false, "guard.k: NaN is not an integer"},
			{"string", " 10 ", 10, true, true, ""},
			{"bad string", "100/min", 0, true, false, `guard.k: "100/min" is not a valid integer`},
			{"unsupported type", true, 0, true, false, "guard.k: unsupported value true"},

			// Bounds of int, valid on any width.
			{"max int", math.MaxInt, math.MaxInt, true, true, ""},
			{"max int string", strconv.Itoa(math.MaxInt), math.MaxInt, true, true, ""},
			{"min int string", strconv.Itoa(math.MinInt), math.MinInt, true, true, ""},
			{"min int64", int64(math.MinInt), math.MinInt, true, true, ""},

			// Outside int on any width.
			{"huge float", 1e20, 0, true, false, "guard.k: 1e+20 is out of range"},
			{"huge negative float", -1e20, 0, true, false, "guard.k: -1e+20 is out of range"},
			// float64(math.MaxInt) rounds up to 2^63, so the bound is exclusive.
			{"float at 2^63", math.Exp2(63), 0, true, false, "guard.k: 9.223372036854776e+18 is out of range"},
			{"+inf float", math.Inf(1), 0, true, false, "guard.k: +Inf is out of range"},
			{"-inf float", math.Inf(-1), 0, true, false, "guard.k: -Inf is out of range"},
			{"string overflows int64", "9223372036854775808", 0, true, false, `guard.k: "9223372036854775808" is not a valid integer`},
		}

		// 2^31 fits in a 64-bit int and overflows a 32-bit one.
		above := int64(math.MaxInt32) + 1
		if strconv.IntSize == 64 {
			cases = append(cases,
				intCase{"int64 above int32", above, int(above), true, true, ""},
				intCase{"string above int32", "2147483648", int(above), true, true, ""},
				intCase{"float above int32", float64(above), int(above), true, true, ""},
			)
		} else {
			cases = append(cases,
				intCase{"int64 above int32", above, 0, true, false, "guard.k: 2147483648 is out of range"},
				intCase{"string above int32", "2147483648", 0, true, false, `guard.k: "2147483648" is not a valid integer`},
				intCase{"float above int32", float64(above), 0, true, false, "guard.k: 2.147483648e+09 is out of range"},
			)
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				v := viper.New()
				if c.set != nil {
					v.Set("guard.k", c.set)
				}
				g := &GuardConf{}
				got, isSet, ok := guardRawInt(v, "guard.k", g)
				require.Equal(t, c.want, got)
				require.Equal(t, c.isSet, isSet)
				require.Equal(t, c.ok, ok)
				if c.invalid == "" {
					require.NoError(t, g.Invalid)
				} else {
					require.EqualError(t, g.Invalid, c.invalid)
				}
			})
		}
	})

	t.Run("list", func(t *testing.T) {
		cases := []struct {
			name    string
			set     any
			want    []string
			ok      bool
			invalid string
		}{
			{"unset", nil, nil, true, ""},
			{"string slice", []string{"a", "b"}, []string{"a", "b"}, true, ""},
			{"interface slice", []interface{}{"a", "b"}, []string{"a", "b"}, true, ""},
			{"non-string entry", []interface{}{"a", 5}, nil, false, "guard.k: non-string entry 5"},
			{"comma separated string", " 1.2.3.4, ,5.6.7.8 ", []string{"1.2.3.4", "5.6.7.8"}, true, ""},
			{"unsupported type", 4, nil, false, "guard.k: unsupported value 4"},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				v := viper.New()
				if c.set != nil {
					v.Set("guard.k", c.set)
				}
				g := &GuardConf{}
				got, ok := guardRawList(v, "guard.k", g)
				require.Equal(t, c.want, got)
				require.Equal(t, c.ok, ok)
				if c.invalid == "" {
					require.NoError(t, g.Invalid)
				} else {
					require.EqualError(t, g.Invalid, c.invalid)
				}
			})
		}
	})

	t.Run("string", func(t *testing.T) {
		v := viper.New()
		g := &GuardConf{}
		got, ok := guardRawString(v, "guard.k", g)
		require.True(t, ok)
		require.Equal(t, "", got)

		v.Set("guard.k", "redis://x")
		got, ok = guardRawString(v, "guard.k", g)
		require.True(t, ok)
		require.Equal(t, "redis://x", got)
		require.NoError(t, g.Invalid)

		v.Set("guard.k", 12)
		_, ok = guardRawString(v, "guard.k", g)
		require.False(t, ok)
		require.EqualError(t, g.Invalid, "guard.k: unsupported value of type int")

		// A URL key may hold a password: a wrongly typed value is reported by
		// type only, never echoed into the error.
		g = &GuardConf{}
		v.Set("guard.k", []string{"redis://:s3cret@host"})
		_, ok = guardRawString(v, "guard.k", g)
		require.False(t, ok)
		require.Error(t, g.Invalid)
		require.NotContains(t, g.Invalid.Error(), "s3cret")
	})
}

// TestParseGuardConfigFailsClosedPerKey sets each guard key to an unusable
// value and requires the whole config to be marked invalid, so no key can be
// silently ignored.
func TestParseGuardConfigFailsClosedPerKey(t *testing.T) {
	cases := []struct {
		key   string
		value any
		want  string
	}{
		{"guard.enabled", "yes", "guard.enabled"},
		{"guard.passive", "yes", "guard.passive"},
		{"guard.rate_limit", "100/min", "guard.rate_limit"},
		{"guard.rate_limit", -1, "guard.rate_limit: -1 is negative"},
		{"guard.rate_limit", 1e20, "guard.rate_limit: 1e+20 is out of range"},
		{"guard.rate_limit_window", "soon", "guard.rate_limit_window"},
		{"guard.rate_limit_window", math.Inf(1), "guard.rate_limit_window: +Inf is out of range"},
		{"guard.rate_limit_window", 0, "guard.rate_limit_window: 0 is not positive"},
		{"guard.max_body_bytes", "big", "guard.max_body_bytes"},
		{"guard.max_body_bytes", 0, "guard.max_body_bytes: 0 is not positive"},
		{"guard.max_body_bytes", "9223372036854775808", "guard.max_body_bytes"},
		{"guard.blacklist", 4, "guard.blacklist"},
		{"guard.whitelist", []interface{}{1}, "guard.whitelist"},
		{"guard.exclude_paths", 4, "guard.exclude_paths"},
		{"guard.trusted_proxies", 4, "guard.trusted_proxies"},
		{"guard.block_cloud_providers", 4, "guard.block_cloud_providers"},
		{"guard.auto_ban", "yes", "guard.auto_ban"},
		{"guard.penetration_detection", "yes", "guard.penetration_detection"},
		{"guard.redis_fail_open", "yes", "guard.redis_fail_open"},
		{"guard.redis_url", 5, "guard.redis_url"},
		{"guard.redis_prefix", 5, "guard.redis_prefix"},
		{"guard.excluded_rules", "941100,abc", `guard.excluded_rules: "abc" is not a valid rule id`},
		{"guard.excluded_rules", []interface{}{941100, 1.5}, "guard.excluded_rules: 1.5 is not a valid rule id"},
		{"guard.excluded_rules", []interface{}{true}, "guard.excluded_rules: true is not a valid rule id"},
		{"guard.excluded_rules", 941100, "guard.excluded_rules"},
	}
	for _, c := range cases {
		t.Run(c.key+"="+c.want, func(t *testing.T) {
			v := viper.New()
			setGuardDefaults(v)
			v.Set(c.key, c.value)
			cfg := &Prest{}
			parseGuardConfig(v, cfg)
			require.Error(t, cfg.Guard.Invalid)
			require.Contains(t, cfg.Guard.Invalid.Error(), c.want)
		})
	}
}

func TestParseGuardConfigValidValues(t *testing.T) {
	v := viper.New()
	setGuardDefaults(v)
	v.Set("guard.enabled", true)
	v.Set("guard.passive", "true")
	v.Set("guard.rate_limit", 50)
	v.Set("guard.rate_limit_window", 30)
	v.Set("guard.max_body_bytes", 4096)
	v.Set("guard.blacklist", "203.0.113.0/24,198.51.100.7")
	v.Set("guard.redis_prefix", "")
	v.Set("guard.auto_ban", true)
	cfg := &Prest{}
	parseGuardConfig(v, cfg)
	g := cfg.Guard
	require.NoError(t, g.Invalid)
	require.True(t, g.Enabled)
	require.True(t, g.Passive)
	require.Equal(t, 50, g.RateLimit)
	require.Equal(t, 30, g.RateLimitWindow)
	require.Equal(t, int64(4096), g.MaxBodyBytes)
	require.Equal(t, []string{"203.0.113.0/24", "198.51.100.7"}, g.Blacklist)
	require.Equal(t, defaultGuardRedisPrefix, g.RedisPrefix, "empty prefix falls back to the default")
	require.True(t, g.AutoBan)
	require.True(t, g.PenetrationDetection, "penetration detection defaults on")
	require.True(t, g.RedisFailOpen, "redis fail-open defaults on")
	require.Empty(t, g.ExcludedRules, "no CRS rule is excluded by default")
}

// TestParseGuardExcludedRules reads CRS rule exclusions from a config-file
// array (TOML decodes integers as int64) and from a comma-separated env value.
func TestParseGuardExcludedRules(t *testing.T) {
	cases := []struct {
		description string
		value       any
		want        []int
	}{
		{"toml array of integers", []interface{}{int64(941100), int64(920420)}, []int{941100, 920420}},
		{"toml array mixing numeric strings", []interface{}{"930120", 942100}, []int{930120, 942100}},
		{"env comma-separated list with blanks", " 941100, ,920420 ", []int{941100, 920420}},
		{"go int slice", []int{941100}, []int{941100}},
		{"empty env value", "", []int{}},
	}
	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			g := parseCacheGuard(t, map[string]any{"guard.excluded_rules": c.value})
			require.NoError(t, g.Invalid)
			require.Equal(t, c.want, g.ExcludedRules)
		})
	}
}

// TestParseGuardConfigWithoutRegisteredDefaults proves the window and body
// size fall back to their defaults even when viper holds no default for them.
func TestParseGuardConfigWithoutRegisteredDefaults(t *testing.T) {
	cfg := &Prest{}
	parseGuardConfig(viper.New(), cfg)
	require.NoError(t, cfg.Guard.Invalid)
	require.Equal(t, defaultGuardRateLimitWindow, cfg.Guard.RateLimitWindow)
	require.Equal(t, int64(defaultGuardMaxBodyBytes), cfg.Guard.MaxBodyBytes)
	require.Equal(t, defaultGuardRedisPrefix, cfg.Guard.RedisPrefix)
}

func parseCacheGuard(t *testing.T, set map[string]any) GuardConf {
	t.Helper()
	v := viper.New()
	setGuardDefaults(v)
	for k, val := range set {
		v.Set(k, val)
	}
	cfg := &Prest{}
	parseGuardConfig(v, cfg)
	return cfg.Guard
}

func TestGuardCacheDefaults(t *testing.T) {
	g := parseCacheGuard(t, nil)
	require.NoError(t, g.Invalid)
	require.Equal(t, "", g.CacheURL)
	require.Equal(t, defaultGuardRedisPrefix, g.CachePrefix)
	require.True(t, g.CacheFailOpen)
	require.Equal(t, defaultGuardRedisPrefix, g.RedisPrefix)
	require.True(t, g.RedisFailOpen)
}

func TestGuardCacheKeysAndAliases(t *testing.T) {
	t.Run("redis aliases feed cache fields", func(t *testing.T) {
		g := parseCacheGuard(t, map[string]any{
			"guard.redis_url": "redis://a", "guard.redis_prefix": "p", "guard.redis_fail_open": false,
		})
		require.NoError(t, g.Invalid)
		require.Equal(t, "redis://a", g.CacheURL)
		require.Equal(t, "p", g.CachePrefix)
		require.False(t, g.CacheFailOpen)
		require.Equal(t, "redis://a", g.RedisURL)
	})
	t.Run("cache keys alone", func(t *testing.T) {
		g := parseCacheGuard(t, map[string]any{
			"guard.cache_url": "redis://c", "guard.cache_prefix": "cp", "guard.cache_fail_open": false,
		})
		require.NoError(t, g.Invalid)
		require.Equal(t, "redis://c", g.CacheURL)
		require.Equal(t, "cp", g.CachePrefix)
		require.False(t, g.CacheFailOpen)
	})
	t.Run("equal values do not conflict", func(t *testing.T) {
		g := parseCacheGuard(t, map[string]any{
			"guard.cache_url": "redis://c", "guard.redis_url": "redis://c",
			"guard.cache_prefix": "p", "guard.redis_prefix": "p",
			"guard.cache_fail_open": false, "guard.redis_fail_open": false,
		})
		require.NoError(t, g.Invalid)
	})
	t.Run("empty cache prefix falls back", func(t *testing.T) {
		g := parseCacheGuard(t, map[string]any{"guard.cache_prefix": ""})
		require.NoError(t, g.Invalid)
		require.Equal(t, defaultGuardRedisPrefix, g.CachePrefix)
	})
}

func TestGuardCacheConflictsFailClosed(t *testing.T) {
	cases := []struct {
		name     string
		set      map[string]any
		keys     []string
		mustHide string
	}{
		{"url", map[string]any{"guard.cache_url": "redis://:s3cret@a", "guard.redis_url": "redis://:other@b"},
			[]string{"guard.cache_url", "guard.redis_url"}, "s3cret"},
		{"prefix", map[string]any{"guard.cache_prefix": "a", "guard.redis_prefix": "b"},
			[]string{"guard.cache_prefix", "guard.redis_prefix"}, ""},
		{"fail open", map[string]any{"guard.cache_fail_open": true, "guard.redis_fail_open": false},
			[]string{"guard.cache_fail_open", "guard.redis_fail_open"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := parseCacheGuard(t, c.set)
			require.Error(t, g.Invalid)
			for _, k := range c.keys {
				require.Contains(t, g.Invalid.Error(), k)
			}
			if c.mustHide != "" {
				require.NotContains(t, g.Invalid.Error(), c.mustHide)
				require.NotContains(t, g.Invalid.Error(), "other")
			}
		})
	}
}

func TestGuardCacheMalformedValues(t *testing.T) {
	for k, val := range map[string]any{
		"guard.cache_url": 5, "guard.cache_prefix": 5, "guard.cache_fail_open": "yes",
	} {
		g := parseCacheGuard(t, map[string]any{k: val})
		require.Error(t, g.Invalid, k)
		require.Contains(t, g.Invalid.Error(), k)
	}
}

func TestGuardCacheEnvPrecedence(t *testing.T) {
	t.Setenv("PREST_GUARD_CACHE_URL", "redis://env")
	t.Setenv("PREST_GUARD_REDIS_PREFIX", "legacy")
	v := viper.New()
	v.SetEnvPrefix("PREST")
	v.AutomaticEnv()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	setGuardDefaults(v)
	cfg := &Prest{}
	parseGuardConfig(v, cfg)
	require.NoError(t, cfg.Guard.Invalid)
	require.Equal(t, "redis://env", cfg.Guard.CacheURL)
	require.Equal(t, "legacy", cfg.Guard.CachePrefix)
}
