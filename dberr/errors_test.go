package dberr

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

var dnsErr = &net.DNSError{Err: "no such host", Name: "db.invalid", IsNotFound: true}

// timeoutErr is a net.Error that reports a timeout, as a dial deadline does.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// sqlStateErr stands in for a driver error that exposes its SQLSTATE, as
// *pq.Error does.
type sqlStateErr struct{ code, msg string }

func (e sqlStateErr) Error() string    { return e.msg }
func (e sqlStateErr) SQLState() string { return e.code }

// S34: integrity-constraint errors are classified by their typed code, never by
// their text, so the HTTP layer can answer a fixed message per category.
func TestIntegrity(t *testing.T) {
	t.Parallel()

	leak := `pq: insert or update on table "atk_hidden_child" violates foreign key constraint "atk_fk"`
	cases := []struct {
		name string
		err  error
		want IntegrityKind
	}{
		{"nil", nil, IntegrityNone},
		{"foreign key 23503", fmt.Errorf("insert: %w", sqlStateErr{"23503", leak}), IntegrityForeignKey},
		{"restrict violation 23001", fmt.Errorf("delete: %w", sqlStateErr{"23001", leak}), IntegrityForeignKey},
		{"unique 23505", fmt.Errorf("insert: %w", sqlStateErr{"23505", leak}), IntegrityUnique},
		{"not null 23502", sqlStateErr{"23502", leak}, IntegrityNotNull},
		{"check 23514", sqlStateErr{"23514", leak}, IntegrityCheck},
		{"exclusion 23P01", sqlStateErr{"23P01", leak}, IntegrityExclusion},
		{"unknown class 23 code", sqlStateErr{"23999", leak}, IntegrityOther},
		{"typed integrity error", &IntegrityError{Kind: IntegrityUnique}, IntegrityUnique},
		{"wrapped typed integrity error", fmt.Errorf("batch: %w", &IntegrityError{Kind: IntegrityCheck}), IntegrityCheck},
		{"cast error 22P02", sqlStateErr{"22P02", "invalid input syntax"}, IntegrityNone},
		{"undefined table 42P01", sqlStateErr{"42P01", "relation does not exist"}, IntegrityNone},
		{"text alone never classifies", errors.New(leak), IntegrityNone},
		{"unavailable", ErrUnavailable, IntegrityNone},

		// S40: database refusals outside class 23 whose text names a hidden
		// view, policy, relation or column map by code to a fixed category.
		{"view check option 44000", fmt.Errorf("insert: %w", sqlStateErr{"44000", `pq: new row violates check option for view "atk3_hidden_filter"`}), IntegrityViewCheck},
		{"unlisted class 44 code", sqlStateErr{"44999", leak}, IntegrityViewCheck},
		{"triggered data change 27000", sqlStateErr{"27000", leak}, IntegrityTriggeredChange},
		{"unlisted class 27 code", sqlStateErr{"27999", leak}, IntegrityTriggeredChange},
		{"insufficient privilege 42501", sqlStateErr{"42501", `pq: new row violates row-level security policy for table "atk3_rls_base"`}, IntegrityPrivilege},
		{"object not in prerequisite state 55000", sqlStateErr{"55000", `pq: cannot insert into view "refusal_hidden_distinct"`}, IntegrityViewNotWritable},
		{"feature not supported 0A000", sqlStateErr{"0A000", `pq: cannot insert into column "name" of view "refusal_hidden_distinct"`}, IntegrityViewNotWritable},
		{"typed view check", &IntegrityError{Kind: IntegrityViewCheck}, IntegrityViewCheck},
		{"typed privilege", &IntegrityError{Kind: IntegrityPrivilege}, IntegrityPrivilege},
		{"typed triggered change", &IntegrityError{Kind: IntegrityTriggeredChange}, IntegrityTriggeredChange},
		{"typed view invalid", fmt.Errorf("x: %w", &IntegrityError{Kind: IntegrityViewInvalid}), IntegrityViewInvalid},
		{"typed view not writable", &IntegrityError{Kind: IntegrityViewNotWritable}, IntegrityViewNotWritable},

		// Only the exact 55000 and 0A000 codes map; their neighbours do not.
		{"lock not available 55006", sqlStateErr{"55006", leak}, IntegrityNone},
		{"0A001 is not 0A000", sqlStateErr{"0A001", leak}, IntegrityNone},
		{"other class 42 code 42000", sqlStateErr{"42000", leak}, IntegrityNone},
		{"undefined column 42703", sqlStateErr{"42703", `pq: column "nope" does not exist`}, IntegrityNone},
		{"raise exception P0001 passes through", sqlStateErr{"P0001", "trigger said no"}, IntegrityNone},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, Integrity(tc.err), tc.name)
		require.Equal(t, tc.want != IntegrityNone, IsIntegrityViolation(tc.err), tc.name)
	}
}

