package sqlerr

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"syscall"
	"testing"
	"unsafe"

	"github.com/ncruces/go-sqlite3"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/dberr"
)

const secretPath = "/srv/private/shop.db"

// driverError builds the driver's struct form of an error. Its fields are
// private and only a real connection fills them, which unit tests never open.
func driverError(t *testing.T, code sqlite3.ExtendedErrorCode, msg string, sys error) *sqlite3.Error {
	t.Helper()
	e := &sqlite3.Error{}
	set := func(name string, value any) {
		field := reflect.ValueOf(e).Elem().FieldByName(name)
		require.True(t, field.IsValid(), "sqlite3.Error has no field %q", name)
		reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().
			Set(reflect.ValueOf(value).Convert(field.Type()))
	}
	set("code", uint32(code))
	set("msg", msg)
	if sys != nil {
		set("sys", sys)
	}
	return e
}

func extended(code sqlite3.ErrorCode) sqlite3.ExtendedErrorCode { return code.ExtendedCode() }

func TestWrap_MapsEveryCodeInBothForms(t *testing.T) {
	t.Parallel()
	const none = dberr.IntegrityNone
	tests := []struct {
		name        string
		code        sqlite3.ExtendedErrorCode
		unavailable bool
		kind        dberr.IntegrityKind
		text        string
	}{
		{"busy", extended(sqlite3.BUSY), true, none, "database unavailable (sqlite error 5)"},
		{"busy snapshot", sqlite3.BUSY_SNAPSHOT, true, none, "database unavailable (sqlite error 517)"},
		{"locked", extended(sqlite3.LOCKED), true, none, "database unavailable (sqlite error 6)"},
		{"cannot open", extended(sqlite3.CANTOPEN), true, none, "database unavailable (sqlite error 14)"},
		{"io", extended(sqlite3.IOERR), true, none, "database unavailable (sqlite error 10)"},
		{"io read", sqlite3.IOERR_READ, true, none, "database unavailable (sqlite error 266)"},
		{"not a database", extended(sqlite3.NOTADB), true, none, "database unavailable (sqlite error 26)"},
		{"corrupt", extended(sqlite3.CORRUPT), true, none, "database unavailable (sqlite error 11)"},
		{"full", extended(sqlite3.FULL), true, none, "database unavailable (sqlite error 13)"},
		{"protocol", extended(sqlite3.PROTOCOL), true, none, "database unavailable (sqlite error 15)"},
		{"perm", extended(sqlite3.PERM), true, none, "database unavailable (sqlite error 3)"},
		{"no memory", extended(sqlite3.NOMEM), true, none, "database unavailable (sqlite error 7)"},

		{"file moved or removed", sqlite3.READONLY_DBMOVED, true, none, "database unavailable (sqlite error 1032)"},
		{"wal recovery refused", sqlite3.READONLY_RECOVERY, true, none, "database unavailable (sqlite error 264)"},
		{"wal lock refused", sqlite3.READONLY_CANTLOCK, true, none, "database unavailable (sqlite error 520)"},
		{"wal index not initialised", sqlite3.READONLY_CANTINIT, true, none, "database unavailable (sqlite error 1288)"},
		{"hot journal not rolled back", sqlite3.READONLY_ROLLBACK, true, none, "database unavailable (sqlite error 776)"},

		{"read-only", extended(sqlite3.READONLY), false, dberr.IntegrityPrivilege, "insufficient privilege"},
		{"read-only directory", sqlite3.READONLY_DIRECTORY, false, dberr.IntegrityPrivilege, "insufficient privilege"},
		{"authorizer", extended(sqlite3.AUTH), false, dberr.IntegrityPrivilege, "insufficient privilege"},
		{"unique", sqlite3.CONSTRAINT_UNIQUE, false, dberr.IntegrityUnique, "unique constraint violation"},
		{"primary key", sqlite3.CONSTRAINT_PRIMARYKEY, false, dberr.IntegrityUnique, "unique constraint violation"},
		{"rowid", sqlite3.CONSTRAINT_ROWID, false, dberr.IntegrityUnique, "unique constraint violation"},
		{"not null", sqlite3.CONSTRAINT_NOTNULL, false, dberr.IntegrityNotNull, "not-null constraint violation"},
		{"check", sqlite3.CONSTRAINT_CHECK, false, dberr.IntegrityCheck, "check constraint violation"},
		{"foreign key", sqlite3.CONSTRAINT_FOREIGNKEY, false, dberr.IntegrityForeignKey, "foreign key constraint violation"},
		{"trigger", sqlite3.CONSTRAINT_TRIGGER, false, dberr.IntegrityTriggeredChange, "triggered data change violation"},
		{"datatype", sqlite3.CONSTRAINT_DATATYPE, false, dberr.IntegrityOther, "integrity constraint violation"},
		{"plain constraint", extended(sqlite3.CONSTRAINT), false, dberr.IntegrityOther, "integrity constraint violation"},

		{"interrupt", extended(sqlite3.INTERRUPT), false, none, "sqlite error 9"},
		{"too big", extended(sqlite3.TOOBIG), false, none, "sqlite error 18"},
		{"mismatch", extended(sqlite3.MISMATCH), false, none, "sqlite error 20"},
		{"misuse", extended(sqlite3.MISUSE), false, none, "sqlite error 21"},
		{"abort", sqlite3.ABORT_ROLLBACK, false, none, "sqlite error 516"},
	}
	for _, tt := range tests {
		forms := map[string]error{
			"bare code":      tt.code,
			"driver struct":  driverError(t, tt.code, "driver text naming "+secretPath, nil),
			"wrapped struct": fmt.Errorf("outer: %w", driverError(t, tt.code, secretPath, nil)),
		}
		for form, raw := range forms {
			t.Run(tt.name+"/"+form, func(t *testing.T) {
				t.Parallel()
				got := Wrap(context.Background(), raw)
				require.EqualError(t, got, tt.text)
				require.Equal(t, tt.unavailable, errors.Is(got, dberr.ErrUnavailable))
				require.Equal(t, tt.kind, dberr.Integrity(got))
				require.NotErrorIs(t, got, dberr.ErrRelationNotFound)
				require.False(t, IsStatement(raw))
				require.Same(t, got, Wrap(context.Background(), got), "a mapped error passes through")
			})
		}
	}
}

