package adapters_test

import (
	"context"
	"testing"

	"github.com/prest/prest/v2/adapters"

	"github.com/stretchr/testify/require"
)

func TestRequestSettingsFromContext(t *testing.T) {
	t.Parallel()

	want := adapters.RequestSettings{adapters.RequestMethodSetting: "GET"}
	got, ok := adapters.RequestSettingsFromContext(adapters.WithRequestSettings(context.Background(), want))
	require.True(t, ok)
	require.Equal(t, want, got)

	// No settings, or none to apply: statements run as they do without
	// pg.request_settings.
	_, ok = adapters.RequestSettingsFromContext(context.Background())
	require.False(t, ok)
	_, ok = adapters.RequestSettingsFromContext(adapters.WithRequestSettings(context.Background(), nil))
	require.False(t, ok)
}
