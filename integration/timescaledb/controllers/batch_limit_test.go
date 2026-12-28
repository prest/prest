package timescaledb_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
)

const timescaleDefaultMaxBatch = 10000

// timescaleTestRowCount returns how many public.test rows carry the given name.
func timescaleTestRowCount(t *testing.T, base, name string) int {
	t.Helper()
	var rows []map[string]any
	testutils.DoRequestJSON(
		t, base+"/prest-test/public/test?name="+url.QueryEscape("$eq."+name),
		nil, http.MethodGet, http.StatusOK, "CountRows", &rows)
	return len(rows)
}

func TestTimescaleBatchRecordCap(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	name := helpers.UniqueName(t, "limit_batch")
	t.Cleanup(func() {
		testutils.DoRequest(t, base+"/prest-test/public/test?name=$eq."+name,
			nil, http.MethodDelete, http.StatusOK, "cleanup")
	})

	tooMany := make([]map[string]any, timescaleDefaultMaxBatch+1)
	for i := range tooMany {
		tooMany[i] = map[string]any{"name": name}
	}

	// POST /batch with 10,001 records, one more than http.max_batch_records.
	// Expected to fail with 413, because the TimescaleDB adapter shares the
	// Postgres decoder and enforces the record cap before any row is written.
	testutils.DoRequest(
		t, base+"/batch/prest-test/public/test",
		tooMany, http.MethodPost, http.StatusRequestEntityTooLarge,
		"TimescaleBatchTooMany", `"error"`)

	// Count the rows that carry the unique name.
	// Expected to be zero, because the refused batch is not partly applied.
	assert.Equal(t, 0, timescaleTestRowCount(t, base, name))

	// POST /batch with 2 records, far below the cap.
	// Expected to succeed with 201, so normal batches are unaffected.
	testutils.DoRequest(
		t, base+"/batch/prest-test/public/test",
		[]map[string]any{{"name": name}, {"name": name}},
		http.MethodPost, http.StatusCreated, "TimescaleBatchTwo")

	// Count the rows that carry the unique name.
	// Expected to be two, the rows of the accepted batch.
	assert.Equal(t, 2, timescaleTestRowCount(t, base, name))
}
