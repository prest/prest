package controllers_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// like builds the LIKE-with-trailing-escape filter of the attack: the
// pattern ends in a backslash, so PostgreSQL raises error 22025 only for the
// rows the pattern is evaluated against.
func like(key, prefix string) url.Values {
	return url.Values{key: {"$like." + prefix + "%\\"}}
}

// orAnchor builds an _or filter whose first branch keeps the visible anchor
// table and whose second branch is the LIKE-with-trailing-escape trap on a
// hidden name. A hidden match must not change the answer.
func orAnchor(col, anchor, prefix string) url.Values {
	return url.Values{"_or": {col + "=$eq." + anchor + " OR " + col + "=$like." + prefix + "%\\"}}
}

// assertSameAnswer requires the hit and the miss request to give the same
// status, Content-Type and decoded body, with no driver text. When anchor is
// not empty, both bodies must also list it.
func assertSameAnswer(t *testing.T, base, token, path string, hit, miss url.Values, anchor string) {
	t.Helper()
	h := helpers.GetListing(t, base+path+"?"+hit.Encode(), token)
	m := helpers.GetListing(t, base+path+"?"+miss.Encode(), token)
	require.Equal(t, m.Status, h.Status, "hit body "+string(h.Body)+" miss body "+string(m.Body))
	require.Equal(t, m.ContentType, h.ContentType)
	require.JSONEq(t, string(m.Body), string(h.Body))
	for _, word := range helpers.ListingDriverText {
		require.NotContains(t, string(h.Body), word)
		require.NotContains(t, string(m.Body), word)
	}
	if anchor != "" {
		require.Equal(t, http.StatusOK, m.Status, string(m.Body))
		require.True(t, strings.Contains(string(m.Body), `"`+anchor+`"`), "miss must list "+anchor+": "+string(m.Body))
		require.True(t, strings.Contains(string(h.Body), `"`+anchor+`"`), "hit must list "+anchor+": "+string(h.Body))
	}
}

// TestListingFilterOrAnchorIsNoOracle: an _or filter that keeps the visible
// anchor table in one branch and carries a LIKE trap on a hidden name in the
// other must answer exactly like the same request with a missing name.
// Expected: hit and miss agree on status, Content-Type and body, the anchor
// is still listed where the scenario names one, and no driver text leaks.
// On the pre-fix tree the hit answers [] (the trap error masks the whole
// listing) while the miss lists the anchor.
func TestListingFilterOrAnchorIsNoOracle(t *testing.T) {
	t.Parallel()
	plain := helpers.ServerURL(t)
	auth := helpers.AuthServerURL(t)
	registry := helpers.RegistryRestrictServerURL(t)
	token := helpers.LoginToken(t, auth, "test@postgres.rest", "123456")

	for _, tc := range []struct {
		description string
		base, token string
		path        string
		hit, miss   url.Values
		anchor      string
	}{
		{
			description: "restrict=false /tables, anchor test OR hidden prest_users LIKE trap: same answer as the missing name, both list test",
			base:        plain, path: "/tables",
			hit:    orAnchor("c.relname", "test", "prest_users"),
			miss:   orAnchor("c.relname", "test", "prest_userz"),
			anchor: "test",
		},
		{
			description: "restrict=true /tables (JWT), anchor test OR hidden employee_secre LIKE trap: same answer as the zqzq miss",
			base:        auth, token: token, path: "/tables",
			hit:  orAnchor("c.relname", "test", "employee_secre"),
			miss: orAnchor("c.relname", "test", "zqzq"),
		},
		{
			description: "restrict=true /tables (JWT), anchor test OR hidden prest_user LIKE trap: same answer as the zqzq miss",
			base:        auth, token: token, path: "/tables",
			hit:  orAnchor("c.relname", "test", "prest_user"),
			miss: orAnchor("c.relname", "test", "zqzq"),
		},
		{
			description: "restrict=true /tables (JWT), anchor test OR hidden prest_users_id_se LIKE trap: same answer as the zqzq miss",
			base:        auth, token: token, path: "/tables",
			hit:  orAnchor("c.relname", "test", "prest_users_id_se"),
			miss: orAnchor("c.relname", "test", "zqzq"),
		},
		{
			description: "restrict=false /prest-test/public (tablename form), anchor test OR hidden employee_secre LIKE trap: same answer as the zqzq miss, both list test",
			base:        plain, path: "/prest-test/public",
			hit:    orAnchor("t.tablename", "test", "employee_secre"),
			miss:   orAnchor("t.tablename", "test", "zqzq"),
			anchor: "test",
		},
		{
			description: "registry alias /tables, anchor test3 OR hidden prest_user LIKE trap: same answer as the zqzq miss, both list test3",
			base:        registry, path: "/tables",
			hit:    orAnchor("c.relname", "test3", "prest_user"),
			miss:   orAnchor("c.relname", "test3", "zqzq"),
			anchor: "test3",
		},
		{
			description: "registry alias /main/public (tablename form), anchor test3 OR hidden prest_user LIKE trap: same answer as the zqzq miss",
			base:        registry, path: "/main/public",
			hit:  orAnchor("t.tablename", "test3", "prest_user"),
			miss: orAnchor("t.tablename", "test3", "zqzq"),
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			assertSameAnswer(t, tc.base, tc.token, tc.path, tc.hit, tc.miss, tc.anchor)
		})
	}
}

