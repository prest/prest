package controllers_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
)

// deleteRowsByNameOnCleanup removes, when the test ends, the rows a test created
// under a unique name. It is best effort (a table may not allow DELETE) and only
// ever filters by the test's own unique name, never by a shared seed value.
func deleteRowsByNameOnCleanup(t *testing.T, tableURL, name string) {
	t.Helper()
	t.Cleanup(func() {
		req, err := http.NewRequest(http.MethodDelete,
			tableURL+"?name="+url.QueryEscape("$eq."+name), nil)
		if err != nil {
			t.Logf("cleanup of %s rows %q: %v", tableURL, name, err)
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Logf("cleanup of %s rows %q: %v", tableURL, name, err)
			return
		}
		resp.Body.Close()
	})
}

func TestGetTables(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	var testCases = []struct {
		description string
		url         string
		method      string
		status      int
	}{
		{"Get tables without custom where clause", "/tables", "GET", http.StatusOK},
		{"Get tables with custom where clause", "/tables?c.relname=$eq.test", "GET", http.StatusOK},
		{"Get tables with custom order clause", "/tables?_order=c.relname", "GET", http.StatusOK},
		{"Get tables with custom where clause and pagination", "/tables?c.relname=$eq.test&_page=1&_page_size=20", "GET", http.StatusOK},
		{"Get tables with COUNT clause", "/tables?_count=*", "GET", http.StatusOK},
		{"Get tables with distinct clause", "/tables?_distinct=true", "GET", http.StatusOK},
		{"Get tables with custom where invalid clause", "/tables?0c.relname=$eq.test", "GET", http.StatusBadRequest},
		{"Get tables with ORDER BY and invalid column", "/tables?_order=0c.relname", "GET", http.StatusBadRequest},
		{"Get tables with noexistent column: refused before SQL as 400 unsupported listing filter: c.rolooo", "/tables?c.rolooo=$eq.test", "GET", http.StatusBadRequest},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		testutils.DoRequest(t, base+tc.url, nil, tc.method, tc.status, "GetTables")
	}

	// Test the refused unknown listing column
	// Expected to fail with 400 and the fixed body naming the key,
	// with no driver text.
	refused := helpers.GetListing(t, base+"/tables?"+url.Values{"c.rolooo": {"$eq.test"}}.Encode(), "")
	if refused.Status != http.StatusBadRequest {
		t.Fatalf("c.rolooo: status %d, body %s", refused.Status, refused.Body)
	}
	var refusedBody map[string]string
	if err := json.Unmarshal(refused.Body, &refusedBody); err != nil {
		t.Fatalf("c.rolooo: body %s: %v", refused.Body, err)
	}
	if refusedBody["error"] != "unsupported listing filter: c.rolooo" {
		t.Fatalf("c.rolooo: body %s", refused.Body)
	}
}

func TestGetTablesByDatabaseAndSchema(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	var testCases = []struct {
		description string
		url         string
		method      string
		status      int
	}{
		{"Get tables by database and schema without custom where clause", "/%s/public", "GET", http.StatusOK},
		{"Get tables by database and schema with custom where clause", "/%s/public?t.tablename=$eq.test", "GET", http.StatusOK},
		{"Get tables by database and schema with order clause", "/%s/public?t.tablename=$eq.test&_order=t.tablename", "GET", http.StatusOK},
		{"Get tables by database and schema with custom where clause and pagination", "/%s/public?t.tablename=$eq.test&_page=1&_page_size=20", "GET", http.StatusOK},
		{"Get tables by database and schema with distinct clause", "/%s/public?_distinct=true", "GET", http.StatusOK},
		{"Get tables by database and schema with custom where invalid clause", "/%s/public?0t.tablename=$eq.test", "GET", http.StatusBadRequest},
		{"Get tables by databases and schema with custom where and pagination invalid", "/%s/public?t.tablename=$eq.test&_page=A&_page_size=20", "GET", http.StatusBadRequest},
		{"Get tables by databases and schema with ORDER BY and column invalid", "/%s/public?_order=0t.tablename", "GET", http.StatusBadRequest},
		{"Get tables by databases with noexistent column: refused before SQL as 400 unsupported listing filter: t.taababa", "/%s/public?t.taababa=$eq.test", "GET", http.StatusBadRequest},
		{"Get tables by databases with not configured database", "/random/public?t.taababa=$eq.test", "GET", http.StatusBadRequest},
	}

	for _, db := range helpers.Databases() {
		for _, tc := range testCases {
			t.Logf("(DB: %s) %s", db, tc.description)
			testutils.DoRequest(t, fmt.Sprintf(base+tc.url, db), nil, tc.method, tc.status, "GetTablesByDatabaseAndSchema")
		}
	}
}

