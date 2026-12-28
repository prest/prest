package mysql_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// seedItems inserts n items rows named name with qty 0 through one batch.
func seedItems(t *testing.T, base, name string, n int) {
	t.Helper()
	rows := make([]map[string]any, n)
	for i := range rows {
		rows[i] = map[string]any{"name": name, "qty": 0}
	}
	status, body := rawRequest(t, http.MethodPost, base+"/batch/shop/shop/items", rows)
	require.Equal(t, http.StatusCreated, status, "seed %s: %.300s", name, body)
}

// The MySQL RETURNING read-back is charged to the in-flight body budget as it
// is read and before it is encoded, inside the write's transaction (S99). Not
// parallel: the refused PATCH holds most of the shared budget while it runs,
// which would refuse other tests' requests.
func TestMySQLUpdateReturningCharged(t *testing.T) {
	base := helpers.ServerURL(t)
	// Unique names so other tests and runs never share these rows.
	big := helpers.UniqueName(t, "ret_big")
	small := helpers.UniqueName(t, "ret_small")
	// Removes the rows even when a step below fails.
	cleanupItems(t, base, big)
	cleanupItems(t, base, small)
	seedItems(t, base, big, 500)
	seedItems(t, base, small, 2)

	patch := map[string]any{"qty": 1, "meta": map[string]any{"k": strings.Repeat("<", 200000)}}

	// PATCH 500 rows with RETURNING *: each row reads back 200 KB of "<", which
	// encodes as 1.2 MB, so the answer would be about 600 MB. The read-back
	// charges about 0.4 MB per row (208 MB) and the encoding about 600 MB.
	// Expected 413 or 503: those charges, about 770 MiB, exceed the 512 MiB
	// default budget.
	status, body := sendUnescapedJSON(t, http.MethodPatch,
		base+"/shop/shop/items?name="+url.QueryEscape("$eq."+big)+"&_returning=*", patch)
	require.Contains(t, []int{http.StatusRequestEntityTooLarge, http.StatusServiceUnavailable}, status,
		"refused update: %.300s", body)

	// GET the rows of the refused PATCH that carry its new qty.
	// Expected none: the refusal rolled the whole update back.
	status, body = sendUnescapedJSON(t, http.MethodGet,
		base+"/shop/shop/items?name="+url.QueryEscape("$eq."+big)+"&qty=$eq.1", nil)
	require.Equal(t, http.StatusOK, status, "read after refusal: %.300s", body)
	require.JSONEq(t, `[]`, body)

	// The same PATCH over 2 rows: an answer of about 2.4 MB fits the budget.
	// Expected 200 with both rows, each "<" escaped as a six-byte \u escape as before.
	status, body = sendUnescapedJSON(t, http.MethodPatch,
		base+"/shop/shop/items?name="+url.QueryEscape("$eq."+small)+"&_returning=*", patch)
	require.Equal(t, http.StatusOK, status, "small update: %.300s", body)
	require.Contains(t, body, strings.Repeat(`\`+"u003c", 64))
	require.NotContains(t, body, "<")
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &rows))
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, small, row["name"])
		require.EqualValues(t, 1, row["qty"])
		require.Equal(t, map[string]any{"k": strings.Repeat("<", 200000)}, row["meta"])
	}
}

// Charging the read-back keeps normal writes admitted at the defaults: one
// 9 MiB plain-ASCII value is inserted and answered in full (S99, AC-24). Not
// parallel, so no other test's requests share the budget while it runs.
func TestMySQLLargePlainInsertAdmitted(t *testing.T) {
	base := helpers.ServerURL(t)
	// Unique name so other tests and runs never share this row.
	name := helpers.UniqueName(t, "ret_plain")
	// Removes the row even when a step below fails.
	cleanupItems(t, base, name)
	value := strings.Repeat("a", 9<<20)

	// POST one items row whose meta holds 9 MiB of plain ASCII, under the
	// 10 MiB body cap.
	// Expected 201 with the whole row, meta included, in the answer.
	status, body := sendUnescapedJSON(t, http.MethodPost, base+"/shop/shop/items",
		map[string]any{"name": name, "meta": map[string]any{"k": value}})
	require.Equal(t, http.StatusCreated, status, "insert: %.300s", body)
	var row map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &row))
	require.Equal(t, name, row["name"])
	require.NotNil(t, row["id"])
	require.Equal(t, map[string]any{"k": value}, row["meta"])
}

// Repeated _returning values name each column once in the read-back SELECT,
// so the answer equals the one for a single value (S100, AC-23).
func TestMySQLReturningDedup(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	// Unique name so other tests and runs never share this row.
	name := helpers.UniqueName(t, "ret_dedup")
	// Removes the row even when a step below fails.
	cleanupItems(t, base, name)
	seedItems(t, base, name, 1)
	target := base + "/shop/shop/items?name=" + url.QueryEscape("$eq."+name)

	// PATCH the row with a single _returning=name.
	// Expected 200 with the row's name only.
	status, single := sendUnescapedJSON(t, http.MethodPatch, target+"&_returning=name", map[string]any{"qty": 3})
	require.Equal(t, http.StatusOK, status, "single: %.300s", single)
	require.JSONEq(t, `[{"name":"`+name+`"}]`, single)

	// PATCH the row again with _returning=name repeated 500 times.
	// Expected 200 with exactly the same answer: the column is selected once.
	status, repeated := sendUnescapedJSON(t, http.MethodPatch,
		target+strings.Repeat("&_returning=name", 500), map[string]any{"qty": 3})
	require.Equal(t, http.StatusOK, status, "repeated: %.300s", repeated)
	require.Equal(t, single, repeated)
}
