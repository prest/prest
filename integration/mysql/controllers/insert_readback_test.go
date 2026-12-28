package mysql_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

// TestMySQLInsertReadBackBounded proves the insert read-back selects only the
// inserted row. shop.readback_keys has a VARCHAR key and seven non-numeric seed
// keys; a JSON boolean key binds as an integer, and MySQL compares the VARCHAR
// column with it numerically, so `id = 0` matches every seed row, '#first'
// before '0'. The read-back must still return exactly the inserted rows.
func TestMySQLInsertReadBackBounded(t *testing.T) {
	// Not parallel: it owns the keys '0', '1', '5' and 'zz' in readback_keys.
	base := helpers.ServerURL(t)
	marker := helpers.UniqueName(t, "rb")
	cleanup := func() {
		testutils.DoRequest(t, base+"/shop/shop/readback_keys?id=$in.0,1,5,zz", nil, http.MethodDelete, http.StatusOK, "cleanup")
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

	// Batch insert with keys false, "zz", true and the number 5 (stored as '0',
	// 'zz', '1' and '5'): 201 and exactly those four rows back, in any order; one
	// value bound as a number in the IN list would make every seed row match.
	var many []map[string]any
	testutils.DoRequestJSON(t, base+"/batch/shop/shop/readback_keys",
		[]map[string]any{{"id": false, "v": marker}, {"id": "zz", "v": marker}, {"id": true, "v": marker}, {"id": 5, "v": marker}},
		http.MethodPost, http.StatusCreated, "batch insert boolean and number keys", &many)
	require.ElementsMatch(t, []map[string]any{
		{"id": "0", "v": marker},
		{"id": "1", "v": marker},
		{"id": "5", "v": marker},
		{"id": "zz", "v": marker},
	}, many, "batch response must hold exactly the inserted rows")

	// Seed rows stay untouched by the writes above.
	testutils.DoRequest(t, base+"/shop/shop/readback_keys?id=$eq.alpha", nil, http.MethodGet, http.StatusOK, "seed intact", "seed-alpha")
}

// TestMySQLInsertReadBackEnumKey proves an ENUM key keeps its lookup by index.
// true is stored as the first member, 'low'; read back as the text '1' it would
// find the seed row, whose member is named '1'.
func TestMySQLInsertReadBackEnumKey(t *testing.T) {
	// Not parallel: it owns the key 'low' in readback_enum_keys.
	base := helpers.ServerURL(t)
	marker := helpers.UniqueName(t, "rbe")
	cleanup := func() {
		testutils.DoRequest(t, base+"/shop/shop/readback_enum_keys?id=$eq.low", nil, http.MethodDelete, http.StatusOK, "cleanup")
	}
	cleanup()
	t.Cleanup(cleanup)

	// Single insert with key true: 201 and the inserted row, whose key is 'low'.
	var one map[string]any
	testutils.DoRequestJSON(t, base+"/shop/shop/readback_enum_keys",
		map[string]any{"id": true, "v": marker},
		http.MethodPost, http.StatusCreated, "single insert boolean ENUM key", &one)
	require.Equal(t, map[string]any{"id": "low", "v": marker}, one)
}
