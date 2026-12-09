package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// unsetEnv clears key for the test and restores it afterwards.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	require.NoError(t, os.Unsetenv(key))
}

// serverMetricNames serves one request with a body through an otelhttp
// handler and returns the names of the metrics it recorded.
func serverMetricNames(t *testing.T) map[string]bool {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	h := otelhttp.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("pong"))
	}), "test", otelhttp.WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader("ping")))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	names := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			names[m.Name] = true
		}
	}
	return names
}

// TestDefaultOtelHTTPMetricsOptIn_KeepsBodySizeMetrics: otelhttp v0.73 made the
// server body-size metrics opt-in; with the env var unset pREST still emits them.
func TestDefaultOtelHTTPMetricsOptIn_KeepsBodySizeMetrics(t *testing.T) {
	unsetEnv(t, otelHTTPMetricsOptInEnv)

	defaultOtelHTTPMetricsOptIn()

	names := serverMetricNames(t)
	require.True(t, names["http.server.request.body.size"], "request body size metric missing: %v", names)
	require.True(t, names["http.server.response.body.size"], "response body size metric missing: %v", names)
}

// TestDefaultOtelHTTPMetricsOptIn_OperatorValueWins: an operator-set value,
// including empty (opt out), is left untouched.
func TestDefaultOtelHTTPMetricsOptIn_OperatorValueWins(t *testing.T) {
	for _, v := range []string{"", "http.server.request.body.size"} {
		t.Setenv(otelHTTPMetricsOptInEnv, v)

		defaultOtelHTTPMetricsOptIn()

		require.Equal(t, v, os.Getenv(otelHTTPMetricsOptInEnv))
	}
}
