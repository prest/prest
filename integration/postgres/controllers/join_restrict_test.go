package controllers_test

import (
	"io"
	"net/http"
	"net/url"
	"sort"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

// joinRow is a decoded response row of the department/employee join. Every
// assertion below is about which keys the row carries, so the response is
// decoded into a map rather than substring-matched.
type joinRow map[string]interface{}

// departmentEmployeeJoin joins department to the employee it belongs to.
// employee is readable in testdata/prest.toml, so its columns must reach the
// response even with access.restrict = true.
const departmentEmployeeJoin = "/prest-test/public/department" +
	"?_join=inner:employee:department.emp_id:$eq:employee.id" +
	"&_order=d_id"

// departmentSecretJoin joins department to employee_secret, which
// testdata/prest.toml grants "write" only. The join is legal SQL, but no
// column of employee_secret may appear in the response.
const departmentSecretJoin = "/prest-test/public/employee_secret" +
	"?_join=inner:department:employee_secret.emp_id:$eq:department.emp_id"

func keysOf(t *testing.T, rows []joinRow) map[string]bool {
	t.Helper()
	require.NotEmpty(t, rows, "join returned no row; the fixtures in testdata/schema.sql should yield two")
	keys := map[string]bool{}
	for _, row := range rows {
		for k := range row {
			keys[k] = true
		}
	}
	return keys
}

// TestJoinRestricted_ReturnsJoinedTableColumns is issue #364: with
// access.restrict = true the select list was built from the queried table's
// permitted fields only, so the joined table contributed no column even though
// the config granted read access to it. The auth server runs
// testdata/prest.toml unmodified, i.e. with restrict = true.
func TestJoinRestricted_ReturnsJoinedTableColumns(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// GET department joined to employee. Expected: the department columns the
	// ACL permits (d_id, dept, emp_id) *and* employee's (id, name).
	var rows []joinRow
	helpers.DoAuthRequestJSON(
		t, base+departmentEmployeeJoin,
		nil, http.MethodGet, token, http.StatusOK, "JoinRestricted", &rows)

	keys := keysOf(t, rows)
	for _, col := range []string{"d_id", "dept", "emp_id", "id", "name"} {
		require.True(t, keys[col], "column %q missing from restricted join response: %v", col, rows)
	}

	// The join must still return the joined rows themselves, not just the shape.
	require.Equal(t, "Computer", rows[0]["dept"])
	require.Equal(t, "gopher", rows[0]["name"])
}

// TestJoinUnrestricted_ReturnsJoinedTableColumns is the contrast the fix aims
// at: the same join on the server that runs with restrict = false. Restricted
// and unrestricted responses must agree on which joined columns come back.
func TestJoinUnrestricted_ReturnsJoinedTableColumns(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	var rows []joinRow
	testutils.DoRequestJSON(
		t, base+departmentEmployeeJoin,
		nil, http.MethodGet, http.StatusOK, "JoinUnrestricted", &rows)

	keys := keysOf(t, rows)
	for _, col := range []string{"d_id", "dept", "emp_id", "id", "name"} {
		require.True(t, keys[col], "column %q missing from unrestricted join response: %v", col, rows)
	}
}

// TestJoinRestricted_DoesNotLeakUnreadableJoinedTable guards the other half of
// the fix: pulling a table into the query with _join must not hand out columns
// the ACL never granted read access to. test_jsonb_bug is readable in
// testdata/prest.toml except for data, so data must never appear. A table
// without read permission cannot be joined at all, see
// TestJoinRestricted_UnreadableTableRejected.
func TestJoinRestricted_DoesNotLeakUnreadableJoinedColumn(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	var testCases = []struct {
		description string
		url         string
		status      int
		wantKeys    []string
		denyKeys    []string
	}{
		{
			// department joined to test_jsonb_bug: every permitted column
			// of both comes back, the hidden one does not.
			"a joined table contributes no unreadable column",
			hiddenColumnJoin + "&_order=d_id",
			http.StatusOK,
			[]string{"d_id", "dept", "emp_id", "id", "name"},
			[]string{"data"},
		},
		{
			// Asking for the unreadable column explicitly must not promote it:
			// dept survives, test_jsonb_bug.data is dropped.
			"_select of an unreadable joined column is dropped, the permitted one survives",
			hiddenColumnJoin + "&_select=dept,test_jsonb_bug.data&_order=d_id",
			http.StatusOK,
			[]string{"dept"},
			[]string{"data"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			var rows []joinRow
			helpers.DoAuthRequestJSON(
				t, base+tc.url,
				nil, http.MethodGet, token, tc.status, "JoinRestrictedLeak", &rows)

			keys := keysOf(t, rows)
			for _, col := range tc.wantKeys {
				require.True(t, keys[col], "column %q missing from response: %v", col, rows)
			}
			for _, col := range tc.denyKeys {
				require.False(t, keys[col], "unreadable column %q leaked into response: %v", col, rows)
			}
		})
	}
}

// TestJoinRestricted_SelectOnlyUnreadableColumnIsRejected: when _select names
// nothing the caller may read, the request has no permitted field left and
// must fail rather than fall back to a broader select list.
func TestJoinRestricted_SelectOnlyUnreadableColumnIsRejected(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// _select asks for employee_secret.ssn alone, which the ACL forbids.
	// Expected: 400 with the "no permission" message, and no row at all.
	helpers.DoAuthRequest(
		t, base+"/prest-test/public/department"+
			"?_join=inner:employee_secret:department.emp_id:$eq:employee_secret.emp_id"+
			"&_select=employee_secret.ssn",
		nil, http.MethodGet, token, http.StatusBadRequest, "JoinRestrictedSelect",
		"you don't have permission for this action")
}

// TestJoinRestricted_SelectQualifiedColumns pins the select syntax the fix
// introduces: a join qualifies columns with their table, so a caller can name
// either side explicitly and gets exactly those columns back.
func TestJoinRestricted_SelectQualifiedColumns(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// _select=dept,employee.name: one bare column of the queried table and one
	// qualified column of the joined table. Expected: those two keys only.
	var rows []joinRow
	helpers.DoAuthRequestJSON(
		t, base+"/prest-test/public/department"+
			"?_join=inner:employee:department.emp_id:$eq:employee.id"+
			"&_select=dept,employee.name&_order=d_id",
		nil, http.MethodGet, token, http.StatusOK, "JoinRestrictedSelect", &rows)

	require.Equal(t, []string{"dept", "name"}, sortedKeys(keysOf(t, rows)))
	require.Equal(t, "Computer", rows[0]["dept"])
	require.Equal(t, "gopher", rows[0]["name"])
}

// TestJoinRestricted_RepeatedJoin covers a request that repeats _join: every
// clause has to reach both the FROM clause and the permitted-column list, so
// every joined table contributes its columns.
func TestJoinRestricted_RepeatedJoin(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// department joined to employee and employee_badge (both readable).
	// Expected: the columns of all three. badge only appears if the *second*
	// clause reached both the FROM clause and the permitted-column list.
	var rows []joinRow
	helpers.DoAuthRequestJSON(
		t, base+"/prest-test/public/department"+
			"?_join=inner:employee:department.emp_id:$eq:employee.id"+
			"&_join=inner:employee_badge:department.emp_id:$eq:employee_badge.emp_id"+
			"&_order=d_id",
		nil, http.MethodGet, token, http.StatusOK, "JoinRestrictedRepeated", &rows)

	require.Equal(t, []string{"badge", "d_id", "dept", "emp_id", "id", "name"}, sortedKeys(keysOf(t, rows)))
	require.Equal(t, "Computer", rows[0]["dept"])
	require.Equal(t, "gopher", rows[0]["name"])
	require.Equal(t, "badge-001", rows[0]["badge"])
}

// TestJoinUnrestricted_RepeatedJoin is the same request on the server that runs
// with restrict = false: the second _join must reach the FROM clause there too,
// which is what makes employee_secret's columns show up.
func TestJoinUnrestricted_RepeatedJoin(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	var rows []joinRow
	testutils.DoRequestJSON(
		t, base+"/prest-test/public/department"+
			"?_join=inner:employee:department.emp_id:$eq:employee.id"+
			"&_join=inner:employee_secret:department.emp_id:$eq:employee_secret.emp_id"+
			"&_order=d_id",
		nil, http.MethodGet, http.StatusOK, "JoinUnrestrictedRepeated", &rows)

	keys := keysOf(t, rows)
	for _, col := range []string{"d_id", "dept", "id", "name", "ssn"} {
		require.True(t, keys[col], "column %q missing from unrestricted repeated join: %v", col, rows)
	}
}

// TestJoin_DuplicateTableIsRejected: a _join carries no alias, so joining the
// same table twice builds a statement Postgres refuses. Before this was caught
// up front the request reached the database and answered with the driver's own
// error ("pq: table name \"employee\" specified more than once (42712)");
// it now fails on the join clause itself, on both servers.
func TestJoin_DuplicateTableIsRejected(t *testing.T) {
	t.Parallel()
	duplicateJoin := "/prest-test/public/department" +
		"?_join=inner:employee:department.emp_id:$eq:employee.id" +
		"&_join=left:employee:department.d_id:$eq:employee.id"

	// restrict = true: rejected while the permitted columns are resolved.
	authBase := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, authBase, "test@postgres.rest", "123456")
	helpers.DoAuthRequest(
		t, authBase+duplicateJoin,
		nil, http.MethodGet, token, http.StatusBadRequest, "JoinDuplicate",
		"invalid join clause")

	// restrict = false: rejected while the join clause is built.
	testutils.DoRequest(
		t, helpers.ServerURL(t)+duplicateJoin,
		nil, http.MethodGet, http.StatusBadRequest, "JoinDuplicate",
		"invalid join clause")
}

