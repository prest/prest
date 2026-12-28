package mysql_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// sendUnescapedJSON sends payload encoded without HTML escaping, so each `<`
// is one body byte that the adapter must re-encode as six (<). It
// returns the status and body without printing the multi-MiB payload.
func sendUnescapedJSON(t *testing.T, method, target string, payload any) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	require.NoError(t, enc.Encode(payload))
	req, err := http.NewRequest(method, target, &buf)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(out)
}

// readItemMeta returns the decoded meta column of the single items row named
// name, whether the server returns it as nested JSON or as a JSON string.
func readItemMeta(t *testing.T, base, name string) any {
	t.Helper()
	status, body := sendUnescapedJSON(t, http.MethodGet,
		base+"/shop/shop/items?name="+url.QueryEscape("$eq."+name), nil)
	require.Equal(t, http.StatusOK, status, "read %s", name)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &rows))
	require.Len(t, rows, 1)
	meta := rows[0]["meta"]
	if s, ok := meta.(string); ok {
		var decoded any
		require.NoError(t, json.Unmarshal([]byte(s), &decoded))
		return decoded
	}
	return meta
}

// Re-encoding a JSON value for the meta column is charged to the request, and
// at the default limits that charge never refuses a normal large value: a
// 1 MiB run of `<` (6 MiB once re-encoded) plus HTML characters, quotes and
// U+2028 round-trips unchanged through insert, read, update and read.
func TestMySQLReencodeRoundTrip(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	// Unique name so parallel tests and other runs never share this row.
	name := helpers.UniqueName(t, "reencode")
	// Removes the row even when a step below fails.
	cleanupItems(t, base, name)

	inserted := map[string]any{
		"big":   strings.Repeat("<", 1<<20),
		"html":  "<b>&amp;</b>",
		"quote": `say "hi" \ bye`,
		"sep":   "line" + string(rune(0x2028)) + "break",
	}
	// POST /shop/shop/items with a meta object whose re-encoding is six times
	// its body size. Expected to succeed with 201: the charge fits the budget.
	status, body := sendUnescapedJSON(t, http.MethodPost, base+"/shop/shop/items",
		map[string]any{"name": name, "qty": 1, "meta": inserted})
	require.Equal(t, http.StatusCreated, status, "insert: %.300s", body)

	// GET the row back by its unique name.
	// Expected to succeed with the same meta JSON value, byte for byte decoded.
	require.Equal(t, inserted, readItemMeta(t, base, name))

	updated := map[string]any{
		"big":  strings.Repeat("<", 1<<20) + "&",
		"list": []any{"<>&", `"`, "x" + string(rune(0x2029))},
	}
	// PATCH the row's meta with another large escaped value.
	// Expected to succeed with 200: update re-encodes through the same charge.
	status, body = sendUnescapedJSON(t, http.MethodPatch,
		base+"/shop/shop/items?name="+url.QueryEscape("$eq."+name),
		map[string]any{"meta": updated})
	require.Equal(t, http.StatusOK, status, "update: %.300s", body)

	// GET the row back after the update.
	// Expected to succeed with the updated meta JSON value.
	require.Equal(t, updated, readItemMeta(t, base, name))
}
