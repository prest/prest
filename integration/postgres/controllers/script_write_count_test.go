package controllers_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/assert"
)

// TestScriptWriteReturningRowsKeepsRowsAffected: write scripts that return rows
// keep answering {"rows_affected": n}, even when n is above the server's row cap.
// Regression guard: the response must not change when the database counts the rows.
func TestScriptWriteReturningRowsKeepsRowsAffected(t *testing.T) {
	t.Parallel()
	base := helpers.BudgetServerURL(t)

	cases := []struct {
		description string
		method      string
		path        string
		want        int
	}{
		{
			description: "POST script that selects 10001 rows (cap is 20) answers 200 with rows_affected 10001",
			method:      http.MethodPost,
			path:        "/_QUERIES/max_rows/write_series",
			want:        10001,
		},
		{
			description: "PUT script UPDATE small.s1 ... RETURNING id (30 seed rows, cap is 20) answers 200 with rows_affected 30",
			method:      http.MethodPut,
			path:        "/_QUERIES/max_rows/touch_returning",
			want:        30,
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Log(tc.description)
			var got map[string]any
			testutils.DoRequestJSON(t, base+tc.path, nil, tc.method,
				http.StatusOK, "ScriptWriteReturningRowsAffected", &got)
			assert.Equal(t, map[string]any{"rows_affected": float64(tc.want)}, got)
		})
	}
}
