package sqlite_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

const (
	seedRows  = "/shop/main/max_rows_seed"
	writeRows = "/shop/main/max_rows_write_seed"
	// maxBodySize leaves 1 KiB under the default http.max_body_bytes.
	maxBodySize = 10<<20 - 1<<10
)

// Reads stop at http.max_rows over the 10001-row seed.
func TestSQLiteMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	// No page: the first 10000 rows.
	require.Len(t, helpers.GetRows(t, base+seedRows, "", true, "no page"), 10000)
	// A page above the cap is capped and marked.
	first := helpers.GetRows(t, base+seedRows+"?_order=id&_page=1&_page_size=12000", "", true, "oversize page")
	require.Equal(t, helpers.Sequence(1, 10000), helpers.Ints(t, first, "id"))
	// Page 2 of that size starts at row 10001 and is complete: no header.
	second := helpers.GetRows(t, base+seedRows+"?_order=id&_page=2&_page_size=12000", "", false, "second page")
	require.Equal(t, []int{10001}, helpers.Ints(t, second, "id"))
	// A non-numeric page size stays refused.
	expect(t, http.MethodGet, base+seedRows+"?_page_size=abc", nil, http.StatusBadRequest, "invalid page size")
	// A page of exactly the cap keeps the requested order and is not marked.
	got := helpers.GetRows(t, base+seedRows+"?_order=-id&_page=1&_page_size=10000", "", false, "page at the cap")
	require.Len(t, got, 10000)
	require.EqualValues(t, 10001, got[0]["id"])
	require.EqualValues(t, 2, got[len(got)-1]["id"])
}

// GET scripts over the cap are capped and marked.
func TestSQLiteScriptMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.QueriesServerURL(t)
	token := helpers.LoginToken(t, base, adminUser, adminPass)
	script := base + "/_QUERIES/max_rows/"

	// A script selecting all 10001 rows answers the first 10000, marked.
	all := helpers.GetRows(t, script+"seed_all", token, true, "script over the cap")
	require.Equal(t, helpers.Sequence(1, 10000), helpers.Ints(t, all, "id"))
	// A limitOffset of 12000 is capped to 10000 and marked.
	first := helpers.GetRows(t, script+"limit_seed?page=1&size=12000", token, true, "oversize limitOffset")
	require.Equal(t, helpers.Sequence(1, 10000), helpers.Ints(t, first, "id"))
	// Page 2 continues at row 10001, with no header.
	second := helpers.GetRows(t, script+"limit_seed?page=2&size=12000", token, false, "second page")
	require.Equal(t, []int{10001}, helpers.Ints(t, second, "id"))
}

// The /databases listing of a registry is marked when the cap leaves an alias
// out. SQLite has one schema and database per file, so two aliases and
// http.max_rows=1 are what make a catalog listing exceed the cap.
func TestSQLiteRegistryDatabasesTruncated(t *testing.T) {
	t.Parallel()
	base := lowMaxRowsServer(t, 1, "store", "archive")

	// Unpaged: one of the two aliases, marked.
	require.Len(t, helpers.GetRows(t, base+"/databases", "", true, "unpaged"), 1)
	// A size above the cap: capped to one alias, marked.
	require.Len(t, helpers.GetRows(t, base+"/databases?_page=1&_page_size=5", "", true, "oversize page 1"), 1)
	// Page 2 holds the last alias: nothing left out, no header.
	require.Len(t, helpers.GetRows(t, base+"/databases?_page=2&_page_size=5", "", false, "oversize page 2"), 1)
}

// A write whose RETURNING set is over the cap is refused and changes nothing.
// serial: a failed run deletes rows of the shared max_rows_write_seed table.
func TestSQLiteReturningOverMaxRowsRollsBack(t *testing.T) {
	base := helpers.ServerURL(t)
	expect(t, http.MethodDelete, base+writeRows+"?id=$gt.0&_returning=id", nil, http.StatusBadRequest, "delete over the cap")
	expect(t, http.MethodPatch, base+writeRows+"?id=$gt.0&_returning=id", map[string]any{"flag": 1}, http.StatusBadRequest, "update over the cap")
	require.JSONEq(t, `[{"count":10001}]`, expect(t, http.MethodGet, base+writeRows+"?_count=*&flag=0", nil, http.StatusOK, "unchanged"))
}

