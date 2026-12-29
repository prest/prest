package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ncruces/go-sqlite3"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/querystore"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/prest/prest/v2/rowbudget"
)

const (
	listSQL = `SELECT "id", "database_alias", "location", "name", "read_sql", "write_sql", "update_sql", "delete_sql", ` +
		`"description", "created_by", CAST("created_at" AS TEXT) AS "created_at", CAST("updated_at" AS TEXT) AS "updated_at" ` +
		`FROM "main"."prest_queries" WHERE 1=1`
	getSQL = `SELECT "id", "database_alias", "location", "name", "read_sql", "write_sql", "update_sql", "delete_sql", ` +
		`"description", "created_by", CAST("created_at" AS TEXT) AS "created_at", CAST("updated_at" AS TEXT) AS "updated_at" ` +
		`FROM "main"."prest_queries" WHERE "database_alias" = ? AND "location" = ? AND "name" = ?`
	upsertSQL = `INSERT INTO "main"."prest_queries" ` +
		`("database_alias", "location", "name", "read_sql", "write_sql", "update_sql", "delete_sql", "description", "created_by") ` +
		`VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ` +
		`ON CONFLICT("database_alias", "location", "name") DO UPDATE SET ` +
		`"read_sql" = excluded."read_sql", "write_sql" = excluded."write_sql", ` +
		`"update_sql" = excluded."update_sql", "delete_sql" = excluded."delete_sql", ` +
		`"description" = excluded."description", "updated_at" = CURRENT_TIMESTAMP`
	deleteSQL = `DELETE FROM "main"."prest_queries" WHERE "database_alias" = ? AND "location" = ? AND "name" = ?`
)

var queryColumns = []string{
	"id", "database_alias", "location", "name", "read_sql", "write_sql", "update_sql", "delete_sql",
	"description", "created_by", "created_at", "updated_at",
}

func queryRow(rows *sqlmock.Rows, id int, name, read string, extra ...driver.Value) *sqlmock.Rows {
	values := []driver.Value{int64(id), "", "r", name, read, nil, nil, nil, nil, nil, "2026-01-01 00:00:00", "2026-01-02 00:00:00"}
	return rows.AddRow(append(values, extra...)...)
}

func expectRead(mock sqlmock.Sqlmock, query string, rows *sqlmock.Rows, args ...driver.Value) {
	mock.ExpectBegin()
	mock.ExpectQuery(query).WithArgs(args...).WillReturnRows(rows)
	mock.ExpectRollback()
}

func expectUpsert(mock sqlmock.Sqlmock, args ...driver.Value) {
	mock.ExpectBegin()
	expectExec(mock, upsertSQL).WithArgs(args...).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
}

func TestUpsertQuery(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	expectUpsert(mock, "shop", "r", "q", "select 1", nil, nil, nil, nil, "me")
	require.NoError(t, a.UpsertQuery(context.Background(), querystore.StoredQuery{
		DatabaseAlias: "shop", Location: "r", Name: "q", ReadSQL: "select 1", CreatedBy: "me",
	}))
}

// The mock expects nothing, so any statement fails too: the exact message proves
// that the guard refused, not the database.
func TestUpsertQuery_Refusals(t *testing.T) {
	t.Parallel()
	a, _ := withMock(t)
	for _, tc := range []struct {
		description string
		query       querystore.StoredQuery
		want        string
	}{
		{"parent directory as location", querystore.StoredQuery{Location: "..", Name: "q", ReadSQL: "x"}, `invalid location ".."`},
		{"empty location", querystore.StoredQuery{Name: "q", ReadSQL: "x"}, `invalid location ""`},
		{"separator in the location", querystore.StoredQuery{Location: "a/b", Name: "q", ReadSQL: "x"}, `invalid location "a/b"`},
		{"blank in the name", querystore.StoredQuery{Location: "r", Name: "a b", ReadSQL: "x"}, `invalid name "a b"`},
		{"empty name", querystore.StoredQuery{Location: "r", ReadSQL: "x"}, `invalid name ""`},
		{"parent directory in the name", querystore.StoredQuery{Location: "r", Name: "../q", ReadSQL: "x"}, `invalid name "../q"`},
		{"separator in the alias", querystore.StoredQuery{Location: "r", Name: "q", DatabaseAlias: "a/b", ReadSQL: "x"}, `invalid database "a/b"`},
		{"no SQL for any verb", querystore.StoredQuery{Location: "r", Name: "q", Description: "d"}, "at least one verb SQL column is required"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.EqualError(t, a.UpsertQuery(context.Background(), tc.query), tc.want)
		})
	}
}

