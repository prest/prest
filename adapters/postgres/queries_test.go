package postgres

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/rowbudget"
	"github.com/stretchr/testify/require"
)

func TestGetScript_InvalidVerb(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	_, err := adapter.GetScript("ANY", "folder", "script")
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid http method")
}

func TestGetScript_MissingFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := defaultTestConf()
	cfg.QueriesPath = dir
	adapter := testAdapter(cfg)

	_, err := adapter.GetScript("GET", "missing", "script")
	require.Error(t, err)
	require.Contains(t, err.Error(), "could not load script")
}

// captureLogs redirects the default slog logger to a buffer for one test.
// Callers must not use t.Parallel().
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// GHSA-xj6f-2f2c-c73g: a script that cannot be loaded from disk must not put the
// queries directory's absolute path in the error. The path goes to the log, and
// the cause stays reachable through errors.Is/As.
// Not parallel: swaps the default slog logger.
func TestScriptFileErrors_HidePath(t *testing.T) {
	dir := t.TempDir()
	// A directory named like a script passes os.Stat and fails os.ReadFile.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "reports", "folder.read.sql"), 0o755))
	cfg := defaultTestConf()
	cfg.QueriesPath = dir
	adapter := testAdapter(cfg)

	var testCases = []struct {
		description string
		call        func() error
		want        string
	}{
		{"GetScript with a missing file", func() error {
			_, err := adapter.GetScript("GET", "reports", "nope")
			return err
		}, "could not load script reports/nope"},
		{"ResolveScript with a missing file", func() error {
			_, err := adapter.ResolveScript(context.Background(), "GET", "reports", "nope", "")
			return err
		}, "could not load script reports/nope"},
		{"ResolveScript with an unreadable file", func() error {
			_, err := adapter.ResolveScript(context.Background(), "GET", "reports", "folder", "")
			return err
		}, "could not load script reports/folder"},
		{"ParseScript with a missing file", func() error {
			_, _, err := adapter.ParseScript(filepath.Join(dir, "reports", "nope.read.sql"), nil)
			return err
		}, "could not read script nope.read.sql"},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			logs := captureLogs(t)
			err := tc.call()
			require.EqualError(t, err, tc.want)
			var pathErr *fs.PathError
			require.ErrorAs(t, err, &pathErr)
			require.Contains(t, logs.String(), dir)
		})
	}
}

