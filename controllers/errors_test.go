package controllers

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/prest/prest/v2/dberr"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJsonError(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	jsonError(rec, "something failed", http.StatusTeapot)

	require.Equal(t, http.StatusTeapot, rec.Code)
	require.Equal(t, `{"error":"something failed"}`+"\n", rec.Body.String())
}

// A message carrying a double quote used to be interpolated straight into the
// body, producing JSON a client cannot parse. Escaping keeps the body valid
// whatever the message contains.
func TestJSONError_EscapesMessage(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	jsonError(rec, `invalid value for parameter "slug"`, http.StatusBadRequest)

	require.Equal(t, http.StatusBadRequest, rec.Code)

	var body struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "body must be valid JSON")
	require.Equal(t, `invalid value for parameter "slug"`, body.Error)
}

// dialError is what database/sql surfaces when the server refuses a
// connection; its text carries host:port, which must not reach clients.
func dialError() error {
	return &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("10.0.0.5"), Port: 5432}, Err: syscall.ECONNREFUSED}
}

func requireNoAddressLeak(t *testing.T, body string) {
	t.Helper()
	for _, s := range []string{"10.0.0.5", "5432", "dial"} {
		require.NotContains(t, body, s)
	}
}

// publicError hides connection details and flags the outage; other errors pass through.
func TestPublicError(t *testing.T) {
	t.Parallel()

	msg, unavailable := publicError(fmt.Errorf("select: %w", dialError()))
	require.True(t, unavailable)
	require.Equal(t, "database unavailable", msg)

	msg, unavailable = publicError(errors.New("bad column"))
	require.False(t, unavailable)
	require.Equal(t, "bad column", msg)
}

// sqlStateError mimics a driver error with a SQLSTATE (as *pq.Error does) whose
// text names the hidden table, its constraint, column and key value.
type sqlStateError struct{ code string }

func (e sqlStateError) SQLState() string { return e.code }
func (e sqlStateError) Error() string {
	return `pq: insert or update on table "atk_hidden_child" violates constraint "atk_hidden_child_secret_col_fkey" Key (secret_col)=(424242)`
}

var integrityLeaks = []string{"atk_hidden_child", "atk_hidden_child_secret_col_fkey", "secret_col", "424242", "pq:"}