func TestUpsertQuery_OneVerbIsEnough(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		description string
		query       querystore.StoredQuery
		args        []driver.Value
	}{
		{"read only", querystore.StoredQuery{ReadSQL: "x"}, []driver.Value{"x", nil, nil, nil}},
		{"write only", querystore.StoredQuery{WriteSQL: "x"}, []driver.Value{nil, "x", nil, nil}},
		{"update only", querystore.StoredQuery{UpdateSQL: "x"}, []driver.Value{nil, nil, "x", nil}},
		{"delete only", querystore.StoredQuery{DeleteSQL: "x"}, []driver.Value{nil, nil, nil, "x"}},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			a, mock := withMock(t)
			args := append([]driver.Value{"", "r", "q"}, tc.args...)
			expectUpsert(mock, append(args, nil, nil)...)
			tc.query.Location, tc.query.Name = "r", "q"
			require.NoError(t, a.UpsertQuery(context.Background(), tc.query))
		})
	}
}

func TestDeleteQuery_Refusals(t *testing.T) {
	t.Parallel()
	a, _ := withMock(t)
	for _, tc := range []struct{ description, alias, location, name, want string }{
		{"parent directory as location", "", "..", "q", `invalid location ".."`},
		{"blank in the name", "", "r", "a b", `invalid name "a b"`},
		{"separator in the alias", "a/b", "r", "q", `invalid database "a/b"`},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.EqualError(t, a.DeleteQuery(context.Background(), tc.alias, tc.location, tc.name), tc.want)
		})
	}
}

func TestDeleteQuery(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	ctx := context.Background()

	mock.ExpectBegin()
	expectExec(mock, deleteSQL).WithArgs("", "r", "q").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, a.DeleteQuery(ctx, "", "r", "q"))

	mock.ExpectBegin()
	expectExec(mock, deleteSQL).WithArgs("", "r", "q").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	require.EqualError(t, a.DeleteQuery(ctx, "", "r", "q"), "query not found")

	mock.ExpectBegin()
	expectExec(mock, deleteSQL).WillReturnError(sqlite3.BUSY)
	mock.ExpectRollback()
	require.ErrorIs(t, a.DeleteQuery(ctx, "", "r", "q"), dberr.ErrUnavailable)
}

func TestRegistry_OnlyMainSchema(t *testing.T) {
	t.Parallel()
	a, _ := withMock(t)
	a.cfg.QueriesConf.Schema = "public"
	ctx := context.Background()

	_, listErr := a.ListQueries(ctx, "", "")
	_, getErr := a.GetQuery(ctx, "", "r", "q")
	upsertErr := a.UpsertQuery(ctx, querystore.StoredQuery{Location: "r", Name: "q", ReadSQL: "x"})
	deleteErr := a.DeleteQuery(ctx, "", "r", "q")
	for _, err := range []error{listErr, getErr, upsertErr, deleteErr} {
		require.ErrorIs(t, err, config.ErrSQLiteConfig)
		require.ErrorContains(t, err, "queries.schema")
	}
}

func TestRegistry_AnotherDatabaseIsRefused(t *testing.T) {
	t.Parallel()
	a, _ := withMock(t)
	ctx := ctxFor("other")

	_, listErr := a.ListQueries(ctx, "", "")
	_, getErr := a.GetQuery(ctx, "", "r", "q")
	upsertErr := a.UpsertQuery(ctx, querystore.StoredQuery{Location: "r", Name: "q", ReadSQL: "x"})
	deleteErr := a.DeleteQuery(ctx, "", "r", "q")
	for _, err := range []error{listErr, getErr, upsertErr, deleteErr} {
		require.ErrorContains(t, err, `unknown database alias "other"`)
	}
}

