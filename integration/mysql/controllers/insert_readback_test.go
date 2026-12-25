package mysql_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

// TestMySQLInsertReadBackBounded proves the insert read-back selects only the
// inserted row. shop.readback_keys has a VARCHAR key and six non-numeric seed
// keys; a JSON boolean key binds as an integer, and MySQL compares the VARCHAR
// column with it numerically, so `id = 0` matches every seed row. The read-back
// must still return exactly the inserted row and nothing more.
func TestMySQLInsertReadBackBounded(t *testing.T) {
	// Not parallel: it owns the keys '0' and '1' in readback_keys.
	base := helpers.ServerURL(t)
	marker := helpers.UniqueName(t, "rb")
	cleanup := func() {
		testutils.DoRequest(t, base+"/shop/shop/readback_keys?id=$in.0,1", nil, http.MethodDelete, http.StatusOK, "cleanup")
	}
	cleanup()
	t.Cleanup(cleanup)

	// Single insert with key false (stored as '0'): 201 and one JSON object,
	// the inserted row, not an array of every seed row that matches id = 0.
	var one map[string]any
	testutils.DoRequestJSON(t, base+"/shop/shop/readback_keys",
		map[string]any{"id": false, "v": marker},
		http.MethodPost, http.StatusCreated, "single insert boolean key", &one)
	require.Equal(t, marker, one["v"], "response must be the inserted row")
	require.Equal(t, "0", one["id"], "response must be the inserted row")

	// Remove '0' so the batch below does not collide with the single insert
	// (a duplicate key would fail the batch instead of exercising read-back).
	cleanup()

	// Batch insert with keys false and true (stored as '0' and '1'): 201 and at
	// most two rows back; `id IN (0, 1)` would otherwise match every seed row.
	var many []map[string]any
	testutils.DoRequestJSON(t, base+"/batch/shop/shop/readback_keys",
		[]map[string]any{{"id": false, "v": marker}, {"id": true, "v": marker}},
		http.MethodPost, http.StatusCreated, "batch insert boolean keys", &many)
	require.LessOrEqual(t, len(many), 2, "batch read-back must not return rows the caller did not insert")
	for _, row := range many {
		require.Equal(t, marker, row["v"], "batch response must hold only inserted rows")
	}

	// Seed rows stay untouched by the writes above.
	testutils.DoRequest(t, base+"/shop/shop/readback_keys?id=$eq.alpha", nil, http.MethodGet, http.StatusOK, "seed intact", "seed-alpha")
}
