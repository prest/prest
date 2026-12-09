package app

import "os"

// otelHTTPMetricsOptInEnv is read by otelhttp.NewHandler. Since otelhttp
// v0.73 the server body-size metrics are emitted only when listed there.
const otelHTTPMetricsOptInEnv = "OTEL_GO_X_HTTP_METRICS_OPTIN"

const serverBodySizeMetrics = "http.server.request.body.size,http.server.response.body.size"

// defaultOtelHTTPMetricsOptIn keeps the body-size metrics pREST emitted before
// the opt-in. Any operator-set value, including empty, is left as is.
func defaultOtelHTTPMetricsOptIn() {
	if _, ok := os.LookupEnv(otelHTTPMetricsOptInEnv); !ok {
		_ = os.Setenv(otelHTTPMetricsOptInEnv, serverBodySizeMetrics)
	}
}
