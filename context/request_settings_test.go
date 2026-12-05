package context_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	pctx "github.com/prest/prest/v2/context"
)

func TestRequestSettingsFromContext(t *testing.T) {
	t.Parallel()

	want := pctx.RequestSettings{pctx.RequestMethodSetting: "GET"}
	got, ok := pctx.RequestSettingsFromContext(pctx.WithRequestSettings(context.Background(), want))
	require.True(t, ok)
	require.Equal(t, want, got)

	// No settings, or none to apply: statements run as they do without
	// pg.request_settings.
	_, ok = pctx.RequestSettingsFromContext(context.Background())
	require.False(t, ok)
	_, ok = pctx.RequestSettingsFromContext(pctx.WithRequestSettings(context.Background(), nil))
	require.False(t, ok)
}