func TestListQueries_MaxRows(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	a.cfg.HTTPMaxRows = 7
	ctx := context.Background()

	rows := queryRow(sqlmock.NewRows(queryColumns), 1, "q", "select 1")
	expectRead(mock, listSQL+` AND "database_alias" = ? AND "location" = ? LIMIT 7`, rows, "shop", "r")
	out, err := a.ListQueries(ctx, "shop", "r")
	require.NoError(t, err)
	require.Equal(t, []querystore.StoredQuery{{
		ID: 1, Location: "r", Name: "q", ReadSQL: "select 1",
		CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-02 00:00:00",
	}}, out)

	expectRead(mock, listSQL+` LIMIT 7`, sqlmock.NewRows(queryColumns))
	out, err = a.ListQueries(ctx, "", "")
	require.NoError(t, err)
	require.Empty(t, out)
}

func TestListQueries_RowBudget(t *testing.T) {
	t.Parallel()
	wrapped := "SELECT q.*, COUNT(*) OVER () AS prest_total FROM (" + listSQL + " LIMIT ?) AS q LIMIT ?"
	cols := append(append([]string{}, queryColumns...), "prest_total")
	rowsOf := func(n int, total int64) *sqlmock.Rows {
		rows := sqlmock.NewRows(cols)
		for i := range n {
			queryRow(rows, i+1, fmt.Sprintf("q%d", i), "select 1", total)
		}
		return rows
	}

	a, mock := withMock(t)
	budget := rowbudget.New(2)
	ctx := rowbudget.WithBudget(context.Background(), budget)

	expectRead(mock, wrapped, rowsOf(2, 3), int64(3), int64(2))
	out, err := a.ListQueries(ctx, "", "")
	require.ErrorIs(t, err, dberr.ErrTooManyRows)
	require.Nil(t, out)
	require.Equal(t, 2, budget.Remaining())

	mock.ExpectBegin()
	mock.ExpectQuery(wrapped).WillReturnError(errors.New("boom"))
	mock.ExpectRollback()
	_, err = a.ListQueries(ctx, "", "")
	require.Error(t, err)
	require.Equal(t, 2, budget.Remaining())

	expectRead(mock, wrapped, rowsOf(2, 2), int64(3), int64(2))
	out, err = a.ListQueries(ctx, "", "")
	require.NoError(t, err)
	require.Len(t, out, 2)
	require.Equal(t, 0, budget.Remaining())

	exists := "SELECT EXISTS (" + listSQL + ")"
	expectRead(mock, exists, sqlmock.NewRows([]string{"e"}).AddRow(1))
	_, err = a.ListQueries(ctx, "", "")
	require.ErrorIs(t, err, dberr.ErrTooManyRows)

	expectRead(mock, exists, sqlmock.NewRows([]string{"e"}).AddRow(0))
	out, err = a.ListQueries(ctx, "", "")
	require.NoError(t, err)
	require.Empty(t, out)

	mock.ExpectBegin()
	mock.ExpectQuery(exists).WillReturnError(errors.New("boom"))
	mock.ExpectRollback()
	_, err = a.ListQueries(ctx, "", "")
	require.Error(t, err)
}

func TestListQueries_RefusedSend(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	mock.ExpectBegin()
	mock.ExpectRollback()
	_, err := a.ListQueries(requestbudget.With(context.Background(), &refuseAfter{}), "", "")
	require.ErrorIs(t, err, requestbudget.ErrExhausted)
}

func TestListQueries_ScanFailure(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	expectRead(mock, listSQL+` LIMIT 10000`, sqlmock.NewRows([]string{"id"}).AddRow("x"))
	_, err := a.ListQueries(context.Background(), "", "")
	require.Error(t, err)
}

