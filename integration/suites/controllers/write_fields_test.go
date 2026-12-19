package controllers_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

// writeFieldsRaw sends an authenticated request and returns status and raw
// body, for assertions on the exact bytes of a write response.
func writeFieldsRaw(t *testing.T, target string, body interface{}, method, token string) (int, string) {
	t.Helper()
	var buf []byte
	if body != nil {
		var err error
		buf, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req, err := http.NewRequest(method, target, bytes.NewReader(buf))
	require.NoError(t, err)
	req.Header.Set("X-Application", "prest")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(out)
}

func writeFieldsNameFilter(name string) string {
	return "?name=" + url.QueryEscape("$eq."+name)
}

// TestWriteFieldAllowlist_RejectsUnwritableColumns: with access.restrict=true,
// a body key outside [[access.tables]] fields must be rejected with 400 and
// nothing may be written, not even the allowed columns of the same body.
func TestWriteFieldAllowlist_RejectsUnwritableColumns(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	table := base + "/prest-test/public/write_fields_restricted"
	batch := base + "/batch/prest-test/public/write_fields_restricted"
	n := helpers.UniqueName(t, "wf")
	auth := map[string]string{"Authorization": "Bearer " + token}

	t.Cleanup(func() {
		for _, s := range []string{n, n + "-x", n + "-r", n + "-b1", n + "-b2"} {
			writeFieldsRaw(t, table+writeFieldsNameFilter(s), nil, http.MethodDelete, token)
		}
	})

	// POST an allowed column only. Expected: 201. Control for the rejections below.
	helpers.DoAuthRequest(t, table, map[string]interface{}{"name": n},
		http.MethodPost, token, http.StatusCreated, "WFControlInsert", n)

	// POST a body setting the non-writable "role". Expected: 400 "not writable".
	// Why: otherwise a caller could self-assign privileged columns (mass assignment).
	helpers.DoAuthRequest(t, table, map[string]interface{}{"name": n + "-x", "role": "admin"},
		http.MethodPost, token, http.StatusBadRequest, "WFInsertRole", "not writable")

	// GET the row the rejected POST would have created. Expected: 200 and [].
	// Why: a rejected request must not partially write the allowed column.
	var rows []map[string]interface{}
	helpers.DoAuthRequestJSON(t, table+writeFieldsNameFilter(n+"-x"), nil,
		http.MethodGet, token, http.StatusOK, "WFNoPartialInsert", &rows)
	require.Empty(t, rows)

	// PUT and PATCH setting "role" on the control row (advisory repro).
	// Expected: 400 for both.
	for _, m := range []string{http.MethodPut, http.MethodPatch} {
		helpers.DoAuthRequest(t, table+writeFieldsNameFilter(n),
			map[string]interface{}{"role": "superadmin"},
			m, token, http.StatusBadRequest, "WFUpdateRole"+m, "not writable")
	}

	// PATCH a body mixing an allowed column (name) with "role". Expected: 400.
	helpers.DoAuthRequest(t, table+writeFieldsNameFilter(n),
		map[string]interface{}{"name": n + "-r", "role": "admin"},
		http.MethodPatch, token, http.StatusBadRequest, "WFPatchMixed", "not writable")

	// GET the control row by its original name. Expected: still exactly 1 row.
	// Why: the allowed "name" column must not have been renamed by the rejected PATCH.
	rows = nil
	helpers.DoAuthRequestJSON(t, table+writeFieldsNameFilter(n), nil,
		http.MethodGet, token, http.StatusOK, "WFNotRenamed", &rows)
	require.Len(t, rows, 1)

	// Batch POST where the second item sets "role". Expected: 400.
	// Why: one bad item must reject the whole batch.
	items := []map[string]interface{}{
		{"name": n + "-b1"},
		{"name": n + "-b2", "role": "admin"},
	}
	helpers.DoAuthRequest(t, batch, items,
		http.MethodPost, token, http.StatusBadRequest, "WFBatchRole", "not writable")

	// Same batch through the COPY path (Prest-Batch-Method: copy). Expected: 400.
	// Why: COPY builds its column list separately from the INSERT path.
	testutils.DoRequestWithHeaders(t, batch, items, http.MethodPost, http.StatusBadRequest,
		"WFBatchCopyRole",
		map[string]string{"Authorization": auth["Authorization"], "Prest-Batch-Method": "copy"},
		"not writable")

	// GET the first batch item. Expected: 200 and [] (no partial batch insert).
	rows = nil
	helpers.DoAuthRequestJSON(t, table+writeFieldsNameFilter(n+"-b1"), nil,
		http.MethodGet, token, http.StatusOK, "WFNoPartialBatch", &rows)
	require.Empty(t, rows)

	// POST with ?_select=role and body {"role":"admin"}. Expected: 400.
	// Why: query params must not widen the write allowlist.
	helpers.DoAuthRequest(t, table+"?_select=role", map[string]interface{}{"role": "admin"},
		http.MethodPost, token, http.StatusBadRequest, "WFSelectWiden", "not writable")
}

// TestWriteFieldAllowlist_ResponsesEchoOnlyReadableColumns: write responses
// must drop columns the caller may not read, keeping the usual JSON shape.
func TestWriteFieldAllowlist_ResponsesEchoOnlyReadableColumns(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	table := base + "/prest-test/public/write_fields_restricted"
	batch := base + "/batch/prest-test/public/write_fields_restricted"
	only := base + "/prest-test/public/write_only_restricted"
	openOnly := helpers.ServerURL(t) + "/prest-test/public/write_only_restricted"
	n := helpers.UniqueName(t, "wf")
	w := n + "-wo"

	t.Cleanup(func() {
		for _, s := range []string{n, n + "-b1", n + "-b2"} {
			writeFieldsRaw(t, table+writeFieldsNameFilter(s), nil, http.MethodDelete, token)
		}
		writeFieldsRaw(t, openOnly+writeFieldsNameFilter(w), nil, http.MethodDelete, token)
	})

	// POST an allowed column. Expected: 201 object with id and name, no role.
	// Why: role has a default and is not readable, so it must not be echoed.
	var obj map[string]interface{}
	helpers.DoAuthRequestJSON(t, table, map[string]interface{}{"name": n},
		http.MethodPost, token, http.StatusCreated, "WFEchoInsert", &obj)
	require.Contains(t, obj, "id")
	require.Contains(t, obj, "name")
	require.NotContains(t, obj, "role")

	// PATCH with _returning=*. Expected: 200 array, rows have name but no role.
	// Why: "*" must be narrowed to the readable columns.
	var rows []map[string]interface{}
	helpers.DoAuthRequestJSON(t, table+writeFieldsNameFilter(n)+"&_returning=*",
		map[string]interface{}{"name": n},
		http.MethodPatch, token, http.StatusOK, "WFReturningStar", &rows)
	require.NotEmpty(t, rows)
	for _, r := range rows {
		require.Contains(t, r, "name")
		require.NotContains(t, r, "role")
	}

	// PATCH with _returning=role. Expected: 200 array of empty objects.
	// Why: explicitly asking for an unreadable column must not leak it.
	rows = nil
	helpers.DoAuthRequestJSON(t, table+writeFieldsNameFilter(n)+"&_returning=role",
		map[string]interface{}{"name": n},
		http.MethodPatch, token, http.StatusOK, "WFReturningRole", &rows)
	require.NotEmpty(t, rows)
	for _, r := range rows {
		require.Empty(t, r)
	}

	// Batch POST of two allowed rows. Expected: 201 array of 2, no role in any row.
	rows = nil
	helpers.DoAuthRequestJSON(t, batch,
		[]map[string]interface{}{{"name": n + "-b1"}, {"name": n + "-b2"}},
		http.MethodPost, token, http.StatusCreated, "WFEchoBatch", &rows)
	require.Len(t, rows, 2)
	for _, r := range rows {
		require.NotContains(t, r, "role")
	}

	// DELETE with _returning=*. Expected: 200 array of deleted rows without role.
	rows = nil
	helpers.DoAuthRequestJSON(t, table+writeFieldsNameFilter(n)+"&_returning=*", nil,
		http.MethodDelete, token, http.StatusOK, "WFDeleteReturning", &rows)
	require.NotEmpty(t, rows)
	for _, r := range rows {
		require.NotContains(t, r, "role")
	}

	// POST to the write-only table (no read permission, no fields list).
	// Expected: 201 and the body is exactly {}.
	// Why: nothing is readable there, so no column may be echoed.
	status, body := writeFieldsRaw(t, only,
		map[string]interface{}{"name": w, "role": "admin"}, http.MethodPost, token)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, "{}", strings.TrimSpace(body))

	// DELETE filtered by an unreadable name. Expected: 403, even for an inserted row.
	helpers.DoAuthRequest(t, only+writeFieldsNameFilter(w), nil,
		http.MethodDelete, token, http.StatusForbidden, "WFWriteOnlyDelete", "not readable")
}

