// Package adapters proves the hardening of the adapter's own connections on
// real files, reached through sqlite.New.
package adapters

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "github.com/ncruces/go-sqlite3/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters/sqlite"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/integration/helpers"
)

// reviewedSQLite is the version whose built-in table-valued names were reviewed
// against the refusal list.
const reviewedSQLite = "3.55.0"

// openAdapter connects the adapter to the tests container's own seeded file,
// with access.restrict off so only the built-in refusals apply.
func openAdapter(t *testing.T) *sqlite.Adapter {
	t.Helper()
	helpers.SQLiteDataDir(t)
	cfg, err := config.Load()
	require.NoError(t, err)
	cfg.AccessConf.Restrict = false
	a, ok := sqlite.New(cfg).(*sqlite.Adapter)
	require.True(t, ok)
	require.NoError(t, a.Connect())
	db, err := a.DB()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	return a
}

// openPlain opens a file with the driver alone, without pREST's hardening.
func openPlain(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=rw")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	return db
}

// A hardened connection refuses every way to change its settings or to reach
// another file, and enforces foreign keys.
// serial: writes and takes the write lock on the shared seeded file.
func TestSQLiteHardenedConnection(t *testing.T) {
	a := openAdapter(t)
	db, err := a.DB()
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "other.db")

	for _, statement := range []string{
		"PRAGMA journal_mode=WAL", "PRAGMA journal_mode", "PRAGMA foreign_keys=off", "PRAGMA writable_schema=on",
		"PRAGMA trusted_schema=on", "PRAGMA busy_timeout=0", "PRAGMA database_list",
		"ATTACH DATABASE '" + out + "' AS other", "ATTACH DATABASE ':memory:' AS other", "DETACH DATABASE main",
		"VACUUM INTO '" + out + "'",
	} {
		// Each statement fails when the engine compiles or runs it.
		_, err := db.ExecContext(t.Context(), statement)
		assert.Error(t, err, statement)
	}
	require.NoFileExists(t, out)

	// A row that names no parent is refused, so foreign keys are on.
	_, err = db.ExecContext(t.Context(), "INSERT INTO pets (owner_id) VALUES (999)")
	require.ErrorContains(t, err, "FOREIGN KEY")
}

// pREST never changes journal_mode: each seeded file keeps the mode it had.
// serial: reads the journal mode of files the other tests here open and write.
func TestSQLiteJournalModeUnchanged(t *testing.T) {
	dir := helpers.SQLiteDataDir(t)
	for file, mode := range map[string]string{
		"prestd/shop.db": "delete", "prestd-wal/shop.db": "wal", "prestd-auth/shop.db": "delete",
		"prestd-queries/shop.db": "delete", "prestd-registry/shop.db": "delete", "prestd-registry/other.db": "delete",
		"prestd-acl/shop.db": "delete", "prestd-readonly/shop.db": "delete", "tests/shop.db": "delete",
	} {
		path := filepath.Join(dir, file)
		_, err := os.Stat(path)
		require.NoError(t, err)
		var got string
		require.NoError(t, openPlain(t, path).QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&got), file)
		require.Equal(t, mode, got, file)
	}
}

// moduleCandidates lists every built-in name that could be read as a table:
// the modules SQLite registers, at start and lazily, one pragma_ name per
// PRAGMA, and the fixed names of the refusal list.
func moduleCandidates(t *testing.T) (names []string, version string) {
	t.Helper()
	db := openPlain(t, filepath.Join(helpers.SQLiteDataDir(t), "tests", "shop.db"))
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
	list := func(query string) []string {
		rows, err := conn.QueryContext(t.Context(), query)
		require.NoError(t, err, query)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			out = append(out, name)
		}
		require.NoError(t, rows.Err())
		return out
	}
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT sqlite_version()").Scan(&version))
	names = list("PRAGMA module_list")
	for _, function := range []string{"json_each", "json_tree", "jsonb_each", "jsonb_tree"} {
		list("SELECT type FROM " + function + "('[1]')")
	}
	names = append(names, list("PRAGMA module_list")...)
	for _, pragma := range list("PRAGMA pragma_list") {
		names = append(names, "pragma_"+pragma)
	}
	names = append(names, "json_each", "json_tree", "jsonb_each", "jsonb_tree", "generate_series", "dbstat", "bytecode", "tables_used")
	slices.Sort(names)
	return slices.Compact(names), version
}

