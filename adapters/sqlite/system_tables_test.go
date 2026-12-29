package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/config"
)

const (
	usersDDL = `CREATE TABLE IF NOT EXISTS "main"."prest_users" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "name" TEXT,
  "username" TEXT UNIQUE,
  "password" TEXT,
  "metadata" JSON
)`
	queriesDDL = `CREATE TABLE IF NOT EXISTS "main"."prest_queries" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "database_alias" TEXT NOT NULL DEFAULT '',
  "location" TEXT NOT NULL,
  "name" TEXT NOT NULL,
  "read_sql" TEXT,
  "write_sql" TEXT,
  "update_sql" TEXT,
  "delete_sql" TEXT,
  "description" TEXT,
  "created_by" TEXT,
  "created_at" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  "updated_at" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  UNIQUE ("database_alias", "location", "name")
)`
	indexDDL = `CREATE INDEX IF NOT EXISTS "main"."prest_queries_location_idx" ON "prest_queries" ("location")`
)

func expectExec(mock sqlmock.Sqlmock, query string) *sqlmock.ExpectedExec {
	return mock.ExpectPrepare(query).ExpectExec()
}

func TestEnsureAuthTable(t *testing.T) {
	t.Parallel()
	for _, schema := range []string{"main", ""} {
		a, mock := withMock(t)
		a.cfg.AuthSchema = schema
		mock.ExpectBegin()
		expectExec(mock, usersDDL).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectCommit()
		require.NoError(t, a.EnsureAuthTable(context.Background()))
	}
}

func TestEnsureQueriesTable(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	mock.ExpectBegin()
	expectExec(mock, queriesDDL).WillReturnResult(sqlmock.NewResult(0, 0))
	expectExec(mock, indexDDL).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	require.NoError(t, a.EnsureQueriesTable(context.Background()))
}

func TestEnsureTables_Failures(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	boom := errors.New("boom")

	mock.ExpectBegin()
	expectExec(mock, usersDDL).WillReturnError(boom)
	mock.ExpectRollback()
	require.ErrorIs(t, a.EnsureAuthTable(context.Background()), boom)

	mock.ExpectBegin()
	expectExec(mock, queriesDDL).WillReturnError(boom)
	mock.ExpectRollback()
	require.ErrorIs(t, a.EnsureQueriesTable(context.Background()), boom)

	mock.ExpectBegin()
	expectExec(mock, queriesDDL).WillReturnResult(sqlmock.NewResult(0, 0))
	expectExec(mock, indexDDL).WillReturnError(boom)
	mock.ExpectRollback()
	require.ErrorIs(t, a.EnsureQueriesTable(context.Background()), boom)
}

func TestEnsureTables_OnlyMainSchema(t *testing.T) {
	t.Parallel()
	a, _ := withMock(t)
	a.cfg.AuthSchema = "public"
	a.cfg.QueriesConf.Schema = "public"

	err := a.EnsureAuthTable(context.Background())
	require.ErrorIs(t, err, config.ErrSQLiteConfig)
	require.ErrorContains(t, err, "auth.schema")

	err = a.EnsureQueriesTable(context.Background())
	require.ErrorIs(t, err, config.ErrSQLiteConfig)
	require.ErrorContains(t, err, "queries.schema")
}

func TestEnsureTables_InvalidTableNamesNameTheKey(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"", "a.b", `u"; DROP TABLE x`, "a b", strings.Repeat("q", 64)} {
		a, _ := withMock(t)
		a.cfg.AuthTable = table
		a.cfg.QueriesConf.Table = table

		err := a.EnsureAuthTable(context.Background())
		require.ErrorIs(t, err, config.ErrSQLiteConfig, table)
		require.ErrorContains(t, err, "auth.table")

		err = a.EnsureQueriesTable(context.Background())
		require.ErrorIs(t, err, config.ErrSQLiteConfig, table)
		require.ErrorContains(t, err, "queries.table")
	}
}

func TestEnsureQueriesTable_LongestName(t *testing.T) {
	t.Parallel()
	for _, length := range []int{50, 51, 63} {
		a, mock := withMock(t)
		table := strings.Repeat("q", length)
		a.cfg.QueriesConf.Table = table
		mock.ExpectBegin()
		expectExec(mock, strings.Replace(queriesDDL, "prest_queries", table, 1)).WillReturnResult(sqlmock.NewResult(0, 0))
		expectExec(mock, strings.ReplaceAll(indexDDL, "prest_queries", table)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectCommit()
		require.NoError(t, a.EnsureQueriesTable(context.Background()), length)
	}
}
