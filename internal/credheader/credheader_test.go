package credheader

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIs(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		"Authorization", "authorization", "Proxy-Authorization", "Cookie",
		"X-Api-Key", "x-api-key", "X-Auth-Token", "X-Access-Token",
	} {
		require.True(t, Is(name), name)
	}
	for _, name := range []string{
		"", "Content-Type", "User-Agent", "X-Request-Id", "Set-Cookie", "X-Api-Key-Id",
	} {
		require.False(t, Is(name), name)
	}
}