// Database-backed scripts: driver errors name socket and certificate paths, and
// hosts, so they get the same treatment as file errors.
// Not parallel: swaps the default slog logger and the connect function.
func TestResolveScriptDatabase_HidesDriverError(t *testing.T) {
	queries := config.QueriesConf{Storage: config.QueriesStorageDatabase, Schema: "public", Table: "prest_queries"}

	t.Run("query failure over a unix socket", func(t *testing.T) {
		const socket = "/var/run/postgresql/.s.PGSQL.5432"
		logs := captureLogs(t)
		adapter, mock := withSQLMock(t)
		adapter.cfg.QueriesConf = queries
		mock.ExpectQuery(`SELECT read_sql`).
			WillReturnError(&fs.PathError{Op: "dial unix", Path: socket, Err: fs.ErrNotExist})

		_, err := adapter.ResolveScript(context.Background(), "GET", "reports", "nope", "")
		require.EqualError(t, err, "could not load script reports/nope")
		require.ErrorIs(t, err, fs.ErrNotExist)
		require.Contains(t, logs.String(), socket)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("connection failure naming a certificate file", func(t *testing.T) {
		const msg = "open /etc/prest/client.crt: no such file or directory password=hunter2"
		logs := captureLogs(t)
		adapter := withFailingDBConnect(t, msg)
		adapter.cfg.QueriesConf = queries

		_, err := adapter.ResolveScript(context.Background(), "GET", "reports", "nope", "")
		require.EqualError(t, err, "could not load script reports/nope")
		require.ErrorContains(t, errors.Unwrap(err), "/etc/prest/client.crt")
		require.Contains(t, logs.String(), "/etc/prest/client.crt")
		require.NotContains(t, logs.String(), "hunter2")
	})
}

func TestGetScript_Success(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	folder := filepath.Join(dir, "queries")
	require.NoError(t, os.MkdirAll(folder, 0o755))
	scriptPath := filepath.Join(folder, "list.read.sql")
	require.NoError(t, os.WriteFile(scriptPath, []byte("SELECT 1"), 0o644))

	cfg := defaultTestConf()
	cfg.QueriesPath = dir
	adapter := testAdapter(cfg)

	got, err := adapter.GetScript("GET", "queries", "list")
	require.NoError(t, err)
	require.Equal(t, scriptPath, got)
}

// TestGetScript_RejectsTraversal keeps the path barrier inside the adapter
// rather than relying on the controller's validatePathSegments gate: getScriptPath
// joins caller-supplied folder and name onto the queries directory, so any caller
// that skips that gate could otherwise read arbitrary files (CodeQL go/path-injection).
func TestGetScript_RejectsTraversal(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	// A readable file one level above the queries directory: the target an
	// escaping path would reach if the join were unchecked.
	outside := filepath.Join(dir, "secret.read.sql")
	require.NoError(t, os.WriteFile(outside, []byte("SELECT 'pwned'"), 0o644))

	queries := filepath.Join(dir, "queries")
	require.NoError(t, os.MkdirAll(queries, 0o755))

	cfg := defaultTestConf()
	cfg.QueriesPath = queries
	adapter := testAdapter(cfg)

	var testCases = []struct {
		description string
		folder      string
		script      string
	}{
		{"parent traversal in the folder segment", "..", "secret"},
		{"parent traversal in the script segment", ".", "../secret"},
		{"nested traversal that normalizes above the base", "sub/../..", "secret"},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		_, err := adapter.GetScript("GET", tc.folder, tc.script)
		require.Error(t, err, tc.description)
		require.Contains(t, err.Error(), "invalid script path", tc.description)
	}

	// An absolute folder segment is not an escape: filepath.Join drops the leading
	// separator, re-rooting it under the queries directory. It fails as a missing
	// file rather than as a rejected path, and must not reach the outside file.
	_, err := adapter.GetScript("GET", dir, "secret")
	require.Error(t, err)
	require.Contains(t, err.Error(), "could not load script")
}

// TestGetScript_RejectsSymlinkEscape covers what the lexical containment check
// cannot see: a symlink that sits inside the queries directory but resolves to a
// file outside it. The joined path looks contained, so only resolving the link
// catches the escape.
func TestGetScript_RejectsSymlinkEscape(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	outside := filepath.Join(dir, "secret.read.sql")
	require.NoError(t, os.WriteFile(outside, []byte("SELECT 'pwned'"), 0o644))

	queries := filepath.Join(dir, "queries", "fulltable")
	require.NoError(t, os.MkdirAll(queries, 0o755))
	// escape.read.sql lives inside the queries tree but points above it.
	require.NoError(t, os.Symlink(outside, filepath.Join(queries, "escape.read.sql")))

	cfg := defaultTestConf()
	cfg.QueriesPath = filepath.Join(dir, "queries")
	adapter := testAdapter(cfg)

	_, err := adapter.GetScript("GET", "fulltable", "escape")
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid script path")
}

// TestGetScript_AllowsSymlinkWithinBase confirms the symlink resolution does not
// break the legitimate case of a link that stays inside the queries directory,
// which operators use to share one script across folders.
func TestGetScript_AllowsSymlinkWithinBase(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	shared := filepath.Join(base, "shared")
	require.NoError(t, os.MkdirAll(shared, 0o755))
	target := filepath.Join(shared, "list.read.sql")
	require.NoError(t, os.WriteFile(target, []byte("SELECT 1"), 0o644))

	folder := filepath.Join(base, "fulltable")
	require.NoError(t, os.MkdirAll(folder, 0o755))
	link := filepath.Join(folder, "list.read.sql")
	require.NoError(t, os.Symlink(target, link))

	cfg := defaultTestConf()
	cfg.QueriesPath = base
	adapter := testAdapter(cfg)

	got, err := adapter.GetScript("GET", "fulltable", "list")
	require.NoError(t, err)
	require.Equal(t, link, got)
}

func TestParseScript_Template(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "query.read.sql")
	require.NoError(t, os.WriteFile(scriptPath, []byte(`SELECT * FROM users WHERE name = '{{ .field1 }}'`), 0o644))

	adapter := testAdapter()

	sql, values, err := adapter.ParseScript(scriptPath, map[string]interface{}{"field1": "abc"})
	require.NoError(t, err)
	require.Equal(t, "SELECT * FROM users WHERE name = 'abc'", sql)
	require.Empty(t, values)
}

func TestParseScript_InvalidTemplate(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "bad.read.sql")
	require.NoError(t, os.WriteFile(scriptPath, []byte(`{{ .missing`), 0o644))

	adapter := testAdapter()

	_, _, err := adapter.ParseScript(scriptPath, map[string]interface{}{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "could not parse template")
}

func TestExecuteScripts_InvalidMethod(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	sc := adapter.ExecuteScripts("ANY", "SELECT 1", nil)
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "invalid method")
	require.Empty(t, sc.Bytes())
}

