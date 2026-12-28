package mysql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Same rule as Postgres, plus what only MySQL reads: XOR, DIV and the backslash
// as an escape inside quotes.
func TestParseScriptTemplate_ValueOutsideQuotes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		description string
		script      string
		value       string
		want        string
	}{
		{"number after a comparison", `SELECT * FROM t WHERE id = {{.v}}`, "42", `SELECT * FROM t WHERE id = 42`},
		{"boolean test after a comparison", `DELETE FROM t WHERE id = {{.v}}`, "0 IS FALSE", ""},
		{"XOR after a comparison", `SELECT * FROM t WHERE o = 'me' AND id = {{.v}}`, "0 XOR 1", ""},
		{"column name after a comparison", `DELETE FROM t WHERE id = {{.v}}`, "id", ""},
		{"sort column with a direction", `SELECT * FROM t ORDER BY {{.v}}`, "name desc", `SELECT * FROM t ORDER BY name desc`},
		{"backslash inside quotes stays data", `SELECT * FROM t WHERE n = '{{.v}}'`, `a\`, `SELECT * FROM t WHERE n = 'a\\'`},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			a := New(testCfg()).(*Adapter)
			sql, _, err := a.ParseScriptTemplate("s", tc.script, map[string]interface{}{"v": tc.value})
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
