package sqlite_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dataPrefix is where every database file lives inside the stack; no answer may
// ever contain it.
const dataPrefix = "/data/"

var client = &http.Client{Timeout: 90 * time.Second}

// send does one request with a JSON body (nil for none) and returns the status
// and body. It does not stop the test, so it is safe from any goroutine.
func send(t *testing.T, method, target string, body any) (int, string) {
	t.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		reader = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if !assert.NoError(t, err) {
			return 0, ""
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, target, reader)
	if !assert.NoError(t, err) {
		return 0, ""
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if !assert.NoError(t, err) {
		return 0, ""
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	return resp.StatusCode, string(out)
}

// expect sends a request and requires the status. No answer may name the data
// directory.
func expect(t *testing.T, method, target string, body any, status int, description string) string {
	t.Helper()
	got, answer := send(t, method, target, body)
	require.Equal(t, status, got, "%s: %s %.300s -> %.500s", description, method, target, answer)
	require.NotContains(t, answer, dataPrefix, description)
	return answer
}

// rows GETs target, requires 200 and decodes the array.
func rows(t *testing.T, target, description string) []map[string]any {
	t.Helper()
	var out []map[string]any
	require.NoError(t, json.Unmarshal([]byte(expect(t, http.MethodGet, target, nil, http.StatusOK, description)), &out))
	return out
}

// column collects one column of rows.
func column(list []map[string]any, name string) []any {
	out := make([]any, 0, len(list))
	for _, row := range list {
		out = append(out, row[name])
	}
	return out
}

// cleanup deletes, when the test ends, the rows that match filter.
func cleanup(t *testing.T, tableURL, column, value string) {
	t.Helper()
	t.Cleanup(func() {
		status, body := send(t, http.MethodDelete, tableURL+"?"+column+"="+url.QueryEscape("$eq."+value), nil)
		assert.Equal(t, http.StatusOK, status, "cleanup: %s", body)
	})
}

// q builds a query string from key, value pairs, escaping both.
func q(pairs ...string) string {
	values := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		values.Add(pairs[i], pairs[i+1])
	}
	return "?" + values.Encode()
}

func mcpCall(id int, tool string, args map[string]any) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params":  map[string]any{"name": tool, "arguments": args},
	}
}

// sendWithHeader POSTs body as JSON with one extra header.
func sendWithHeader(t *testing.T, target string, body any, key, value string) (int, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(key, value)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(out)
}

func itoa(n int) string { return strconv.Itoa(n) }
