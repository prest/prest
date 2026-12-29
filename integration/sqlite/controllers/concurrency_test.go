package sqlite_test

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	_ "github.com/ncruces/go-sqlite3/driver"
	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 50 clients mix inserts, batches, _returning updates and reads on a rollback
// journal file and on a WAL file: every answer is 2xx and no row is lost.
func TestSQLiteConcurrentWrites(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		description string
		server      func(*testing.T) string
	}{
		{"rollback journal", helpers.ServerURL},
		{"wal", helpers.SQLiteWALServerURL},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			base := tc.server(t)
			table := base + "/shop/main/conc"
			run := helpers.UniqueName(t, "conc")
			cleanup(t, table, "run", run)

			const clients, rounds = 50, 4
			var wg sync.WaitGroup
			for client := range clients {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for round := range rounds {
						n := client*1000 + round
						ok := func(method, target string, body any) {
							status, answer := send(t, method, target, body)
							assert.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, "%s %s: %s", method, target, answer)
						}
						ok(http.MethodPost, table, map[string]any{"run": run, "n": n})
						ok(http.MethodPost, base+"/batch/shop/main/conc", []map[string]any{{"run": run, "n": n}, {"run": run, "n": n, "a": "x"}})
						ok(http.MethodPatch, table+q("run", run, "n", "$eq."+itoa(n))+"&_returning=id", map[string]any{"c": 1})
						ok(http.MethodGet, table+q("run", run, "n", "$eq."+itoa(n)), nil)
					}
				}()
			}
			wg.Wait()
			require.JSONEq(t, `[{"count":600}]`, expect(t, http.MethodGet, table+q("_count", "*", "run", run), nil, http.StatusOK, "count"))
			require.JSONEq(t, `[{"count":600}]`, expect(t, http.MethodGet, table+q("_count", "*", "run", run, "c", "1"), nil, http.StatusOK, "updated"))
		})
	}
}

// Another process holds the write lock past the busy timeout: the write is 503
// without a path, and succeeds once the lock is gone.
// serial: the lock blocks every writer of the file.
func TestSQLiteLockedDatabaseIs503(t *testing.T) {
	for _, tc := range []struct {
		description, file string
		server            func(*testing.T) string
	}{
		{"rollback journal", "prestd/shop.db", helpers.ServerURL},
		{"wal", "prestd-wal/shop.db", helpers.SQLiteWALServerURL},
	} {
		t.Run(tc.description, func(t *testing.T) {
			base := tc.server(t)
			path := filepath.Join(helpers.SQLiteDataDir(t), tc.file)
			_, err := os.Stat(path)
			require.NoError(t, err)
			db, err := sql.Open("sqlite3", "file:"+path+"?mode=rw")
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, db.Close()) })
			holder, err := db.Conn(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, holder.Close()) })
			_, err = holder.ExecContext(t.Context(), "BEGIN IMMEDIATE")
			require.NoError(t, err)

			table := base + "/shop/main/lock_probe"
			marker := helpers.UniqueName(t, "locked")
			cleanup(t, table, "v", marker)
			// A write while the lock is held waits the busy timeout, then 503.
			status, answer := send(t, http.MethodPost, table, map[string]any{"v": marker})
			_, err = holder.ExecContext(t.Context(), "ROLLBACK")
			require.NoError(t, err)
			require.Equal(t, http.StatusServiceUnavailable, status, answer)
			require.JSONEq(t, `{"error":"database unavailable"}`, answer)

			// The same write succeeds once the lock is gone.
			expect(t, http.MethodPost, table, map[string]any{"v": marker}, http.StatusCreated, "after the lock")
			// Only that write left a row.
			require.Len(t, rows(t, table+q("v", marker), "one row"), 1)
		})
	}
}
