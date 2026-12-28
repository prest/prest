package mysql_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// maxBodyBytes is the default http.max_body_bytes; maxBodySize leaves 1 KiB
// under it, so every request below is a body the defaults must admit.
const (
	maxBodyBytes = 10 << 20
	maxBodySize  = maxBodyBytes - 1<<10
)

// mysqlMaxBusyRetries bounds how often mysqlRetryingBusy repeats a request.
const mysqlMaxBusyRetries = 5

// mysqlRetryingBusy sends body as JSON with a Content-Length and returns the
// status and body of the answer. A 503 means other requests of the shared
// prestd hold the in-flight body budget (a max-size body may be admitted one
// at a time), so it waits for the Retry-After the server sent (one second when
// absent) and sends again, at most mysqlMaxBusyRetries times. The last answer
// is returned whatever its status, so a persistent 503 still fails the
// caller's assertion.
func mysqlRetryingBusy(t *testing.T, method, target, body string) (int, string) {
	t.Helper()
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequest(method, target, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		out, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		if resp.StatusCode != http.StatusServiceUnavailable || attempt >= mysqlMaxBusyRetries {
			return resp.StatusCode, string(out)
		}
		wait := time.Second
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs >= 0 {
			wait = time.Duration(secs) * time.Second
		}
		t.Logf("server busy (503), retry %d of %d in %s", attempt+1, mysqlMaxBusyRetries, wait)
		time.Sleep(wait)
	}
}

// padded fills a value with ASCII letters derived from seed, so each value
// differs from the others and needs no JSON escaping (its body bytes are its
// stored bytes).
func padded(seed, n int) string {
	var b strings.Builder
	b.Grow(n)
	for i := range n {
		b.WriteByte(byte('a' + (seed+i)%26))
	}
	return b.String()
}

// deepBodyLevels is how deep the deep body nests: one object and 9989 arrays,
// under batchvalues.MaxDepth (10000), so the walker admits it.
const deepBodyLevels = 9990

// cleanupTest7 removes the test7 rows named name when the test ends.
func cleanupTest7(t *testing.T, base, name string) {
	t.Helper()
	t.Cleanup(func() {
		status, body := rawRequest(t, http.MethodDelete, base+"/shop/shop/test7?name=$eq."+name, nil)
		if status != http.StatusOK {
			t.Errorf("cleanup of test7 row %q: status %d: %s", name, status, body)
		}
	})
}

// A body nested close to the depth limit makes the walker charge its stack
// mark, and the answer then closes the HTTP/1 connection so the goroutine
// stack it grew is not kept for the next request (S116, AC-15). A flat body
// keeps the connection open. Not parallel, so no other request of this
// package shares the budget while it runs.
func TestMySQLDeepBodyClosesConnection(t *testing.T) {
	base := helpers.ServerURL(t)
	// Unique names so other tests and runs never share these rows; surname
	// (TEXT) stores the nested array as JSON text.
	deep := helpers.UniqueName(t, "deep_body")
	flat := helpers.UniqueName(t, "flat_body")
	// Remove the rows even when a step below fails.
	cleanupTest7(t, base, deep)
	cleanupTest7(t, base, flat)
	nested := strings.Repeat("[", deepBodyLevels-1) + strings.Repeat("]", deepBodyLevels-1)
	send := func(body string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, base+"/shop/shop/test7", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
		return resp
	}

	// POST one test7 row whose surname nests 9989 arrays, 9990 levels with the
	// record, about 20 KB.
	// Expected 201 (the row is stored as on HEAD) with Connection: close.
	resp := send(fmt.Sprintf(`{"name":%q,"surname":%s}`, deep, nested))
	require.Equal(t, http.StatusCreated, resp.StatusCode, "deep insert")
	require.True(t, resp.Close, "a deep body's answer must close the connection")

	// POST a flat test7 row.
	// Expected 201 with the connection kept open.
	resp = send(fmt.Sprintf(`{"name":%q,"surname":"flat"}`, flat))
	require.Equal(t, http.StatusCreated, resp.StatusCode, "flat insert")
	require.False(t, resp.Close, "a flat body's answer must keep the connection")
}

