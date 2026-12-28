package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A value outside quotes is part of the statement, so it is accepted only where
// it cannot change what the statement does.
func TestParseScriptTemplate_ValueOutsideQuotes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		description string
		script      string
		value       string
		want        string
	}{
		{"number after a comparison", `SELECT * FROM t WHERE id = {{.v}}`, "42", `SELECT * FROM t WHERE id = 42`},
		{"boolean test after a comparison", `SELECT * FROM t WHERE id = {{.v}}`, "0 IS FALSE", ""},
		{"NOTNULL after a comparison", `SELECT * FROM t WHERE id = {{.v}}`, "0 NOTNULL", ""},
		{"column name after a comparison", `DELETE FROM t WHERE id = {{.v}}`, "id", ""},
		{"column arithmetic after a comparison", `DELETE FROM t WHERE id = {{.v}}`, "id-0", ""},
		{"sort column with a direction", `SELECT * FROM t ORDER BY {{.v}}`, "name desc", `SELECT * FROM t ORDER BY name desc`},
		{"table name", `CREATE TABLE {{.v}};`, "abc", `CREATE TABLE abc;`},
		{"any screened value inside quotes", `SELECT * FROM t WHERE n = '{{.v}}'`, "0 IS FALSE", `SELECT * FROM t WHERE n = '0 IS FALSE'`},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			sql, _, err := testAdapter().ParseScriptTemplate("s", tc.script, map[string]interface{}{"v": tc.value})
			if tc.want == "" {
				require.ErrorContains(t, err, "outside quotes")
				require.NotContains(t, err.Error(), " "+tc.value+" ", "the value must not reach the log")
				require.Empty(t, sql)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, sql)
		})
	}
}
