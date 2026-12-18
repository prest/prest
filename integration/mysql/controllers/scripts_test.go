package mysql_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// TestMySQLMissingScriptHidesPath guards GHSA-xj6f-2f2c-c73g on MySQL: the error
// for a script that does not exist used to carry the os.Stat message, which
// disclosed the absolute path of the queries directory to any caller.
func TestMySQLMissingScriptHidesPath(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	var testCases = []struct {
		description string
		url         string
	}{
		{"GET missing script returns BadRequest without a path", "/_QUERIES/fulltable/nope"},
		{"GET missing script with a database segment returns BadRequest without a path", "/_QUERIES/shop/fulltable/nope"},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			resp, err := http.Get(base + tc.url)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
			require.Contains(t, string(body), "could not load script fulltable/nope")
			require.NotContains(t, string(body), "no such file")
			// The caller's own location/script is the only slash allowed.
			require.NotContains(t, strings.ReplaceAll(string(body), "fulltable/nope", ""), "/")
		})
	}
}
