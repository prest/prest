package mysql_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
)

// A write script whose first statement is a SELECT carrying an executable
// comment (/*!40001 ... */) is not a write MySQL can run as one: it used to
// stream every row and answer 200 {"rows_affected":0}. It is now refused,
// while a plain INSERT script still runs. Runs on the queries server, which
// imports testdata/queries.
func TestMySQLExecutableCommentWriteRefused(t *testing.T) {
	t.Parallel()
	base := helpers.QueriesServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")

	// POST a write script that hides SELECT behind an executable comment.
	// Expected to fail with 400 "could not execute sql" and run nothing.
	helpers.DoAuthRequest(t, base+"/_QUERIES/max_rows/exec_comment", nil,
		http.MethodPost, token, http.StatusBadRequest, "ExecCommentRefused",
		"could not execute sql")

	// POST the ordinary bound INSERT script (it falls back to an allowlisted
	// keyword). Expected to succeed with rows_affected 1.
	name := helpers.UniqueName(t, "execcomment")
	t.Cleanup(func() {
		helpers.DoAuthRequest(t, base+"/_QUERIES/fulltable/delete_bound?field1="+url.QueryEscape(name),
			nil, http.MethodDelete, token, http.StatusOK, "ExecCommentCleanup")
	})
	helpers.DoAuthRequest(t,
		base+"/_QUERIES/fulltable/write_bound?field1="+url.QueryEscape(name)+"&field2=x",
		nil, http.MethodPost, token, http.StatusOK, "ExecCommentBoundInsert",
		`"rows_affected":1`)
}
