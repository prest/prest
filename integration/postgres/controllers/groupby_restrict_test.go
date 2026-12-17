package controllers_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

const groupByRestrictedPath = "/prest-test/public/groupby_restricted"

// splitQuoteGroupBy builds the GHSA-p3g9-5vc2-f2f9 variant 1: two coalesce()
// fields whose quotes only balance once the comma split is undone, smuggling
// "ssn BETWEEN <lo> AND <hi>" into the SQL as a boolean oracle.
func splitQuoteGroupBy(lo, hi string) string {
	return url.QueryEscape("coalesce('a),coalesce(' IS NOT NULL AND id BETWEEN 1 AND 2 AND ssn BETWEEN '" +
		lo + "' AND '" + hi + "')")
}

// TestGroupByRestricted_SplitQuoteHasNoOracle: variant 1 over the hidden ssn,
// once with a range that matches alice's ssn and once with one that matches no
// row. Expected: 403 for both with identical bodies. _count=* keeps the SQL
// valid, so only the ACL check can produce the 403, and equal bodies mean the
// response does not reveal whether the range matched.
func TestGroupByRestricted_SplitQuoteHasNoOracle(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// Range '123'..'124' matches alice (ssn 123-45-6789). Expected: 403.
	hit := doAuthBody(t, base+groupByRestrictedPath+"?_count=*&_groupby="+splitQuoteGroupBy("123", "124"),
		token, http.StatusForbidden)
	// Range '900'..'901' matches no row. Expected: 403, same body as the hit.
	miss := doAuthBody(t, base+groupByRestrictedPath+"?_count=*&_groupby="+splitQuoteGroupBy("900", "901"),
		token, http.StatusForbidden)

	require.Contains(t, hit, `is not readable on this table`)
	require.Equal(t, hit, miss, "match and no-match must be indistinguishable")
}

// TestGroupByRestricted_ArithmeticHasNoOracle: abs(salary-N) over the hidden
// salary, with an offset that overflowed int4 before 5621bc6 and one that did
// not. Expected: 403 for both with identical bodies naming salary, so neither
// an SQL error nor a result reveals anything.
func TestGroupByRestricted_ArithmeticHasNoOracle(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// Offset 2147483647+100000 overflows int4. Expected: 403, not a 500.
	overflow := doAuthBody(t, base+groupByRestrictedPath+"?_count=*&_groupby=abs(salary-2147483647-100000)",
		token, http.StatusForbidden)
	// Offset 2147483647+1 does not overflow. Expected: 403, same body.
	noOverflow := doAuthBody(t, base+groupByRestrictedPath+"?_count=*&_groupby=abs(salary-2147483647-1)",
		token, http.StatusForbidden)

	require.Contains(t, overflow, `column \"salary\" is not readable on this table`)
	require.Equal(t, overflow, noOverflow, "overflow and no-overflow must be indistinguishable")
}

// TestGroupByRestricted_UppercaseHiddenColumnRejected: the function name in
// capitals must not dodge the column check. Expected: 403 naming salary.
func TestGroupByRestricted_UppercaseHiddenColumnRejected(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// ABS(salary-1) over the hidden salary. Expected: 403 naming salary.
	body := doAuthBody(t, base+groupByRestrictedPath+"?_count=*&_groupby=ABS(salary-1)",
		token, http.StatusForbidden)
	require.Contains(t, body, `column \"salary\" is not readable on this table`)
}

// TestGroupByRestricted_PermittedFunctionsStillWork: functions over readable
// columns keep working on the restricted table. Expected: 200.
func TestGroupByRestricted_PermittedFunctionsStillWork(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	for _, tc := range []struct{ description, groupBy string }{
		{"abs over the readable id with arithmetic", "abs(id-1)"},
		{"lower over the readable name", "lower(name)"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			doAuthBody(t, base+groupByRestrictedPath+"?_count=*&_groupby="+tc.groupBy, token, http.StatusOK)
		})
	}
}
