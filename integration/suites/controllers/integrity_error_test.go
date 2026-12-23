package controllers_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
)

// integrityForbidden are names that must never reach the client in an
// integrity-violation message (schema: testdata/schema.sql).
var integrityForbidden = []string{
	"department", "employee", "emp_id", "department_emp_id_fkey",
	"returning_errors", "returning_errors_code_key", "returning_errors_qty_check",
	"qty", "code", "dept",
}

// TestIntegrityViolationAnswersGenericMessage: a write that violates a
// constraint answers 400 with one fixed message per category, naming no
// table, column, constraint or value. Every failing write is rolled back, so
// the shared seed rows stay as they were.
func TestIntegrityViolationAnswersGenericMessage(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	returning := base + "/prest-test/public/returning_errors"

	// A row whose code the unique case then repeats; deleted afterwards.
	u := helpers.UniqueName(t, "ie")
	dup := u + "_dup"
	t.Cleanup(func() {
		testutils.DoRequest(t, returning+"?code="+dup, nil, http.MethodDelete,
			http.StatusOK, "IntegrityCleanup")
	})
	// First insert of the code succeeds.
	testutils.DoRequest(t, returning, map[string]any{"code": dup, "qty": 1},
		http.MethodPost, http.StatusCreated, "IntegrityUniqueSeed")

	cases := []struct {
		description string
		method      string
		url         string
		body        any
		want        string
		secrets     []string
	}{
		{"POST department with an unknown emp_id answers a foreign key message",
			http.MethodPost, base + "/prest-test/public/department",
			map[string]any{"dept": "x", "emp_id": 987654},
			"could not perform InsertInTables: the write violates a foreign key constraint", nil},
		{"PUT employee changing a referenced id answers a foreign key message",
			http.MethodPut, base + "/prest-test/public/employee?id=$eq.1",
			map[string]any{"id": 424242},
			"the write violates a foreign key constraint", nil},
		{"DELETE of a referenced employee answers a foreign key message",
			http.MethodDelete, base + "/prest-test/public/employee?id=$eq.1",
			nil, "could not perform DeleteFromTable: the write violates a foreign key constraint", nil},
		{"batch POST department with an unknown emp_id answers a foreign key message",
			http.MethodPost, base + "/batch/prest-test/public/department",
			[]map[string]any{{"dept": "x", "emp_id": 987654}},
			"could not perform BatchInsertInTables: the write violates a foreign key constraint", nil},
		{"POST department without dept answers a not-null message",
			http.MethodPost, base + "/prest-test/public/department",
			map[string]any{"emp_id": 1},
			"could not perform InsertInTables: the write violates a not-null constraint", nil},
		{"POST returning_errors repeating a code answers a unique message and hides the value",
			http.MethodPost, returning,
			map[string]any{"code": dup, "qty": 1},
			"could not perform InsertInTables: the write violates a unique constraint", []string{dup, u}},
		{"POST returning_errors with a negative qty answers a check message",
			http.MethodPost, returning,
			map[string]any{"code": u + "_chk", "qty": -1},
			"could not perform InsertInTables: the write violates a check constraint", []string{u}},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// Expected 400, exactly the category message, none of the forbidden names.
			var got struct {
				Error string `json:"error"`
			}
			testutils.DoRequestJSON(t, tc.url, tc.body, tc.method,
				http.StatusBadRequest, tc.description, &got)
			require.Equal(t, tc.want, got.Error)
			lower := strings.ToLower(got.Error)
			for _, name := range append(append([]string{}, integrityForbidden...), tc.secrets...) {
				require.NotContains(t, lower, strings.ToLower(name),
					"error leaks %q: %s", name, got.Error)
			}
		})
	}

	// employee 1 survived the failed PUT and DELETE.
	var employees []map[string]any
	testutils.DoRequestJSON(t, base+"/prest-test/public/employee?id=$eq.1", nil,
		http.MethodGet, http.StatusOK, "IntegrityEmployeeUnchanged", &employees)
	require.Len(t, employees, 1)
	require.Equal(t, "gopher", employees[0]["name"])

	// The failed inserts left no department row with dept "x".
	var departments []map[string]any
	testutils.DoRequestJSON(t, base+"/prest-test/public/department?dept=$eq.x", nil,
		http.MethodGet, http.StatusOK, "IntegrityDepartmentUnchanged", &departments)
	require.Empty(t, departments)
}

// TestViewCheckOptionAnswersFixedText: a write refused by a writable view
// answers 400 with one fixed text per refusal kind and never names the
// relations the caller did not address (testdata/schema.sql, refusal_*).
// refusal_rw sits on refusal_hidden_filter, which sits on refusal_base; a row
// named "blocked" fails the inner view's check option. refusal_rw_nested sits
// on refusal_hidden_distinct, a DISTINCT view that cannot be written.
func TestViewCheckOptionAnswersFixedText(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	hidden := []string{"refusal_hidden_filter", "refusal_hidden_distinct", "refusal_base"}

	cases := []struct {
		description string
		url         string
		body        any
		want        string
	}{
		{"POST refusal_rw with a blocked name answers the view check option text",
			base + "/prest-test/public/refusal_rw",
			map[string]any{"name": "blocked"},
			"could not perform InsertInTables: the write violates a view check option"},
		{"batch POST refusal_rw with a blocked name answers the view check option text",
			base + "/batch/prest-test/public/refusal_rw",
			[]map[string]any{{"name": "blocked"}},
			"could not perform BatchInsertInTables: the write violates a view check option"},
		{"POST refusal_rw_nested answers the unwritable target text (HEAD leaks 55000 text)",
			base + "/prest-test/public/refusal_rw_nested",
			map[string]any{"name": "x"},
			"could not perform InsertInTables: the target cannot be written"},
		{"batch POST refusal_rw_nested answers the unwritable target text",
			base + "/batch/prest-test/public/refusal_rw_nested",
			[]map[string]any{{"name": "x"}},
			"could not perform BatchInsertInTables: the target cannot be written"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// Expected 400, exactly the fixed text, none of the inner relation names.
			var got struct {
				Error string `json:"error"`
			}
			testutils.DoRequestJSON(t, tc.url, tc.body, http.MethodPost,
				http.StatusBadRequest, tc.description, &got)
			require.Equal(t, tc.want, got.Error)
			lower := strings.ToLower(got.Error)
			for _, name := range hidden {
				require.NotContains(t, lower, name,
					"error leaks %q: %s", name, got.Error)
			}
		})
	}

	t.Run("POST refusal_rw with an allowed name succeeds", func(t *testing.T) {
		// Control: a row that passes both check options is created (201), so
		// the 400s above come from the check option and not from the route.
		// The row is removed afterwards.
		name := "ok_" + helpers.UniqueName(t, "rw")
		t.Cleanup(func() {
			testutils.DoRequest(t, base+"/prest-test/public/refusal_rw?name=$eq."+name,
				nil, http.MethodDelete, http.StatusOK, "RefusalRWCleanup")
		})
		testutils.DoRequest(t, base+"/prest-test/public/refusal_rw",
			map[string]any{"name": name}, http.MethodPost,
			http.StatusCreated, "RefusalRWAllowedInsert")
	})
}