// TestWriteFilterACL_RejectsUnreadableReferences: a PUT, PATCH or DELETE that
// filters or joins by something the caller cannot read must answer 403 and
// write nothing. rows_affected would otherwise reveal whether the hidden value
// matched (GHSA-85q4-xhmq-ghr6).
func TestWriteFilterACL_RejectsUnreadableReferences(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	schema := base + "/prest-test/public/"
	table := schema + "write_fields_restricted"
	n := helpers.UniqueName(t, "wfacl")
	byName := writeFieldsNameFilter(n)

	t.Cleanup(func() {
		writeFieldsRaw(t, table+byName, nil, http.MethodDelete, token)
	})

	// POST the row every request below aims at. Expected: 201; its unreadable
	// role takes the column default, "user".
	helpers.DoAuthRequest(t, table, map[string]interface{}{"name": n},
		http.MethodPost, token, http.StatusCreated, "WFACLSeed", n)

	testCases := []struct {
		description string
		query       string
		want        string
	}{
		{"filter by unreadable role that matches the row: 403", byName + "&role=$eq.user", "role"},
		{"filter by unreadable role that does not match: 403 as well, so the two are indistinguishable", byName + "&role=$eq.admin", "role"},
		{"prefix probe of role with $like: 403", byName + "&role=$like.u%25", "role"},
		{"role inside an _or group next to a readable column: 403", byName + "&_or=" + url.QueryEscape("id=$eq.0 OR role=$eq.user"), "role"},
		{"role behind the :jsonb key suffix: 403", byName + "&" + url.QueryEscape("role->>a:jsonb") + "=$eq.1", "role"},
		{
			"join to a table the caller cannot read: 403",
			byName + "&_join=inner:employee_secret:employee_secret.emp_id:$eq:write_fields_restricted.id",
			"not readable",
		},
	}
	for _, tc := range testCases {
		for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
			t.Run(method+" "+tc.description, func(t *testing.T) {
				helpers.DoAuthRequest(t, table+tc.query, map[string]interface{}{"name": n},
					method, token, http.StatusForbidden, "WFACLReject"+method, tc.want)
			})
		}
	}

	// GET the row by name. Expected: still exactly 1 row.
	// Why: none of the refused DELETEs may have run.
	var rows []map[string]interface{}
	helpers.DoAuthRequestJSON(t, table+byName, nil,
		http.MethodGet, token, http.StatusOK, "WFACLRowKept", &rows)
	require.Len(t, rows, 1)

	// PATCH employee_secret (write only) filtered by role. Expected: 403.
	// Why: a write grant does not permit filtering when no columns are readable.
	helpers.DoAuthRequest(t, schema+"employee_secret?role=$eq.x", map[string]interface{}{"ssn": "x"},
		http.MethodPatch, token, http.StatusForbidden, "WFACLWriteOnly", "role")

	// DELETE from delete_fields_restricted (delete only) filtered by role.
	// Expected: 403 because no columns are readable to this caller.
	helpers.DoAuthRequest(t, schema+"delete_fields_restricted?role=$eq.user", nil,
		http.MethodDelete, token, http.StatusForbidden, "WFACLDeleteOnly", "role")
}