func TestSelectFromTables(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	var testCases = []struct {
		description string
		url         string
		method      string
		status      int
		body        string
	}{
		{"execute select in a table with array (row 100 only: parallel inserts add rows with other ids)", "/%s/public/testarray?id=100", "GET", http.StatusOK, "[{\"id\": 100, \"data\": [\"Gohan\", \"Goten\"]}]"},
		{"execute select in a table without custom where clause", "/%s/public/test", "GET", http.StatusOK, ""},
		{"execute select in a table case sentive", "/%s/public/Reply", "GET", http.StatusOK, "[{\"id\": 1, \"name\": \"prest tester\"}]"},
		{"execute select in a table with count all fields *", "/%s/public/test?_count=*", "GET", http.StatusOK, ""},
		{"execute select in a table with count function", "/%s/public/test?_count=name", "GET", http.StatusOK, ""},
		{"execute select in a table with custom where clause", "/%s/public/test?name=$eq.test", "GET", http.StatusOK, ""},
		{"execute select in a table with custom join clause", "/%s/public/test?_join=inner:test8:test8.nameforjoin:$eq:test.name", "GET", http.StatusOK, ""},
		{"execute select in a table with order clause empty", "/%s/public/test?_order=", "GET", http.StatusOK, ""},
		{"execute select in a table with custom where clause and pagination", "/%s/public/test?name=$eq.test&_page=1&_page_size=20", "GET", http.StatusOK, ""},
		{"execute select in a table with select fields", "/%s/public/test5?_select=celphone,name", "GET", http.StatusOK, ""},
		{"execute select in a table with select *", "/%s/public/test5?_select=*", "GET", http.StatusOK, ""},
		{"execute select in a table with select * and distinct", "/%s/public/test5?_select=*&_distinct=true", "GET", http.StatusOK, ""},
		{"execute select in a table with group by clause", "/%s/public/test_group_by_table?_select=age,sum:salary&_groupby=age", "GET", http.StatusOK, ""},
		{"execute select in a table with group by and having clause", "/%s/public/test_group_by_table?_select=age,sum:salary&_groupby=age->>having:sum:salary:$gt:3000", "GET", http.StatusOK, "[{\"age\": 19, \"sum\": 7997}]"},
		{"execute select in a view without custom where clause", "/%s/public/view_test", "GET", http.StatusOK, ""},
		{"execute select in a view with count all fields *", "/%s/public/view_test?_count=*", "GET", http.StatusOK, ""},
		{"execute select in a view with count function", "/%s/public/view_test?_count=player", "GET", http.StatusOK, ""},
		{"execute select in a view with count function check return list", "/%s/public/view_test?_count=player", "GET", http.StatusOK, "[{\"count\": 1}]"},
		{"execute select in a view with count function check return object (_count_first)", "/%s/public/view_test?_count=player&_count_first=true", "GET", http.StatusOK, "{\"count\":1}"},
		{"execute select in a view with order function", "/%s/public/view_test?_order=-player", "GET", http.StatusOK, ""},
		{"execute select in a view with custom where clause", "/%s/public/view_test?player=$eq.gopher", "GET", http.StatusOK, ""},
		{"execute select in a view with custom join clause", "/%s/public/view_test?_join=inner:test2:test2.name:eq:view_test.player", "GET", http.StatusOK, ""},
		{"execute select in a view with custom where clause and pagination", "/%s/public/view_test?player=$eq.gopher&_page=1&_page_size=20", "GET", http.StatusOK, ""},
		{"execute select in a view with select fields", "/%s/public/view_test?_select=player", "GET", http.StatusOK, ""},
		{"execute select in a table with invalid join clause", "/%s/public/test?_join=inner:test2:test2.name", "GET", http.StatusBadRequest, ""},
		{"execute select in a table with invalid where clause", "/%s/public/test?0name=$eq.test", "GET", http.StatusBadRequest, ""},
		{"execute select in a table with order clause and column invalid", "/%s/public/test?_order=0name", "GET", http.StatusBadRequest, ""},
		{"execute select in a table with invalid pagination clause", "/%s/public/test?name=$eq.test&_page=A", "GET", http.StatusBadRequest, ""},
		{"execute select in a table with invalid count clause", "/%s/public/test?_count=0name", "GET", http.StatusBadRequest, ""},
		{"execute select in a table with invalid order clause", "/%s/public/test?_order=0name", "GET", http.StatusBadRequest, ""},
		{"execute select in a table with invalid fields using group by clause", "/%s/public/test_group_by_table?_select=pa,sum:pum&_groupby=pa", "GET", http.StatusBadRequest, ""},
		{"execute select in a table with invalid fields using group by and having clause", "/%s/public/test_group_by_table?_select=pa,sum:pum&_groupby=pa->>having:sum:pmu:$eq:150", "GET", http.StatusBadRequest, ""},
		// GHSA-qvx3-q8vx-9q3c: a _select field carrying a quoted alias used to reach raw SQL
		// via the SelectFields fast-path. It must now be rejected, not executed.
		{"execute select rejects _select projection injection", "/%s/public/test?_select=(1)\"x\"", "GET", http.StatusBadRequest, ""},
		// Same class through the second sink: _select interpolated into SELECT COUNT(...) when _count is set.
		{"execute select rejects _select injection via the _count sink", "/%s/public/test?_count=*&_select=pg_read_file('/etc/passwd')\"f\"", "GET", http.StatusBadRequest, ""},
		// _groupby sibling of GHSA-qvx3-q8vx-9q3c: the raw-SQL-expression branch used to accept a
		// balanced-paren subquery/UNION riding past the outer allowlisted function. GroupByClause now
		// rejects it and drops the clause entirely, so pairing it with an aggregate _select surfaces
		// as a "column must appear in GROUP BY" error instead of executing the injected UNION SELECT.
		{"execute select rejects _groupby subquery/UNION injection", "/%s/public/test_group_by_table?_select=age,sum:salary&_groupby=upper((SELECT+1))+UNION+SELECT+current_user", "GET", http.StatusBadRequest, ""},
		// Nested pg_* call as a function argument (pg_sleep DoS primitive) must be rejected the same way.
		{"execute select rejects _groupby nested pg_* call injection", "/%s/public/test_group_by_table?_select=age,sum:salary&_groupby=abs((SELECT+1+FROM+pg_sleep(3)))", "GET", http.StatusBadRequest, ""},
		{"execute select in a view with an other column", "/%s/public/view_test?_select=celphone", "GET", http.StatusBadRequest, ""},
		{"execute select in a view with where and column invalid", "/%s/public/view_test?0celphone=$eq.888888", "GET", http.StatusBadRequest, ""},
		{"execute select in a view with custom join clause invalid", "/%s/public/view_test?_join=inner:test2.name:eq:view_test.player", "GET", http.StatusBadRequest, ""},
		{"execute select in a view with custom where clause and pagination invalid", "/%s/public/view_test?player=$eq.gopher&_page=A&_page_size=20", "GET", http.StatusBadRequest, ""},
		{"execute select in a view with order by and column invalid", "/%s/public/view_test?_order=0celphone", "GET", http.StatusBadRequest, ""},
		{"execute select in a view with count column invalid", "/%s/public/view_test?_count=0celphone", "GET", http.StatusBadRequest, ""},
		{"execute select in a db that does not exist", "/invalid/public/view_test?_count=0celphone", "GET", http.StatusBadRequest, ""},
	}
	for _, db := range helpers.Databases() {
		for _, tc := range testCases {
			t.Logf("(DB: %s) %s", db, tc.description)

			if tc.body != "" {
				testutils.DoRequest(t, fmt.Sprintf(base+tc.url, db), nil, tc.method, tc.status, "SelectFromTables", tc.body)
				continue
			}
			testutils.DoRequest(t, fmt.Sprintf(base+tc.url, db), nil, tc.method, tc.status, "SelectFromTables")
		}
	}
}