// TestJoin_DuplicateTableAcrossSchemasIsRejected: the statement exposes a
// joined table under its bare name, so naming a schema does not make a second
// join of the same table distinct.
func TestJoin_DuplicateTableAcrossSchemasIsRejected(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	testutils.DoRequest(
		t, base+"/prest-test/public/department"+
			"?_join=inner:employee:department.emp_id:$eq:employee.id"+
			"&_join=left:public.employee:department.d_id:$eq:employee.id",
		nil, http.MethodGet, http.StatusBadRequest, "JoinDuplicateSchema",
		"invalid join clause")
}

// TestJoinRestricted_SelectCannotWidenPermittedColumns is the negative side of
// the qualified-select syntax: none of the ways a caller might spell a column
// may reach past what the ACL granted. Dropping the qualifier must not make an
// unreadable column look like one of the queried table's, and "<table>.*" must
// not expand a table the config pins to an explicit field list.
func TestJoinRestricted_SelectCannotWidenPermittedColumns(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	const employeeJoin = "?_join=inner:employee:department.emp_id:$eq:employee.id"
	const secretJoin = "?_join=inner:employee_secret:department.emp_id:$eq:department.emp_id"

	var testCases = []struct {
		description string
		url         string
	}{
		{
			// employee is readable but pinned to fields = ["id", "name"], so
			// asking for all of it must not expand to the whole table.
			"table.* does not expand a table the ACL pins to a field list",
			"/prest-test/public/department" + employeeJoin + "&_select=employee.*",
		},
		{
			// employee_secret has no read permission at all.
			"table.* does not expand a table without read permission",
			"/prest-test/public/department" + secretJoin + "&_select=employee_secret.*",
		},
		{
			// The queried table is pinned to a field list of its own.
			"table.* does not expand the queried table past its field list",
			"/prest-test/public/department" + employeeJoin + "&_select=department.*",
		},
		{
			// The same column named without its table qualifier: a bare name
			// resolves against the queried table, so it must not reach a
			// joined table the caller may not read.
			"an unqualified column of a table without read permission is not selectable",
			"/prest-test/public/department" + secretJoin + "&_select=ssn",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			// Nothing the caller may read survives, so the request must fail
			// rather than fall back to a wider select list.
			helpers.DoAuthRequest(
				t, base+tc.url,
				nil, http.MethodGet, token, http.StatusBadRequest, "JoinSelectWiden",
				"you don't have permission for this action")
		})
	}

	// The same attempts alongside a column the caller *may* read: the permitted
	// column comes back on its own and the widening attempt is simply dropped,
	// so a caller cannot smuggle one in behind a legitimate one.
	for _, attempt := range []string{"employee.*", "department.*", "ssn"} {
		t.Run("dropped alongside a permitted column: "+attempt, func(t *testing.T) {
			var rows []joinRow
			helpers.DoAuthRequestJSON(
				t, base+"/prest-test/public/department"+employeeJoin+
					"&_select=dept,"+attempt+"&_order=d_id",
				nil, http.MethodGet, token, http.StatusOK, "JoinSelectWiden", &rows)

			require.Equal(t, []string{"dept"}, sortedKeys(keysOf(t, rows)))
		})
	}
}

