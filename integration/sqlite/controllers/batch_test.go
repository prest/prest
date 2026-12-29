package sqlite_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// 7000 records bind far more than SQLite's 32766 values per statement, with
// records of different key sets: each missing key takes its column default and
// the answer keeps request order.
func TestSQLiteBatchUnevenKeysOverBindLimit(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	run := helpers.UniqueName(t, "bigbatch")
	cleanup(t, base+"/shop/main/conc", "run", run)

	const records = 7000
	batch := make([]map[string]any, records)
	for i := range batch {
		batch[i] = map[string]any{"run": run, "n": i, "a": "A", "b": "B", "c": 1}
		if i%3 == 1 {
			delete(batch[i], "b")
		}
		if i%3 == 2 {
			delete(batch[i], "a")
			delete(batch[i], "c")
		}
	}
	body := expect(t, http.MethodPost, base+"/batch/shop/main/conc", batch, http.StatusCreated, "batch")
	var got []map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	require.Len(t, got, records)
	for i, row := range got {
		require.EqualValues(t, i, row["n"], "request order")
		want := [][3]any{{"A", "B", float64(1)}, {"A", "db", float64(1)}, {"da", "B", float64(7)}}[i%3]
		require.Equal(t, want, [3]any{row["a"], row["b"], row["c"]}, "record %d", i)
	}
}

func TestSQLiteBatchCopyAndRollback(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	run := helpers.UniqueName(t, "copy")
	cleanup(t, base+"/shop/main/conc", "run", run)

	// Prest-Batch-Method copy inserts the same way.
	status, body := sendWithHeader(t, base+"/batch/shop/main/conc", []map[string]any{{"run": run, "n": 1}, {"run": run, "n": 2}}, "Prest-Batch-Method", "copy")
	require.Equal(t, http.StatusCreated, status, body)
	require.Len(t, rows(t, base+"/shop/main/conc"+q("run", run), "copied"), 2)

	// A constraint violation in the third record stores none of the batch.
	expect(t, http.MethodPost, base+"/batch/shop/main/pets",
		[]map[string]any{{"owner_id": 1, "name": run}, {"owner_id": 1, "name": run}, {"owner_id": 999, "name": run}},
		http.StatusBadRequest, "rollback")
	require.Empty(t, rows(t, base+"/shop/main/pets"+q("name", run), "rolled back"))
}

// One record over http.max_batch_records is refused before anything runs.
func TestSQLiteBatchRecordCap(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	run := helpers.UniqueName(t, "cap")
	cleanup(t, base+"/shop/main/conc", "run", run)
	batch := make([]map[string]any, 10001)
	for i := range batch {
		batch[i] = map[string]any{"run": run, "n": i}
	}
	expect(t, http.MethodPost, base+"/batch/shop/main/conc", batch, http.StatusRequestEntityTooLarge, "over the cap")
	require.Empty(t, rows(t, base+"/shop/main/conc"+q("run", run), "nothing stored"))
}
