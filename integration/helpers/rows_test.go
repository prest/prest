package helpers

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// pagedServer serves ids 1..total, at most limit per page, and marks the pages
// it cut the way prestd does.
func pagedServer(t *testing.T, total, limit int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("_page"))
		rows := []map[string]int{}
		for id := (max(page, 1)-1)*limit + 1; id <= total && len(rows) < limit; id++ {
			rows = append(rows, map[string]int{"id": id})
		}
		if max(page, 1)*limit < total {
			w.Header().Set(TruncatedHeader, "true")
		}
		_ = json.NewEncoder(w).Encode(rows)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestWalkPagesReadsEveryRow(t *testing.T) {
	t.Parallel()

	url := pagedServer(t, 7, 3)

	// Test following the header with a size above the server's limit of 3.
	// Expected ids 1..7, each once.
	require.Equal(t, Sequence(1, 7), WalkPages(t, url+"?_order=id", "", "id", 100, 5))

	// Test the first page. Expected 3 rows and the header, because 4 are left.
	require.Len(t, GetRows(t, url, "", true, "first page is cut"), 3)

	// Test the last page. Expected the one remaining row and no header.
	require.Len(t, GetRows(t, url+"?_page=3", "", false, "last page is not"), 1)
}

func TestFetchSendsTokenHeadersAndBody(t *testing.T) {
	t.Parallel()

	var got *http.Request
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)

	// Test a POST with a token, a header and a body.
	// Expected the server's status back, and the server to receive all three.
	a := Fetch(t, http.MethodPost, srv.URL, "secret", map[string]int{"n": 1}, map[string]string{"Origin": "http://other"})
	require.Equal(t, http.StatusTeapot, a.Status)
	require.Equal(t, http.MethodPost, got.Method)
	require.Equal(t, "Bearer secret", got.Header.Get("Authorization"))
	require.Equal(t, "http://other", got.Header.Get("Origin"))
	require.JSONEq(t, `{"n":1}`, string(body))
}