// TestJoinRestricted_SchemaQualifiedColumn is GHSA-vcmj-hc24-8wfw: a column
// written schema.table.column skipped the joined table's rule whenever the
// queried table allows "*". test5 allows "*"; employee_secret is write-only.
func TestJoinRestricted_SchemaQualifiedColumn(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// The ON clause names only readable columns: naming one of employee_secret's
	// is refused on its own and would hide what is tested here.
	const secretJoin = "/prest-test/public/test5?_join=inner:employee_secret:test5.id:$eq:test5.id"

	// Selecting only the hidden table's columns leaves nothing to read.
	// Expected: 400 with the "no permission" message.
	for _, sel := range []string{
		"public.employee_secret.ssn",
		"public.employee_secret.*",
		"max:public.employee_secret.ssn",
	} {
		t.Run("_select="+sel+" is refused", func(t *testing.T) {
			helpers.DoAuthRequest(
				t, base+secretJoin+"&_select="+sel,
				nil, http.MethodGet, token, http.StatusBadRequest, "JoinSchemaQualified",
				"you don't have permission for this action")
		})
	}

	// Outside _select the same name would be a value oracle. Expected: 403.
	for _, ref := range []string{
		"&public.employee_secret.ssn=$eq.ssn-top-secret-1",
		"&_order=public.employee_secret.ssn",
		"&_groupby=name,public.employee_secret.ssn",
		"&_count=public.employee_secret.ssn",
	} {
		t.Run(ref+" is refused", func(t *testing.T) {
			helpers.DoAuthRequest(
				t, base+secretJoin+"&_select=name"+ref,
				nil, http.MethodGet, token, http.StatusForbidden, "JoinSchemaQualifiedRef",
				"is not readable on this table")
		})
	}

	// department allows dept and employee allows name, so the schema-qualified
	// spelling returns both. employee.salary is not allowed and is dropped.
	t.Run("permitted schema-qualified columns are returned", func(t *testing.T) {
		var rows []joinRow
		helpers.DoAuthRequestJSON(
			t, base+"/prest-test/public/department?_join=inner:employee:department.emp_id:$eq:employee.id"+
				"&_select=public.department.dept,public.employee.name,public.employee.salary",
			nil, http.MethodGet, token, http.StatusOK, "JoinSchemaQualifiedAllowed", &rows)
		require.Equal(t, []string{"dept", "name"}, sortedKeys(keysOf(t, rows)))
	})
}

