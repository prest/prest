package mysql_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// jsonTrap appends an _or group whose :jsonb key makes MySQL raise error
// 3141 for every row the plain filter keeps. The _or group repeats value so
// both bound values are equal and the trap arms whatever order the adapter
// binds them in.
func jsonTrap(key, value string) url.Values {
	return url.Values{key: {value}, "_or": {key + "->>a:jsonb=" + value}}
}

// assertSameAnswer requires the hit and the miss request to give the same
// status, Content-Type and decoded body, with no driver text. wantStatus is
// the status both must have. A 400 must carry exactly the fixed refusal body
// naming refusedKey (the caller's own key, not driver text); a 200 must carry
// no driver text and, when anchor is not empty, list it.
func assertSameAnswer(t *testing.T, base, path string, hit, miss url.Values, wantStatus int, refusedKey, anchor string) {
	t.Helper()
	h := helpers.GetListing(t, base+path+"?"+hit.Encode(), "")
	m := helpers.GetListing(t, base+path+"?"+miss.Encode(), "")
	require.Equal(t, wantStatus, m.Status, "miss body "+string(m.Body))
	require.Equal(t, m.Status, h.Status, "hit body "+string(h.Body)+" miss body "+string(m.Body))
	require.Equal(t, m.ContentType, h.ContentType)
	require.JSONEq(t, string(m.Body), string(h.Body))
	if wantStatus == http.StatusBadRequest {
		want := `{"error":"unsupported listing filter: ` + refusedKey + `"}`
		require.JSONEq(t, want, string(m.Body))
		require.JSONEq(t, want, string(h.Body))
	} else {
		for _, word := range helpers.ListingDriverText {
			require.NotContains(t, string(h.Body), word)
			require.NotContains(t, string(m.Body), word)
		}
	}
	if anchor != "" {
		require.Contains(t, string(m.Body), `"`+anchor+`"`)
		require.Contains(t, string(h.Body), `"`+anchor+`"`)
	}
}

// twoGroupTrap builds the two-group vector: the first _or group keeps the
// anchor and names target, the second group repeats the anchor beside a
// :jsonb key, which MySQL refuses with error 3141 for every row it reaches.
func twoGroupTrap(col, anchor, target string) url.Values {
	return url.Values{"_or": {
		col + "=$eq." + anchor + " OR " + col + "=$eq." + target,
		col + "=$eq." + anchor + " OR " + col + "->>a:jsonb=x",
	}}
}

// TestMySQLListingOrAnchorIsNoOracle: a two-group _or filter whose second
// group carries a :jsonb key must answer the same whether the first group
// names a hidden table (tags) or a missing one (zqzq).
// Expected: same status, Content-Type and body, no driver text. After the fix
// the :jsonb key is refused before SQL with 400 unsupported listing filter.
// On the pre-fix tree the hit answers [] (error 3141 fires when the tags row
// reaches the JSON group and is masked as empty) while the miss lists the
// anchor, so a visible name differs from a hidden one.
func TestMySQLListingOrAnchorIsNoOracle(t *testing.T) {
	t.Parallel()
	acl := helpers.MySQLListingACLServerURL(t)

	for _, tc := range []struct {
		description string
		path        string
		hit, miss   url.Values
	}{
		{
			description: "ACL /tables, anchor items, hidden tags vs missing zqzq in the first group: same 400 unsupported listing filter",
			path:        "/tables",
			hit:         twoGroupTrap("name", "items", "tags"),
			miss:        twoGroupTrap("name", "items", "zqzq"),
		},
		{
			description: "ACL /shop/shop, anchor items (TABLE_NAME form), hidden tags vs missing zqzq: same 400 unsupported listing filter",
			path:        "/shop/shop",
			hit:         twoGroupTrap("TABLE_NAME", "items", "tags"),
			miss:        twoGroupTrap("TABLE_NAME", "items", "zqzq"),
		},
		{
			description: "ACL /other/other (TABLE_NAME form), anchor tags is the only table of that database and is ACL-denied, so no visible anchor exists: hit tags vs miss zqzq still give the same 400",
			path:        "/other/other",
			hit:         twoGroupTrap("TABLE_NAME", "tags", "tags"),
			miss:        twoGroupTrap("TABLE_NAME", "tags", "zqzq"),
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			key := "name->>a:jsonb"
			if tc.path != "/tables" {
				key = "TABLE_NAME->>a:jsonb"
			}
			assertSameAnswer(t, acl, tc.path, tc.hit, tc.miss, http.StatusBadRequest, key, "")
		})
	}

	// Plain pair: no :jsonb key, so the evaluator runs end to end. Both the
	// hidden-name and the missing-name request still list the anchor items.
	t.Run("ACL /tables, plain _or anchor items OR hidden tags vs zqzq, no trap: same 200 answer listing items", func(t *testing.T) {
		t.Parallel()
		hit := url.Values{"_or": {"name=$eq.items OR name=$eq.tags"}}
		miss := url.Values{"_or": {"name=$eq.items OR name=$eq.zqzq"}}
		assertSameAnswer(t, acl, "/tables", hit, miss, http.StatusOK, "", "items")
	})
}

