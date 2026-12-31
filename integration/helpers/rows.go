package helpers

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// TruncatedHeader is the response header that marks an answer http.max_rows cut.
// The literal pins the name clients read.
const TruncatedHeader = "Prest-Rows-Truncated"

// Answer is one response: status, headers and body.
type Answer struct {
	Status int
	Header http.Header
	Body   []byte
}

// Rows decodes the body as a JSON array of objects.
func (a Answer) Rows(t testing.TB) []map[string]any {
	t.Helper()
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(a.Body, &rows), "body: %.300s", a.Body)
	return rows
}

// Fetch sends a request, with a bearer token and extra headers when given, and
// returns the whole answer. A non-nil body is sent as JSON.
func Fetch(t testing.TB, method, url, token string, body any, headers map[string]string) Answer {
	t.Helper()
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req, err := http.NewRequest(method, url, bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("X-Application", "prest")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return Answer{Status: resp.StatusCode, Header: resp.Header, Body: out}
}

// RequireTruncated asserts that the header is exactly "true" when want is set,
// and absent (not "false") when it is not.
func RequireTruncated(t testing.TB, a Answer, want bool, description string) {
	t.Helper()
	if want {
		require.Equal(t, []string{"true"}, a.Header.Values(TruncatedHeader), description)
		return
	}
	require.Empty(t, a.Header.Values(TruncatedHeader), description)
}

// GetRows reads url, expects 200 and the given truncation state, and returns
// the rows.
func GetRows(t testing.TB, url, token string, truncated bool, description string) []map[string]any {
	t.Helper()
	a := Fetch(t, http.MethodGet, url, token, nil, nil)
	require.Equal(t, http.StatusOK, a.Status, "%s: %.300s", description, a.Body)
	RequireTruncated(t, a, truncated, description)
	return a.Rows(t)
}

// Ints returns the integer column of every row.
func Ints(t testing.TB, rows []map[string]any, column string) []int {
	t.Helper()
	out := make([]int, len(rows))
	for i, row := range rows {
		n, ok := row[column].(float64)
		require.True(t, ok, "row %d: %s is %v", i, column, row[column])
		out[i] = int(n)
	}
	return out
}

// Sequence returns the integers from first to last.
func Sequence(first, last int) []int {
	out := make([]int, 0, last-first+1)
	for n := first; n <= last; n++ {
		out = append(out, n)
	}
	return out
}

// WalkPages asks for pages of size rows, following the next page while the
// answer says it was truncated, and returns the column of every row read. url
// already carries a query string.
func WalkPages(t testing.TB, url, token, column string, size, maxPages int) []int {
	t.Helper()
	var all []int
	for page := 1; page <= maxPages; page++ {
		a := Fetch(t, http.MethodGet, url+"&_page="+strconv.Itoa(page)+"&_page_size="+strconv.Itoa(size), token, nil, nil)
		require.Equal(t, http.StatusOK, a.Status, "page %d: %.300s", page, a.Body)
		all = append(all, Ints(t, a.Rows(t), column)...)
		if len(a.Header.Values(TruncatedHeader)) == 0 {
			return all
		}
		RequireTruncated(t, a, true, "page "+strconv.Itoa(page))
	}
	t.Fatalf("still truncated after %d pages", maxPages)
	return nil
}