func TestInsertInTables(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Rows are named uniquely so parallel tests never touch each other's data.
	name := helpers.UniqueName(t, "crud_insert")
	deleteRowsByNameOnCleanup(t, base+"/prest-test/public/test", name)
	deleteRowsByNameOnCleanup(t, base+"/prest-test/public/testjson", name)

	m := make(map[string]interface{})
	m["name"] = name

	mJSON := make(map[string]interface{})
	mJSON["name"] = name
	mJSON["data"] = `{"term": "name", "subterm": ["names", "of", "subterms"], "obj": {"emp": "prestd"}}`

	mARRAY := make(map[string]interface{})
	mARRAY["data"] = []string{"value 1", "value 2", "value 3"}

	var testCases = []struct {
		description string
		url         string
		request     map[string]interface{}
		status      int
	}{
		{"execute insert in a table with array field", "/prest-test/public/testarray", mARRAY, http.StatusCreated},
		{"execute insert in a table with jsonb field", "/prest-test/public/testjson", mJSON, http.StatusCreated},
		{"execute insert in a table without custom where clause", "/prest-test/public/test", m, http.StatusCreated},
		{"execute insert in a table with invalid database", "/0prest-test/public/test", m, http.StatusBadRequest},
		{"execute insert in a table with invalid schema", "/prest-test/0public/test", m, http.StatusNotFound},
		{"execute insert in a table with invalid table", "/prest-test/public/0test", m, http.StatusNotFound},
		{"execute insert in a table with invalid body", "/prest-test/public/test", nil, http.StatusBadRequest},
		{"execute insert in a database that does not exist", "/invalid/public/0test", m, http.StatusBadRequest},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		testutils.DoRequest(t, base+tc.url, tc.request, "POST", tc.status, "InsertInTables")
	}
}