// TestJoin_MalformedClauseIsRejected covers the _join parser's negative paths
// end to end. Every one of these is rejected before a statement is built, so
// none of them can reach the database.
func TestJoin_MalformedClauseIsRejected(t *testing.T) {
	t.Parallel()
	// wantErr pins *why* each clause is rejected, so a case cannot keep passing
	// on an unrelated 400 if the parser changes underneath it.
	var testCases = []struct {
		description string
		join        string
		wantErr     string
	}{
		{"too few arguments", "inner:employee",
			"invalid number of arguments in join statement"},
		{"too many arguments", "inner:employee:department.emp_id:$eq:employee.id:extra",
			"invalid number of arguments in join statement"},
		{"join type outside the whitelist", "weird:employee:department.emp_id:$eq:employee.id",
			"invalid join clause"},
		{"join target is not a valid identifier", "inner:0bad:department.emp_id:$eq:employee.id",
			"invalid identifier"},
		{"comparison operator outside the whitelist", "inner:employee:department.emp_id:$bad:employee.id",
			"invalid operator"},
		{"left operand is not table.column", "inner:employee:emp_id:$eq:employee.id",
			"invalid join clause"},
		{"right operand is not table.column", "inner:employee:department.emp_id:$eq:id",
			"invalid join clause"},
		// Read-only injection attempts through the identifier slots. Asserting
		// on "invalid identifier" is the point: the payload has to be rejected
		// by identifier validation, not by the database choking on it later.
		{"injection through the join target",
			`inner:employee" UNION SELECT current_user--:department.emp_id:$eq:employee.id`,
			"invalid identifier"},
		{"injection through the ON operand",
			`inner:employee:department.emp_id:$eq:employee.id" UNION SELECT current_user--`,
			"invalid identifier"},
	}

	unrestricted := helpers.ServerURL(t)
	authBase := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, authBase, "test@postgres.rest", "123456")

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			query := "?_join=" + url.QueryEscape(tc.join)

			// restrict = false: rejected while the join clause is built.
			testutils.DoRequest(
				t, unrestricted+"/prest-test/public/department"+query,
				nil, http.MethodGet, http.StatusBadRequest, "JoinMalformed", tc.wantErr)

			// restrict = true: the same clause must not become permitted just
			// because column resolution runs first.
			helpers.DoAuthRequest(
				t, authBase+"/prest-test/public/department"+query,
				nil, http.MethodGet, token, http.StatusBadRequest, "JoinMalformed", tc.wantErr)
		})
	}
}

// TestJoin_QualifiedAsteriskSelectRejectsInvalidIdentifier covers the select
// syntax the join support added: "<table>.*" is quoted as an identifier, so a
// prefix that is not one has to be rejected rather than interpolated. These run
// on the unrestricted server, where _select reaches the SQL builder verbatim.
func TestJoin_QualifiedAsteriskSelectRejectsInvalidIdentifier(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	const employeeJoin = "?_join=inner:employee:department.emp_id:$eq:employee.id"

	// Positive control first: the legitimate spelling works, so the rejections
	// below are about the prefix and not about "<table>.*" being unsupported.
	var rows []joinRow
	testutils.DoRequestJSON(
		t, base+"/prest-test/public/department"+employeeJoin+"&_select=employee.*&_order=d_id",
		nil, http.MethodGet, http.StatusOK, "JoinAsteriskSelect", &rows)
	require.Equal(t, []string{"id", "name"}, sortedKeys(keysOf(t, rows)))

	for _, selectField := range []string{
		"0bad.*",                   // prefix is not a valid identifier
		`employee".*`,              // quote escape attempt in the prefix
		"(SELECT current_user).*",  // subquery in the prefix
		"employee.* , pg_sleep(3)", // second field rides in behind the first
	} {
		t.Run(selectField, func(t *testing.T) {
			// Each of these must fail identifier validation, not reach the
			// database and fail there.
			testutils.DoRequest(
				t, base+"/prest-test/public/department"+employeeJoin+
					"&_select="+url.QueryEscape(selectField),
				nil, http.MethodGet, http.StatusBadRequest, "JoinAsteriskSelect",
				"invalid identifier")
		})
	}
}