// lowMaxRowsServer runs the stack's prestd binary with http.max_rows on its own
// copy of the seeded file, and returns its URL. With aliases it serves a
// [[databases]] registry instead, one copy per alias. Every service of the stack keeps
// the default of 10000, where http.max_batch_records refuses a batch first.
func lowMaxRowsServer(t *testing.T, maxRows int, aliases ...string) string {
	t.Helper()
	bin := os.Getenv("PRESTD_BIN")
	if bin == "" {
		t.Skip("prestd binary not configured (PRESTD_BIN); run make test-integration-sqlite")
	}
	dir := t.TempDir()
	// Nothing writes the read-only service's file, so the copy is complete.
	raw, err := os.ReadFile(filepath.Join(helpers.SQLiteDataDir(t), "prestd-readonly", "shop.db"))
	require.NoError(t, err)
	db := filepath.Join(dir, "shop.db")
	require.NoError(t, os.WriteFile(db, raw, 0o600))
	conf := filepath.Join(dir, "prest.toml")
	toml := "[access]\nrestrict = false\n"
	for _, alias := range aliases {
		file := filepath.Join(dir, alias+".db")
		require.NoError(t, os.WriteFile(file, raw, 0o600))
		toml += fmt.Sprintf("\n[[databases]]\nalias = %q\nengine = \"sqlite\"\npath = %q\n", alias, file)
	}
	require.NoError(t, os.WriteFile(conf, []byte(toml), 0o600))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().(*net.TCPAddr)
	require.NoError(t, listener.Close())

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin)
	cmd.Dir = dir
	// A clean environment: no PREST_* setting of the tests container leaks in.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"PREST_CONF=" + conf,
		"PREST_JWT_DEFAULT=false",
		"PREST_ENGINE=sqlite",
		"PREST_HTTP_PORT=" + strconv.Itoa(address.Port),
		"PREST_HTTP_MAX_ROWS=" + strconv.Itoa(maxRows),
	}
	if len(aliases) == 0 {
		cmd.Env = append(cmd.Env, "PREST_SQLITE_PATH="+db)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 5 * time.Second
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
		if t.Failed() {
			t.Log(out.String())
		}
	})
	base := "http://" + address.String()
	require.Eventually(t, func() bool {
		resp, err := http.Get(base + "/_health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 20*time.Second, 50*time.Millisecond)
	return base
}

// A batch larger than http.max_rows is refused before any insert, with both
// batch methods; a batch of exactly the cap is stored.
func TestSQLiteBatchInsertMaxRows(t *testing.T) {
	t.Parallel()
	const maxRows = 20
	base := lowMaxRowsServer(t, maxRows)
	for _, tc := range []struct {
		description string
		method      string
		records     int
		status      int
		stored      int
	}{
		{"values over the cap stores nothing", "", maxRows + 1, http.StatusBadRequest, 0},
		{"copy over the cap stores nothing", "copy", maxRows + 1, http.StatusBadRequest, 0},
		{"values at the cap stores every record", "", maxRows, http.StatusCreated, maxRows},
	} {
		t.Run(tc.description, func(t *testing.T) {
			run := helpers.UniqueName(t, "batch_max_rows")
			batch := make([]map[string]any, tc.records)
			for i := range batch {
				batch[i] = map[string]any{"run": run, "n": i}
			}
			// POST the batch: refused with 400 over the cap, 201 at it.
			status, answer := sendWithHeader(t, base+"/batch/shop/main/conc", batch, "Prest-Batch-Method", tc.method)
			require.Equal(t, tc.status, status, "%.300s", answer)
			if tc.status == http.StatusBadRequest {
				// The row cap refused it, not another check.
				require.Contains(t, answer, "result exceeds the maximum number of rows")
			}
			// Count the run's rows: a refused batch is not partly stored.
			require.JSONEq(t, fmt.Sprintf(`[{"count":%d}]`, tc.stored),
				expect(t, http.MethodGet, base+"/shop/main/conc"+q("_count", "*", "run", run), nil, http.StatusOK, "stored rows"))
		})
	}
}

// sendRetryingBusy repeats a request that another large body of the shared
// prestd made wait for the in-flight budget, as long as the server asks.
func sendRetryingBusy(t *testing.T, method, target, body string) (int, string) {
	t.Helper()
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequest(method, target, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		out, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		if resp.StatusCode != http.StatusServiceUnavailable || attempt >= 5 {
			return resp.StatusCode, string(out)
		}
		wait := time.Second
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs >= 0 {
			wait = time.Duration(secs) * time.Second
		}
		// The server's Retry-After, not a way to order events.
		time.Sleep(wait)
	}
}

func padded(seed, n int) string {
	var b strings.Builder
	b.Grow(n)
	for i := range n {
		b.WriteByte(byte('a' + (seed+i)%26))
	}
	return b.String()
}

// Bodies up to the default cap stay admitted and are stored byte for byte.
// serial: the request bodies take most of the shared in-flight budget.
func TestSQLiteMaxBodyAccepted(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/shop/main/conc"

	// One string that makes the body 10 MiB - 1 KiB.
	run := helpers.UniqueName(t, "maxbody_one")
	cleanup(t, table, "run", run)
	prefix := fmt.Sprintf(`{"run":%q,"a":"`, run)
	value := padded(0, maxBodySize-len(prefix)-2)
	// The large single value is stored: 201.
	status, answer := sendRetryingBusy(t, http.MethodPost, table, prefix+value+`"}`)
	require.Equal(t, http.StatusCreated, status, "%.300s", answer)
	// It reads back byte for byte.
	require.Equal(t, []any{value}, column(rows(t, table+q("run", run), "read"), "a"))

	// 8000 records in one batch.
	many := helpers.UniqueName(t, "maxbody_many")
	cleanup(t, table, "run", many)
	values := make([]string, 8000)
	records := make([]string, len(values))
	for i := range values {
		values[i] = padded(i, 1200)
		records[i] = fmt.Sprintf(`{"run":%q,"n":%d,"a":%q}`, many, i, values[i])
	}
	body := "[" + strings.Join(records, ",") + "]"
	require.Less(t, len(body), maxBodySize)
	// The batch body under the cap is admitted: 201.
	status, answer = sendRetryingBusy(t, http.MethodPost, base+"/batch/shop/main/conc", body)
	require.Equal(t, http.StatusCreated, status, "%.300s", answer)
	// All 8000 records read back in order, unchanged.
	status, answer = sendRetryingBusy(t, http.MethodGet, table+q("run", many, "_order", "n"), "")
	require.Equal(t, http.StatusOK, status, "%.300s", answer)
	var got []map[string]any
	require.NoError(t, json.Unmarshal([]byte(answer), &got))
	require.Len(t, got, len(values))
	for i, row := range got {
		require.Equal(t, values[i], row["a"], "record %d", i)
	}
}

// Read-backs are charged inside the write's transaction: an answer far over the
// budget is refused and rolled back, a small one is served.
// serial: the refused update holds most of the shared budget while it runs.
func TestSQLiteReturningIsCharged(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/shop/main/conc"
	big, small := helpers.UniqueName(t, "ret_big"), helpers.UniqueName(t, "ret_small")
	cleanup(t, table, "run", big)
	cleanup(t, table, "run", small)
	seed := func(run string, n int) {
		batch := make([]map[string]any, n)
		for i := range batch {
			batch[i] = map[string]any{"run": run, "n": 0}
		}
		expect(t, http.MethodPost, base+"/batch/shop/main/conc", batch, http.StatusCreated, "seed")
	}
	seed(big, 500)
	seed(small, 2)
	patch := `{"n":1,"a":"` + strings.Repeat("<", 200000) + `"}`

	// 500 rows of 200 KB of "<", which encodes six times longer: about 600 MB.
	status, answer := sendRetryingBusy(t, http.MethodPatch, table+q("run", big)+"&_returning=*", patch)
	require.Equal(t, http.StatusRequestEntityTooLarge, status, "%.300s", answer)
	require.JSONEq(t, `{"error":"request body is too large to process"}`, answer)
	require.Empty(t, rows(t, table+q("run", big, "n", "1"), "rolled back"))

	// The same update over 2 rows fits.
	status, answer = sendRetryingBusy(t, http.MethodPatch, table+q("run", small)+"&_returning=*", patch)
	require.Equal(t, http.StatusOK, status, "%.300s", answer)
	var got []map[string]any
	require.NoError(t, json.Unmarshal([]byte(answer), &got))
	require.Equal(t, []any{strings.Repeat("<", 200000), strings.Repeat("<", 200000)}, column(got, "a"))
}

// A large value with HTML characters, quotes and U+2028 round-trips unchanged.
func TestSQLiteReencodeRoundTrip(t *testing.T) {
	t.Parallel()
	items := helpers.ServerURL(t) + "/shop/main/items"
	name := helpers.UniqueName(t, "reencode")
	cleanup(t, items, "name", name)
	meta := map[string]any{"big": strings.Repeat("<", 1<<20), "html": "<b>&amp;</b>", "quote": `say "hi" \ bye`, "sep": "line\u2028break"}
	expect(t, http.MethodPost, items, map[string]any{"name": name, "meta": meta}, http.StatusCreated, "insert")
	require.Equal(t, []any{meta}, column(rows(t, items+q("name", "$eq."+name), "read"), "meta"))
}

// A body nested near the depth limit closes the connection with its answer.
// serial: no other request of this package shares the budget while it runs.
func TestSQLiteDeepBodyClosesConnection(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/shop/main/test7"
	marker := helpers.UniqueName(t, "deep")
	cleanup(t, table, "surname", marker)
	nested := strings.Repeat("[", 9989) + strings.Repeat("]", 9989)
	for _, tc := range []struct {
		name  string
		close bool
	}{{nested, true}, {`"flat"`, false}} {
		req, err := http.NewRequest(http.MethodPost, table, strings.NewReader(`{"surname":"`+marker+`","name":`+tc.name+`}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		require.Equal(t, tc.close, resp.Close)
	}
}
