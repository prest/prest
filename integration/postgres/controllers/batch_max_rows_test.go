package controllers_test

import (
	"crypto/rand"
	"math/big"
	"net/http"
	"strconv"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

// batchBudgetPath is a one-column (id int) table of the prest-budget database,
// served by prestd-budget with http.max_rows = 20.
const batchBudgetPath = "/prest-budget/public/b01"

// batchMarkerRecords returns n records that all carry the marker id, so one
// filtered GET or DELETE addresses exactly the rows a test inserted.
func batchMarkerRecords(n, marker int) []map[string]interface{} {
	recs := make([]map[string]interface{}, n)
	for i := range recs {
		recs[i] = map[string]interface{}{"id": marker}
	}
	return recs
}

// newBatchMarker picks a random id nobody else uses (the table is shared by
// parallel tests) and deletes its rows when the test ends.
func newBatchMarker(t *testing.T, base string) int {
	t.Helper()
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000))
	require.NoError(t, err)
	marker := 1_000_000_000 + int(n.Int64())
	t.Cleanup(func() {
		testutils.DoRequest(t, base+batchBudgetPath+"?id="+strconv.Itoa(marker), nil,
			http.MethodDelete, http.StatusOK, "BatchMaxRowsCleanup")
	})
	return marker
}

// TestBatchInsertMaxRows: a batch larger than http.max_rows is refused up
// front; one exactly at the limit is accepted.
func TestBatchInsertMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.BudgetServerURL(t)

	t.Run("over the limit is refused and inserts nothing", func(t *testing.T) {
		t.Parallel()
		marker := newBatchMarker(t, base)
		q := base + batchBudgetPath + "?id=" + strconv.Itoa(marker)

		// Test POST /batch with 21 records against max_rows 20.
		// Expected 400: the batch is rejected before any insert.
		testutils.DoRequest(t, base+"/batch"+batchBudgetPath, batchMarkerRecords(21, marker),
			http.MethodPost, http.StatusBadRequest, "BatchOverMaxRows")

		// Test GET filtered on the marker.
		// Expected []: the rejected batch left no rows behind (no partial insert).
		var rows []map[string]interface{}
		testutils.DoRequestJSON(t, q, nil, http.MethodGet, http.StatusOK, "BatchOverMaxRowsNothingInserted", &rows)
		require.Empty(t, rows)
	})

	t.Run("at the limit is accepted", func(t *testing.T) {
		t.Parallel()
		marker := newBatchMarker(t, base)
		q := base + batchBudgetPath + "?id=" + strconv.Itoa(marker)

		// Test POST /batch with exactly 20 records.
		// Expected 201: the limit is inclusive.
		testutils.DoRequest(t, base+"/batch"+batchBudgetPath, batchMarkerRecords(20, marker),
			http.MethodPost, http.StatusCreated, "BatchAtMaxRows")

		// Test GET filtered on the marker.
		// Expected 20 rows, all inserted (20 rows still fits the read budget).
		var rows []map[string]interface{}
		testutils.DoRequestJSON(t, q, nil, http.MethodGet, http.StatusOK, "BatchAtMaxRowsInserted", &rows)
		require.Len(t, rows, 20)
	})

	t.Run("copy method over the limit is refused", func(t *testing.T) {
		t.Parallel()
		marker := newBatchMarker(t, base)
		q := base + batchBudgetPath + "?id=" + strconv.Itoa(marker)

		// Test POST /batch with 21 records and Prest-Batch-Method: copy.
		// Expected 400: the COPY path enforces the same row limit.
		testutils.DoRequestWithHeaders(t, base+"/batch"+batchBudgetPath, batchMarkerRecords(21, marker),
			http.MethodPost, http.StatusBadRequest, "BatchCopyOverMaxRows",
			map[string]string{"Prest-Batch-Method": "copy"})

		// Test GET filtered on the marker.
		// Expected []: nothing was copied in.
		var rows []map[string]interface{}
		testutils.DoRequestJSON(t, q, nil, http.MethodGet, http.StatusOK, "BatchCopyOverMaxRowsNothingInserted", &rows)
		require.Empty(t, rows)
	})
}
