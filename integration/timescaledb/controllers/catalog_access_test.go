package timescaledb_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// TestTimescaleListingHidesDeniedTables: table listings on TimescaleDB use the
// same read filter as Postgres. Expected: 200, the hypertable sensor_data is
// listed and the reserved credentials table prest_users never is.
func TestTimescaleListingHidesDeniedTables(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	for _, tc := range []struct {
		description string
		path        string
	}{
		{"GET /prest-test/public lists sensor_data and hides prest_users", "/prest-test/public"},
		{"GET /tables lists sensor_data and hides prest_users", "/tables"},
	} {
		var rows []map[string]any
		helpers.DoAuthRequestJSON(
			t, base+tc.path,
			nil, http.MethodGet, "", http.StatusOK, tc.description, &rows)
		names := make([]string, 0, len(rows))
		for _, row := range rows {
			name, _ := row["name"].(string)
			names = append(names, name)
		}
		require.Contains(t, names, "sensor_data", tc.description)
		require.NotContains(t, names, "prest_users", tc.description)
	}
}
