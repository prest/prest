package controllers_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

func exposeGet(t *testing.T, url string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("X-Application", "prest")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

// The expose service has [expose] on with every listing off and the ACL open
// (PREST_ACCESS_RESTRICT=false), so a 401 here can only come from the
// exposure gate. The gate's error text ("unauthorized listing") differs from
// the ACL's, which proves which layer answered.
func TestExposeTables_CatalogRoutesDenied(t *testing.T) {
	t.Parallel()
	base := helpers.ExposeServerURL(t)

	cases := []struct {
		description string
		path        string
	}{
		{"schema table listing is denied", "/prest-test/public"},
		{"/show table description is denied", "/show/prest-test/public/test"},
		{"schema listing on an unknown database is denied", "/nope-db/public"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// Expect 401 with the exposure gate's error text.
			status, body := exposeGet(t, base+tc.path)
			require.Equal(t, http.StatusUnauthorized, status, "body: %s", body)
			var got struct {
				Error string `json:"error"`
			}
			require.NoError(t, json.Unmarshal(body, &got), "body: %s", body)
			require.Equal(t, "unauthorized listing", got.Error)
		})
	}

	// Trailing-slash variants must not bypass the gate (never a 200).
	bypass := []struct {
		description string
		path        string
	}{
		{"trailing slash on the schema listing is not a bypass", "/prest-test/public/"},
		{"trailing slash on /show is not a bypass", "/show/prest-test/public/test/"},
	}
	for _, tc := range bypass {
		t.Run(tc.description, func(t *testing.T) {
			status, body := exposeGet(t, base+tc.path)
			require.NotEqual(t, http.StatusOK, status, "body: %s", body)
		})
	}
}

// With [expose] off (the default service) the same routes keep working.
func TestExposeTables_CatalogRoutesAllowedWhenExposeOff(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	for _, path := range []string{"/prest-test/public", "/show/prest-test/public/test"} {
		t.Run(path, func(t *testing.T) {
			// Expose off: the catalog route answers 200.
			status, body := exposeGet(t, base+path)
			require.Equal(t, http.StatusOK, status, "body: %s", body)
		})
	}
}