func TestBatchInsertInTables(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// Rows are named uniquely so parallel tests never touch each other's data.
	bName := helpers.UniqueName(t, "crud_batch_b")
	aName := helpers.UniqueName(t, "crud_batch_a")
	cName := helpers.UniqueName(t, "crud_batch_c")
	dName := helpers.UniqueName(t, "crud_batch_d")
	for _, n := range []string{bName, aName} {
		deleteRowsByNameOnCleanup(t, base+"/prest-test/public/test", n)
	}
	for _, n := range []string{cName, dName} {
		deleteRowsByNameOnCleanup(t, base+"/prest-test/public/testjson", n)
	}

	m := make([]map[string]interface{}, 0)
	m = append(m, map[string]interface{}{"name": bName}, map[string]interface{}{"name": aName})

	mJSON := make([]map[string]interface{}, 0)
	mJSON = append(mJSON, map[string]interface{}{"name": cName, "data": `{"term": "name", "subterm": ["names", "of", "subterms"], "obj": {"emp": "prestd"}}`}, map[string]interface{}{"name": dName, "data": `{"term": "name", "subterms": ["names", "of", "subterms"], "obj": {"emp": "prestd"}}`})

	mARRAY := make([]map[string]interface{}, 0)
	mARRAY = append(mARRAY, map[string]interface{}{"data": []string{"1", "2"}}, map[string]interface{}{"data": []string{"1", "2", "3"}})

	var testCases = []struct {
		description string
		url         string
		request     []map[string]interface{}
		status      int
		isCopy      bool
	}{
		{"execute insert in a table with array field", "/batch/prest-test/public/testarray", mARRAY, http.StatusCreated, false},
		{"execute insert in a table with jsonb field", "/batch/prest-test/public/testjson", mJSON, http.StatusCreated, false},
		{"execute insert in a table without custom where clause", "/batch/prest-test/public/test", m, http.StatusCreated, false},
		{"execute insert in a table with invalid database", "/batch/0prest-test/public/test", m, http.StatusBadRequest, false},
		{"execute insert in a table with invalid schema", "/batch/prest-test/0public/test", m, http.StatusNotFound, false},
		{"execute insert in a table with invalid table", "/batch/prest-test/public/0test", m, http.StatusNotFound, false},
		{"execute insert in a table with invalid body", "/batch/prest-test/public/test", nil, http.StatusBadRequest, false},
		{"execute insert in a table with array field with copy", "/batch/prest-test/public/testarray", mARRAY, http.StatusCreated, true},
		{"execute insert in a table with jsonb field with copy", "/batch/prest-test/public/testjson", mJSON, http.StatusCreated, true},
		{"execute insert in a db that does not exist", "/batch/invalid/public/test", nil, http.StatusBadRequest, false},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			byt, err := json.Marshal(tc.request)
			if err != nil {
				t.Error("error on json marshal", err)
			}
			req, err := http.NewRequest(http.MethodPost, base+tc.url, bytes.NewReader(byt))
			if err != nil {
				t.Error("error on New Request", err)
			}
			if tc.isCopy {
				req.Header.Set("Prest-Batch-Method", "copy")
			}
			client := &http.Client{}
			resp, err := client.Do(req)
			if err != nil {
				t.Error("error on Do Request", err)
			}
			if resp.StatusCode != tc.status {
				t.Errorf("expected %d, got: %d", tc.status, resp.StatusCode)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Error("error on io ReadAll", err)
			}
			if tc.isCopy && len(body) != 0 {
				t.Errorf("len body is %d", len(body))
			}
		})
	}
}

