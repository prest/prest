package sqlite

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
)

var scriptMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

func ctxFor(database string) context.Context {
	return context.WithValue(context.Background(), pctx.DBNameKey, database)
}

func TestExecuteScripts_RefusesStatements(t *testing.T) {
	t.Parallel()
	cases := []struct{ description, script, want string }{
		{"pragma", "PRAGMA query_only=on", "PRAGMA"},
		{"begin", "BEGIN IMMEDIATE", "BEGIN"},
		{"commit", "COMMIT", "COMMIT"},
		{"end", "END", "END"},
		{"rollback", "ROLLBACK", "ROLLBACK"},
		{"savepoint", "SAVEPOINT a", "SAVEPOINT"},
		{"release", "RELEASE a", "RELEASE"},
		{"attach", "ATTACH 'x' AS y", "ATTACH"},
		{"detach", "DETACH y", "DETACH"},
		{"vacuum", "VACUUM INTO 'x'", "VACUUM"},
		{"lower case", "pragma database_list", "PRAGMA"},
		{"after a line comment", "-- note\nBEGIN", "BEGIN"},
		{"after a block comment", " /* a */ \tcommit", "COMMIT"},
		{"after semicolons", ";; ;\nrollback", "ROLLBACK"},
		{"after a byte order mark", "\ufeffattach 'x' as y", "ATTACH"},
		{"explain", "EXPLAIN PRAGMA query_only=on", "PRAGMA"},
		{"explain query plan", "explain /* x */ query plan vacuum", "VACUUM"},
		{"empty", "", "no statement"},
		{"blank", " \n\t ", "no statement"},
		{"semicolons only", ";;", "no statement"},
		{"line comment only", "-- nothing", "no statement"},
		{"block comment only", "/* nothing */", "no statement"},
		{"byte order mark only", "\ufeff", "no statement"},
		{"explain alone", "EXPLAIN ;", "no statement"},
	}
	a, _ := withMock(t)
	for _, method := range scriptMethods {
		for _, tc := range cases {
			t.Run(method+" "+tc.description, func(t *testing.T) {
				t.Parallel()
				require.ErrorContains(t, a.ExecuteScriptsCtx(context.Background(), method, tc.script, nil).Err(), tc.want)
				require.ErrorContains(t, a.ExecuteScripts(method, tc.script, nil).Err(), tc.want)
			})
		}
	}
}

func TestExecuteScripts_UnknownMethod(t *testing.T) {
	t.Parallel()
	a, _ := withMock(t)
	for _, method := range []string{"HEAD", "get", ""} {
		require.EqualError(t, a.ExecuteScripts(method, "SELECT 1", nil).Err(), "invalid method "+method)
	}
}

func TestExecuteScripts_GetReads(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT ?").WithArgs("x").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("x"))
	mock.ExpectRollback()
	got := a.ExecuteScripts("GET", "SELECT ?", []any{"x"})
	require.NoError(t, got.Err())
	require.JSONEq(t, `[{"v":"x"}]`, string(got.Bytes()))
}

func TestExecuteScripts_OtherVerbsWrite(t *testing.T) {
	t.Parallel()
	const script = "-- keep\nUPDATE t SET a = 1"
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		a, mock := withMock(t)
		total := func(n int) {
			mock.ExpectQuery(totalChangesSQL).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(n))
		}
		mock.ExpectBegin()
		total(0)
		mock.ExpectPrepare(script).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 2))
		total(2)
		mock.ExpectCommit()
		mock.ExpectExec(resetQueryOnlySQL).WillReturnResult(sqlmock.NewResult(0, 0))
		got := a.ExecuteScripts(method, script, nil)
		require.NoError(t, got.Err(), method)
		require.JSONEq(t, `{"rows_affected":2}`, string(got.Bytes()))
	}
}

func scriptsDir(t *testing.T, files map[string]string) (*Adapter, string) {
	t.Helper()
	dir := writeQueries(t, files)
	cfg := testCfg()
	cfg.QueriesPath = dir
	return New(cfg).(*Adapter), dir
}

func TestScripts_FromFilesystem(t *testing.T) {
	t.Parallel()
	a, dir := scriptsDir(t, map[string]string{"r/list.read.sql": "SELECT {{sqlVal \"id\"}}", "r/list.update.sql": "u"})

	path, err := a.GetScript("GET", "r", "list")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "r", "list.read.sql"), path)

	source, err := a.ResolveScript(context.Background(), "PATCH", "r", "list", "shop")
	require.NoError(t, err)
	require.Equal(t, "list.update.sql", source.Name)
	require.Equal(t, "u", source.Content)

	query, values, err := a.ParseScript(path, map[string]any{"id": "7"})
	require.NoError(t, err)
	require.Equal(t, "SELECT ?", query)
	require.Equal(t, []any{"7"}, values)
}