// S40: each refusal kind prints only its category, never the driver text.
func TestIntegrityErrorRefusalCategoryWords(t *testing.T) {
	t.Parallel()

	for kind, want := range map[IntegrityKind]string{
		IntegrityViewCheck:       "view check option violation",
		IntegrityPrivilege:       "insufficient privilege",
		IntegrityTriggeredChange: "triggered data change violation",
		IntegrityViewInvalid:     "invalid view",
		IntegrityViewNotWritable: "target not writable",
	} {
		err := fmt.Errorf("x: %w", &IntegrityError{Kind: kind})
		require.ErrorIs(t, err, ErrIntegrityViolation)
		require.Equal(t, "x: "+want, err.Error())
	}
}

func TestIntegrityErrorNamesOnlyItsCategory(t *testing.T) {
	t.Parallel()

	for kind, word := range map[IntegrityKind]string{
		IntegrityForeignKey: "foreign key",
		IntegrityUnique:     "unique",
		IntegrityNotNull:    "not-null",
		IntegrityCheck:      "check",
		IntegrityExclusion:  "exclusion",
		IntegrityOther:      "integrity",
		IntegrityNone:       "integrity",
	} {
		err := fmt.Errorf("x: %w", &IntegrityError{Kind: kind})
		require.ErrorIs(t, err, ErrIntegrityViolation)
		require.Equal(t, "x: "+word+" constraint violation", err.Error())
	}
	require.NotErrorIs(t, sqlStateErr{"23505", "dup"}, ErrIntegrityViolation)
}

func TestIsUnavailable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain", errors.New("syntax error"), false},
		{"relation not found", ErrRelationNotFound, false},
		{"sentinel", ErrUnavailable, true},
		{"wrapped sentinel", fmt.Errorf("query: %w", ErrUnavailable), true},
		{"bad conn", driver.ErrBadConn, true},
		{"refused", fmt.Errorf("x: %w", syscall.ECONNREFUSED), true},
		{"dial op error", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, true},
		// lib/pq dials with net.Dialer, so DNS failures and connect_timeout
		// both arrive as *net.OpError.
		{"dial dns error", fmt.Errorf("connect: %w", &net.OpError{Op: "dial", Net: "tcp", Err: dnsErr}), true},
		{"dial timeout", fmt.Errorf("connect: %w", &net.OpError{Op: "dial", Net: "tcp", Err: timeoutErr{}}), true},
		// A resolver error that is not wrapped in an OpError still means the
		// host cannot be reached.
		{"bare dns error", fmt.Errorf("lookup: %w", dnsErr), true},
		// A statement deadline is a slow query, not an outage; it keeps its
		// existing 400 mapping.
		{"context deadline", fmt.Errorf("query: %w", context.DeadlineExceeded), false},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, IsUnavailable(tc.err), tc.name)
	}
}

// ValueError marks the cause without changing its text, so today's messages stay.
func TestValueErrorKeepsTextAndCause(t *testing.T) {
	t.Parallel()

	cause := errors.New("Incorrect DATE value")
	err := fmt.Errorf("query: %w", &ValueError{Err: cause})

	if got, want := err.Error(), "query: Incorrect DATE value"; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
	if !errors.Is(err, ErrValue) || !errors.Is(err, cause) {
		t.Fatal("a ValueError must match ErrValue and its cause")
	}
	if errors.Is(cause, ErrValue) || errors.Is(err, ErrUnavailable) || IsIntegrityViolation(err) {
		t.Fatal("a ValueError must not match other classes")
	}
}

func TestTimeoutErrorKeepsTextAndCause(t *testing.T) {
	t.Parallel()

	cause := errors.New("Query execution was interrupted, maximum statement execution time exceeded")
	err := fmt.Errorf("read: %w", &TimeoutError{Err: cause})

	require.EqualError(t, err, "read: "+cause.Error())
	require.ErrorIs(t, err, ErrTimeout)
	require.ErrorIs(t, err, cause)
	require.NotErrorIs(t, err, ErrUnavailable)
	require.NotErrorIs(t, err, ErrValue)
	require.NotErrorIs(t, cause, ErrTimeout)
}