// TestJoin_QualifiedAsteriskSelectCannotReachAnUnjoinedTable covers the other
// half of "<table>.*": a prefix can be a perfectly valid identifier and still
// name a table the query never joined. "pg_catalog.pg_authid" is exactly that,
// and the two servers refuse it at different points -- worth pinning both,
// because only one of them is pREST's own doing.
func TestJoin_QualifiedAsteriskSelectCannotReachAnUnjoinedTable(t *testing.T) {
	t.Parallel()
	const employeeJoin = "?_join=inner:employee:department.emp_id:$eq:employee.id"
	const catalogSelect = "&_select=" + "pg_catalog.pg_authid.*"

	// restrict = false: _select reaches SQL verbatim, so the prefix is quoted
	// and Postgres rejects the statement for naming a table not in its FROM
	// clause. No row of pg_authid comes back either way.
	testutils.DoRequest(
		t, helpers.ServerURL(t)+"/prest-test/public/department"+employeeJoin+catalogSelect,
		nil, http.MethodGet, http.StatusBadRequest, "JoinAsteriskUnjoined",
		"missing FROM-clause entry")

	// restrict = true: it never gets that far. The prefix matches neither the
	// queried table nor a joined one, so the ACL drops it and nothing is left
	// to select.
	authBase := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, authBase, "test@postgres.rest", "123456")
	helpers.DoAuthRequest(
		t, authBase+"/prest-test/public/department"+employeeJoin+catalogSelect,
		nil, http.MethodGet, token, http.StatusBadRequest, "JoinAsteriskUnjoined",
		"you don't have permission for this action")
}

// TestJoin_RequiresAuth is the baseline for every restricted case above: the
// join query string must not get a request past authentication.
func TestJoin_RequiresAuth(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)

	helpers.DoAuthRequest(
		t, base+departmentEmployeeJoin,
		nil, http.MethodGet, "", http.StatusUnauthorized, "JoinRequiresAuth")
}

// TestJoin_SelfJoinIsRejected: the statement already names the queried table,
// so a clause joining it to itself names the same relation twice. Before this
// was caught up front the request reached the database and answered with the
// driver's own error; it now fails on the join clause, on both servers.
func TestJoin_SelfJoinIsRejected(t *testing.T) {
	t.Parallel()
	selfJoin := "/prest-test/public/department" +
		"?_join=inner:department:department.emp_id:$eq:department.d_id"

	// restrict = false: rejected while the join clause is built.
	testutils.DoRequest(
		t, helpers.ServerURL(t)+selfJoin,
		nil, http.MethodGet, http.StatusBadRequest, "JoinSelf",
		"invalid join clause")

	// restrict = true: rejected while the permitted columns are resolved.
	authBase := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, authBase, "test@postgres.rest", "123456")
	helpers.DoAuthRequest(
		t, authBase+selfJoin,
		nil, http.MethodGet, token, http.StatusBadRequest, "JoinSelf",
		"invalid join clause")

	// Naming the schema does not make it a different relation.
	testutils.DoRequest(
		t, helpers.ServerURL(t)+"/prest-test/public/department"+
			"?_join=inner:public.department:department.emp_id:$eq:department.d_id",
		nil, http.MethodGet, http.StatusBadRequest, "JoinSelf",
		"invalid join clause")

	// The collision does not have to be the first clause: a legitimate join
	// ahead of it must not carry the request through.
	testutils.DoRequest(
		t, helpers.ServerURL(t)+"/prest-test/public/department"+
			"?_join=inner:employee:department.emp_id:$eq:employee.id"+
			"&_join=left:department:department.d_id:$eq:department.emp_id",
		nil, http.MethodGet, http.StatusBadRequest, "JoinSelf",
		"invalid join clause")

	// _select names only columns the caller may read, so the request would
	// otherwise be well formed: the join is what refuses it.
	helpers.DoAuthRequest(
		t, authBase+"/prest-test/public/department"+
			"?_join=inner:department:department.emp_id:$eq:department.d_id"+
			"&_select=dept",
		nil, http.MethodGet, token, http.StatusBadRequest, "JoinSelf",
		"invalid join clause")
}

// TestJoin_CollisionIsRefusedBeforeTheDatabase is the point of catching these
// up front rather than letting Postgres do it: the caller gets pREST's own
// error, and no driver internals. If a collision ever slips through to the
// database again, the body carries "pq: ... specified more than once (42712)"
// and these assertions fail.
func TestJoin_CollisionIsRefusedBeforeTheDatabase(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	var testCases = []struct {
		description string
		url         string
	}{
		{
			"the queried table joined to itself",
			"/prest-test/public/department" +
				"?_join=inner:department:department.emp_id:$eq:department.d_id",
		},
		{
			"one table joined twice",
			"/prest-test/public/department" +
				"?_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=left:employee:department.d_id:$eq:employee.id",
		},
		{
			"a third clause colliding with the first",
			"/prest-test/public/department" +
				"?_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=left:employee_badge:department.emp_id:$eq:employee_badge.emp_id" +
				"&_join=inner:employee:department.d_id:$eq:employee.id",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			body := doRequestBody(t, base+tc.url)

			require.Contains(t, body, "invalid join clause",
				"expected pREST's own join error")
			require.NotContains(t, body, "pq:",
				"driver error reached the client: %s", body)
			require.NotContains(t, body, "42712",
				"driver SQLSTATE reached the client: %s", body)
		})
	}
}

// doRequestBody performs a GET and returns the raw body, for assertions about
// what a response must *not* contain -- which the shared helpers, being
// substring-contains only, cannot express.
func doRequestBody(t *testing.T, url string) string {
	t.Helper()

	resp, err := http.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, "body: %s", body)
	return string(body)
}