func TestWrap_UnavailableKeepsItsCode(t *testing.T) {
	t.Parallel()
	busy := Wrap(context.Background(), driverError(t, sqlite3.BUSY_SNAPSHOT, "locked", nil))
	require.ErrorIs(t, busy, sqlite3.BUSY)
	require.NotErrorIs(t, busy, sqlite3.LOCKED)

	notADB := Wrap(context.Background(), extended(sqlite3.NOTADB))
	require.ErrorIs(t, notADB, sqlite3.NOTADB)
	require.NotErrorIs(t, notADB, sqlite3.BUSY)
}

func TestWrap_StatementErrorsKeepTheirText(t *testing.T) {
	t.Parallel()
	code := extended(sqlite3.ERROR)
	tests := []struct {
		name     string
		err      error
		text     string
		notFound bool
		kind     dberr.IntegrityKind
	}{
		{"no such column", driverError(t, code, "no such column: nope", nil), "no such column: nope", false, dberr.IntegrityNone},
		{"no such table", driverError(t, code, "no such table: main.nope", nil), "relation not found: no such table: main.nope", true, dberr.IntegrityNone},
		{"wrapped no such table", fmt.Errorf("query: %w", driverError(t, code, "no such table: t", nil)), "relation not found: no such table: t", true, dberr.IntegrityNone},
		{"write to a view", driverError(t, code, "cannot modify totals because it is a view", nil), "target not writable", false, dberr.IntegrityViewNotWritable},
		{"column named like the table message", driverError(t, code, "no such column: no such table: x", nil), "no such column: no such table: x", false, dberr.IntegrityNone},
		{"column named like the view message", driverError(t, code, "no such column: because it is a view", nil), "no such column: because it is a view", false, dberr.IntegrityNone},
		{"extended code", driverError(t, sqlite3.ERROR_MISSING_COLLSEQ, "no such collation sequence: x", nil), "no such collation sequence: x", false, dberr.IntegrityNone},
		{"no message", driverError(t, code, "", nil), "SQL logic error", false, dberr.IntegrityNone},
		{"bare extended code", code, "SQL logic error", false, dberr.IntegrityNone},
		{"bare primary code", sqlite3.ERROR, "SQL logic error", false, dberr.IntegrityNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.True(t, IsStatement(tt.err))
			got := Wrap(context.Background(), tt.err)
			require.EqualError(t, got, tt.text)
			require.Equal(t, tt.notFound, errors.Is(got, dberr.ErrRelationNotFound))
			require.Equal(t, tt.kind, dberr.Integrity(got))
			require.NotErrorIs(t, got, dberr.ErrUnavailable)
			require.False(t, IsStatement(got), "only a raw driver error is a statement error")
			require.Same(t, got, Wrap(context.Background(), got))
		})
	}
}

func TestWrap_NeverShowsTheFilePath(t *testing.T) {
	t.Parallel()
	sys := &fs.PathError{Op: "open", Path: secretPath, Err: syscall.EACCES}
	for _, code := range []sqlite3.ExtendedErrorCode{
		extended(sqlite3.CANTOPEN), sqlite3.CANTOPEN_ISDIR, extended(sqlite3.IOERR), sqlite3.IOERR_READ,
	} {
		raw := driverError(t, code, "", sys)
		require.Contains(t, raw.Error(), secretPath, "the driver text has the path")
		got := Wrap(context.Background(), raw)
		require.ErrorIs(t, got, dberr.ErrUnavailable)
		require.NotContains(t, got.Error(), secretPath)
		require.NotContains(t, fmt.Sprintf("%+v", got), secretPath)
		var pathErr *fs.PathError
		require.False(t, errors.As(got, &pathErr), "the cause must not be reachable")
	}
}

func TestWrap_PassThrough(t *testing.T) {
	t.Parallel()
	require.NoError(t, Wrap(context.Background(), nil))
	require.False(t, IsStatement(nil))

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, Wrap(cancelled, nil))

	mapped := []error{
		dberr.ErrUnavailable,
		fmt.Errorf("%w: no such table: x", dberr.ErrRelationNotFound),
		dberr.ErrTooManyRows,
		&dberr.IntegrityError{Kind: dberr.IntegrityCheck},
	}
	for _, err := range mapped {
		require.Equal(t, err, Wrap(cancelled, err))
		require.False(t, IsStatement(err))
	}

	other := errors.New("not from the driver")
	require.Equal(t, other, Wrap(context.Background(), other))
	require.Equal(t, driver.ErrBadConn, Wrap(context.Background(), driver.ErrBadConn))
	require.False(t, IsStatement(other))
}

func TestWrap_DoneContextWins(t *testing.T) {
	t.Parallel()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithTimeout(context.Background(), 0)
	defer stop()

	for _, raw := range []error{
		extended(sqlite3.INTERRUPT),
		driverError(t, extended(sqlite3.BUSY), "database is locked", nil),
		errors.New("anything else"),
	} {
		require.Equal(t, context.Canceled, Wrap(cancelled, raw))
		require.Equal(t, context.DeadlineExceeded, Wrap(expired, raw))
	}
}