func TestDeleteFromTable(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// The row this test deletes is its own: a unique name, never a seed value.
	name := helpers.UniqueName(t, "crud_delete")
	byName := "?name=" + url.QueryEscape("$eq."+name)
	deleteRowsByNameOnCleanup(t, base+"/prest-test/public/test", name)

	// Insert the row the delete cases target. Expected: 201.
	testutils.DoRequest(t, base+"/prest-test/public/test", map[string]interface{}{"name": name},
		http.MethodPost, http.StatusCreated, "DeleteSeed", name)

	var testCases = []struct {
		description string
		url         string
		request     map[string]interface{}
		status      int
	}{
		// GHSA-r867-ghgv-mrp9: a DELETE without a filter would wipe the table.
		{"reject delete in a table without custom where clause", "/prest-test/public/test", nil, http.StatusBadRequest},
		{"reject delete with only _returning and no filter", "/prest-test/public/test?_returning=*", nil, http.StatusBadRequest},
		{"excute delete in a table with where clause", "/prest-test/public/test" + byName, nil, http.StatusOK},
		{"execute delete in a table with invalid database", "/0prest-test/public/test", nil, http.StatusBadRequest},
		{"execute delete in a table with invalid schema", "/prest-test/0public/test" + byName, nil, http.StatusNotFound},
		{"execute delete in a table with invalid table", "/prest-test/public/0test" + byName, nil, http.StatusNotFound},
		{"execute delete in a table with invalid where clause", "/prest-test/public/test?0name=$eq.nuveo", nil, http.StatusBadRequest},
		{"execute delete in a invalid db", "/invalid/public/0test", nil, http.StatusBadRequest},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		testutils.DoRequest(t, base+tc.url, tc.request, "DELETE", tc.status, "DeleteFromTable")
	}
}

