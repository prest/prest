package controllers_test

import (
	"io"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// getBody sends a GET with the given headers and returns status and body.
func getBody(t *testing.T, target string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	require.NoError(t, err)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// The request-settings server runs GET scripts in a read-only transaction. A
// script that starts with COPY would stream through the wire protocol instead
// of returning rows, so it is refused before it runs, and the pooled
// connection stays usable for the next request.
func TestScriptCopyGetRefused(t *testing.T) {
	t.Parallel()
	base := helpers.RequestSettingsServerURL(t)
	token := helpers.LoginToken(t, base, requestSettingsUser, "123456")
	headers := requestSettingsHeaders(token)

	for i := 0; i < 3; i++ {
		// GET a script whose SQL starts with COPY ... TO STDOUT.
		// Expected to fail with 400 "could not execute sql" and not echo the SQL.
		status, body := getBody(t, base+"/_QUERIES/max_rows/copy_out", headers)
		require.Equal(t, http.StatusBadRequest, status, "round %d: %s", i, body)
		require.Contains(t, body, "could not execute sql")
		require.NotContains(t, body, "generate_series")

		// GET the ordinary settings script right after on the same server.
		// Expected to succeed with 200: no broken pooled connection surfaces.
		status, body = getBody(t, base+requestSettingsScript, headers)
		require.Equal(t, http.StatusOK, status, "round %d: %s", i, body)
	}
}