// TestWriteFilterACL_PermittedFiltersStillWrite: filters on readable columns
// continue to select rows for writes.
func TestWriteFilterACL_PermittedFiltersStillWrite(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	schema := base + "/prest-test/public/"
	table := schema + "write_fields_restricted"
	n := helpers.UniqueName(t, "wfacl_ok")
	byName := writeFieldsNameFilter(n)

	t.Cleanup(func() {
		writeFieldsRaw(t, table+byName, nil, http.MethodDelete, token)
	})

	// POST a row with readable name. Expected: 201.
	status, _ := writeFieldsRaw(t, table, map[string]interface{}{"name": n}, http.MethodPost, token)
	require.Equal(t, http.StatusCreated, status)

	// PUT and PATCH filtered by readable columns, alone and in an _or group.
	// Expected: 200 and one row affected.
	orGroup := "?_or=" + url.QueryEscape("id=$eq.0 OR name=$eq."+n)
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		for _, query := range []string{byName, orGroup} {
			helpers.DoAuthRequest(t, table+query, map[string]interface{}{"name": n},
				method, token, http.StatusOK, "WFACLPermitted"+method, `"rows_affected":1`)
		}
	}

	// DELETE filtered by a readable column. Expected: 200 and one row affected.
	helpers.DoAuthRequest(t, table+byName, nil,
		http.MethodDelete, token, http.StatusOK, "WFACLPermittedDelete", `"rows_affected":1`)

	// DELETE on a delete-only table filtered by an unreadable but delete-allowed
	// name. Expected: 403 before matching rows are checked.
	helpers.DoAuthRequest(t, schema+"delete_fields_restricted"+byName, nil,
		http.MethodDelete, token, http.StatusForbidden, "WFACLDeleteOnlyFilter", "not readable")
}