// TestJoinRestricted_QueriedTableIsUnreadable: reversing the join does not
// widen anything. employee_secret has no read permission, so querying it
// directly is rejected by the access control middleware, join or not.
func TestJoinRestricted_QueriedTableIsUnreadable(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	helpers.DoAuthRequest(
		t, base+departmentSecretJoin,
		nil, http.MethodGet, token, http.StatusUnauthorized, "JoinRestrictedReverse")
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// GHSA-48r9-g6f9-x3gm: _count rebuilt the projection from the raw _select, and
// filters, _or, _groupby/HAVING, _order and _count named columns without the
// field ACL. These run against testdata/prest.toml (restrict = true).

// secretJoin joins department to employee_secret, which is never readable in
// testdata/prest.toml. Its ON clause names readable columns only. The join is
// refused on its own, after the columns, with another message: the tests below
// match the message, so they still pin the column under test.
const secretJoin = "/prest-test/public/department" +
	"?_join=inner:employee_secret:department.emp_id:$eq:department.emp_id"

// hiddenColumnJoin joins department to test_jsonb_bug, which is readable in
// testdata/prest.toml except for its data column.
const hiddenColumnJoin = "/prest-test/public/department" +
	"?_join=inner:test_jsonb_bug:department.d_id:$eq:test_jsonb_bug.id"

// doAuthBody sends an authenticated GET, asserts its status and returns the
// body, for checks on what the response must not contain.
func doAuthBody(t *testing.T, url, token string, wantStatus int) string {
	t.Helper()

	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, wantStatus, resp.StatusCode, "body: %s", body)
	return string(body)
}

// TestJoinRestricted_CountCannotReadUnreadableColumn is the advisory's EXP-1:
// _count plus _groupby on a joined, unreadable column returned the SSNs.
// Expected: 403, and no SSN in the body.
func TestJoinRestricted_CountCannotReadUnreadableColumn(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	body := doAuthBody(t, base+secretJoin+
		"&_select=dept,employee_secret.ssn&_count=*&_groupby=dept,employee_secret.ssn",
		token, http.StatusForbidden)
	require.Contains(t, body, "is not readable on this table")
	require.NotContains(t, body, "ssn-top-secret")
}

// TestJoinRestricted_CountDropsUnreadableSelect: an unreadable column named
// only in _select is dropped from the count projection, exactly as it is
// dropped from a plain select. Expected: 200 with count and dept only.
func TestJoinRestricted_CountDropsUnreadableSelect(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	var rows []joinRow
	helpers.DoAuthRequestJSON(t, base+hiddenColumnJoin+"&_select=dept,test_jsonb_bug.data&_count=*&_groupby=dept",
		nil, http.MethodGet, token, http.StatusOK, "CountDropsUnreadableSelect", &rows)
	keys := keysOf(t, rows)
	require.False(t, keys["data"], "unreadable column leaked: %v", rows)
	require.Equal(t, []string{"count", "dept"}, sortedKeys(keys))
}

// TestJoinRestricted_CountWithPermittedColumnsWorks is the reporter's control:
// counting by a readable column still works. Expected: 200, one row per dept.
func TestJoinRestricted_CountWithPermittedColumnsWorks(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	var rows []joinRow
	helpers.DoAuthRequestJSON(t, base+"/prest-test/public/department?_select=dept&_count=*&_groupby=dept",
		nil, http.MethodGet, token, http.StatusOK, "CountPermitted", &rows)
	require.Len(t, rows, 2)
}

// TestJoinRestricted_ReferenceOraclesRejected: every position that names a
// column (filter, _or, _order, _count, HAVING, a _groupby function, a bare
// name) must be readable, or it becomes a value oracle. Expected: 403 each.
func TestJoinRestricted_ReferenceOraclesRejected(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	var testCases = []struct {
		description string
		suffix      string
	}{
		{"a filter on an unreadable joined column is rejected",
			"&employee_secret.ssn=$like.ssn%25"},
		{"an _or group on an unreadable joined column is rejected",
			"&_or=employee_secret.ssn=$eq.x%20OR%20dept=$eq.Maths"},
		{"ordering by an unreadable joined column is rejected",
			"&_order=employee_secret.ssn"},
		{"counting an unreadable joined column is rejected",
			"&_count=employee_secret.ssn"},
		{"a HAVING aggregate over an unreadable joined column is rejected",
			"&_select=dept&_groupby=dept->>having:count:employee_secret.ssn:$gt:0"},
		{"a _groupby function over an unreadable joined column is rejected",
			"&_select=dept&_groupby=dept,lower(employee_secret.ssn)"},
		{"a bare name that resolves to the unreadable joined table is rejected",
			"&ssn=$like.%25"},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			body := doAuthBody(t, base+secretJoin+tc.suffix, token, http.StatusForbidden)
			require.Contains(t, body, "is not readable on this table")
			require.NotContains(t, body, "ssn-top-secret")
		})
	}
}