func TestScripts_EnvOverridesTheLocation(t *testing.T) {
	a, _ := scriptsDir(t, nil)
	other := writeQueries(t, map[string]string{"r/list.read.sql": "SELECT 1"})
	t.Setenv("PREST_QUERIES_LOCATION", other)
	path, err := a.GetScript("GET", "r", "list")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(other, "r", "list.read.sql"), path)
}

func TestScripts_RefusedPaths(t *testing.T) {
	t.Parallel()
	root := writeQueries(t, map[string]string{
		"secret.read.sql":           "SELECT 'pwned'",
		"queries/shared/a.read.sql": "SELECT 1",
		"queries/r/keep.read.sql":   "SELECT 1",
	})
	base := filepath.Join(root, "queries")
	require.NoError(t, os.Symlink(filepath.Join(root, "secret.read.sql"), filepath.Join(base, "r", "escape.read.sql")))
	require.NoError(t, os.Symlink(filepath.Join(base, "shared", "a.read.sql"), filepath.Join(base, "r", "a.read.sql")))
	cfg := testCfg()
	cfg.QueriesPath = base
	a := New(cfg).(*Adapter)

	for _, tc := range []struct{ description, folder, script string }{
		{"parent in the folder", "..", "secret"},
		{"parent in the script", ".", "../secret"},
		{"normalizes above the base", "sub/../..", "secret"},
		{"symlink out of the base", "r", "escape"},
	} {
		_, err := a.GetScript("GET", tc.folder, tc.script)
		require.ErrorContains(t, err, "invalid script path", tc.description)
		_, err = a.ResolveScript(context.Background(), "GET", tc.folder, tc.script, "")
		require.ErrorContains(t, err, "invalid script path", tc.description)
	}
	_, err := a.GetScript("GET", root, "secret")
	require.ErrorContains(t, err, "could not load script")

	_, err = a.GetScript("GET", "r", "a")
	require.NoError(t, err)
	_, err = a.GetScript("HEAD", "r", "a")
	require.EqualError(t, err, "invalid http method HEAD")

	a.cfg.QueriesPath = filepath.Join(root, "nowhere")
	require.False(t, resolvedWithinBase(a.cfg.QueriesPath, base))
	require.False(t, resolvedWithinBase(base, a.cfg.QueriesPath))
}

// A path that leaves the base is refused before the file system is asked: were
// it asked, the answer would tell which files exist outside the base.
func TestScripts_LexicalEscapeIsNoOracle(t *testing.T) {
	t.Parallel()
	root := writeQueries(t, map[string]string{
		"exists.read.sql":         "SELECT 1",
		"queries/r/keep.read.sql": "SELECT 1",
	})
	cfg := testCfg()
	cfg.QueriesPath = filepath.Join(root, "queries")
	a := New(cfg).(*Adapter)
	for _, tc := range []struct{ description, folder, script, want string }{
		{"file that exists outside", "..", "exists", "invalid script path: ../exists"},
		{"file missing outside", "..", "missing", "invalid script path: ../missing"},
		{"escape in the script name", "r", "../../missing", "invalid script path: r/../../missing"},
		{"file missing inside", "r", "missing", "could not load script r/missing"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			path, err := a.GetScript("GET", tc.folder, tc.script)
			require.EqualError(t, err, tc.want)
			require.Empty(t, path)
		})
	}
}