// TestListingFilterErrorsReadAsMiss: a catalog listing whose SQL fails on a
// hidden table must answer exactly like the same request on a table that
// does not exist (200 "[]"), so the error is no oracle for the hidden name.
// Expected: hit and miss agree on status, body and Content-Type, and carry
// no driver text.
func TestListingFilterErrorsReadAsMiss(t *testing.T) {
	t.Parallel()
	plain := helpers.ServerURL(t)
	auth := helpers.AuthServerURL(t)
	registry := helpers.RegistryRestrictServerURL(t)
	token := helpers.LoginToken(t, auth, "test@postgres.rest", "123456")

	for _, tc := range []helpers.ListingPair{
		{
			Description: "restrict=false /tables on reserved prest_users: hidden name reads as the missing name, 200 []",
			Base:        plain, Path: "/tables",
			Hit: like("relname", "prest_users"), Miss: like("relname", "prest_userz"),
		},
		{
			Description: "restrict=true /tables on write-only test_write_and_delete_access (JWT): reads as missing, 200 []",
			Base:        auth, Token: token, Path: "/tables",
			Hit:  like("relname", "test_write_and_delete_access"),
			Miss: like("relname", "test_write_and_delete_accesz"),
		},
		{
			Description: "restrict=true /schemas on system schema pg_toast (JWT): reads as missing, 200 []",
			Base:        auth, Token: token, Path: "/schemas",
			Hit: like("schema_name", "pg_toas"), Miss: like("schema_name", "pg_toaz"),
		},
		{
			Description: "registry alias /tables on reserved prest_users: reads as missing, 200 []",
			Base:        registry, Path: "/tables",
			Hit: like("relname", "prest_users"), Miss: like("relname", "prest_userz"),
		},
		{
			Description: "registry alias /main/public on reserved prest_users: reads as the missing name, 200 []",
			Base:        registry, Path: "/main/public",
			Hit: like("tablename", "prest_users"), Miss: like("tablename", "prest_userz"),
		},
	} {
		t.Run(tc.Description, func(t *testing.T) {
			t.Parallel()
			helpers.AssertReadsAsMiss(t, tc)
		})
	}

	// Control: a plain equality filter on the visible table test still lists
	// it, so the fix did not turn every listing into an empty answer.
	var rows []map[string]any
	control := helpers.GetListing(t, plain+"/tables?"+url.Values{"relname": {"test"}}.Encode(), "")
	require.Equal(t, http.StatusOK, control.Status, string(control.Body))
	require.NoError(t, json.Unmarshal(control.Body, &rows))
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		name, _ := row["name"].(string)
		names = append(names, name)
	}
	require.Contains(t, names, "test")

	// Control: the LIKE trap on the visible table test answers 200 "[]"
	// because the error now reads as no rows.
	trap := helpers.GetListing(t, plain+"/tables?"+like("relname", "test").Encode(), "")
	require.Equal(t, http.StatusOK, trap.Status, string(trap.Body))
	require.JSONEq(t, "[]", string(trap.Body))
}