// TestJoinRestricted_OnClauseOracleRejected is GHSA-r67c-j9x6-j893: the ON
// clause compared an unreadable column with one the caller controls, and
// whether rows came back spelled the hidden value out. Expected: 403 naming the
// column, whichever side, clause or operator it is used with.
func TestJoinRestricted_OnClauseOracleRejected(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	const department = "/prest-test/public/department"
	var testCases = []struct {
		description string
		query       string
		column      string
	}{
		{"pattern match on a table without read permission",
			"?_join=inner:employee_secret:employee_secret.ssn:$like:department.dept", "employee_secret.ssn"},
		{"the unreadable column as the right operand",
			"?_join=inner:employee_secret:department.dept:$lt:employee_secret.ssn", "employee_secret.ssn"},
		{"range comparison on an unreadable column",
			"?_join=inner:employee_secret:employee_secret.ssn:$gt:department.dept", "employee_secret.ssn"},
		{"plain equality, which still confirms a guess",
			"?_join=inner:employee_secret:department.emp_id:$eq:employee_secret.emp_id", "employee_secret.emp_id"},
		{"an outer join, which shows the match in its NULLs",
			"?_join=left:employee_secret:employee_secret.ssn:$like:department.dept", "employee_secret.ssn"},
		{"a schema-qualified join target",
			"?_join=inner:public.employee_secret:employee_secret.ssn:$like:department.dept", "employee_secret.ssn"},
		{"a second clause behind a permitted one",
			"?_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=inner:employee_secret:employee_secret.ssn:$like:employee.name", "employee_secret.ssn"},
		{"a column the ACL leaves out of a readable joined table",
			"?_join=inner:test_list_only_id:test_list_only_id.name:$like:department.dept", "test_list_only_id.name"},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			body := doAuthBody(t, base+department+tc.query, token, http.StatusForbidden)
			require.Contains(t, body, `column \"`+tc.column+`\" is not readable on this table`)
		})
	}

	// The hidden column can also belong to the queried table itself.
	// Expected: 403, as for a filter on the same column.
	t.Run("a column the ACL leaves out of the queried table", func(t *testing.T) {
		body := doAuthBody(t, base+"/prest-test/public/test_list_only_id"+
			"?_join=inner:department:test_list_only_id.name:$like:department.dept",
			token, http.StatusForbidden)
		require.Contains(t, body, `column \"test_list_only_id.name\" is not readable on this table`)
	})
}

// TestJoinRestricted_ReadableReferencesStillWork: filtering and ordering by
// readable columns, bare or qualified, is unaffected. Expected: 200, one row.
func TestJoinRestricted_ReadableReferencesStillWork(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	for _, suffix := range []string{"&dept=$eq.Computer", "&employee.name=$eq.gopher&_order=-d_id"} {
		t.Run(suffix, func(t *testing.T) {
			var rows []joinRow
			helpers.DoAuthRequestJSON(t, base+departmentEmployeeJoin+suffix,
				nil, http.MethodGet, token, http.StatusOK, "ReadableReferences", &rows)
			require.Len(t, rows, 1)
		})
	}
}

// TestRestricted_UnjoinedUnreadableColumnRejected: the oracle also exists
// without a join, on a table whose ACL lists only some columns
// (test_list_only_id allows id, not name). Expected: 403.
func TestRestricted_UnjoinedUnreadableColumnRejected(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	body := doAuthBody(t, base+"/prest-test/public/test_list_only_id?name=$like.%25", token, http.StatusForbidden)
	require.Contains(t, body, `column \"name\" is not readable on this table`)
}

// TestJoinRestricted_ReservedJoinStillRejected is the advisory's EXP-2:
// joining prest_users to read password hashes stays rejected (#1070).
// Expected: not 200, and no hash in the body.
func TestJoinRestricted_ReservedJoinStillRejected(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	req, err := http.NewRequest(http.MethodGet, base+"/prest-test/public/department"+
		"?_join=inner:prest_users:department.emp_id:$eq:prest_users.id"+
		"&_select=dept,prest_users.username,prest_users.password"+
		"&_count=*&_groupby=dept,prest_users.username,prest_users.password", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NotEqual(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.NotContains(t, string(body), "e10adc3949ba59abbe56e057f20f883e")
}

// GHSA-4w7f-9j4w-86gp: a join to a table without read permission counted its
// rows, and several spellings reached the SQL builders without the ACL check
// seeing the column. These run against testdata/prest.toml (restrict = true).

// TestJoinRestricted_UnreadableTableRejected is the advisory's row-count
// oracle: an ON clause that is always true multiplies the readable rows by the
// hidden table's. Expected: 403 naming the table, however the join is written.
func TestJoinRestricted_UnreadableTableRejected(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	const department = "/prest-test/public/department"
	var testCases = []struct {
		description string
		query       string
	}{
		{"counting the product of both tables",
			"?_count=*&_join=inner:employee_secret:department.d_id:$eq:department.d_id"},
		{"returning one row per hidden row instead of counting them",
			"?_join=inner:employee_secret:department.d_id:$eq:department.d_id"},
		{"an outer join",
			"?_count=*&_join=left:employee_secret:department.d_id:$eq:department.d_id"},
		{"a schema-qualified join target",
			"?_count=*&_join=inner:public.employee_secret:department.d_id:$eq:department.d_id"},
		{"a second clause behind a permitted one",
			"?_count=*&_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=inner:employee_secret:department.d_id:$eq:employee.id"},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			body := doAuthBody(t, base+department+tc.query, token, http.StatusForbidden)
			require.Contains(t, body, `table \"employee_secret\" is not readable`)
		})
	}

	// The same always-true join to a readable table is allowed: its rows can be
	// counted directly anyway. Expected: 200 and a count.
	t.Run("a readable table can still be joined and counted", func(t *testing.T) {
		var rows []joinRow
		helpers.DoAuthRequestJSON(t, base+department+
			"?_count=*&_join=inner:employee:department.d_id:$eq:department.d_id",
			nil, http.MethodGet, token, http.StatusOK, "JoinReadableCount", &rows)
		require.True(t, keysOf(t, rows)["count"])
	})
}

