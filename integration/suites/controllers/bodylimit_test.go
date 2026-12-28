package controllers_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
)

// Default server limits: http.max_body_bytes is 10 MiB and
// http.max_batch_records is 10,000. The record-key cap is 4096.
const (
	bodyLimitDefaultMaxBody  = 10 << 20
	bodyLimitDefaultMaxBatch = 10000
	bodyLimitMaxColumns      = 4096
)

// countRowsByName returns how many rows of the table carry the given name.
func countRowsByName(t *testing.T, tableURL, name string) int {
	t.Helper()
	var rows []map[string]any
	testutils.DoRequestJSON(
		t, tableURL+"?name="+url.QueryEscape("$eq."+name),
		nil, http.MethodGet, http.StatusOK, "CountRows", &rows)
	return len(rows)
}

// oversizeRecord is a single JSON record whose serialized size is just above
// the default body cap.
func oversizeRecord(name string) map[string]any {
	return map[string]any{
		"name": name,
		"pad":  strings.Repeat("a", bodyLimitDefaultMaxBody+1),
	}
}

// Every test in this file shares one prestd with a 512 MiB in-flight body
// budget, and several deliberately charge most of it. They therefore do not
// call t.Parallel(): go test runs a top-level test without t.Parallel to
// completion before it releases the parallel tests (of this package, whatever
// the file), so these tests never overlap each other or the parallel ones.
// What can still overlap them is other packages' tests on the same prestd;
// those send small requests, and the admitted requests below that need budget
// headroom retry on 503 (see sendRetryingBusy).

func TestBodyLimitInsertOversize(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/test"
	name := helpers.UniqueName(t, "bodylimit_insert")
	deleteRowsByNameOnCleanup(t, table, name)

	// POST an insert whose body is larger than the 10 MiB default cap.
	// Expected to fail with 413 and a JSON error, because the cap is enforced
	// before the body is parsed or any SQL is built.
	testutils.DoRequest(
		t, table,
		oversizeRecord(name), http.MethodPost, http.StatusRequestEntityTooLarge,
		"InsertOversize", `"error"`)

	// Count the rows that carry the unique name.
	// Expected to be zero, because the refused insert wrote nothing.
	assert.Equal(t, 0, countRowsByName(t, table, name))
}