func TestGetQuery(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	ctx := context.Background()

	expectRead(mock, getSQL, sqlmock.NewRows(queryColumns), "shop", "r", "q")
	expectRead(mock, getSQL, queryRow(sqlmock.NewRows(queryColumns), 4, "q", "select 1"), "", "r", "q")
	got, err := a.GetQuery(ctx, "shop", "r", "q")
	require.NoError(t, err)
	require.Equal(t, int64(4), got.ID)

	expectRead(mock, getSQL, sqlmock.NewRows(queryColumns), "", "r", "q")
	_, err = a.GetQuery(ctx, "", "r", "q")
	require.ErrorIs(t, err, sql.ErrNoRows)

	mock.ExpectBegin()
	mock.ExpectQuery(getSQL).WillReturnError(sqlite3.BUSY)
	mock.ExpectRollback()
	_, err = a.GetQuery(ctx, "", "r", "q")
	require.ErrorIs(t, err, dberr.ErrUnavailable)
}

func writeQueries(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	return dir
}

func TestImportFromFilesystem_SkipsUnusableFiles(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	dir := writeQueries(t, map[string]string{
		"r/a.read.sql":        "read a",
		"r/a.write.sql":       "write a",
		"r/a.update.sql":      "update a",
		"r/a.delete.sql":      "delete a",
		"r/b.read.sql":        "read b",
		"r/nested/c.read.sql": "x",
		"bad name/d.read.sql": "x",
		"r/bad name.read.sql": "x",
		"r/plain.sql":         "x",
		"r/.read.sql":         "x",
		"root.read.sql":       "x",
	})
	expectRead(mock, getSQL, sqlmock.NewRows(queryColumns), "", "r", "a")
	expectUpsert(mock, "", "r", "a", "read a", "write a", "update a", "delete a", nil, "filesystem-import")
	expectRead(mock, getSQL, sqlmock.NewRows(queryColumns), "", "r", "b")
	expectUpsert(mock, "", "r", "b", "read b", nil, nil, nil, nil, "filesystem-import")

	report, err := a.ImportFromFilesystem(context.Background(), dir, "")
	require.NoError(t, err)
	require.Equal(t, querystore.ImportReport{Inserted: 2}, report)
}

func TestImportFromFilesystem_SymlinkOutOfTheDirectory(t *testing.T) {
	t.Parallel()
	a, _ := withMock(t)
	outside := writeQueries(t, map[string]string{"secret.txt": "SELECT 'pwned'"})
	dir := writeQueries(t, map[string]string{"r/keep.read.sql": "keep"})
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "r", "escape.read.sql")))

	report, err := a.ImportFromFilesystem(context.Background(), dir, "")
	require.EqualError(t, err, "invalid script path: r/escape.read.sql")
	require.Zero(t, report)
}

// serial: changes the working directory to use a relative queries location.
func TestImportFromFilesystem_RelativeLocationWithAbsoluteSymlinks(t *testing.T) {
	dir := writeQueries(t, map[string]string{"queries/shared/body.txt": "shared", "secret.txt": "SELECT 'pwned'"})
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "queries", "r"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(dir, "queries", "shared", "body.txt"), filepath.Join(dir, "queries", "r", "a.read.sql")))
	t.Chdir(dir)

	a, mock := withMock(t)
	expectRead(mock, getSQL, sqlmock.NewRows(queryColumns), "", "r", "a")
	expectUpsert(mock, "", "r", "a", "shared", nil, nil, nil, nil, "filesystem-import")
	report, err := a.ImportFromFilesystem(context.Background(), "queries", "")
	require.NoError(t, err)
	require.Equal(t, querystore.ImportReport{Inserted: 1}, report)

	require.NoError(t, os.Symlink(filepath.Join(dir, "secret.txt"), filepath.Join(dir, "queries", "r", "escape.read.sql")))
	_, err = a.ImportFromFilesystem(context.Background(), "queries", "")
	require.EqualError(t, err, "invalid script path: r/escape.read.sql")
}

