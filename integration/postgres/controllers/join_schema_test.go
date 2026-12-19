package controllers_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

// GHSA-69h6-wm35-gwfh: the ACL reads a bare _join target as a table of the
// routed schema, so the SQL must read that same table. testdata/schema.sql has
// join_orders and join_customers both in public, where join_customers holds
// ssn, and as views without ssn in join_api and "join-api". testdata/prest.toml
// grants the join_api views only.

const joinCustomersOn = ":join_customers.id:$eq:join_orders.customer_id"

// TestJoinBareTarget_ReadsTheRoutedSchema sends the advisory's request. It must
// answer with the view's columns, on the restricted server and the open one.
func TestJoinBareTarget_ReadsTheRoutedSchema(t *testing.T) {
	t.Parallel()
	auth := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, auth, "test@postgres.rest", "123456")
	open := helpers.ServerURL(t)

	for _, tc := range []struct {
		description string
		path        string
		restricted  bool
	}{
		{"restricted, bare target: the view's columns, no ssn", "/prest-test/join_api/join_orders?_join=inner:join_customers" + joinCustomersOn, true},
		{"restricted, qualified target: same answer", "/prest-test/join_api/join_orders?_join=inner:join_api.join_customers" + joinCustomersOn, true},
		{"unrestricted, bare target: same table as with the ACL", "/prest-test/join_api/join_orders?_join=inner:join_customers" + joinCustomersOn, false},
		{"unrestricted, routed schema with a hyphen: its own view", "/prest-test/join-api/join_orders?_join=inner:join_customers" + joinCustomersOn, false},
	} {
		t.Run(tc.description, func(t *testing.T) {
			var rows []joinRow
			if tc.restricted {
				helpers.DoAuthRequestJSON(t, auth+tc.path, nil, http.MethodGet, token, http.StatusOK, tc.description, &rows)
			} else {
				testutils.DoRequestJSON(t, open+tc.path, nil, http.MethodGet, http.StatusOK, tc.description, &rows)
			}
			require.Len(t, rows, 1)
			require.Equal(t, "carol", rows[0]["name"])
			require.Equal(t, "book", rows[0]["item"])
			require.NotContains(t, rows[0], "ssn", "public.join_customers was read through search_path")
		})
	}
}

// TestJoinBareTarget_HiddenTableIsUnreachable covers the other ways to reach
// the public tables from join_api. None may answer 200.
func TestJoinBareTarget_HiddenTableIsUnreachable(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	for _, tc := range []struct {
		description string
		path        string
		status      int
		body        string
	}{
		// The view has no ssn, so Postgres rejects the column: 400.
		{"_select of the hidden column", "/prest-test/join_api/join_orders?_select=join_orders.id,join_customers.ssn&_join=inner:join_customers" + joinCustomersOn,
			http.StatusBadRequest, "ssn does not exist"},
		// Naming public is refused by the ACL before any SQL runs: 403.
		{"the public table by its qualified name", "/prest-test/join_api/join_orders?_join=inner:public.join_customers" + joinCustomersOn,
			http.StatusForbidden, "is not readable"},
		// Granted in join_api but existing only in public: Postgres looks in
		// join_api and finds nothing. 400, as for any missing joined table.
		{"a table that exists only in public", "/prest-test/join_api/join_orders?_join=inner:join_public_only:join_public_only.id:$eq:join_orders.id",
			http.StatusBadRequest, `join_api.join_public_only\" does not exist`},
	} {
		t.Run(tc.description, func(t *testing.T) {
			helpers.DoAuthRequest(t, base+tc.path, nil, http.MethodGet, token, tc.status, tc.description, tc.body)
		})
	}
}

// TestJoinDottedTarget_IsRefused: Postgres would take a target with three parts
// as one bare name and find public."join_api.dotted.note" through search_path.
// Expected: 400 before any SQL runs, even without an ACL.
func TestJoinDottedTarget_IsRefused(t *testing.T) {
	t.Parallel()
	testutils.DoRequest(t,
		helpers.ServerURL(t)+"/prest-test/join_api/join_orders?_join=inner:join_api.dotted.note:join_orders.id:$eq:join_orders.id",
		nil, http.MethodGet, http.StatusBadRequest, "three-part join target", "invalid join target")
}
