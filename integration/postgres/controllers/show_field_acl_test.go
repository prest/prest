package controllers_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// TestShowTable_EnforcesFieldACL guards GHSA-qf67-3jm6-mqvv: /show used to
// return the name, type and default of every column of a table the caller may
// read, although CRUD select and MCP describe_table apply the field ACL.
func TestShowTable_EnforcesFieldACL(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	testCases := []struct {
		description string
		path        string
		columns     []string
	}{
		{
			"a table granted only id describes id and hides name",
			"/show/prest-test/public/test_list_only_id",
			[]string{"id"},
		},
		{
			"_select naming the hidden column does not bring it back",
			"/show/prest-test/public/test_list_only_id?_select=name",
			[]string{"id"},
		},
		{
			"a _join to a wider table does not widen the column list",
			"/show/prest-test/public/test_list_only_id?_join=inner:test:test.id:$eq:test_list_only_id.id",
			[]string{"id"},
		},
		{
			"a table granted id and name describes both",
			"/show/prest-test/public/test_readonly_access",
			[]string{"id", "name"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			var rows []map[string]any
			helpers.DoAuthRequestJSON(
				t, base+tc.path,
				nil, http.MethodGet, token, http.StatusOK,
				"ShowTableFieldACL", &rows)

			columns := make([]string, 0, len(rows))
			for _, row := range rows {
				name, _ := row["column_name"].(string)
				columns = append(columns, name)
			}
			require.ElementsMatch(t, tc.columns, columns)
		})
	}
}