// S34: an integrity-constraint error answers 400 with a fixed message per
// category; the driver text, which names tables, constraints, columns and key
// values the caller may not read, never reaches the response.
func TestIntegrityViolationMessageNamesNoTable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		code string
		msg  string
	}{
		{"23503", "the write violates a foreign key constraint"},
		{"23001", "the write violates a foreign key constraint"},
		{"23505", "the write violates a unique constraint"},
		{"23502", "the write violates a not-null constraint"},
		{"23514", "the write violates a check constraint"},
		{"23P01", "the write violates an exclusion constraint"},
		{"23999", "the write violates an integrity constraint"},
	}
	for _, tc := range cases {
		err := fmt.Errorf("insert: %w", sqlStateError{tc.code})

		rec := httptest.NewRecorder()
		writeStatementError(rec, err, "public", "parent", "table not found: ", "could not perform InsertInTables: ")
		require.Equal(t, http.StatusBadRequest, rec.Code, tc.code)
		var body struct {
			Error string `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), tc.code)
		require.Equal(t, "could not perform InsertInTables: "+tc.msg, body.Error, tc.code)
		for _, leak := range integrityLeaks {
			require.NotContains(t, rec.Body.String(), leak, tc.code)
		}

		msg, unavailable := publicError(err)
		require.False(t, unavailable, tc.code)
		require.Equal(t, tc.msg, msg, tc.code)
	}

	// A typed integrity error from an adapter (MySQL) maps the same way.
	msg, unavailable := publicError(fmt.Errorf("batch: %w", &dberr.IntegrityError{Kind: dberr.IntegrityUnique}))
	require.False(t, unavailable)
	require.Equal(t, "the write violates a unique constraint", msg)

	// A kind this package does not know still fails closed to the generic text.
	msg, _ = publicError(&dberr.IntegrityError{Kind: dberr.IntegrityKind(99)})
	require.Equal(t, "the write violates an integrity constraint", msg)

	// Regression: other database errors keep their text and statuses.
	status, text := statusFor(errors.New(`pq: invalid input syntax for type integer: "abc"`), "public", "parent")
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, `pq: invalid input syntax for type integer: "abc"`, text)
	status, text = statusFor(fmt.Errorf("x: %w", dberr.ErrRelationNotFound), "public", "parent")
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, "x: relation not found", text)
	status, text = statusFor(dialError(), "public", "parent")
	require.Equal(t, http.StatusServiceUnavailable, status)
	require.Equal(t, "database unavailable", text)
}

// pqRefusal mimics a *pq.Error outside class 23 whose text names a hidden
// view, policy, relation or column.
type pqRefusal struct{ code, msg string }

func (e pqRefusal) SQLState() string { return e.code }
func (e pqRefusal) Error() string    { return e.msg }

// S40: write refusals with SQLSTATE class 44, class 27, 42501, 55000 or 0A000
// answer 400 with a fixed text; the names in the driver text never reach the
// response. Trigger text, missing relations and cast errors keep their mapping.
func TestWriteErrorsOutsideIntegrityClassUseFixedText(t *testing.T) {
	t.Parallel()

	leaks := []string{"atk3_hidden_filter", "atk3_rls_base", "refusal_hidden_distinct", "refusal_base", "pq:"}
	cases := []struct {
		name string
		err  pqRefusal
		msg  string
	}{
		{"view check option", pqRefusal{"44000", `pq: new row violates check option for view "atk3_hidden_filter"`}, "the write violates a view check option"},
		{"triggered data change", pqRefusal{"27000", `pq: tuple to be updated was already modified by an operation triggered by the current command on "atk3_hidden_filter"`}, "the write conflicts with a triggered data change"},
		{"row-level security", pqRefusal{"42501", `pq: new row violates row-level security policy for table "atk3_rls_base"`}, "the database denied the operation"},
		{"view not writable, relation form", pqRefusal{"55000", `pq: cannot insert into view "refusal_hidden_distinct"`}, "the target cannot be written"},
		{"view not writable, column form", pqRefusal{"0A000", `pq: cannot insert into column "name" of view "refusal_hidden_distinct"`}, "the target cannot be written"},
	}
	for _, tc := range cases {
		err := fmt.Errorf("insert: %w", tc.err)

		rec := httptest.NewRecorder()
		writeStatementError(rec, err, "public", "refusal_rw", "table not found: ", "could not perform InsertInTables: ")
		require.Equal(t, http.StatusBadRequest, rec.Code, tc.name)
		var body struct {
			Error string `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), tc.name)
		require.Equal(t, "could not perform InsertInTables: "+tc.msg, body.Error, tc.name)
		for _, leak := range leaks {
			require.NotContains(t, rec.Body.String(), leak, tc.name)
		}

		msg, unavailable := publicError(err)
		require.False(t, unavailable, tc.name)
		require.Equal(t, tc.msg, msg, tc.name)
	}

	// MySQL's typed refusals map to the same texts.
	for kind, want := range map[dberr.IntegrityKind]string{
		dberr.IntegrityViewCheck:       "the write violates a view check option",
		dberr.IntegrityPrivilege:       "the database denied the operation",
		dberr.IntegrityTriggeredChange: "the write conflicts with a triggered data change",
		dberr.IntegrityViewInvalid:     "the view cannot be used",
		dberr.IntegrityViewNotWritable: "the target cannot be written",
	} {
		status, text := statusFor(fmt.Errorf("batch: %w", &dberr.IntegrityError{Kind: kind}), "public", "refusal_rw")
		require.Equal(t, http.StatusBadRequest, status, want)
		require.Equal(t, want, text)
	}

	// Pin: trigger text (P0001) passes through verbatim (S44).
	trigger := pqRefusal{"P0001", "pq: refusal trigger says no"}
	status, text := statusFor(trigger, "public", "refusal_rw")
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "pq: refusal trigger says no", text)

	// Pin: a MySQL 1142 refusal stays 404 relation not found.
	rec := httptest.NewRecorder()
	writeStatementError(rec, fmt.Errorf("%w", dberr.ErrRelationNotFound), "public", "refusal_rw", "table not found: ", "could not perform InsertInTables: ")
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, `{"error":"table not found: relation not found"}`, rec.Body.String())

	// Pin: a cast error (22P02) passes through.
	cast := pqRefusal{"22P02", `pq: invalid input syntax for type integer: "abc"`}
	status, text = statusFor(cast, "public", "refusal_rw")
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, `pq: invalid input syntax for type integer: "abc"`, text)
}

func TestStatusFor(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		err    error
		status int
		msg    string
	}{
		{"nil", nil, http.StatusOK, ""},
		{"sentinel unavailable", dberr.ErrUnavailable, http.StatusServiceUnavailable, "database unavailable"},
		{"wrapped unavailable", fmt.Errorf("query: %w", dberr.ErrUnavailable), http.StatusServiceUnavailable, "database unavailable"},
		{"net op error", dialError(), http.StatusServiceUnavailable, "database unavailable"},
		{"relation sentinel", fmt.Errorf("x: %w", dberr.ErrRelationNotFound), http.StatusNotFound, "x: relation not found"},
		{"pq relation", errors.New(`pq: relation "public.users" does not exist`), http.StatusNotFound, `pq: relation "public.users" does not exist`},
		{"plain", errors.New("syntax error"), http.StatusBadRequest, "syntax error"},
	} {
		status, msg := statusFor(tc.err, "public", "users")
		require.Equal(t, tc.status, status, tc.name)
		require.Equal(t, tc.msg, msg, tc.name)
	}
}
