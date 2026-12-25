package timescaledb_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// TestTimescaleTimeBucketMaxRows: reads over a 10001-row hypertable never exceed the cap.
func TestTimescaleTimeBucketMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test a plain read with no _page over the 10001-row max_rows_seed hypertable.
	// Expected to succeed with exactly 10000 objects.
	var plain []map[string]any
	helpers.DoAuthRequestJSON(t,
		base+"/prest-test/public/max_rows_seed",
		nil, http.MethodGet, "", http.StatusOK, "TimescaleMaxRowsNoPage", &plain)
	require.Len(t, plain, 10000)

	// Test _groupby=time_bucket at one minute (rows are one minute apart, so 10001 buckets).
	// Expected to succeed with exactly 10000 objects.
	var bucketed []map[string]any
	helpers.DoAuthRequestJSON(t,
		base+"/prest-test/public/max_rows_seed?_groupby=time_bucket(%271%20minute%27,ts)",
		nil, http.MethodGet, "", http.StatusOK, "TimescaleMaxRowsTimeBucket", &bucketed)
	require.Len(t, bucketed, 10000)
}