// TestRestricted_HiddenColumnSpellingsRejected sends every spelling that
// reached the database without its column being checked. test_jsonb_bug hides
// data, test_list_only_id hides name, test5 allows every column of its own.
// Expected: 403 naming the hidden column, as for its plain spelling.
func TestRestricted_HiddenColumnSpellingsRejected(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	const test5Join = "/prest-test/public/test5?_join=inner:test_jsonb_bug:test5.id:$eq:test_jsonb_bug.id"
	var testCases = []struct {
		description string
		path        string
		column      string
	}{
		{"control: a jsonb filter with its exact suffix",
			"/prest-test/public/test_jsonb_bug?data->>description:jsonb=$like.t%25", "data"},
		{"a jsonb filter with an extra suffix",
			"/prest-test/public/test_jsonb_bug?_count=*&data->>description:jsonb:1=$like.t%25", "data"},
		{"a jsonb filter with an extra suffix inside _or",
			"/prest-test/public/test_jsonb_bug?_count=*&_or=data->>description:jsonb:x=$like.t%25", "data"},
		{"a tsquery filter that names its text search config",
			"/prest-test/public/test_list_only_id?_count=*&name$english:tsquery=test01", "name"},
		{"an _or group that starts with the separator",
			"/prest-test/public/test_list_only_id?_count=*&_or=OR%20name=$like.t%25", "name"},
		{"a _groupby function over a signed column",
			"/prest-test/public/test_list_only_id?_count=*&_groupby=abs(-name)", "name"},
		{"a bare name that resolves to the joined table",
			test5Join + "&data->>description:jsonb=$like.t%25", "data"},
		{"an aggregate that quotes a permitted column after the hidden one",
			"/prest-test/public/test_list_only_id?_select=max:name:x:%22id%22", "name"},
		{"an aggregate over a bare name that resolves to the joined table",
			test5Join + "&_select=max:data", "data"},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			body := doAuthBody(t, base+tc.path, token, http.StatusForbidden)
			require.Contains(t, body, `column \"`+tc.column+`\" is not readable on this table`)
			require.NotContains(t, body, "test01")
		})
	}
}

// TestRestricted_PermittedSpellingsStillWork: the same spellings over readable
// columns keep working on the restricted server. Expected: 200.
func TestRestricted_PermittedSpellingsStillWork(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	for description, path := range map[string]string{
		"a tsquery filter with a config":              "/prest-test/public/test_jsonb_bug?name$simple:tsquery=goku",
		"an _or group that starts with the separator": "/prest-test/public/department?_or=OR%20dept=$eq.Maths",
		"a _groupby function over a column":           "/prest-test/public/department?_count=*&_groupby=lower(dept)",
		"an aggregate":                                "/prest-test/public/department?_select=dept,max:d_id&_groupby=dept",
		"a qualified filter on a fully readable table in a join": "/prest-test/public/test5" +
			"?_join=inner:test_jsonb_bug:test5.id:$eq:test_jsonb_bug.id&test5.name=$like.%25",
	} {
		t.Run(description, func(t *testing.T) {
			doAuthBody(t, base+path, token, http.StatusOK)
		})
	}
}

// TestFilter_UnparseableKey: the ACL cannot check a key that is not a column
// name, so it is refused where the ACL restricts columns. Expected: 403 on the
// restricted server, and the builder's own 400 where nothing is restricted.
func TestFilter_UnparseableKey(t *testing.T) {
	t.Parallel()
	const path = "/prest-test/public/test_list_only_id?na-me=$eq.x"

	// restrict = true: refused before any SQL is built.
	authBase := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, authBase, "test@postgres.rest", "123456")
	helpers.DoAuthRequest(
		t, authBase+path,
		nil, http.MethodGet, token, http.StatusForbidden, "UnparseableKeyRestricted",
		"is not readable on this table")

	// restrict = false: the query builder rejects the key as before.
	testutils.DoRequest(
		t, helpers.ServerURL(t)+path,
		nil, http.MethodGet, http.StatusBadRequest, "UnparseableKeyUnrestricted",
		"invalid identifier")
}
