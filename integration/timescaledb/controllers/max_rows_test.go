package timescaledb_test

import (
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

const timescaleMaxRowsSeed = "/prest-test/public/max_rows_seed"

// TestTimescaleTimeBucketMaxRows: reads over a 10001-row hypertable never exceed the cap.
func TestTimescaleTimeBucketMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test a plain read with no _page over the 10001-row max_rows_seed hypertable.
	// Expected 200 with exactly 10000 objects and the truncation header.
	plain := helpers.GetRows(t, base+timescaleMaxRowsSeed, "", true, "TimescaleMaxRowsNoPage")
	require.Len(t, plain, 10000)

	// Test _groupby=time_bucket at one minute (rows are one minute apart, so 10001 buckets).
	// Expected 200 with exactly 10000 objects and the truncation header.
	bucketed := helpers.GetRows(t, base+timescaleMaxRowsSeed+"?_groupby=time_bucket(%271%20minute%27,ts)",
		"", true, "TimescaleMaxRowsTimeBucket")
	require.Len(t, bucketed, 10000)
}

// TestTimescaleOversizePageCapped: a page size above the cap is capped on a hypertable.
func TestTimescaleOversizePageCapped(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test _page=1&_page_size=12000 ordered by id.
	// Expected ids 1..10000 and the truncation header.
	rows := helpers.GetRows(t, base+timescaleMaxRowsSeed+"?_order=id&_page=1&_page_size=12000", "", true, "TimescalePage1")
	require.Equal(t, helpers.Sequence(1, 10000), helpers.Ints(t, rows, "id"))

	// Test page 2 of the same size.
	// Expected only row 10001 and no header.
	rows = helpers.GetRows(t, base+timescaleMaxRowsSeed+"?_order=id&_page=2&_page_size=12000", "", false, "TimescalePage2")
	require.Equal(t, []int{10001}, helpers.Ints(t, rows, "id"))
}

// TestTimescaleScriptMaxRows: GET scripts over the cap are capped and marked.
func TestTimescaleScriptMaxRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Test a GET script that selects all 10001 rows.
	// Expected ids 1..10000 and the truncation header.
	rows := helpers.GetRows(t, base+"/_QUERIES/max_rows/seed_all", "", true, "TimescaleScriptAll")
	require.Equal(t, helpers.Sequence(1, 10000), helpers.Ints(t, rows, "id"))

	// Test a GET script whose limitOffset asks for 12000 rows.
	// Expected the size capped to 10000 and the header.
	rows = helpers.GetRows(t, base+"/_QUERIES/max_rows/limit_seed?page=1&size=12000", "", true, "TimescaleScriptPage1")
	require.Equal(t, helpers.Sequence(1, 10000), helpers.Ints(t, rows, "id"))

	// Test page 2 of the same script.
	// Expected to continue at row 10001, with no header.
	rows = helpers.GetRows(t, base+"/_QUERIES/max_rows/limit_seed?page=2&size=12000", "", false, "TimescaleScriptPage2")
	require.Equal(t, []int{10001}, helpers.Ints(t, rows, "id"))
}