// Every built-in that can be read as a table is refused by the permission check
// or by the connection itself.
// serial: reads tests/shop.db, which TestSQLiteScriptSecondLine write-locks.
func TestSQLiteEveryBuiltinModuleIsRefused(t *testing.T) {
	a := openAdapter(t)
	db, err := a.DB()
	require.NoError(t, err)
	names, version := moduleCandidates(t)
	require.Equal(t, reviewedSQLite, version, "review D1 internal names for this SQLite version")
	for _, prefix := range []string{"pragma_", "json_", "generate_series"} {
		require.True(t, slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, prefix) }), "no %s candidate collected", prefix)
	}
	for _, name := range names {
		if !a.TablePermissions("shop", "main", name, "read", "") {
			continue
		}
		var n int
		err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM "main"."`+name+`"`).Scan(&n)
		assert.ErrorContains(t, err, "authori", "%s is allowed by the ACL and readable", name)
	}

	// Scripts skip the permission check, so the connection alone must refuse the
	// modules it lists. An empty list would let this read through.
	var n int
	assert.ErrorContains(t, db.QueryRowContext(t.Context(), "SELECT value FROM generate_series(1, 3)").Scan(&n), "authori")
}

// The adapter refuses the scripts by keyword, and even a transaction that runs
// one of them leaves the connection and the file writable.
// serial: takes the write lock on tests/shop.db, which the tests above use.
func TestSQLiteScriptSecondLine(t *testing.T) {
	a := openAdapter(t)
	db, err := a.DB()
	require.NoError(t, err)
	ctx := t.Context()
	marker := helpers.UniqueName(t, "second_line")
	other := openPlain(t, filepath.Join(helpers.SQLiteDataDir(t), "tests", "shop.db"))

	for _, statement := range []string{"BEGIN", "COMMIT", "ROLLBACK", "SAVEPOINT a", "PRAGMA query_only=on"} {
		for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
			require.ErrorContains(t, a.ExecuteScriptsCtx(ctx, method, statement, nil).Err(), "not allowed in scripts", "%s %s", method, statement)
		}
	}

	for _, tc := range []struct {
		statement string
		// execError and commitError are fragments of the expected errors,
		// empty when the step succeeds.
		execError, commitError string
	}{
		{"BEGIN", "within a transaction", ""},
		{"COMMIT", "", "no transaction is active"},
		{"ROLLBACK", "", "no transaction is active"},
		{"SAVEPOINT a", "", ""},
		{"PRAGMA query_only=on", "", ""},
	} {
		conn, err := db.Conn(ctx)
		require.NoError(t, err)
		tx, err := conn.BeginTx(ctx, nil)
		require.NoError(t, err, tc.statement)
		// The adapter's order: the statement, then commit (rollback when the
		// statement failed), then query_only=off on the connection.
		_, err = tx.ExecContext(ctx, tc.statement)
		if tc.execError != "" {
			require.ErrorContains(t, err, tc.execError, tc.statement)
			require.NoError(t, tx.Rollback(), tc.statement)
		} else {
			require.NoError(t, err, tc.statement)
			if tc.commitError != "" {
				require.ErrorContains(t, tx.Commit(), tc.commitError, tc.statement)
			} else {
				require.NoError(t, tx.Commit(), tc.statement)
			}
		}
		_, err = conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA query_only=off")
		require.NoError(t, err, tc.statement)
		// That connection writes again.
		_, err = conn.ExecContext(ctx, "INSERT INTO lock_probe (v) VALUES (?)", marker)
		require.NoError(t, err, tc.statement)
		require.NoError(t, conn.Close())

		// The pool writes, and another connection takes the write lock.
		require.NoError(t, a.ExecuteScriptsCtx(ctx, "POST", "INSERT INTO lock_probe (v) VALUES (?)", []any{marker}).Err(), tc.statement)
		holder, err := other.Conn(ctx)
		require.NoError(t, err)
		_, err = holder.ExecContext(ctx, "BEGIN IMMEDIATE")
		require.NoError(t, err, tc.statement)
		_, err = holder.ExecContext(ctx, "ROLLBACK")
		require.NoError(t, err, tc.statement)
		require.NoError(t, holder.Close())
	}
	_, err = db.ExecContext(ctx, "DELETE FROM lock_probe WHERE v = ?", marker)
	require.NoError(t, err)
}
