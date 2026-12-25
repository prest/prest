package mysql

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
)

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
	cfg := testCfg()
	cfg.QueriesPath = dir
	a := New(cfg).(*Adapter)

	var testCases = []struct {
		description string
		call        func() error
		want        string
	}{
		{"GetScript with a missing file", func() error {
			_, err := a.GetScript("GET", "reports", "nope")
			return err
		}, "could not load script reports/nope"},
		{"ResolveScript with a missing file", func() error {
			_, err := a.ResolveScript(context.Background(), "GET", "reports", "nope", "")
			return err
		}, "could not load script reports/nope"},
		{"ResolveScript with an unreadable file", func() error {
			_, err := a.ResolveScript(context.Background(), "GET", "reports", "folder", "")
			return err
		}, "could not load script reports/folder"},
		{"ParseScript with a missing file", func() error {
			_, _, err := a.ParseScript(filepath.Join(dir, "reports", "nope.read.sql"), nil)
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
	t.Run("query failure over a unix socket", func(t *testing.T) {
		const socket = "/var/run/mysqld/mysqld.sock"
		logs := captureLogs(t)
		a, mock := withFlex(t)
		a.cfg.QueriesConf.Storage = config.QueriesStorageDatabase
		mock.ExpectQuery("read_sql").
			WillReturnError(&fs.PathError{Op: "dial unix", Path: socket, Err: fs.ErrNotExist})

		_, err := a.ResolveScript(context.Background(), "GET", "reports", "nope", "")
		require.EqualError(t, err, "could not load script reports/nope")
		require.ErrorIs(t, err, fs.ErrNotExist)
		require.Contains(t, logs.String(), socket)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("connection failure naming a certificate file", func(t *testing.T) {
		restore := SetDBConnectForTest(func(_, _ string) (*sqlx.DB, error) {
			return nil, errors.New("open /etc/prest/ca.pem: no such file or directory password=hunter2")
		})
		t.Cleanup(restore)
		logs := captureLogs(t)
		cfg := testCfg()
		cfg.QueriesConf.Storage = config.QueriesStorageDatabase
		a := New(cfg).(*Adapter)

		_, err := a.ResolveScript(context.Background(), "GET", "reports", "nope", "")
		require.EqualError(t, err, "could not load script reports/nope")
		require.ErrorContains(t, errors.Unwrap(err), "/etc/prest/ca.pem")
		require.Contains(t, logs.String(), "/etc/prest/ca.pem")
		require.NotContains(t, logs.String(), "hunter2")
	})
}

func TestMySQLScriptLimitOffsetMaxRows(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)

	// A page size above the default max (10000) aborts the render instead of emitting a LIMIT.
	_, _, err := a.ParseScriptTemplate("q", `SELECT 1 {{limitOffset "1" "10001"}}`, map[string]interface{}{})
	require.Error(t, err)

	// A page within the max renders the evaluated LIMIT/OFFSET pair.
	sql, _, err := a.ParseScriptTemplate("q", `SELECT 1 {{limitOffset "2" "10"}}`, map[string]interface{}{})
	require.NoError(t, err)
	require.Equal(t, "SELECT 1 LIMIT 10 OFFSET 10", sql)

	// The adapter's configured max is the bound, not the package default.
	cfg := testCfg()
	cfg.HTTPMaxRows = 5
	small := New(cfg).(*Adapter)
	_, _, err = small.ParseScriptTemplate("q", `SELECT 1 {{limitOffset "1" "6"}}`, map[string]interface{}{})
	require.Error(t, err)
	sql, _, err = small.ParseScriptTemplate("q", `SELECT 1 {{limitOffset "1" "5"}}`, map[string]interface{}{})
	require.NoError(t, err)
	require.Equal(t, "SELECT 1 LIMIT 5 OFFSET 0", sql)
}