func TestImportFromFilesystem_SymlinkWithinTheDirectory(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	dir := writeQueries(t, map[string]string{"shared/body.txt": "shared"})
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "r"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(dir, "shared", "body.txt"), filepath.Join(dir, "r", "a.read.sql")))
	expectRead(mock, getSQL, sqlmock.NewRows(queryColumns), "", "r", "a")
	expectUpsert(mock, "", "r", "a", "shared", nil, nil, nil, nil, "filesystem-import")

	report, err := a.ImportFromFilesystem(context.Background(), dir, "")
	require.NoError(t, err)
	require.Equal(t, querystore.ImportReport{Inserted: 1}, report)
}

func TestImportFromFilesystem_Existing(t *testing.T) {
	t.Parallel()
	existing := func() *sqlmock.Rows {
		return queryRow(sqlmock.NewRows(queryColumns), 1, "a", "old")
	}
	cases := []struct {
		description string
		files       map[string]string
		policy      string
		upsert      []driver.Value
		want        querystore.ImportReport
		wantErr     string
	}{
		{"same content is skipped", map[string]string{"r/a.read.sql": "old"}, "", nil, querystore.ImportReport{Skipped: 1}, ""},
		{"a new verb is merged", map[string]string{"r/a.write.sql": "w"}, config.QueriesImportPolicyError,
			[]driver.Value{"", "r", "a", "old", "w", nil, nil, nil, nil}, querystore.ImportReport{Updated: 1}, ""},
		{"a conflict overwrites by default", map[string]string{"r/a.read.sql": "new", "r/a.update.sql": "u", "r/a.delete.sql": "d"}, "",
			[]driver.Value{"", "r", "a", "new", nil, "u", "d", nil, nil}, querystore.ImportReport{Updated: 1}, ""},
		{"a conflict is skipped", map[string]string{"r/a.read.sql": "new"}, config.QueriesImportPolicySkip, nil, querystore.ImportReport{Skipped: 1}, ""},
		{"a conflict fails", map[string]string{"r/a.read.sql": "new"}, config.QueriesImportPolicyError, nil, querystore.ImportReport{}, "import conflict for r/a"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			a, mock := withMock(t)
			expectRead(mock, getSQL, existing(), "", "r", "a")
			if tc.upsert != nil {
				expectUpsert(mock, tc.upsert...)
			}
			report, err := a.ImportFromFilesystem(context.Background(), writeQueries(t, tc.files), tc.policy)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, report)
		})
	}
}

func TestImportFromFilesystem_Failures(t *testing.T) {
	t.Parallel()
	a, mock := withMock(t)
	ctx := context.Background()
	boom := errors.New("boom")
	dir := writeQueries(t, map[string]string{"r/a.read.sql": "read"})

	mock.ExpectBegin()
	mock.ExpectQuery(getSQL).WillReturnError(boom)
	mock.ExpectRollback()
	_, err := a.ImportFromFilesystem(ctx, dir, "")
	require.ErrorIs(t, err, boom)
	require.ErrorContains(t, err, "r/a")

	expectRead(mock, getSQL, sqlmock.NewRows(queryColumns), "", "r", "a")
	mock.ExpectBegin()
	expectExec(mock, upsertSQL).WillReturnError(boom)
	mock.ExpectRollback()
	_, err = a.ImportFromFilesystem(ctx, dir, "")
	require.ErrorIs(t, err, boom)

	expectRead(mock, getSQL, queryRow(sqlmock.NewRows(queryColumns), 1, "a", "old"), "", "r", "a")
	mock.ExpectBegin()
	expectExec(mock, upsertSQL).WillReturnError(boom)
	mock.ExpectRollback()
	_, err = a.ImportFromFilesystem(ctx, dir, "")
	require.ErrorIs(t, err, boom)

	report, err := a.ImportFromFilesystem(ctx, filepath.Join(dir, "missing"), "")
	require.NoError(t, err)
	require.Zero(t, report)

	_, err = a.ImportFromFilesystem(ctx, filepath.Join(dir, "r", "a.read.sql"), "")
	require.EqualError(t, err, "queries path is not a directory")

	_, err = a.ImportFromFilesystem(ctx, filepath.Join(dir, "r", "a.read.sql", "x"), "")
	require.ErrorContains(t, err, "stat queries path")
}