func TestBodyLimitInsertOversizeChunked(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/test"
	name := helpers.UniqueName(t, "bodylimit_chunked")
	deleteRowsByNameOnCleanup(t, table, name)

	byt, err := json.Marshal(oversizeRecord(name))
	require.NoError(t, err)

	// POST the same oversize insert with no Content-Length (chunked transfer).
	// Expected to fail with 413, because the cap counts the bytes actually read,
	// so omitting the length does not bypass it.
	// io.MultiReader hides the length, which makes net/http send chunked.
	req, err := http.NewRequest(http.MethodPost, table,
		io.MultiReader(bytes.NewReader(byt)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, string(body))

	// Count the rows that carry the unique name.
	// Expected to be zero, because the refused insert wrote nothing.
	assert.Equal(t, 0, countRowsByName(t, table, name))
}

func TestBodyLimitBatchRecordCap(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/test"
	name := helpers.UniqueName(t, "bodylimit_batch")
	deleteRowsByNameOnCleanup(t, table, name)

	tooMany := make([]map[string]any, bodyLimitDefaultMaxBatch+1)
	for i := range tooMany {
		tooMany[i] = map[string]any{"name": name}
	}

	// POST /batch with 10,001 records, one more than http.max_batch_records.
	// Expected to fail with 413, because the record cap is checked while
	// decoding, before any row is inserted.
	testutils.DoRequest(
		t, base+"/batch/prest-test/public/test",
		tooMany, http.MethodPost, http.StatusRequestEntityTooLarge,
		"BatchTooManyRecords", `"error"`)

	// Count the rows that carry the unique name.
	// Expected to be zero, because the refused batch is not partly applied.
	assert.Equal(t, 0, countRowsByName(t, table, name))

	// POST /batch with 2 records, far below the cap.
	// Expected to succeed with 201, so the cap does not hurt normal batches.
	testutils.DoRequest(
		t, base+"/batch/prest-test/public/test",
		[]map[string]any{{"name": name}, {"name": name}},
		http.MethodPost, http.StatusCreated, "BatchTwoRecords")

	// Count the rows that carry the unique name.
	// Expected to be two, the rows of the accepted batch.
	assert.Equal(t, 2, countRowsByName(t, table, name))
}

func TestBodyLimitRecordKeyCap(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/test"
	name := helpers.UniqueName(t, "bodylimit_keys")
	deleteRowsByNameOnCleanup(t, table, name)

	record := map[string]any{"name": name}
	for i := 0; len(record) < bodyLimitMaxColumns+1; i++ {
		record[fmt.Sprintf("k%d", i)] = 1
	}

	// POST an insert whose record has 4097 keys, one over the column cap.
	// Expected to fail with 413 and the column-limit message, because the key
	// cap is applied by the same decoder pass that builds the SQL, so no
	// quadratic column or placeholder text is built first.
	testutils.DoRequest(
		t, table,
		record, http.MethodPost, http.StatusRequestEntityTooLarge,
		"InsertTooManyKeys", "record exceeds the limit of 4096 columns")

	// Count the rows that carry the unique name.
	// Expected to be zero, because the refused insert wrote nothing.
	assert.Equal(t, 0, countRowsByName(t, table, name))
}

func TestBodyLimitMCPOversize(t *testing.T) {
	base := helpers.ServerURL(t)

	// POST /_mcp with a body larger than the 10 MiB default cap.
	// Expected to fail with 413, because the JSON-RPC route reads its body
	// through the same cap as every other route.
	testutils.DoRequest(
		t, base+"/_mcp",
		map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "ping",
			"params":  map[string]any{"pad": strings.Repeat("a", bodyLimitDefaultMaxBody+1)},
		},
		http.MethodPost, http.StatusRequestEntityTooLarge, "MCPOversize", `"error"`)
}

func TestBodyLimitAuthOversize(t *testing.T) {
	base := helpers.AuthServerURL(t)

	// POST /auth with a body larger than the 10 MiB default cap.
	// Expected to fail with 413 and not 401, because the cap runs before the
	// login handler reads credentials, so an anonymous caller cannot make the
	// server buffer a huge body.
	testutils.DoRequest(
		t, base+"/auth",
		map[string]any{
			"username": "user",
			"password": strings.Repeat("a", bodyLimitDefaultMaxBody+1),
		},
		http.MethodPost, http.StatusRequestEntityTooLarge, "AuthOversize", `"error"`)
}

// TestBodyLimitRenderFallback covers a body-carrying request that asks for a
// non-JSON renderer. A response above the 1 KiB render cap is sent unrendered
// as JSON and marked, because rendering it would need memory proportional to
// the response; a small response is still rendered as asked.
func TestBodyLimitRenderFallback(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/test"
	name := helpers.UniqueName(t, "bodylimit_render") + strings.Repeat("x", 128)
	deleteRowsByNameOnCleanup(t, table, name)

	// 400 rows with a name of over 128 bytes echo back as roughly 50 KB, above the cap.
	const batchSize = 400
	batch := make([]map[string]any, batchSize)
	for i := range batch {
		batch[i] = map[string]any{"name": name}
	}

	// POST a 400-row batch with _renderer=xml; the returned rows exceed 1 KiB.
	// Expected: 201 with Content-Type application/json and the fallback marker,
	// because the response is passed through unrendered instead of being
	// buffered and rendered to XML.
	testutils.DoRequestExpectResponseHeaders(
		t, base+"/batch/prest-test/public/test?_renderer=xml",
		batch, http.MethodPost, http.StatusCreated, "BatchRenderFallback",
		nil,
		map[string]string{
			"Content-Type":            "application/json",
			"Prest-Renderer-Fallback": "json",
		})

	// Count the rows that carry the unique name.
	// Expected to be the batch size, because the fallback changes only how the
	// answer is encoded, not whether the insert happened.
	assert.Equal(t, batchSize, countRowsByName(t, table, name))

	// POST a one-row insert with _renderer=xml; the response is tiny.
	// Expected: 201 with Content-Type application/xml and no fallback marker,
	// because a small response is still rendered as asked. A non-JSON render
	// reserves 8 MiB of the shared budget, so a 503 from other packages' traffic
	// is retried (at most 5 times, honouring Retry-After); any other status, or a
	// 503 that outlasts the retries, fails.
	status, header, body := sendRetryingBusy(
		t, http.MethodPost, table+"?_renderer=xml", `{"name":`+strconv.Quote(name)+`}`)
	assert.Equal(t, http.StatusCreated, status, "InsertRenderXML: %.200s", body)
	assert.Equal(t, "application/xml", header.Get("Content-Type"), "InsertRenderXML Content-Type")
	assert.Equal(t, "", header.Get("Prest-Renderer-Fallback"), "InsertRenderXML fallback marker")

	// Count the rows again.
	// Expected to be one more than the batch, the row of the small insert.
	assert.Equal(t, batchSize+1, countRowsByName(t, table, name))
}