func TestExecuteScripts_GET(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	expectCapped(mock, "SELECT * FROM users", 10000).
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[{"id":1}]`)))

	sc := adapter.ExecuteScripts("GET", "SELECT * FROM users", nil)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"id":1}]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

// A script GET is a caller-shaped statement; whatever LIMIT it renders, the
// engine sink caps the rows it can return.
func TestExecuteScriptsCtxGetMaxRows(t *testing.T) {
	t.Parallel()

	t.Run("ExecuteScriptsCtx default cap", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectCapped(mock, "SELECT * FROM users", 10000).
			ExpectQuery().
			WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[{"id":1}]`)))

		sc := adapter.ExecuteScriptsCtx(context.Background(), "GET", "SELECT * FROM users", nil)
		require.NoError(t, sc.Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("ExecuteScripts configured cap", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 5
		expectCapped(mock, "SELECT * FROM users LIMIT 100000", 5).
			ExpectQuery().
			WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[{"id":1}]`)))

		sc := adapter.ExecuteScripts("GET", "SELECT * FROM users LIMIT 100000", nil)
		require.NoError(t, sc.Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// A script GET runs through QueryCtx, so it spends the request budget: more
// rows than remain are refused instead of truncated.
func TestExecuteScriptsCtxGetRequestBudget(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	b := rowbudget.New(3)
	ctx := rowbudget.WithBudget(context.Background(), b)

	// Four rows against a budget of three: refused, nothing spent.
	expectGuarded(mock, budgetedWrap("SELECT * FROM users LIMIT 100000", 0)).
		ExpectQuery().
		WillReturnRows(budgetedRows(`[1,2,3]`, 4))
	sc := adapter.ExecuteScriptsCtx(ctx, "GET", "SELECT * FROM users LIMIT 100000", nil)
	require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
	require.Equal(t, 3, b.Remaining())

	// Three rows fit and spend the budget.
	expectGuarded(mock, budgetedWrap("SELECT * FROM users LIMIT 100000", 0)).
		ExpectQuery().
		WillReturnRows(budgetedRows(`[1,2,3]`, 3))
	sc = adapter.ExecuteScriptsCtx(ctx, "GET", "SELECT * FROM users LIMIT 100000", nil)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[1,2,3]`, string(sc.Bytes()))
	require.Equal(t, 0, b.Remaining())
	require.NoError(t, mock.ExpectationsWereMet())
}

// limitOffset in a script template is bound by http.max_rows: oversize pages
// fail the render, valid ones format the window.
func TestParseScriptTemplateLimitOffsetMaxRows(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	_, _, err := adapter.ParseScriptTemplate("over", `SELECT * FROM users {{limitOffset "1" "10001"}}`, nil)
	require.Error(t, err)

	sql, _, err := adapter.ParseScriptTemplate("ok", `SELECT * FROM users {{limitOffset "2" "10"}}`, nil)
	require.NoError(t, err)
	require.Equal(t, "SELECT * FROM users LIMIT 10 OFFSET 10", sql)

	cfg := defaultTestConf()
	cfg.HTTPMaxRows = 5
	capped := testAdapter(cfg)
	_, _, err = capped.ParseScriptTemplate("capped", `SELECT * FROM users {{limitOffset "1" "6"}}`, nil)
	require.Error(t, err)
}