// With a relative base, a failed resolution gives "", which cleans to "." and
// would count as inside. t.Chdir rules out t.Parallel.
func TestScripts_UnresolvableSymlinkIsRefused(t *testing.T) {
	dir := writeQueries(t, map[string]string{"r/list.read.sql": "SELECT 1"})
	require.NoError(t, os.Symlink("loop.read.sql", filepath.Join(dir, "r", "loop.read.sql")))
	t.Chdir(dir)
	cfg := testCfg()
	cfg.QueriesPath = "."
	a := New(cfg).(*Adapter)

	path, err := a.GetScript("GET", "r", "loop")
	require.EqualError(t, err, "invalid script path: r/loop")
	require.Empty(t, path)

	path, err = a.GetScript("GET", "r", "list")
	require.NoError(t, err)
	require.Equal(t, filepath.Join("r", "list.read.sql"), path)

	script := filepath.Join("r", "list.read.sql")
	require.True(t, resolvedWithinBase(".", script))
	require.False(t, resolvedWithinBase("missing", script), "a base that does not resolve")
	require.False(t, resolvedWithinBase(".", "missing"), "a path that does not resolve")
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestScriptFileErrors_HidePath(t *testing.T) {
	a, dir := scriptsDir(t, map[string]string{"r/folder.read.sql/x": ""})
	for _, tc := range []struct {
		description string
		call        func() error
		want        string
	}{
		{"missing file", func() error { _, err := a.GetScript("GET", "r", "nope"); return err }, "could not load script r/nope"},
		{"unreadable file", func() error {
			_, err := a.ResolveScript(context.Background(), "GET", "r", "folder", "")
			return err
		}, "could not load script r/folder"},
		{"parse of a missing file", func() error {
			_, _, err := a.ParseScript(filepath.Join(dir, "r", "nope.read.sql"), nil)
			return err
		}, "could not read script nope.read.sql"},
	} {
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

func TestParseScriptTemplate(t *testing.T) {
	t.Parallel()
	a, _ := withMock(t)
	a.cfg.HTTPMaxRows = 5

	limited, _, err := a.ParseScriptTemplate("q", `SELECT 1 {{limitOffset "1" "5"}}`, map[string]any{})
	require.NoError(t, err)
	require.Equal(t, "SELECT 1 LIMIT 5 OFFSET 0", limited)

	_, _, err = a.ParseScriptTemplate("q", `SELECT 1 {{limitOffset "1" "6"}}`, map[string]any{})
	require.Error(t, err)

	_, _, err = a.ParseScriptTemplate("q", `{{`, nil)
	require.ErrorContains(t, err, "could not parse template")

	query, values, err := a.ParseScriptTemplate("q", `SELECT '\', {{sqlVal "v"}}`, map[string]any{"v": "x"})
	require.NoError(t, err)
	require.Equal(t, `SELECT '\', ?`, query)
	require.Equal(t, []any{"x"}, values)
}

func databaseScripts(t *testing.T) (*Adapter, sqlmock.Sqlmock) {
	t.Helper()
	a, mock := withMock(t)
	a.cfg.QueriesConf.Storage = config.QueriesStorageDatabase
	return a, mock
}

const resolveSQL = `SELECT "read_sql" FROM "main"."prest_queries" WHERE "database_alias" = ? AND "location" = ? AND "name" = ?`

func TestResolveScript_Database(t *testing.T) {
	t.Parallel()
	a, mock := databaseScripts(t)
	ctx := context.Background()
	empty := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"read_sql"}) }

	expectRead(mock, resolveSQL, empty(), "shop", "r", "q")
	expectRead(mock, resolveSQL, empty().AddRow("BEGIN"), "", "r", "q")
	source, err := a.ResolveScript(ctx, "GET", "r", "q", "shop")
	require.NoError(t, err)
	require.Equal(t, "r/q", source.Name)
	query, values, err := a.ParseScriptTemplate(source.Name, source.Content, nil)
	require.NoError(t, err)
	require.ErrorContains(t, a.ExecuteScripts("GET", query, values).Err(), "BEGIN")

	expectRead(mock, resolveSQL, empty(), "", "r", "q")
	_, err = a.ResolveScript(ctx, "GET", "r", "q", "")
	require.EqualError(t, err, "could not load script: query not found")

	expectRead(mock, resolveSQL, empty().AddRow(nil), "", "r", "q")
	_, err = a.ResolveScript(ctx, "GET", "r", "q", "")
	require.EqualError(t, err, "could not load script: no GET template")

	_, err = a.ResolveScript(ctx, "HEAD", "r", "q", "")
	require.EqualError(t, err, "invalid http method HEAD")

	a.cfg.QueriesConf.Schema = "public"
	_, err = a.ResolveScript(ctx, "GET", "r", "q", "")
	require.ErrorContains(t, err, "queries.schema")
}

func TestResolveScript_DatabaseHidesDriverErrors(t *testing.T) {
	a, mock := databaseScripts(t)
	logs := captureLogs(t)
	cause := &fs.PathError{Op: "open", Path: "/data/shop.db", Err: fs.ErrNotExist}
	mock.ExpectBegin()
	mock.ExpectQuery(resolveSQL).WillReturnError(cause)
	mock.ExpectRollback()

	_, err := a.ResolveScript(context.Background(), "GET", "r", "q", "")
	require.EqualError(t, err, "could not load script r/q")
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Contains(t, logs.String(), "/data/shop.db")

	_, err = a.ResolveScript(ctxFor("other"), "GET", "r", "q", "")
	require.EqualError(t, err, "could not load script r/q")
	require.False(t, errors.Is(err, dberr.ErrTooManyRows))
}
