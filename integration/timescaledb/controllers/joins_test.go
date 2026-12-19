package timescaledb_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

func TestTimescaleSensorDataAccess(t *testing.T) {
	t.Parallel()
	// Verify read access to the sensor_data hypertable.
	base := helpers.ServerURL(t)
	testutils.DoRequest(
		t,
		base+"/prest-test/public/sensor_data?_limit=1",
		nil,
		http.MethodGet,
		http.StatusOK,
		"TimescaleSensorDataAccess",
		"device_id",
	)
}

func TestTimescaleJoinWithDistinctDevices(t *testing.T) {
	t.Parallel()
	// Query hypertable filtering by multiple device IDs.
	// Expected to return rows for the queried devices.
	base := helpers.ServerURL(t)
	testutils.DoRequest(
		t,
		base+"/prest-test/public/sensor_data?device_id=$in.device-1,device-2",
		nil,
		http.MethodGet,
		http.StatusOK,
		"TimescaleJoinWithDistinctDevices",
		"device_id",
	)
}

func TestTimescaleOrderByAndLimit(t *testing.T) {
	t.Parallel()
	// Query with limit to test complex queries on hypertables.
	// Expected to return limited results.
	base := helpers.ServerURL(t)
	testutils.DoRequest(
		t,
		base+"/prest-test/public/sensor_data?_page_size=3",
		nil,
		http.MethodGet,
		http.StatusOK,
		"TimescaleOrderByAndLimit",
		"temperature",
	)
}

// GHSA-69h6-wm35-gwfh on the TimescaleDB adapter, which forwards optional ports
// by hand: a bare _join target is read from the routed schema. The join_api
// view has no ssn column; public.join_customers, which search_path finds, does.
func TestTimescaleJoinBareTargetReadsTheRoutedSchema(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	var rows []map[string]any
	testutils.DoRequestJSON(
		t,
		base+"/prest-test/join_api/join_orders"+
			"?_join=inner:join_customers:join_customers.id:$eq:join_orders.customer_id",
		nil,
		http.MethodGet,
		http.StatusOK,
		"TimescaleJoinBareTarget",
		&rows,
	)
	require.Len(t, rows, 1)
	require.Equal(t, "carol", rows[0]["name"])
	require.NotContains(t, rows[0], "ssn")
}
