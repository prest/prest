package postgres

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

const leakyErrMsg = "dial postgres://u:s3cr3tPW@db:5432/x password=s3cr3tPW"

// logErr must hide DSN and password values at every level.
func TestLogErrRedacts(t *testing.T) {
	for _, lvl := range []slog.Level{slog.LevelError, slog.LevelInfo, slog.LevelWarn} {
		logs := captureDebugLogs(t)
		logErr(lvl, "boom", errors.New(leakyErrMsg))
		out := logs()
		require.NotContains(t, out, "s3cr3tPW")
		require.Contains(t, out, "password=***")
		require.Contains(t, out, "u:***@")
	}
}

// A prepare failure in insert() is logged redacted while the caller still gets the raw error.
func TestInsertPrepareErrorLogIsRedacted(t *testing.T) {
	logs := captureDebugLogs(t)
	adapter, mock := withSQLMock(t)
	mock.ExpectBegin()
	mock.ExpectPrepare("INSERT INTO").WillReturnError(errors.New(leakyErrMsg))
	mock.ExpectRollback()

	sc := adapter.Insert(`INSERT INTO "test"."public"."users"("name") VALUES($1)`, "alice")

	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "s3cr3tPW")
	out := logs()
	require.NotContains(t, out, "s3cr3tPW")
	require.Contains(t, out, "password=***")
	require.Contains(t, out, "u:***@")
}

// The insert() debug line carries only the parameter count, never SQL text or values.
func TestInsertDebugLogOmitsSQL(t *testing.T) {
	logs := captureDebugLogs(t)
	adapter, mock := withSQLMock(t)
	mock.ExpectBegin()
	mock.ExpectPrepare("INSERT INTO").
		ExpectQuery().
		WithArgs("hunter2").
		WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).AddRow(int64(1), []byte(`{}`)))
	mock.ExpectCommit()

	sc := adapter.Insert(`INSERT INTO "test"."public"."users"("pw_marker_col") VALUES($1)`, "hunter2")

	require.NoError(t, sc.Err())
	out := logs()
	require.NotContains(t, out, "pw_marker_col")
	require.NotContains(t, out, "hunter2")
	require.Contains(t, out, "parameter_count=1")
}
