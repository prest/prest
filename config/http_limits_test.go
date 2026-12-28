package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The default in-flight budget admits one maximum-size request of every
// measured form (the worst, a 10 MiB MySQL batch with its read-back answer,
// charges about 252 MiB) with about twice that as margin.
func TestHTTPInflightDefaultAdmitsMaxRequest(t *testing.T) {
	require.Equal(t, int64(512<<20), DefaultHTTPMaxInflightBodyBytes)
	require.GreaterOrEqual(t, DefaultHTTPMaxInflightBodyBytes, 2*int64(252<<20))
}

func TestHTTPLimitAccessors(t *testing.T) {
	for name, c := range map[string]*Prest{
		"nil":      nil,
		"zero":     {},
		"negative": {HTTPMaxBodyBytes: -1, HTTPMaxInflightBodyBytes: -5, HTTPReadTimeout: -3, HTTPMaxBatchRecords: -9},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, DefaultHTTPMaxBodyBytes, c.MaxBodyBytes())
			require.Equal(t, DefaultHTTPMaxInflightBodyBytes, c.MaxInflightBodyBytes())
			require.Equal(t, time.Duration(DefaultHTTPReadTimeout)*time.Second, c.ReadTimeout())
			require.Equal(t, DefaultHTTPMaxBatchRecords, c.MaxBatchRecords())
			require.GreaterOrEqual(t, c.MaxInflightBodyBytes(), c.MaxBodyBytes())
		})
	}

	c := &Prest{HTTPMaxBodyBytes: 500 << 20, HTTPMaxInflightBodyBytes: 1, HTTPReadTimeout: 5, HTTPMaxBatchRecords: 3}
	require.Equal(t, int64(500<<20), c.MaxBodyBytes())
	require.Equal(t, int64(500<<20), c.MaxInflightBodyBytes())
	require.Equal(t, 5*time.Second, c.ReadTimeout())
	require.Equal(t, 3, c.MaxBatchRecords())

	c = &Prest{HTTPMaxBodyBytes: 10, HTTPMaxInflightBodyBytes: 100}
	require.Equal(t, int64(100), c.MaxInflightBodyBytes())
}