func TestUpdateFromTable(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	// The row this test updates is its own: a unique name, never a seed value or
	// a fixed id. The update body keeps the name, so the PUT and the PATCH of each
	// case both match the same row.
	name := helpers.UniqueName(t, "crud_update")
	byName := "name=" + url.QueryEscape("$eq."+name)
	deleteRowsByNameOnCleanup(t, base+"/prest-test/public/test", name)

	// Insert the row the update cases target. Expected: 201.
	testutils.DoRequest(t, base+"/prest-test/public/test", map[string]interface{}{"name": name},
		http.MethodPost, http.StatusCreated, "UpdateSeed", name)

	m := make(map[string]interface{})
	m["name"] = name

	var testCases = []struct {
		description string
		url         string
		request     map[string]interface{}
		status      int
	}{
		// GHSA-r867-ghgv-mrp9: an UPDATE without a filter would rewrite every row.
		{"reject update in a table without custom where clause", "/prest-test/public/test", m, http.StatusBadRequest},
		{"execute update in a table with where clause", "/prest-test/public/test?" + byName, m, http.StatusOK},
		{"execute update in a table with where clause and returning all fields", "/prest-test/public/test?" + byName + "&_returning=*", m, http.StatusOK},
		{"execute update in a table with where clause and returning name field", "/prest-test/public/test?" + byName + "&_returning=name", m, http.StatusOK},
		{"execute update in a table with invalid database", "/0prest-test/public/test", m, http.StatusBadRequest},
		{"execute update in a table with invalid schema", "/prest-test/0public/test?" + byName, m, http.StatusNotFound},
		{"execute update in a table with invalid table", "/prest-test/public/0test?" + byName, m, http.StatusNotFound},
		{"execute update in a table with invalid where clause", "/prest-test/public/test?0name=$eq.nuveo", m, http.StatusBadRequest},
		{"execute update in a table with invalid body", "/prest-test/public/test?" + byName, nil, http.StatusBadRequest},
		{"execute update in a invalid db", "/invalid/public/test", m, http.StatusBadRequest},
	}

	for _, tc := range testCases {
		t.Log(tc.description)

		testutils.DoRequest(t, base+tc.url, tc.request, "PUT", tc.status, "UpdateTable")
		testutils.DoRequest(t, base+tc.url, tc.request, "PATCH", tc.status, "UpdateTable")
	}
}

// TestUnscopedWritesRejected guards GHSA-r867-ghgv-mrp9: DELETE/PUT/PATCH
// without a filter must return 400 and leave every row untouched, instead of
// running a bare DELETE FROM / UPDATE against the whole table.
func TestUnscopedWritesRejected(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	table := base + "/prest-test/public/test"
	name := helpers.UniqueName(t, "unscoped")
	filter := "?name=" + url.QueryEscape("$eq."+name)

	t.Cleanup(func() {
		testutils.DoRequest(t, table+filter, nil, http.MethodDelete, http.StatusOK, "UnscopedCleanup")
	})

	// Seed a row we can look up afterwards to prove nothing was deleted or rewritten.
	testutils.DoRequest(t, table, map[string]interface{}{"name": name},
		http.MethodPost, http.StatusCreated, "UnscopedSeed", name)

	// No query string at all: the advisory's exact repro. Expect 400, not rows_affected.
	testutils.DoRequest(t, table, nil,
		http.MethodDelete, http.StatusBadRequest, "UnscopedDelete", "without a WHERE condition")

	// Only reserved "_" params yield no WHERE either; must still be rejected.
	testutils.DoRequest(t, table+"?_returning=*", nil,
		http.MethodDelete, http.StatusBadRequest, "UnscopedDeleteReturning", "without a WHERE condition")

	// PUT and PATCH without a filter would rewrite every row's name.
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		testutils.DoRequest(t, table, map[string]interface{}{"name": "rewritten"},
			method, http.StatusBadRequest, "Unscoped"+method, "refusing "+method+" without a WHERE condition")
	}

	// The seeded row is still there with its original name.
	testutils.DoRequest(t, table+filter, nil,
		http.MethodGet, http.StatusOK, "UnscopedRowSurvives", name)
}

func TestShowTable(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	var testCases = []struct {
		description string
		url         string
		method      string
		status      int
	}{
		{"execute select in a table test custom information table", "/show/prest-test/public/test", "GET", http.StatusOK},
		{"execute select in a table test2 custom information table", "/show/prest-test/public/test2", "GET", http.StatusOK},
		{"execute select in a invalid db", "/show/invalid/public/test2", "GET", http.StatusBadRequest},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		testutils.DoRequest(t, base+tc.url, nil, tc.method, tc.status, "ShowTable")
	}
}
