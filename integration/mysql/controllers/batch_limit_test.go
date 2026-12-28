package mysql_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
)

const mysqlDefaultMaxBatch = 10000

// mysqlItemCount returns how many shop.items rows carry the given name.
func mysqlItemCount(t *testing.T, base, name string) int {
	t.Helper()
	var rows []map[string]any
	testutils.DoRequestJSON(
		t, base+"/shop/shop/items?name="+url.QueryEscape("$eq."+name),
		nil, http.MethodGet, http.StatusOK, "CountItems", &rows)
	return len(rows)
}

func TestMySQLBatchRecordCap(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	name := helpers.UniqueName(t, "limit_batch")
	t.Cleanup(func() {
		testutils.DoRequest(t, base+"/shop/shop/items?name=$eq."+name,
			nil, http.MethodDelete, http.StatusOK, "cleanup")
	})

	tooMany := make([]map[string]any, mysqlDefaultMaxBatch+1)
	for i := range tooMany {
		tooMany[i] = map[string]any{"name": name, "qty": 1}
	}

	// POST /batch with 10,001 records, one more than http.max_batch_records.
	// Expected to fail with 413, because the MySQL adapter enforces the same
	// record cap while decoding, before any statement runs.
	testutils.DoRequest(
		t, base+"/batch/shop/shop/items",
		tooMany, http.MethodPost, http.StatusRequestEntityTooLarge,
		"MySQLBatchTooMany", `"error"`)

	// Count the rows that carry the unique name.
	// Expected to be zero, because the refused batch is not partly applied.
	assert.Equal(t, 0, mysqlItemCount(t, base, name))

	// POST /batch with 2 records, far below the cap.
	// Expected to succeed with 201, so normal batches are unaffected.
	testutils.DoRequest(
		t, base+"/batch/shop/shop/items",
		[]map[string]any{{"name": name, "qty": 1}, {"name": name, "qty": 2}},
		http.MethodPost, http.StatusCreated, "MySQLBatchTwo")

	// Count the rows that carry the unique name.
	// Expected to be two, the rows of the accepted batch.
	assert.Equal(t, 2, mysqlItemCount(t, base, name))
}
