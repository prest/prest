package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
)

const (
	DefaultHTTPMaxBodyBytes         int64 = 10 << 20
	DefaultHTTPMaxInflightBodyBytes int64 = 512 << 20
	DefaultHTTPReadTimeout                = 60
	DefaultHTTPMaxBatchRecords            = 10000
)

var ErrInvalidHTTPLimit = errors.New("invalid http limit")

type httpLimitKey struct {
	key string
	env string
	max int64
}

var (
	httpBodyKey     = httpLimitKey{"http.max_body_bytes", "PREST_HTTP_MAX_BODY_BYTES", math.MaxInt64}
	httpInflightKey = httpLimitKey{"http.max_inflight_body_bytes", "PREST_HTTP_MAX_INFLIGHT_BODY_BYTES", math.MaxInt64}
	httpTimeoutKey  = httpLimitKey{"http.read_timeout", "PREST_HTTP_READ_TIMEOUT", math.MaxInt64 / int64(time.Second)}
	httpBatchKey    = httpLimitKey{"http.max_batch_records", "PREST_HTTP_MAX_BATCH_RECORDS", math.MaxInt32}
)

func setHTTPLimitDefaults(v *viper.Viper) {
	v.SetDefault(httpBodyKey.key, DefaultHTTPMaxBodyBytes)
	v.SetDefault(httpInflightKey.key, DefaultHTTPMaxInflightBodyBytes)
	v.SetDefault(httpTimeoutKey.key, DefaultHTTPReadTimeout)
	v.SetDefault(httpBatchKey.key, DefaultHTTPMaxBatchRecords)
}

func readHTTPLimit(v *viper.Viper, k httpLimitKey) (int64, error) {
	raw := v.GetString(k.key)
	if envRaw, ok := os.LookupEnv(k.env); ok {
		raw = envRaw
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 || n > k.max {
		return 0, fmt.Errorf("%w %s=%q: use an integer from 1 to %d", ErrInvalidHTTPLimit, k.key, raw, k.max)
	}
	return n, nil
}

func parseHTTPLimits(v *viper.Viper, cfg *Prest) error {
	body, err := readHTTPLimit(v, httpBodyKey)
	if err != nil {
		return err
	}
	inflight, err := readHTTPLimit(v, httpInflightKey)
	if err != nil {
		return err
	}
	timeout, err := readHTTPLimit(v, httpTimeoutKey)
	if err != nil {
		return err
	}
	batch, err := readHTTPLimit(v, httpBatchKey)
	if err != nil {
		return err
	}
	if inflight < body {
		return fmt.Errorf("%w %s=%d: must be at least %s=%d", ErrInvalidHTTPLimit,
			httpInflightKey.key, inflight, httpBodyKey.key, body)
	}
	cfg.HTTPMaxBodyBytes = body
	cfg.HTTPMaxInflightBodyBytes = inflight
	cfg.HTTPReadTimeout = int(timeout)
	cfg.HTTPMaxBatchRecords = int(batch)
	return nil
}

func (c *Prest) MaxBodyBytes() int64 {
	if c == nil || c.HTTPMaxBodyBytes <= 0 {
		return DefaultHTTPMaxBodyBytes
	}
	return c.HTTPMaxBodyBytes
}

func (c *Prest) MaxInflightBodyBytes() int64 {
	v := DefaultHTTPMaxInflightBodyBytes
	if c != nil && c.HTTPMaxInflightBodyBytes > 0 {
		v = c.HTTPMaxInflightBodyBytes
	}
	return max(v, c.MaxBodyBytes())
}

func (c *Prest) ReadTimeout() time.Duration {
	if c == nil || c.HTTPReadTimeout <= 0 {
		return DefaultHTTPReadTimeout * time.Second
	}
	return time.Duration(c.HTTPReadTimeout) * time.Second
}

func (c *Prest) MaxBatchRecords() int {
	if c == nil || c.HTTPMaxBatchRecords <= 0 {
		return DefaultHTTPMaxBatchRecords
	}
	return c.HTTPMaxBatchRecords
}
