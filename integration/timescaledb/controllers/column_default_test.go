package timescaledb_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// TestTimescaleShowRedactsDefaultNamingRelation guards S55 on TimescaleDB:
// /show must print "redacted" for a default naming a sequence, and keep the
// hypertable sensor_data, which has no defaults, all null.
func TestTimescaleShowRedactsDefaultNamingRelation(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	for _, tc := range []struct {
		description string
		path        string
		check       func(t *testing.T, defaults map[string]any, raw string)
	}{
		{
			"/show/prest-test/public/test: id default is redacted and test_id_seq never appears",
			"/show/prest-test/public/test",
			func(t *testing.T, defaults map[string]any, raw string) {
				require.Equal(t, "redacted", defaults["id"])
				require.NotContains(t, raw, "test_id_seq")
				require.NotContains(t, raw, "nextval")
			},
		},
		{
			"/show/prest-test/public/sensor_data: every default stays null",
			"/show/prest-test/public/sensor_data",
			func(t *testing.T, defaults map[string]any, raw string) {
				require.NotEmpty(t, defaults)
				for col, def := range defaults {
					require.Nil(t, def, "column %s", col)
				}
			},
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			// GET the table description.
			// Expected 200 with default_value as the case states.
			// Why: S55, a default must not reveal a relation name.
			var raw json.RawMessage
			helpers.DoAuthRequestJSON(t, base+tc.path, nil, http.MethodGet, "",
				http.StatusOK, "TimescaleShowDefault", &raw)
			var rows []map[string]any
			require.NoError(t, json.Unmarshal(raw, &rows))
			defaults := map[string]any{}
			for _, row := range rows {
				col, _ := row["column_name"].(string)
				defaults[col] = row["default_value"]
			}
			tc.check(t, defaults, string(raw))
		})
	}
}