// TestWriteFilterACL_WriteOnlyGuessesDenied: a write-only caller must get the
// same rejection for matching and nonmatching guesses, with or without RETURNING.
func TestWriteFilterACL_WriteOnlyGuessesDenied(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	only := base + "/prest-test/public/write_only_restricted"
	openOnly := helpers.ServerURL(t) + "/prest-test/public/write_only_restricted"
	name := helpers.UniqueName(t, "oracle")
	secret := helpers.UniqueName(t, "secret")
	t.Cleanup(func() {
		writeFieldsRaw(t, openOnly+writeFieldsNameFilter(name), nil, http.MethodDelete, token)
	})

	// POST one test-owned row with a unique hidden role. Expected: 201.
	status, _ := writeFieldsRaw(t, only, map[string]string{"name": name, "role": secret}, http.MethodPost, token)
	require.Equal(t, http.StatusCreated, status)

	// Direct GET must remain denied. Expected: 401.
	status, _ = writeFieldsRaw(t, only+writeFieldsNameFilter(name), nil, http.MethodGet, token)
	require.Equal(t, http.StatusUnauthorized, status)

	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, returning := range []string{"", "&_returning=*"} {
			for _, match := range []string{"$eq." + secret, "$like." + secret + "%"} {
				query := "?role=" + url.QueryEscape(match) + returning
				miss := "?role=" + url.QueryEscape("$eq.wrong") + returning
				body := interface{}(map[string]string{"name": name})
				if method == http.MethodDelete {
					body = nil
				}
				t.Run(method+" "+returning+" "+match, func(t *testing.T) {
					// Miss and hit must both fail before SQL runs, exposing no row count.
					missStatus, missBody := writeFieldsRaw(t, only+miss, body, method, token)
					hitStatus, hitBody := writeFieldsRaw(t, only+query, body, method, token)
					require.Equal(t, http.StatusForbidden, missStatus, missBody)
					require.Equal(t, missStatus, hitStatus)
					require.Equal(t, missBody, hitBody)
				})
			}
		}
	}

	// Every other way to name a column in a write filter. Expected: 403.
	filters := []struct {
		description string
		query       string
	}{
		{"primary key, id", "?id=$eq.1"},
		{"role inside an _or group", "?_or=" + url.QueryEscape("id=$eq.0 OR role=$eq."+secret)},
		{"role behind the :jsonb key suffix", "?" + url.QueryEscape("role->>a:jsonb") + "=$eq.1"},
		{"role behind the :tsquery key suffix", "?" + url.QueryEscape("role:tsquery") + "=secret"},
	}
	for _, tc := range filters {
		for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
			t.Run(method+" "+tc.description, func(t *testing.T) {
				helpers.DoAuthRequest(t, only+tc.query, map[string]interface{}{"name": name},
					method, token, http.StatusForbidden, "WFACLWriteOnlyFilter"+method, "is not readable on this table")
			})
		}
	}

	// PUT and PATCH employee_secret (write only, fields emp_id and ssn) filtered
	// by the listed ssn, with a value no row has. Expected: 403.
	// Why: fields says ssn may be written, which must not let a caller guess it.
	listed := base + "/prest-test/public/employee_secret?ssn=$eq.no-such-ssn"
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		helpers.DoAuthRequest(t, listed, map[string]interface{}{"ssn": "x"},
			method, token, http.StatusForbidden, "WFACLListedFilter"+method, "is not readable on this table")
	}

	// Read through the unrestricted test server. Expected: the row still exists.
	status, body := writeFieldsRaw(t, openOnly+writeFieldsNameFilter(name), nil, http.MethodGet, token)
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, body, secret)
}
