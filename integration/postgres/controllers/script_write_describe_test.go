package controllers_test

import (
	"io"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScriptWriteDescribedRowsRefused: a write script whose statement is a
// leading WITH holding DML cannot be counted in the database, and describes as
// row-returning, so the server refuses it instead of materialising the rows.
// The nested-count and plain-DML paths must keep answering rows_affected.
func TestScriptWriteDescribedRowsRefused(t *testing.T) {
	t.Parallel()
	base := helpers.BudgetServerURL(t)

	// Test PUT of a script that is a leading WITH holding an UPDATE.
	// Expected to fail with 400 and a generic message, without the SQL text.
	// Why: the count wrap fails for it, and the describe step sees rows coming back.
	t.Run("PUT leading WITH holding UPDATE answers 400 without SQL text", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPut, base+"/_QUERIES/max_rows/with_dml", nil)
		require.NoError(t, err)
		req.Header.Set("X-Application", "prest")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
		assert.Contains(t, string(body), "could not execute sql")
		assert.NotContains(t, string(body), "small.s1")
		assert.NotContains(t, string(body), "UPDATE")
	})

	// Test PUT of the nested-path script UPDATE ... RETURNING id.
	// Expected to succeed with rows_affected 30 (the 30 seed rows of small.s1).
	// Why: regression guard, the nested count wrap still works.
	t.Run("PUT UPDATE RETURNING keeps rows_affected 30", func(t *testing.T) {
		var got map[string]any
		testutils.DoRequestJSON(t, base+"/_QUERIES/max_rows/touch_returning", nil,
			http.MethodPut, http.StatusOK, "ScriptWriteDescribedNested", &got)
		assert.Equal(t, map[string]any{"rows_affected": float64(30)}, got)
	})

	// Test POST of the script that selects 10001 rows.
	// Expected to succeed with rows_affected 10001, above the row cap of 20.
	// Why: regression guard, the count is taken in the database.
	t.Run("POST series script keeps rows_affected 10001", func(t *testing.T) {
		var got map[string]any
		testutils.DoRequestJSON(t, base+"/_QUERIES/max_rows/write_series", nil,
			http.MethodPost, http.StatusOK, "ScriptWriteDescribedSeries", &got)
		assert.Equal(t, map[string]any{"rows_affected": float64(10001)}, got)
	})
}
