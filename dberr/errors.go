package dberr

import (
	"database/sql/driver"
	"errors"
	"net"
	"strings"
	"syscall"
)

// ErrRelationNotFound is returned when a statement targets a table or view
// that does not exist. MySQL error 1146 is wrapped with this sentinel.
// Postgres keeps its driver string ("pq: relation ... does not exist"); the
// CRUD handler treats both as HTTP 404.
var ErrRelationNotFound = errors.New("relation not found")

// ErrUnavailable marks a failure to reach the database (refused, reset, bad
// connection). Handlers answer 503 without the driver text.
var ErrUnavailable = errors.New("database unavailable")

var ErrIntegrityViolation = errors.New("integrity constraint violation")

var ErrTooManyRows = errors.New("result exceeds the maximum number of rows")

var ErrValue = errors.New("value does not fit the column")

type ValueError struct {
	Err error
}

func (e *ValueError) Error() string { return e.Err.Error() }

func (e *ValueError) Unwrap() error { return e.Err }

func (e *ValueError) Is(target error) bool { return target == ErrValue }

var ErrTimeout = errors.New("statement timed out")

type TimeoutError struct {
	Err error
}

func (e *TimeoutError) Error() string { return e.Err.Error() }

func (e *TimeoutError) Unwrap() error { return e.Err }

func (e *TimeoutError) Is(target error) bool { return target == ErrTimeout }

type IntegrityKind int

const (
	IntegrityNone IntegrityKind = iota
	IntegrityForeignKey
	IntegrityUnique
	IntegrityNotNull
	IntegrityCheck
	IntegrityExclusion
	IntegrityOther
	IntegrityViewCheck
	IntegrityPrivilege
	IntegrityTriggeredChange
	IntegrityViewInvalid
	IntegrityViewNotWritable
)

var sqlStateKinds = map[string]IntegrityKind{
	"23503": IntegrityForeignKey,
	"23001": IntegrityForeignKey,
	"23505": IntegrityUnique,
	"23502": IntegrityNotNull,
	"23514": IntegrityCheck,
	"23P01": IntegrityExclusion,
}

type IntegrityError struct {
	Kind IntegrityKind
}

var integrityWords = map[IntegrityKind]string{
	IntegrityForeignKey:      "foreign key constraint violation",
	IntegrityUnique:          "unique constraint violation",
	IntegrityNotNull:         "not-null constraint violation",
	IntegrityCheck:           "check constraint violation",
	IntegrityExclusion:       "exclusion constraint violation",
	IntegrityViewCheck:       "view check option violation",
	IntegrityPrivilege:       "insufficient privilege",
	IntegrityTriggeredChange: "triggered data change violation",
	IntegrityViewInvalid:     "invalid view",
	IntegrityViewNotWritable: "target not writable",
}

func (e *IntegrityError) Error() string {
	if word, ok := integrityWords[e.Kind]; ok {
		return word
	}
	return ErrIntegrityViolation.Error()
}

func (e *IntegrityError) Is(target error) bool {
	return target == ErrIntegrityViolation
}

func Integrity(err error) IntegrityKind {
	if err == nil {
		return IntegrityNone
	}
	var ie *IntegrityError
	if errors.As(err, &ie) {
		return ie.Kind
	}
	var coded interface{ SQLState() string }
	if !errors.As(err, &coded) {
		return IntegrityNone
	}
	return sqlStateKind(coded.SQLState())
}

var refusalStateKinds = map[string]IntegrityKind{
	"42501": IntegrityPrivilege,
	"55000": IntegrityViewNotWritable,
	"0A000": IntegrityViewNotWritable,
}

var refusalClassKinds = map[string]IntegrityKind{
	"44": IntegrityViewCheck,
	"27": IntegrityTriggeredChange,
}

func sqlStateKind(code string) IntegrityKind {
	if kind, ok := refusalStateKinds[code]; ok {
		return kind
	}
	if len(code) >= 2 {
		if kind, ok := refusalClassKinds[code[:2]]; ok {
			return kind
		}
	}
	if !strings.HasPrefix(code, "23") {
		return IntegrityNone
	}
	if kind, ok := sqlStateKinds[code]; ok {
		return kind
	}
	return IntegrityOther
}

func IsIntegrityViolation(err error) bool {
	return Integrity(err) != IntegrityNone
}

// IsUnavailable reports connection-level failures from any engine: the
// sentinel, stdlib network errors (dial, DNS, dial timeouts), and
// driver.ErrBadConn. A bare context.DeadlineExceeded is not included: it is a
// slow statement, not an unreachable database.
func IsUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrUnavailable) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return true
	}
	var dns *net.DNSError
	return errors.As(err, &dns)
}
