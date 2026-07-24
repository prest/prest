package controllers

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/prest/prest/v2/dberr"
	"log/slog"
	"net/http"

	"github.com/prest/prest/v2/internal/logsafe"
	"github.com/prest/prest/v2/queryguard"
)

var (
	ErrUserNotFound            = errors.New(unf)
	ErrUnknownEncryptAlgorithm = errors.New("unknown encrypt algorithm")
	ErrAuthDialectMissing      = errors.New("auth: no SQL dialect configured")
	jsonErrorMsg               = `{"error":"%s"}`
)

const (
	unf = "user not found"
	// unavailableMsg replaces driver text on connection failures, which
	// carries the database host:port.
	unavailableMsg = "database unavailable"
)

// jsonError writes message as a JSON error body.
//
// The message is escaped rather than interpolated raw: a message containing a
// double quote — or any control character — would otherwise emit a body that is
// not valid JSON, which clients cannot parse to discover what went wrong.
func jsonError(writer http.ResponseWriter, message string, status int) {
	encoded, err := json.Marshal(message)
	if err != nil {
		// Marshalling a string is not expected to fail; fall back to a fixed,
		// certainly-valid body rather than emitting an unchecked one.
		http.Error(writer, fmt.Sprintf(jsonErrorMsg, "request failed"), status)
		return
	}
	http.Error(writer, fmt.Sprintf(`{"error":%s}`, encoded), status)
}

// statusFor maps a statement error to its HTTP status and public message:
// connection failures are 503 with a fixed message, a missing relation is 404
// and anything else is 400 with the error text. A nil error is 200.
func statusFor(err error, schema, table string) (int, string) {
	if err == nil {
		return http.StatusOK, ""
	}
	msg, unavailable := publicMessage(err)
	switch {
	case unavailable:
		return http.StatusServiceUnavailable, msg
	case isRelationNotFound(err, schema, table):
		return http.StatusNotFound, msg
	default:
		return http.StatusBadRequest, msg
	}
}

var integrityMessages = map[dberr.IntegrityKind]string{
	dberr.IntegrityForeignKey: "the write violates a foreign key constraint",
	dberr.IntegrityUnique:     "the write violates a unique constraint",
	dberr.IntegrityNotNull:    "the write violates a not-null constraint",
	dberr.IntegrityCheck:      "the write violates a check constraint",
	dberr.IntegrityExclusion:  "the write violates an exclusion constraint",
	dberr.IntegrityOther:      "the write violates an integrity constraint",

	dberr.IntegrityViewCheck:       "the write violates a view check option",
	dberr.IntegrityPrivilege:       "the database denied the operation",
	dberr.IntegrityTriggeredChange: "the write conflicts with a triggered data change",
	dberr.IntegrityViewInvalid:     "the view cannot be used",
	dberr.IntegrityViewNotWritable: "the target cannot be written",
}

func publicMessage(err error) (msg string, unavailable bool) {
	if dberr.IsUnavailable(err) {
		return unavailableMsg, true
	}
	if k := dberr.Integrity(err); k != dberr.IntegrityNone {
		if text, ok := integrityMessages[k]; ok {
			return text, false
		}
		return integrityMessages[dberr.IntegrityOther], false
	}
	return err.Error(), false
}

// publicError returns the client-safe message for err: connection failures
// become unavailableMsg (cause logged redacted), anything else is unchanged.
func publicError(err error) (msg string, unavailable bool) {
	msg, unavailable = publicMessage(err)
	if unavailable {
		slog.Error(unavailableMsg, "err", logsafe.Error(err))
	}
	return msg, unavailable
}

// writeStatementError answers a failed statement using statusFor. The
// prefixes keep each endpoint's existing 404/400 messages; 503 never carries
// one and logs the redacted cause instead.
func writeStatementError(w http.ResponseWriter, err error, schema, table, notFoundPrefix, badRequestPrefix string) {
	status, msg := statusFor(err, schema, table)
	switch status {
	case http.StatusServiceUnavailable:
		slog.Error(unavailableMsg, "err", logsafe.Error(err))
	case http.StatusNotFound:
		msg = notFoundPrefix + msg
	default:
		msg = badRequestPrefix + msg
	}
	jsonError(w, msg, status)
}

// guardRejection is the body returned when Query Guard refuses a query. The rule
// is included so clients can tell which limit they hit without parsing prose.
type guardRejection struct {
	Error  string `json:"error"`
	Reason string `json:"reason"`
	Rule   string `json:"rule"`
}

// newGuardRejection renders a rejection as the payload shared by the REST and
// MCP error paths, so both report the same rule and reason.
func newGuardRejection(rejection *queryguard.RejectionError) guardRejection {
	return guardRejection{
		Error:  queryguard.ErrRejected.Error(),
		Reason: rejection.Reason,
		Rule:   rejection.Rule,
	}
}

// jsonGuardError answers a refused query with 422 Unprocessable Entity: the
// request is well formed and authorized, but its execution plan is not
// acceptable. That keeps it distinguishable from a malformed request (400) and
// from a permission denial (403).
func jsonGuardError(writer http.ResponseWriter, rejection *queryguard.RejectionError) {
	body, err := json.Marshal(newGuardRejection(rejection))
	if err != nil {
		jsonError(writer, rejection.Error(), http.StatusUnprocessableEntity)
		return
	}
	http.Error(writer, string(body), http.StatusUnprocessableEntity)
}