// Charging the driver's send buffers to the in-flight budget keeps bodies up
// to the default cap admitted on MySQL (S108, AC-14): a single 10 MiB string
// and a 10 MiB batch of many values are both inserted and stored byte for
// byte. Not parallel, so no other test of this package shares the budget
// while it runs.
func TestMySQLMaxBodyAccepted(t *testing.T) {
	base := helpers.ServerURL(t)

	t.Run("single string", func(t *testing.T) {
		// Unique name so other tests and runs never share this row.
		name := helpers.UniqueName(t, "maxbody_one")
		// Removes the row even when a step below fails.
		cleanupItems(t, base, name)
		prefix := fmt.Sprintf(`{"name":%q,"meta":{"k":"`, name)
		suffix := `"}}`
		value := padded(0, maxBodySize-len(prefix)-len(suffix))
		body := prefix + value + suffix
		require.Len(t, body, maxBodySize)

		// POST one items row whose meta holds one string that makes the body
		// 10 MiB - 1 KiB, under the default cap.
		// Expected 201: the send charge of that one value fits the defaults.
		status, answer := mysqlRetryingBusy(t, http.MethodPost, base+"/shop/shop/items", body)
		require.Equal(t, http.StatusCreated, status, "insert: %.300s", answer)

		// GET the row back.
		// Expected the stored string equal to the sent one, byte for byte.
		require.Equal(t, map[string]any{"k": value}, readItemMeta(t, base, name))
	})

	t.Run("many values", func(t *testing.T) {
		// Unique name so other tests and runs never share these rows.
		name := helpers.UniqueName(t, "maxbody_many")
		// Removes the rows even when a step below fails.
		cleanupItems(t, base, name)
		// 8000 records of three values each (24,000 bound values in one
		// statement), each meta value about 1.3 KiB, the last one padded so the
		// body is 10 MiB - 1 KiB.
		const records = 8000
		head := func(i int) string { return fmt.Sprintf(`{"name":%q,"qty":%d,"meta":{"k":"`, name, i) }
		const tail = `"}}`
		fixed := 2 + records - 1
		for i := range records {
			fixed += len(head(i)) + len(tail)
		}
		width := (maxBodySize - fixed) / records
		values := make([]string, records)
		var b strings.Builder
		b.Grow(maxBodySize)
		b.WriteByte('[')
		for i := range records {
			n := width
			if i == records-1 {
				n = maxBodySize - fixed - width*(records-1)
			}
			values[i] = padded(i, n)
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(head(i) + values[i] + tail)
		}
		b.WriteByte(']')
		body := b.String()
		require.Len(t, body, maxBodySize)

		// POST the 8000 records as one batch insert, a 10 MiB - 1 KiB body.
		// Expected 201: the send charge of 24,000 values fits the defaults.
		status, answer := mysqlRetryingBusy(t, http.MethodPost, base+"/batch/shop/shop/items", body)
		require.Equal(t, http.StatusCreated, status, "batch: %.300s", answer)

		// GET every row of the batch back.
		// Expected 8000 rows, each meta string equal to the one sent with its qty.
		status, answer = mysqlRetryingBusy(t, http.MethodGet,
			base+"/shop/shop/items?name="+url.QueryEscape("$eq."+name), "")
		require.Equal(t, http.StatusOK, status, "read: %.300s", answer)
		var rows []map[string]any
		require.NoError(t, json.Unmarshal([]byte(answer), &rows))
		require.Len(t, rows, records)
		seen := make(map[int]bool, records)
		for _, row := range rows {
			qty, ok := row["qty"].(float64)
			require.True(t, ok, "qty of %v", row["id"])
			i := int(qty)
			require.False(t, seen[i], "qty %d stored twice", i)
			seen[i] = true
			meta := row["meta"]
			if s, isString := meta.(string); isString {
				require.NoError(t, json.Unmarshal([]byte(s), &meta))
			}
			require.Equal(t, map[string]any{"k": values[i]}, meta, "meta of qty %d", i)
		}
	})
}
