package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// Every file a prestd service or the tests container points at must be one the
// seed creates; a typo would otherwise only show as a service that cannot start.
func TestEveryConfiguredPathIsSeeded(t *testing.T) {
	t.Parallel()
	seeded := map[string]bool{}
	for _, f := range files {
		seeded["/data/"+f.path] = true
	}
	ref := regexp.MustCompile(`/data/[A-Za-z0-9_./-]+\.db`)
	for _, name := range []string{"../docker-compose.yml", "../../../testdata/prest_sqlite_registry.toml"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw, err := os.ReadFile(name)
			require.NoError(t, err)
			refs := ref.FindAllString(string(raw), -1)
			require.NotEmpty(t, refs, "no database path found")
			for _, r := range refs {
				require.True(t, seeded[r], "%s is referenced but not seeded", r)
			}
		})
	}
}

// prestd-wal is the only service whose file uses the write-ahead log.
func TestOnlyWALServiceUsesWAL(t *testing.T) {
	t.Parallel()
	var wal []string
	for _, f := range files {
		if f.wal {
			wal = append(wal, f.path)
		}
		_, err := fixtures.ReadFile("sql/" + f.script)
		require.NoError(t, err, "fixture %s", f.script)
	}
	require.Equal(t, []string{"prestd-wal/shop.db"}, wal)
}

// mockOpener answers the statements seeding one file runs, in order.
func mockOpener(t *testing.T, integrity string, orphans int) func(string) (*sql.DB, error) {
	t.Helper()
	i := 0
	return func(string) (*sql.DB, error) {
		f := files[i]
		i++
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		mock.ExpectExec(".").WillReturnResult(sqlmock.NewResult(0, 0))
		if f.wal {
			mock.ExpectQuery("journal_mode=WAL").WillReturnRows(sqlmock.NewRows([]string{"m"}).AddRow("wal"))
		}
		mock.ExpectQuery("integrity_check").WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(integrity))
		if integrity == "ok" {
			rows := sqlmock.NewRows([]string{"c"}).AddRow(orphans)
			mock.ExpectQuery("foreign_key_check").WillReturnRows(rows)
		}
		mock.ExpectClose()
		t.Cleanup(func() { require.NoError(t, mock.ExpectationsWereMet()) })
		return db, nil
	}
}

// Seeding removes what a previous run left, sidecar files included, so a stale
// WAL is never replayed into a new database.
func TestSeedReplacesOldFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old := filepath.Join(dir, files[0].path)
	require.NoError(t, os.MkdirAll(filepath.Dir(old), 0o755))
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		require.NoError(t, os.WriteFile(old+suffix, []byte("stale"), 0o600))
	}

	require.NoError(t, seed(context.Background(), dir, mockOpener(t, "ok", 0)))

	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		require.NoFileExists(t, old+suffix)
	}
}

// A file that fails either check stops the stack with the file named.
func TestSeedFailsOnBadFile(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		integrity string
		orphans   int
		want      string
	}{
		{"corrupt page", "row 1 missing from index", 0, "integrity_check"},
		{"orphan row", "ok", 1, "foreign_key_check"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := seed(context.Background(), t.TempDir(), mockOpener(t, tc.integrity, tc.orphans))
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, files[0].path)
		})
	}
}

// An open failure is returned, not ignored.
func TestSeedReturnsOpenError(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	err := seed(context.Background(), t.TempDir(), func(string) (*sql.DB, error) { return nil, boom })
	require.ErrorIs(t, err, boom)
}