// TestMySQLListingRefusesColumnOutsideRoute: a filter on a column that the
// /shop/shop listing does not have is refused before SQL.
// Expected: 400 with the fixed body naming the key, no driver text.
func TestMySQLListingRefusesColumnOutsideRoute(t *testing.T) {
	t.Parallel()
	acl := helpers.MySQLListingACLServerURL(t)
	got := helpers.GetListing(t, acl+"/shop/shop?"+url.Values{"TABLE_ROWS": {"$gt.0"}}.Encode(), "")
	require.Equal(t, http.StatusBadRequest, got.Status, string(got.Body))
	require.JSONEq(t, `{"error":"unsupported listing filter: TABLE_ROWS"}`, string(got.Body))
}

// TestMySQLListingFilterErrorsReadAsMiss: the r7 :jsonb vector on a hidden
// table (reserved or ACL-denied) and on a missing table must give the same
// answer, so the filter is no oracle for the name.
// Expected: same 400 unsupported listing filter on both sides.
func TestMySQLListingFilterErrorsReadAsMiss(t *testing.T) {
	t.Parallel()
	plain := helpers.ServerURL(t)
	acl := helpers.MySQLListingACLServerURL(t)

	for _, tc := range []helpers.ListingPair{
		{
			Description: "restrict=false /tables on reserved prest_users: same 400 unsupported listing filter as the missing name",
			Base:        plain, Path: "/tables",
			Hit: jsonTrap("name", "prest_users"), Miss: jsonTrap("name", "no_such_table_xyz"),
		},
		{
			Description: "restrict=false /shop/shop on reserved prest_users: same 400 unsupported listing filter as the missing name",
			Base:        plain, Path: "/shop/shop",
			Hit:  jsonTrap("TABLE_NAME", "prest_users"),
			Miss: jsonTrap("TABLE_NAME", "no_such_table_xyz"),
		},
		{
			Description: "ACL server /tables on denied table tags (database other): same 400 unsupported listing filter as the missing name",
			Base:        acl, Path: "/tables",
			Hit: jsonTrap("name", "tags"), Miss: jsonTrap("name", "no_such_table_xyz"),
		},
		{
			Description: "ACL server /other/other on denied table tags: same 400 unsupported listing filter as the missing name",
			Base:        acl, Path: "/other/other",
			Hit:  jsonTrap("TABLE_NAME", "tags"),
			Miss: jsonTrap("TABLE_NAME", "no_such_table_xyz"),
		},
	} {
		t.Run(tc.Description, func(t *testing.T) {
			t.Parallel()
			key := "name->>a:jsonb"
			if tc.Path != "/tables" {
				key = "TABLE_NAME->>a:jsonb"
			}
			assertSameAnswer(t, tc.Base, tc.Path, tc.Hit, tc.Miss, http.StatusBadRequest, key, "")
		})
	}

	// Control: the ACL server still lists the readable table items, so the
	// fix did not empty every listing.
	var rows []map[string]any
	control := helpers.GetListing(t, acl+"/tables?"+url.Values{"name": {"items"}}.Encode(), "")
	require.Equal(t, http.StatusOK, control.Status, string(control.Body))
	require.NoError(t, json.Unmarshal(control.Body, &rows))
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		name, _ := row["name"].(string)
		names = append(names, name)
	}
	require.Contains(t, names, "items")
}