func TestExecuteScripts_POST(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	expectWrapRefused(mock, "INSERT INTO users(name) VALUES('alice')")
	bare := mock.ExpectPrepare(`INSERT INTO users`)
	expectDescribed(mock, "INSERT INTO users(name) VALUES('alice')", nil)
	bare.ExpectExec().
		WillReturnResult(sqlmock.NewResult(1, 1))

	sc := adapter.ExecuteScripts("POST", "INSERT INTO users(name) VALUES('alice')", nil)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestWriteSQL_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	expectWrapRefused(mock, "UPDATE users SET active=true")
	bare := mock.ExpectPrepare(`UPDATE users`)
	expectDescribed(mock, "UPDATE users SET active=true", nil)
	bare.ExpectExec().
		WillReturnResult(sqlmock.NewResult(0, 2))

	sc := adapter.WriteSQL("UPDATE users SET active=true", nil)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":2}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestWriteSQL_PrepareError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	expectWrapRefused(mock, "DELETE FROM users")
	mock.ExpectPrepare(`DELETE FROM users`).WillReturnError(errors.New("prepare failed"))

	sc := adapter.WriteSQL("DELETE FROM users", nil)
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "could not prepare sql")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestExecuteScriptsCtx_WithContext(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	expectBare(ctxMock, "SELECT 1")
	ctxMock.ExpectPrepare(`SELECT json_agg\(s\.\*\) FROM \(SELECT \* FROM \(SELECT 1\) s`).
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))

	sc := adapter.ExecuteScriptsCtx(ctx, "GET", "SELECT 1", nil)
	require.NoError(t, sc.Err())
	require.Equal(t, "[1]", string(sc.Bytes()))
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestWriteSQLCtx_Success(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	expectWrapRefused(ctxMock, "DELETE FROM users WHERE id=1")
	bare := ctxMock.ExpectPrepare(`DELETE FROM users`)
	expectDescribed(ctxMock, "DELETE FROM users WHERE id=1", nil)
	bare.ExpectExec().
		WillReturnResult(sqlmock.NewResult(0, 1))

	sc := adapter.WriteSQLCtx(ctx, "DELETE FROM users WHERE id=1", nil)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestWriteSQLCtx_PrepareError(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	expectWrapRefused(ctxMock, "DELETE FROM users")
	ctxMock.ExpectPrepare(`DELETE FROM users`).WillReturnError(errors.New("prepare failed"))

	sc := adapter.WriteSQLCtx(ctx, "DELETE FROM users", nil)
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "could not prepare sql")
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestWriteSQLCtx_ExecError(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	expectWrapRefused(ctxMock, "DELETE FROM users")
	bare := ctxMock.ExpectPrepare(`DELETE FROM users`)
	expectDescribed(ctxMock, "DELETE FROM users", nil)
	bare.ExpectExec().
		WillReturnError(errors.New("exec failed"))

	sc := adapter.WriteSQLCtx(ctx, "DELETE FROM users", nil)
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "could not peform sql")
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestExecuteScriptsCtx_WriteMethods(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)

	testCases := []struct {
		method      string
		sql         string
		prepareLike string
	}{
		{"POST", "INSERT INTO users(name) VALUES('alice')", `INSERT INTO users`},
		{"PUT", "UPDATE users SET active=true", `UPDATE users SET`},
		{"PATCH", "UPDATE users SET active=false WHERE id=1", `UPDATE users SET`},
		{"DELETE", "DELETE FROM users WHERE id=1", `DELETE FROM users`},
	}

	for _, tc := range testCases {
		t.Run(tc.method, func(t *testing.T) {
			expectWrapRefused(ctxMock, tc.sql)
			bare := ctxMock.ExpectPrepare(tc.prepareLike)
			expectDescribed(ctxMock, tc.sql, nil)
			bare.ExpectExec().
				WillReturnResult(sqlmock.NewResult(0, 1))

			sc := adapter.ExecuteScriptsCtx(ctx, tc.method, tc.sql, nil)
			require.NoError(t, sc.Err())
			require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
		})
	}
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

// captureDebugLogs redirects the default slog logger into a buffer at debug level
// so a test can assert on what was — and was not — logged. It swaps a
// process-wide global, so callers must not run in parallel.
func captureDebugLogs(t *testing.T) func() string {
	t.Helper()

	buf := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	return buf.String
}

// syncBuffer is a bytes.Buffer safe for the driver to write to from any goroutine.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestWriteSQLCtx_ErrorsDoNotLogStatement covers the script-reachable write verbs.
// POST, PUT, PATCH and DELETE scripts all execute through WriteSQLCtx, and a
// script template renders request headers and query parameters straight into the
// statement — so the SQL text on this path is caller-controlled data, not a fixed
// pREST-built statement. Neither the prepare nor the exec failure may put it in
// the logs, at any level (CodeQL go/clear-text-logging).
//
// Not parallel: captureDebugLogs replaces the global default logger.
func TestWriteSQLCtx_ErrorsDoNotLogStatement(t *testing.T) {
	logs := captureDebugLogs(t)

	adapter, defaultMock, ctxMock := withSQLMocks(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)

	// A marker that could only appear in the logs by way of the statement itself.
	const marker = "SCRIPT_RENDERED_SECRET"

	testCases := []struct {
		description string
		method      string
		sql         string
		prepareLike string
	}{
		{"POST script failing to prepare", "POST",
			"INSERT INTO users(note) VALUES('" + marker + "')", `INSERT INTO users`},
		{"PUT script failing to prepare", "PUT",
			"UPDATE users SET note='" + marker + "'", `UPDATE users SET`},
		{"PATCH script failing to prepare", "PATCH",
			"UPDATE users SET note='" + marker + "' WHERE id=1", `UPDATE users SET`},
		{"DELETE script failing to prepare", "DELETE",
			"DELETE FROM users WHERE note='" + marker + "'", `DELETE FROM users`},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		expectWrapRefused(ctxMock, tc.sql)
		ctxMock.ExpectPrepare(tc.prepareLike).WillReturnError(errors.New("prepare failed"))

		sc := adapter.ExecuteScriptsCtx(ctx, tc.method, tc.sql, nil)
		require.Error(t, sc.Err(), tc.description)
	}

	// Exec failure takes a different branch and must be just as quiet.
	t.Log("DELETE script failing to execute")
	expectWrapRefused(ctxMock, "DELETE FROM users WHERE note='"+marker+"'")
	bare := ctxMock.ExpectPrepare(`DELETE FROM users`)
	expectDescribed(ctxMock, "DELETE FROM users WHERE note='"+marker+"'", nil)
	bare.ExpectExec().
		WillReturnError(errors.New("exec failed"))
	sc := adapter.ExecuteScriptsCtx(ctx, "DELETE",
		"DELETE FROM users WHERE note='"+marker+"'", nil)
	require.Error(t, sc.Err())

	// A nested statement whose count query fails takes the third branch.
	t.Log("row-returning script failing inside the count query")
	countSQL := "SELECT g FROM t WHERE note='" + marker + "'"
	wrap := ctxMock.ExpectPrepare(wantCountWrap(countSQL))
	ctxMock.ExpectPrepare(exactSQL(countSQL))
	wrap.ExpectQuery().WillReturnError(errors.New("count failed"))
	sc = adapter.ExecuteScriptsCtx(ctx, "POST", countSQL, nil)
	require.Error(t, sc.Err())

	require.NotContains(t, logs(), marker,
		"a script-rendered statement must never reach the logs")
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

// TestWriteSQL_ErrorsDoNotLogStatement is the same contract for the non-context
// entry point, which ExecuteScripts (the legacy script path) still uses.
//
// Not parallel: captureDebugLogs replaces the global default logger.
func TestWriteSQL_ErrorsDoNotLogStatement(t *testing.T) {
	logs := captureDebugLogs(t)

	adapter, mock := withSQLMock(t)
	const marker = "SCRIPT_RENDERED_SECRET"

	// Prepare failure.
	expectWrapRefused(mock, "DELETE FROM users WHERE note='"+marker+"'")
	mock.ExpectPrepare(`DELETE FROM users`).WillReturnError(errors.New("prepare failed"))
	sc := adapter.ExecuteScripts("DELETE", "DELETE FROM users WHERE note='"+marker+"'", nil)
	require.Error(t, sc.Err())

	// Exec failure.
	expectWrapRefused(mock, "INSERT INTO users(note) VALUES('"+marker+"')")
	bare := mock.ExpectPrepare(`INSERT INTO users`)
	expectDescribed(mock, "INSERT INTO users(note) VALUES('"+marker+"')", nil)
	bare.ExpectExec().
		WillReturnError(errors.New("exec failed"))
	sc = adapter.ExecuteScripts("POST", "INSERT INTO users(note) VALUES('"+marker+"')", nil)
	require.Error(t, sc.Err())

	require.NotContains(t, logs(), marker,
		"a script-rendered statement must never reach the logs")
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestCRUDBuilders_StillLogStatementAtDebug is the other half of the contract:
// the statement is still available to operators on the paths a script cannot
// reach. The CRUD insert/update/delete builders compose their SQL from validated
// identifiers with bound parameters, so logging it at debug level costs nothing
// and is the main way a failing query gets diagnosed.
//
// Not parallel: captureDebugLogs replaces the global default logger.
func TestCRUDBuilders_StillLogStatementAtDebug(t *testing.T) {
	logs := captureDebugLogs(t)

	adapter, mock := withSQLMock(t)

	// Only update and delete report a prepare failure through logFailedSQL. Insert
	// routes its prepare through fullInsert, which reports the error without the
	// statement, so there is no logFailedSQL call on that path to assert on.
	testCases := []struct {
		description string
		sql         string
		prepareLike string
		call        func(string) adapters.Scanner
	}{
		{"update builder", `UPDATE public.users SET name=$1`,
			`UPDATE`, func(s string) adapters.Scanner { return adapter.Update(s) }},
		{"delete builder", `DELETE FROM public.users WHERE id=$1`,
			`DELETE FROM`, func(s string) adapters.Scanner { return adapter.Delete(s) }},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		mock.ExpectPrepare(tc.prepareLike).WillReturnError(errors.New("prepare failed"))

		sc := tc.call(tc.sql)
		require.Error(t, sc.Err(), tc.description)
	}

	// Each statement reached the debug log through logFailedSQL — these paths are
	// unreachable from a script template, so the SQL is pREST-built and safe to log.
	out := logs()
	require.Contains(t, out, "failed sql")
	for _, tc := range testCases {
		require.Contains(t, out, tc.sql, tc.description)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

// exactSQL matches exactly s, so a regexp expectation cannot also match a
// statement that merely contains s (the count wrap contains the script).
func exactSQL(s string) string {
	return "^" + regexp.QuoteMeta(s) + "$"
}

// expectBare expects the bare statement text to be prepared on its own, the
// guard every wrap of statement text runs before the wrap is prepared.
func expectBare(mock sqlmock.Sqlmock, stmt string) {
	mock.ExpectPrepare(exactSQL(stmt))
}

// wantCountWrap is the statement a write script is counted with: the script
// nested in a materialized CTE, so the database sends one row.
func wantCountWrap(script string) string {
	return exactSQL("WITH w AS MATERIALIZED (" + script + "\n) SELECT count(*) FROM w")
}

// errNoReturning is what PostgreSQL answers when the nested statement is DML
// without RETURNING: raised while parsing, before anything runs.
var errNoReturning = &pq.Error{Code: "0A000", Message: `WITH query "w" does not have a RETURNING clause`}

// expectWrapRefused expects the count wrap of script to fail to prepare, as it
// does for DML without RETURNING, DDL and other statements that cannot nest.
func expectWrapRefused(mock sqlmock.Sqlmock, script string) {
	mock.ExpectPrepare(wantCountWrap(script)).WillReturnError(errNoReturning)
}

const (
	savepointSQL         = "SAVEPOINT prest_write_count"
	rollbackSavepointSQL = "ROLLBACK TO SAVEPOINT prest_write_count"
	releaseSavepointSQL  = "RELEASE SAVEPOINT prest_write_count"
)

func countRows(n int64) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"count"}).AddRow(n)
}

// TestWriteSQLCtxCountsInDatabase: a row-returning write script is counted in
// the database. The terminator is stripped before nesting, the original text is
// prepared once more to prove it is a single complete statement, and only the
// count row is read. No Exec runs, so prestd never receives the 200000 rows.
func TestWriteSQLCtxCountsInDatabase(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	wrap := mock.ExpectPrepare(wantCountWrap("SELECT g FROM t"))
	mock.ExpectPrepare(exactSQL("SELECT g FROM t;"))
	wrap.ExpectQuery().WillReturnRows(countRows(200000))

	sc := adapter.WriteSQLCtx(context.Background(), "SELECT g FROM t;", nil)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":200000}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestWriteSQLCountsInDatabase is the same contract for the non-context entry
// point that ExecuteScripts uses; bound values reach the count query.
func TestWriteSQLCountsInDatabase(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	wrap := mock.ExpectPrepare(wantCountWrap("SELECT g FROM t WHERE g > $1"))
	mock.ExpectPrepare(exactSQL("SELECT g FROM t WHERE g > $1;"))
	wrap.ExpectQuery().WithArgs(7).WillReturnRows(countRows(200000))

	sc := adapter.WriteSQL("SELECT g FROM t WHERE g > $1;", []interface{}{7})
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":200000}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())

	adapter, mock = withSQLMock(t)
	wrap = mock.ExpectPrepare(wantCountWrap("SELECT g FROM t"))
	mock.ExpectPrepare(exactSQL("SELECT g FROM t"))
	wrap.ExpectQuery().WillReturnRows(countRows(200000))

	sc = adapter.ExecuteScripts("POST", "SELECT g FROM t", nil)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":200000}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestWriteSQLCtxFallsBackOnPrepareError: a wrap that fails to prepare has not
// executed, so today's path runs once on the original text and reports its tag.
func TestWriteSQLCtxFallsBackOnPrepareError(t *testing.T) {
	t.Parallel()

	t.Run("bare statement runs once", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		mock.ExpectPrepare(wantCountWrap("UPDATE t SET a = $1")).
			WillReturnError(&pq.Error{Code: "0A000"})
		bare := mock.ExpectPrepare(exactSQL("UPDATE t SET a = $1;"))
		expectDescribed(mock, "UPDATE t SET a = $1;", nil)
		bare.ExpectExec().WithArgs(1).
			WillReturnResult(sqlmock.NewResult(0, 3))

		sc := adapter.WriteSQLCtx(context.Background(), "UPDATE t SET a = $1;", []interface{}{1})
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":3}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("bare prepare error is today's", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		mock.ExpectPrepare(wantCountWrap("CREAT TABLE x")).
			WillReturnError(&pq.Error{Code: "42601"})
		mock.ExpectPrepare(exactSQL("CREAT TABLE x")).
			WillReturnError(&pq.Error{Code: "42601", Message: `syntax error at or near "CREAT"`})

		sc := adapter.WriteSQLCtx(context.Background(), "CREAT TABLE x", nil)
		require.Error(t, sc.Err())
		require.True(t, strings.HasPrefix(sc.Err().Error(), "could not prepare sql:"), sc.Err().Error())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("non-ctx entry point falls back too", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectWrapRefused(mock, "DELETE FROM t")
		bare := mock.ExpectPrepare(exactSQL("DELETE FROM t"))
		expectDescribed(mock, "DELETE FROM t", nil)
		bare.ExpectExec().
			WillReturnResult(sqlmock.NewResult(0, 4))

		sc := adapter.WriteSQL("DELETE FROM t", nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":4}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// TestWriteSQLCtxSavepointInRequestTx: in a request transaction a failed
// prepare would abort the transaction, so the wrap attempt runs under a
// savepoint that is rolled back before today's path, or released on success.
func TestWriteSQLCtxSavepointInRequestTx(t *testing.T) {
	t.Parallel()

	t.Run("fallback order", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectWrapRefused(mock, "INSERT INTO audit(note) VALUES($1)")
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		bare := mock.ExpectPrepare(exactSQL("INSERT INTO audit(note) VALUES($1)"))
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectDescribed(mock, "INSERT INTO audit(note) VALUES($1)", nil)
		mock.ExpectExec(exactSQL(releaseSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		bare.ExpectExec().WithArgs("note").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), "INSERT INTO audit(note) VALUES($1)", []interface{}{"note"})
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("success order", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		wrap := mock.ExpectPrepare(wantCountWrap("UPDATE t SET a = 1 RETURNING id"))
		mock.ExpectExec(exactSQL(releaseSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(exactSQL("UPDATE t SET a = 1 RETURNING id"))
		wrap.ExpectQuery().WillReturnRows(countRows(42))
		mock.ExpectCommit()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), "UPDATE t SET a = 1 RETURNING id", nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":42}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("rollback to savepoint fails", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectWrapRefused(mock, "DELETE FROM t")
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnError(errors.New("rollback to failed"))
		mock.ExpectRollback()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), "DELETE FROM t", nil)
		require.ErrorContains(t, sc.Err(), "rollback to failed")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("savepoint fails", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnError(errors.New("savepoint failed"))
		mock.ExpectRollback()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), "DELETE FROM t", nil)
		require.ErrorContains(t, sc.Err(), "savepoint failed")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("release fails", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(wantCountWrap("SELECT 1"))
		mock.ExpectExec(exactSQL(releaseSavepointSQL)).WillReturnError(errors.New("release failed"))
		mock.ExpectRollback()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), "SELECT 1", nil)
		require.ErrorContains(t, sc.Err(), "release failed")
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// TestWriteSQLCtxRuntimeErrorNoFallback: once the count query has started the
// statement may already have written, so an execution error is returned with
// today's prefix and nothing runs a second time.
func TestWriteSQLCtxRuntimeErrorNoFallback(t *testing.T) {
	t.Parallel()

	t.Run("without request tx", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		wrap := mock.ExpectPrepare(wantCountWrap("SELECT 1/(g-3) FROM generate_series(1, 5) g"))
		mock.ExpectPrepare(exactSQL("SELECT 1/(g-3) FROM generate_series(1, 5) g"))
		divErr := &pq.Error{Code: "22012", Message: "division by zero"}
		wrap.ExpectQuery().WillReturnError(divErr)

		sc := adapter.WriteSQLCtx(context.Background(), "SELECT 1/(g-3) FROM generate_series(1, 5) g", nil)
		require.Error(t, sc.Err())
		require.Equal(t, "could not peform sql: "+divErr.Error(), sc.Err().Error())
		require.ErrorIs(t, sc.Err(), divErr)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("in request tx", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		wrap := mock.ExpectPrepare(wantCountWrap("DELETE FROM t RETURNING id"))
		mock.ExpectExec(exactSQL(releaseSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(exactSQL("DELETE FROM t RETURNING id"))
		wrap.ExpectQuery().WillReturnError(errors.New("canceling statement due to statement timeout"))
		mock.ExpectRollback()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), "DELETE FROM t RETURNING id", nil)
		require.Error(t, sc.Err())
		require.True(t, strings.HasPrefix(sc.Err().Error(), "could not peform sql:"), sc.Err().Error())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// TestWriteSQLCtxGuardRefusesBreakout: the count runs only when the original
// text also prepares on its own. Text that is not one complete statement could
// close the CTE early and append statements of its own (for example
// "...”) , y AS (DELETE FROM u RETURNING 1), z AS (SELECT '1"), which would
// run when nested although the bare text fails today. Such text gets today's
// prepare error and the count query never runs.
func TestWriteSQLCtxGuardRefusesBreakout(t *testing.T) {
	t.Parallel()

	const script = `SELECT * FROM t WHERE a = '') , y AS (DELETE FROM u RETURNING 1), z AS (SELECT '1'`

	t.Run("without request tx", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		syntaxErr := &pq.Error{Code: "42601", Message: `syntax error at or near ")"`}
		mock.ExpectPrepare(wantCountWrap(script))
		mock.ExpectPrepare(exactSQL(script)).WillReturnError(syntaxErr)

		sc := adapter.WriteSQLCtx(context.Background(), script, nil)
		require.Error(t, sc.Err())
		require.Equal(t, "could not prepare sql: "+syntaxErr.Error(), sc.Err().Error())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("the prepared wrap is closed when the guard refuses", func(t *testing.T) {
		t.Parallel()
		// pg cache off and no tx: nothing else would ever close the wrap
		// statement, so the refusal must close it.
		adapter, mock := withSQLMock(t)
		mock.ExpectPrepare(wantCountWrap(script)).WillBeClosed()
		mock.ExpectPrepare(exactSQL(script)).
			WillReturnError(&pq.Error{Code: "42601", Message: `syntax error at or near ")"`})

		sc := adapter.WriteSQLCtx(context.Background(), script, nil)
		require.ErrorContains(t, sc.Err(), "could not prepare sql:")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("in request tx", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(wantCountWrap(script))
		mock.ExpectExec(exactSQL(releaseSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(exactSQL(script)).
			WillReturnError(&pq.Error{Code: "42601", Message: `syntax error at or near ")"`})
		mock.ExpectRollback()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), script, nil)
		require.ErrorContains(t, sc.Err(), "could not prepare sql:")
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// TestWriteSQLCtxRetriesPlainTrimAfterCut: the comment cut after the last ';'
// can land inside a string. The cut wrap then fails to prepare, and the wrap is
// tried once more on the plain trim, which nests. No Exec runs.
func TestWriteSQLCtxRetriesPlainTrimAfterCut(t *testing.T) {
	t.Parallel()

	const script = `SELECT x FROM t WHERE y = 'a; --b'`

	t.Run("without request tx", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		mock.ExpectPrepare(wantCountWrap(`SELECT x FROM t WHERE y = 'a`)).
			WillReturnError(&pq.Error{Code: "42601", Message: "unterminated quoted string"})
		wrap := mock.ExpectPrepare(wantCountWrap(script))
		mock.ExpectPrepare(exactSQL(script))
		wrap.ExpectQuery().WillReturnRows(countRows(9))

		sc := adapter.WriteSQLCtx(context.Background(), script, nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":9}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("in request tx", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(wantCountWrap(`SELECT x FROM t WHERE y = 'a`)).
			WillReturnError(&pq.Error{Code: "42601", Message: "unterminated quoted string"})
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		wrap := mock.ExpectPrepare(wantCountWrap(script))
		mock.ExpectExec(exactSQL(releaseSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(exactSQL(script))
		wrap.ExpectQuery().WillReturnRows(countRows(9))
		mock.ExpectCommit()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), script, nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":9}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("both wraps refused fall back once", func(t *testing.T) {
		t.Parallel()
		const dml = `UPDATE t SET y = 'a; --b'`
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectPrepare(wantCountWrap(`UPDATE t SET y = 'a`)).
			WillReturnError(&pq.Error{Code: "42601"})
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectWrapRefused(mock, dml)
		mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		bare := mock.ExpectPrepare(exactSQL(dml))
		mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectDescribed(mock, dml, nil)
		mock.ExpectExec(exactSQL(releaseSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
		bare.ExpectExec().
			WillReturnResult(sqlmock.NewResult(0, 6))
		mock.ExpectCommit()

		sc := adapter.WriteSQLCtx(requestSettingsCtx(), dml, nil)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"rows_affected":6}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// TestTrimTerminator: the plain trim drops trailing whitespace and ';'. The cut
// also drops a tail of whitespace and comments after a ';'. A cut that lands
// inside a string leaves an unterminated token, which fails to prepare.
func TestTrimTerminator(t *testing.T) {
	t.Parallel()

	tests := []struct {
		description string
		in          string
		plain       string
		cut         string
	}{
		{"nothing to trim", "SELECT 1", "SELECT 1", "SELECT 1"},
		{"terminator and spaces", "SELECT 1;  ", "SELECT 1", "SELECT 1"},
		{"several terminators", "SELECT 1 ; ;\n\t", "SELECT 1", "SELECT 1"},
		{"line comment after terminator", "SELECT 1; -- c", "SELECT 1; -- c", "SELECT 1"},
		{"block comment after terminator", "SELECT 1; /* c */\n", "SELECT 1; /* c */", "SELECT 1"},
		{"nested block comment after terminator", "SELECT 1; /* a /* b */ c */", "SELECT 1; /* a /* b */ c */", "SELECT 1"},
		{"comments and terminators mixed", "SELECT 1; -- a\n; /* b */ ;\r\n-- c", "SELECT 1; -- a\n; /* b */ ;\r\n-- c", "SELECT 1"},
		{"comment before the last terminator stays", "SELECT 1 -- a; -- b", "SELECT 1 -- a; -- b", "SELECT 1 -- a"},
		{"cut inside a string", "SELECT 'a; --b'", "SELECT 'a; --b'", "SELECT 'a"},
		{"text after terminator is not a comment", "SELECT 1; SELECT 2", "SELECT 1; SELECT 2", "SELECT 1; SELECT 2"},
		{"unterminated block comment is not cut", "SELECT 1; /* c", "SELECT 1; /* c", "SELECT 1; /* c"},
		{"hash is not a comment on postgres", "SELECT 1; # c", "SELECT 1; # c", "SELECT 1; # c"},
		{"only terminators", " ; ; ", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			plain, cut := trimTerminator(tc.in)
			require.Equal(t, tc.plain, plain)
			require.Equal(t, tc.cut, cut)
		})
	}
}