// rawJSON encodes v without HTML escaping, so a '<' costs one body byte while
// its JSON re-encoding on the server costs six.
func rawJSON(t *testing.T, v any) []byte {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	require.NoError(t, enc.Encode(v))
	return b.Bytes()
}

// jsonbData reads back the data column of the testjson row with the name.
func jsonbData(t *testing.T, tableURL, name string) any {
	t.Helper()
	var rows []map[string]any
	testutils.DoRequestJSON(
		t, tableURL+"?name="+url.QueryEscape("$eq."+name),
		nil, http.MethodGet, http.StatusOK, "ReadJSONB", &rows)
	require.Len(t, rows, 1)
	return rows[0]["data"]
}

func TestBodyLimitReencodeRoundTrip(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/testjson"
	name := helpers.UniqueName(t, "bodylimit_reencode")
	deleteRowsByNameOnCleanup(t, table, name)
	filter := table + "?name=" + url.QueryEscape("$eq."+name)

	// Insert the row the updates below change.
	// Expected to succeed with 201. An insert binds a jsonb column from a JSON
	// string (as in crud_test.go), not from a nested object.
	testutils.DoRequest(
		t, table,
		map[string]any{"name": name, "data": `{}`}, http.MethodPost, http.StatusCreated,
		"ReencodeSeed")

	// PATCH data to an object with <>&, quotes, U+2028 and a 1 MiB '<' string.
	// Expected to succeed at the default limits: the re-encoding (about 6 MiB,
	// HTML escaped) is charged to the request budget, which has room for it.
	object := map[string]any{
		"mix":   `<a href="x">&amp;` + " " + `</a>`,
		"big":   strings.Repeat("<", 1<<20),
		"inner": map[string]any{"q": `"\`},
	}
	testutils.DoRequestRaw(
		t, filter,
		rawJSON(t, map[string]any{"data": object}), http.MethodPatch, http.StatusOK,
		"ReencodeObject", nil)

	// GET the row back.
	// Expected: the stored JSON equals what was sent, byte for byte after
	// decoding, so the charged encoder wrote the same JSON as json.Marshal.
	assert.Equal(t, any(object), jsonbData(t, table, name))

	// PATCH data to an array of strings, re-encoded by the slice path.
	// Expected to succeed with 200.
	testutils.DoRequestRaw(
		t, filter,
		rawJSON(t, map[string]any{"data": []any{"a", "b c"}}), http.MethodPatch, http.StatusOK,
		"ReencodeArray", nil)

	// GET the row back.
	// Expected: the same array.
	assert.Equal(t, any([]any{"a", "b c"}), jsonbData(t, table, name))
}

// expandingNumber is 8 bytes of body that jsonb stores as a numeric and
// row_to_json prints back as 131,001 digits.
const expandingNumber = "1e131000"

// doRaw sends body as JSON and returns the status and the response body.
func doRaw(t *testing.T, method, target, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(out)
}

// maxBusyRetries bounds how often sendRetryingBusy repeats a request.
const maxBusyRetries = 5

// sendRetryingBusy sends body as JSON like doRaw and returns the status,
// headers and body of the answer. A 503 means other requests of the shared
// prestd (tests of other packages run alongside this one) hold the in-flight
// body budget, so it waits for the Retry-After the server sent (one second when
// absent) and sends again, at most maxBusyRetries times. The last answer is
// returned whatever its status, so a persistent 503 still fails the caller's
// assertion; it is never accepted as a pass.
func sendRetryingBusy(t *testing.T, method, target, body string) (int, http.Header, string) {
	t.Helper()
	return sendRetryingBusyAs(t, method, target, body, false)
}

// sendRetryingBusyAs is sendRetryingBusy with a choice of framing: chunked
// hides the length behind io.MultiReader, so net/http sends the body chunked
// with no Content-Length.
func sendRetryingBusyAs(t *testing.T, method, target, body string, chunked bool) (int, http.Header, string) {
	t.Helper()
	for attempt := 0; ; attempt++ {
		var reader io.Reader = strings.NewReader(body)
		if chunked {
			reader = io.MultiReader(reader)
		}
		req, err := http.NewRequest(method, target, reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		out, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		if resp.StatusCode != http.StatusServiceUnavailable || attempt >= maxBusyRetries {
			return resp.StatusCode, resp.Header, string(out)
		}
		wait := time.Second
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs >= 0 {
			wait = time.Duration(secs) * time.Second
		}
		t.Logf("server busy (503), retry %d of %d in %s", attempt+1, maxBusyRetries, wait)
		time.Sleep(wait)
	}
}

// expandingRecords is a JSON array of n records named name whose data is
// expandingNumber, written by hand because Go cannot hold the number.
func expandingRecords(name string, n int) string {
	record := fmt.Sprintf(`{"name":%q,"data":%s}`, name, expandingNumber)
	return "[" + strings.TrimSuffix(strings.Repeat(record+",", n), ",") + "]"
}

// namesOnly counts the rows of the table with the name, selecting only the
// name, so a stored 131,001-digit number is never decoded.
func namesOnly(t *testing.T, tableURL, name string) int {
	t.Helper()
	var rows []map[string]any
	testutils.DoRequestJSON(
		t, tableURL+"?_select=name&name="+url.QueryEscape("$eq."+name),
		nil, http.MethodGet, http.StatusOK, "CountNames", &rows)
	return len(rows)
}

// refusedForBudget reports whether status is a refusal of the in-flight body
// budget: 413 when the answer alone exceeds it, 503 when other requests of
// the parallel suite hold the budget the answer waits for.
func refusedForBudget(status int) bool {
	return status == http.StatusRequestEntityTooLarge || status == http.StatusServiceUnavailable
}

func TestBodyLimitReturningCharged(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/testjson"
	batch := base + "/batch/prest-test/public/testjson"
	refused := helpers.UniqueName(t, "bodylimit_returning_refused")
	admitted := helpers.UniqueName(t, "bodylimit_returning_admitted")
	deleteRowsByNameOnCleanup(t, table, refused)
	deleteRowsByNameOnCleanup(t, table, admitted)

	// POST /batch with 2500 records of about 30 bytes each whose data the
	// database expands to 131,001 digits: about 330 MB of answer, charged about
	// twice (each scanned row and its kept copy), so about 655 MB.
	// Expected: refused (413) because the answer exceeds the 512 MiB default
	// in-flight budget.
	status, body := doRaw(t, http.MethodPost, batch, expandingRecords(refused, 2500))
	assert.True(t, refusedForBudget(status), "status %d: %.200s", status, body)

	// Count the rows of the refused batch.
	// Expected zero: the refusal rolled the insert back.
	assert.Equal(t, 0, namesOnly(t, table, refused))

	// POST /batch with 10 such records, about 1.3 MB of answer.
	// Expected 201 with every record in the answer, digits included. A 503 from
	// other packages' traffic on the shared prestd is retried (at most 5 times).
	status, _, body = sendRetryingBusy(t, http.MethodPost, batch, expandingRecords(admitted, 10))
	require.Equal(t, http.StatusCreated, status, "%.200s", body)
	assert.Equal(t, 10, strings.Count(body, fmt.Sprintf("%q", admitted)))
	assert.Greater(t, len(body), 10*131001)

	// Count the rows of the admitted batch.
	// Expected ten, all committed.
	assert.Equal(t, 10, namesOnly(t, table, admitted))
}

func TestBodyLimitReturningSmallBatchAdmitted(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/test"
	name := helpers.UniqueName(t, "bodylimit_returning_small")
	deleteRowsByNameOnCleanup(t, table, name)

	records := make([]map[string]any, bodyLimitDefaultMaxBatch)
	for i := range records {
		records[i] = map[string]any{"name": name}
	}

	// POST /batch with 10,000 small records, the most the default allows.
	// Expected 201: each answer row is charged near its size, so a normal
	// write is never refused for its answer.
	testutils.DoRequest(
		t, base+"/batch/prest-test/public/test",
		records, http.MethodPost, http.StatusCreated, "BatchTenThousandSmall")

	// Count the rows that carry the unique name.
	// Expected 10,000, all committed.
	assert.Equal(t, bodyLimitDefaultMaxBatch, countRowsByName(t, table, name))
}

func TestBodyLimitUpdateReturningCharged(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/testjson"
	name := helpers.UniqueName(t, "bodylimit_update_returning")
	deleteRowsByNameOnCleanup(t, table, name)
	filter := table + "?name=" + url.QueryEscape("$eq."+name)

	seed := make([]map[string]any, 2500)
	for i := range seed {
		seed[i] = map[string]any{"name": name, "data": "1"}
	}

	// Seed 2500 rows whose data is the small jsonb value 1.
	// Expected 201.
	testutils.DoRequest(
		t, base+"/batch/prest-test/public/testjson",
		seed, http.MethodPost, http.StatusCreated, "SeedUpdateReturning")

	// PATCH every seeded row to the expanding number and ask for the rows
	// back (_returning=*): about 330 MB of answer from 18 bytes of body, which
	// update RETURNING charges at least twice (about 625 MiB or more).
	// Expected: refused (413 or 503) because the charge exceeds the 512 MiB budget.
	status, body := doRaw(t, http.MethodPatch, filter+"&_returning=*", `{"data":`+expandingNumber+`}`)
	assert.True(t, refusedForBudget(status), "status %d: %.200s", status, body)

	// GET the data of the seeded rows.
	// Expected: all 2500 still hold 1, because the refusal rolled the update back.
	var rows []map[string]any
	testutils.DoRequestJSON(
		t, filter+"&_select=data",
		nil, http.MethodGet, http.StatusOK, "ReadUpdateReturning", &rows)
	require.Len(t, rows, 2500)
	for _, row := range rows {
		assert.Equal(t, float64(1), row["data"])
	}
}

// deleteRowsByNamePrefixOnCleanup removes the rows whose name starts with prefix.
func deleteRowsByNamePrefixOnCleanup(t *testing.T, tableURL, prefix string) {
	t.Helper()
	t.Cleanup(func() {
		req, err := http.NewRequest(http.MethodDelete,
			tableURL+"?name="+url.QueryEscape("$like."+prefix+"%"), nil)
		if err != nil {
			t.Logf("cleanup of %s rows %q: %v", tableURL, prefix, err)
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Logf("cleanup of %s rows %q: %v", tableURL, prefix, err)
			return
		}
		resp.Body.Close()
	})
}

func TestBodyLimitUpdateReturningText(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/testjson"
	many := helpers.UniqueName(t, "bodylimit_returning_text_many")
	few := helpers.UniqueName(t, "bodylimit_returning_text_few")
	deleteRowsByNameOnCleanup(t, table, many)
	deleteRowsByNamePrefixOnCleanup(t, table, few)
	big := strings.Repeat("x", 1<<20)

	seed := func(name string, n int) {
		records := make([]map[string]any, n)
		for i := range records {
			records[i] = map[string]any{"name": name, "data": "1"}
		}
		testutils.DoRequest(
			t, base+"/batch/prest-test/public/testjson",
			records, http.MethodPost, http.StatusCreated, "SeedReturningText")
	}

	// Seed 240 rows under one unique name.
	// Expected 201.
	seed(many, 240)

	// PATCH all 240 rows to a name of 1 MiB and ask for the name back
	// (_returning=name): about 240 MiB of text in the answer from a 1 MiB body,
	// which update RETURNING charges about 3x (each row, the encoding and its
	// copy), about 720 MiB.
	// Expected: refused (413 or 503), because the charge exceeds the 512 MiB
	// budget; text values are charged by their length like any other value.
	status, body := doRaw(t, http.MethodPatch,
		table+"?name="+url.QueryEscape("$eq."+many)+"&_returning=name",
		fmt.Sprintf(`{"name":%q}`, many+big))
	assert.True(t, refusedForBudget(status), "status %d: %.200s", status, body)

	// Count the rows still under the original name.
	// Expected 240, because the refusal rolled the update back.
	assert.Equal(t, 240, namesOnly(t, table, many))

	// Seed two rows and PATCH both with the same 1 MiB name and _returning=name.
	// Expected 200 with both rows in the answer, about 2 MiB, which fits.
	seed(few, 2)
	// A 503 from other packages' traffic on the shared prestd is retried (at most 5 times).
	status, _, body = sendRetryingBusy(t, http.MethodPatch,
		table+"?name="+url.QueryEscape("$eq."+few)+"&_returning=name",
		fmt.Sprintf(`{"name":%q}`, few+big))
	require.Equal(t, http.StatusOK, status, "%.200s", body)
	assert.Equal(t, 2, strings.Count(body, few))
	assert.Greater(t, len(body), 2<<20)
}

func TestBodyLimitReturningDedup(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/testjson"
	name := helpers.UniqueName(t, "bodylimit_returning_dedup")
	deleteRowsByNameOnCleanup(t, table, name)
	filter := table + "?name=" + url.QueryEscape("$eq."+name)
	patch := fmt.Sprintf(`{"data":%q}`, `"`+strings.Repeat("y", 300000)+`"`)

	// Seed one row.
	// Expected 201.
	testutils.DoRequest(
		t, base+"/batch/prest-test/public/testjson",
		[]map[string]any{{"name": name, "data": "1"}}, http.MethodPost, http.StatusCreated, "SeedReturningDedup")

	// PATCH the row with _returning=data repeated 1000 times and a 300,000 byte
	// value.
	// Expected 200, because each column is read once however often it is named
	// (1000 copies of the value would be 300 MB, charged about 3x, over the
	// 512 MiB budget, and refused).
	repeated := filter + strings.Repeat("&_returning=data", 1000)
	status, many := doRaw(t, http.MethodPatch, repeated, patch)
	require.Equal(t, http.StatusOK, status, "%.200s", many)

	// PATCH the same row with a single _returning=data.
	// Expected: the same answer bytes as the repeated request.
	status, single := doRaw(t, http.MethodPatch, filter+"&_returning=data", patch)
	require.Equal(t, http.StatusOK, status, "%.200s", single)
	assert.Equal(t, single, many)

	// PATCH with _returning=* then _returning=name, and with _returning=* alone.
	// Expected: the same answer, because * already holds every column.
	status, star := doRaw(t, http.MethodPatch, filter+"&_returning=*", patch)
	require.Equal(t, http.StatusOK, status, "%.200s", star)
	status, starName := doRaw(t, http.MethodPatch, filter+"&_returning=*&_returning=name", patch)
	require.Equal(t, http.StatusOK, status, "%.200s", starName)
	assert.Equal(t, star, starName)
}

// celphones reads back the celphone column of the test5 rows with the name,
// ordered by celphone.
func celphones(t *testing.T, tableURL, name string) []string {
	t.Helper()
	var rows []map[string]any
	testutils.DoRequestJSON(
		t, tableURL+"?_select=celphone&_order=celphone&name="+url.QueryEscape("$eq."+name),
		nil, http.MethodGet, http.StatusOK, "ReadCelphones", &rows)
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i], _ = row["celphone"].(string)
	}
	return out
}

// singleStringBody is a test5 record of exactly size bytes whose celphone is
// one long string, returned with that string.
func singleStringBody(name string, size int) (string, string) {
	head := `{"name":"` + name + `","celphone":"`
	value := strings.Repeat("s", size-len(head)-len(`"}`))
	return head + value + `"}`, value
}

// manyValuesBody is a batch of records for test5 of exactly size bytes: each
// record carries the name and a celphone of about 1 KiB that starts with its
// index, so the values read back in order. It returns the body and the values.
func manyValuesBody(name string, records, size int) (string, []string) {
	recordHead := `{"name":"` + name + `","celphone":"`
	fixed := len(recordHead) + len(`"}`) + 5
	pad := (size-2-(records-1))/records - fixed
	extra := size - 2 - (records - 1) - records*(fixed+pad)
	values := make([]string, records)
	parts := make([]string, records)
	for i := range values {
		n := pad
		if i == records-1 {
			n += extra
		}
		values[i] = fmt.Sprintf("%05d", i) + strings.Repeat("m", n)
		parts[i] = recordHead + values[i] + `"}`
	}
	return "[" + strings.Join(parts, ",") + "]", values
}

// A body at the default 10 MiB cap is admitted under the default 512 MiB
// in-flight budget whether it is one long string or many values, sent with a
// Content-Length or chunked, and the stored bytes are exactly the ones sent.
// The charges of the segmented fill, the copies, the decoder windows and the
// answer must all fit at once.
func TestBodyLimitMaxBodyAccepted(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/test5"

	for _, chunked := range []bool{false, true} {
		framing := "content-length"
		if chunked {
			framing = "chunked"
		}

		t.Run("single string of 10 MiB minus 1 KiB, "+framing, func(t *testing.T) {
			name := helpers.UniqueName(t, "bodylimit_max_string")
			deleteRowsByNameOnCleanup(t, table, name)
			body, value := singleStringBody(name, bodyLimitDefaultMaxBody-1<<10)
			require.Equal(t, bodyLimitDefaultMaxBody-1<<10, len(body))

			// POST one record whose celphone is a single string filling the body
			// to 10 MiB - 1 KiB. Expected 201: a body under the cap is accepted at
			// the defaults (a 503 from other packages' traffic is retried).
			status, _, answer := sendRetryingBusyAs(t, http.MethodPost, table, body, chunked)
			require.Equal(t, http.StatusCreated, status, "InsertMaxString: %.200s", answer)

			// GET the celphone back.
			// Expected: one row holding exactly the string that was sent.
			got := celphones(t, table, name)
			require.Len(t, got, 1)
			assert.True(t, got[0] == value, "stored string differs: %d bytes, want %d", len(got[0]), len(value))
		})

		t.Run("many values in a 10 MiB batch, "+framing, func(t *testing.T) {
			name := helpers.UniqueName(t, "bodylimit_max_values")
			deleteRowsByNameOnCleanup(t, table, name)
			body, values := manyValuesBody(name, bodyLimitDefaultMaxBatch, bodyLimitDefaultMaxBody)
			require.Equal(t, bodyLimitDefaultMaxBody, len(body))

			// POST /batch with 10,000 records of about 1 KiB each, exactly 10 MiB.
			// Expected 201: the record cap and the body cap are both met, not
			// exceeded (a 503 from other packages' traffic is retried).
			status, _, answer := sendRetryingBusyAs(t, http.MethodPost,
				base+"/batch/prest-test/public/test5", body, chunked)
			require.Equal(t, http.StatusCreated, status, "BatchMaxValues: %.200s", answer)

			// GET every celphone back, ordered.
			// Expected: the 10,000 values exactly as sent.
			got := celphones(t, table, name)
			require.Len(t, got, len(values))
			for i := range values {
				if got[i] != values[i] {
					t.Fatalf("value %d differs: %d bytes, want %d", i, len(got[i]), len(values[i]))
				}
			}
		})
	}
}

// A record padded with 4 MiB of whitespace between its tokens stores the same
// row as the same record without padding: the metered decoder charges the
// whitespace window and still decodes the record unchanged.
func TestBodyLimitWhitespaceBodyStored(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/test5"
	name := helpers.UniqueName(t, "bodylimit_whitespace")
	deleteRowsByNameOnCleanup(t, table, name)

	plain := `{"name":"` + name + `","celphone":"ws-stored"}`
	space := strings.Repeat(" ", 1<<20)
	padded := space + `{` + space + `"name":"` + name + `",` + space + `"celphone":"ws-stored"` + "\n\t\r" + space + `}`
	require.Greater(t, len(padded), 4<<20)

	// POST the record without padding.
	// Expected 201.
	status, _, answer := sendRetryingBusy(t, http.MethodPost, table, plain)
	require.Equal(t, http.StatusCreated, status, "InsertPlain: %.200s", answer)

	// POST the same record with 4 MiB of whitespace around and between tokens.
	// Expected 201: whitespace is valid JSON and the body is under the cap.
	status, _, answer = sendRetryingBusy(t, http.MethodPost, table, padded)
	require.Equal(t, http.StatusCreated, status, "InsertPadded: %.200s", answer)

	// GET both rows back.
	// Expected: two identical celphones, so the padding changed nothing stored.
	assert.Equal(t, []string{"ws-stored", "ws-stored"}, celphones(t, table, name))
}

// sendClosing POSTs body like sendRetryingBusy and also reports whether the
// answer asked the client to close the connection (Connection: close).
func sendClosing(t *testing.T, target, body string) (status int, closed bool, answer string) {
	t.Helper()
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		out, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		if resp.StatusCode != http.StatusServiceUnavailable || attempt >= maxBusyRetries {
			return resp.StatusCode, resp.Close, string(out)
		}
		t.Logf("server busy (503), retry %d of %d", attempt+1, maxBusyRetries)
		time.Sleep(time.Second)
	}
}

// deepArrays is a JSON array nested levels deep.
func deepArrays(levels int) string {
	return strings.Repeat("[", levels) + strings.Repeat("]", levels)
}

// A body nested 9990 levels (about 20 KB, under the decoders' 10000-level
// limit) makes its readers grow the request goroutine's stack, which the body
// layer charges to the request's stack mark (S113, C7). Over HTTP/1 such an
// answer carries Connection: close, so net/http ends the connection goroutine
// and frees the grown stack instead of keeping it for the next request. The
// status of each answer is the one the route gave the same body before the
// change. A flat body still keeps the connection alive.
func TestBodyLimitDeepBodyClosesConnection(t *testing.T) {
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/test"
	const levels = 9990

	// POST one record whose name is nested 9989 arrays deep (the record is
	// the 9990th level). Expected 201 (the adapter stores the array literal
	// as text) and Connection: close.
	status, closed, answer := sendClosing(t, table, `{"name":`+deepArrays(levels-1)+`}`)
	assert.Equal(t, http.StatusCreated, status, "DeepInsert: %.200s", answer)
	assert.True(t, closed, "DeepInsert answers with Connection: close")

	// POST a one-record batch nested to the same depth (array, record, then
	// 9988 arrays). Expected 201 and Connection: close.
	status, closed, answer = sendClosing(t, base+"/batch/prest-test/public/test", `[{"name":`+deepArrays(levels-2)+`}]`)
	assert.Equal(t, http.StatusCreated, status, "DeepBatch: %.200s", answer)
	assert.True(t, closed, "DeepBatch answers with Connection: close")

	// POST an MCP tools/call whose arguments.x is nested so the envelope
	// reaches 9990 levels; prest.list_databases ignores it. Expected 200 and
	// Connection: close, because the envelope walk charged the stack.
	status, closed, answer = sendClosing(t, base+"/_mcp",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.list_databases","arguments":{"x":`+deepArrays(levels-3)+`}}}`)
	assert.Equal(t, http.StatusOK, status, "DeepMCP: %.200s", answer)
	assert.True(t, closed, "DeepMCP answers with Connection: close")

	// POST a flat record. Expected 201 with the connection kept alive: only a
	// request that charged its stack closes it.
	name := helpers.UniqueName(t, "bodylimit_flat")
	status, closed, answer = sendClosing(t, table, fmt.Sprintf(`{"name":%q}`, name))
	assert.Equal(t, http.StatusCreated, status, "FlatInsert: %.200s", answer)
	assert.False(t, closed, "FlatInsert keeps the connection alive")
}
