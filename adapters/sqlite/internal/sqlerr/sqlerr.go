package sqlerr

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ncruces/go-sqlite3"

	"github.com/prest/prest/v2/dberr"
)

type unavailableError struct {
	code sqlite3.ExtendedErrorCode
}

func (e *unavailableError) Error() string {
	return fmt.Sprintf("%v (sqlite error %d)", dberr.ErrUnavailable, uint32(e.code))
}

func (e *unavailableError) Unwrap() []error { return []error{dberr.ErrUnavailable, e.code} }

var constraintKinds = map[sqlite3.ExtendedErrorCode]dberr.IntegrityKind{
	sqlite3.CONSTRAINT_UNIQUE:     dberr.IntegrityUnique,
	sqlite3.CONSTRAINT_PRIMARYKEY: dberr.IntegrityUnique,
	sqlite3.CONSTRAINT_ROWID:      dberr.IntegrityUnique,
	sqlite3.CONSTRAINT_NOTNULL:    dberr.IntegrityNotNull,
	sqlite3.CONSTRAINT_CHECK:      dberr.IntegrityCheck,
	sqlite3.CONSTRAINT_FOREIGNKEY: dberr.IntegrityForeignKey,
	sqlite3.CONSTRAINT_TRIGGER:    dberr.IntegrityTriggeredChange,
}

var unusableFileCodes = map[sqlite3.ExtendedErrorCode]bool{
	sqlite3.READONLY_DBMOVED:  true,
	sqlite3.READONLY_RECOVERY: true,
	sqlite3.READONLY_CANTLOCK: true,
	sqlite3.READONLY_CANTINIT: true,
	sqlite3.READONLY_ROLLBACK: true,
}

func Wrap(ctx context.Context, err error) error {
	if err == nil || isMapped(err) {
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	code, ok := extendedCode(err)
	if !ok {
		return err
	}
	switch code.Code() {
	case sqlite3.BUSY, sqlite3.LOCKED, sqlite3.CANTOPEN, sqlite3.IOERR, sqlite3.NOTADB,
		sqlite3.CORRUPT, sqlite3.FULL, sqlite3.PROTOCOL, sqlite3.PERM, sqlite3.NOMEM:
		return &unavailableError{code: code}
	case sqlite3.READONLY, sqlite3.AUTH:
		if unusableFileCodes[code] {
			return &unavailableError{code: code}
		}
		return &dberr.IntegrityError{Kind: dberr.IntegrityPrivilege}
	case sqlite3.CONSTRAINT:
		if kind, ok := constraintKinds[code]; ok {
			return &dberr.IntegrityError{Kind: kind}
		}
		return &dberr.IntegrityError{Kind: dberr.IntegrityOther}
	case sqlite3.ERROR:
		return statementError(err, code)
	default:
		return fmt.Errorf("sqlite error %d", uint32(code))
	}
}

func IsStatement(err error) bool {
	code, ok := extendedCode(err)
	return ok && code.Code() == sqlite3.ERROR
}

func isMapped(err error) bool {
	return errors.Is(err, dberr.ErrUnavailable) ||
		errors.Is(err, dberr.ErrIntegrityViolation) ||
		errors.Is(err, dberr.ErrRelationNotFound) ||
		errors.Is(err, dberr.ErrTooManyRows)
}

func extendedCode(err error) (sqlite3.ExtendedErrorCode, bool) {
	var code sqlite3.ExtendedErrorCode
	ok := errors.As(err, &code)
	return code, ok
}

func statementError(err error, code sqlite3.ExtendedErrorCode) error {
	text := code.Error()
	var detailed *sqlite3.Error
	if errors.As(err, &detailed) {
		text = detailed.Error()
	}
	text = strings.TrimPrefix(text, "sqlite3: ")
	text = strings.TrimPrefix(text, "SQL logic error: ")
	switch {
	case strings.HasPrefix(text, "no such table"):
		return fmt.Errorf("%w: %s", dberr.ErrRelationNotFound, text)
	case strings.HasPrefix(text, "cannot modify ") && strings.HasSuffix(text, "because it is a view"):
		return &dberr.IntegrityError{Kind: dberr.IntegrityViewNotWritable}
	default:
		return errors.New(text)
	}
}
