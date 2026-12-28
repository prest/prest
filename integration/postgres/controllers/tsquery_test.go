package controllers_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

const tsqueryPath = "/prest-test/public/test_jsonb_bug"

// TestTsqueryFilter covers the :tsquery filter end to end. The table
// test_jsonb_bug seeds two rows named goku; no row is named vegeta.
func TestTsqueryFilter(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	cases := []struct {
		description string
		query       url.Values
		wantStatus  int
		wantRows    int
		injection   bool
	}{
		{description: "plain tsquery matches both goku rows", query: url.Values{"name:tsquery": {"goku"}}, wantStatus: 200, wantRows: 2},
		{description: "tsquery with $english config matches both goku rows", query: url.Values{"name$english:tsquery": {"goku"}}, wantStatus: 200, wantRows: 2},
		{description: "tsquery with $simple config matches both goku rows", query: url.Values{"name$simple:tsquery": {"goku"}}, wantStatus: 200, wantRows: 2},
		{description: "tsquery for a missing word returns no rows", query: url.Values{"name:tsquery": {"vegeta"}}, wantStatus: 200, wantRows: 0},
		{
			description: "tsquery combined with id and name filters keeps placeholders aligned",
			query:       url.Values{"id": {"$gt.0"}, "name:tsquery": {"goku"}, "name": {"$eq.goku"}},
			wantStatus:  200, wantRows: 2,
		},
		{
			description: "tsquery inside _or next to a plain filter",
			query:       url.Values{"_or": {"name:tsquery=goku||name=$eq.nobody"}},
			wantStatus:  200, wantRows: 2,
		},
		{
			description: "tsquery with config inside _or followed by an outer filter",
			query:       url.Values{"_or": {"name$english:tsquery=goku||id=$eq.-1"}, "id": {"$gt.0"}},
			wantStatus:  200, wantRows: 2,
		},
		{
			description: "advisory payload 1 is bound text: 400 from the tsquery parser, no goku row",
			query:       url.Values{"name:tsquery": {`$eq.\' OR 1=1--`}},
			wantStatus:  http.StatusBadRequest, injection: true,
		},
		{
			description: "advisory payload 2 is bound text: 400 from the tsquery parser, no goku row",
			query:       url.Values{"name:tsquery": {`$eq.\') OR 1=1--`}},
			wantStatus:  http.StatusBadRequest, injection: true,
		},
		{
			// Unquoted, current_user is the connected role and this returned every row.
			description: "a keyword before :tsquery is a column name: 400, no goku row",
			query:       url.Values{"current_user:tsquery": {"postgres"}},
			wantStatus:  http.StatusBadRequest,
		},
		{
			description: "invalid config identifier is rejected with 400 before reaching SQL",
			query:       url.Values{"name$eng'lish:tsquery": {"goku"}},
			wantStatus:  http.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			resp, err := http.Get(base + tsqueryPath + "?" + tc.query.Encode())
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			t.Logf("status %d body %s", resp.StatusCode, body)

			require.NotContains(t, string(body), "syntax error at or near")
			if tc.injection {
				require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
				require.Contains(t, string(body), "syntax error in tsquery")
				require.NotContains(t, string(body), "goku")
				return
			}
			require.Equal(t, tc.wantStatus, resp.StatusCode, string(body))
			if tc.wantStatus == http.StatusOK {
				var rows []map[string]any
				require.NoError(t, json.Unmarshal(body, &rows), string(body))
				require.Len(t, rows, tc.wantRows)
			} else {
				require.NotContains(t, string(body), "goku")
			}
		})
	}
}
