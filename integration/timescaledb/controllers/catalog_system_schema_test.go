package timescaledb_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

func tsGet(t *testing.T, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("X-Application", "prest")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// TestTimescaleInternalSchemasAreReserved: TimescaleDB's own catalogs
// (timescaledb_information, _timescaledb_catalog) are system schemas on the
// default server (access.restrict=false). Expected: 401 on direct reads, no
// _timescaledb_/timescaledb_ rows in /tables, and the user hypertable
// sensor_data stays listed and readable.
func TestTimescaleInternalSchemasAreReserved(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	for _, tc := range []struct {
		description string
		path        string
	}{
		{"timescaledb_information.hypertables is denied with 401", "/prest-test/timescaledb_information/hypertables"},
		{"timescaledb_information.chunks is denied with 401", "/prest-test/timescaledb_information/chunks"},
		{"_timescaledb_catalog.hypertable is denied with 401", "/prest-test/_timescaledb_catalog/hypertable"},
		{"_timescaledb_catalog.chunk is denied with 401", "/prest-test/_timescaledb_catalog/chunk"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			// Expected 401 and no hypertable metadata in the body.
			status, body := tsGet(t, base+tc.path)
			require.Equal(t, http.StatusUnauthorized, status, "body: %s", body)
			require.NotContains(t, body, "sensor_data")
		})
	}

	t.Run("/tables lists sensor_data and no Timescale internal schema", func(t *testing.T) {
		// Expected 200: sensor_data present; no row whose schema starts with
		// _timescaledb_ or timescaledb_.
		status, body := tsGet(t, base+"/tables")
		require.Equal(t, http.StatusOK, status, "body: %s", body)
		var rows []map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &rows), "body: %s", body)
		var sawSensor bool
		for _, row := range rows {
			schema, _ := row["schema"].(string)
			name, _ := row["name"].(string)
			if name == "sensor_data" {
				sawSensor = true
			}
			require.False(t,
				strings.HasPrefix(schema, "_timescaledb_") || strings.HasPrefix(schema, "timescaledb_"),
				"internal schema listed: %v", row)
		}
		require.True(t, sawSensor, "sensor_data missing from /tables: %s", body)
	})

	t.Run("control: the user hypertable is still readable", func(t *testing.T) {
		// Expected 200: only internal schemas are reserved.
		status, body := tsGet(t, base+"/prest-test/public/sensor_data?_limit=1")
		require.Equal(t, http.StatusOK, status, "body: %s", body)
	})
}
