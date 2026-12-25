package mysql

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/rowbudget"
	"github.com/stretchr/testify/require"
)

func TestScanFilesystemQueriesIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "itest", "nested"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "bad name"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "itest", "get.read.sql"), []byte("select 1"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "itest", "get.write.sql"), []byte("insert 1"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "itest", "nested", "get.read.sql"), []byte("select nested"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad name", "get.read.sql"), []byte("select bad"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "itest", "bad name.read.sql"), []byte("select unsafe"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "itest", "get.sql"), []byte("select plain"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "get.read.sql"), []byte("select root"), 0o644))

	got, err := scanFilesystemQueries(dir)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "itest", got[0].Location)
	require.Equal(t, "get", got[0].Name)
	require.Equal(t, "select 1", got[0].ReadSQL)
	require.Equal(t, "insert 1", got[0].WriteSQL)
	require.Empty(t, got[0].UpdateSQL)
	require.Empty(t, got[0].DeleteSQL)
}

func TestImportFromFilesystemLookupError(t *testing.T) {
	a, mock := withFlex(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "itest"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "itest", "get.read.sql"), []byte("select 1"), 0o644))

	driverErr := errors.New("connection reset")
	mock.ExpectQuery("name = ?").WillReturnError(driverErr)
	report, err := a.ImportFromFilesystem(ctx, dir, "")
	require.ErrorIs(t, err, driverErr)
	require.Contains(t, err.Error(), "itest/get")
	require.Equal(t, 0, report.Inserted)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestImportFromFilesystemInsertsOnNoRows(t *testing.T) {
	a, mock := withFlex(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "itest"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "itest", "get.read.sql"), []byte("select 1"), 0o644))

	mock.ExpectQuery("name = ?").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectExec("VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) AS new").WillReturnResult(sqlmock.NewResult(1, 1))
	report, err := a.ImportFromFilesystem(ctx, dir, "")
	require.NoError(t, err)
	require.Equal(t, 1, report.Inserted)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestMySQLListQueriesMaxRows(t *testing.T) {
	cols := []string{"id", "database_alias", "location", "name", "read_sql", "write_sql", "update_sql", "delete_sql", "description", "created_by", "created_at", "updated_at"}
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	t.Run("default max bounds the registry list", func(t *testing.T) {
		a, mock := withFlex(t)
		// The filters come first and the fixed LIMIT closes the statement.
		mock.ExpectQuery("AND database_alias = ? AND location = ? LIMIT 10000").
			WithArgs("shop", "r").
			WillReturnRows(sqlmock.NewRows(cols))
		_, err := a.ListQueries(ctx, "shop", "r")
		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("configured max bounds the unfiltered list", func(t *testing.T) {
		a, mock := withFlex(t)
		a.cfg.HTTPMaxRows = 7
		// No filters: the LIMIT follows the base WHERE 1=1 directly.
		mock.ExpectQuery("WHERE 1=1 LIMIT 7").
			WithoutArgs().
			WillReturnRows(sqlmock.NewRows(cols))
		_, err := a.ListQueries(ctx, "", "")
		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// S61: the budgeted registry listing counts the grant+1 subquery with a window
// in the database, binds both LIMITs, and sends at most the grant.
func TestMySQLListQueriesBudgetNeverReceivesProbeRow(t *testing.T) {
	const listing = "SELECT id, database_alias, location, name, read_sql, write_sql, update_sql, delete_sql,\n" +
		"\t\tdescription, created_by, CAST(created_at AS CHAR), CAST(updated_at AS CHAR)\n" +
		"\t\tFROM `shop`.`prest_queries` WHERE 1=1"
	wrap := func(filters string) string {
		return "SELECT q.*, COUNT(*) OVER () AS prest_total FROM (" + listing + filters + " LIMIT ?) AS q LIMIT ?"
	}
	cols := []string{"id", "database_alias", "location", "name", "read_sql", "write_sql", "update_sql", "delete_sql", "description", "created_by", "created_at", "updated_at", "prest_total"}
	rowsOf := func(n int, total int64) *sqlmock.Rows {
		rows := sqlmock.NewRows(cols)
		for i := 1; i <= n; i++ {
			rows.AddRow(int64(i), "", "r", fmt.Sprintf("q%d", i), "select 1", nil, nil, nil, nil, nil, "2024-01-01", "2024-01-02", total)
		}
		return rows
	}
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	t.Run("total above the grant is refused from grant rows", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(2)
		mock.ExpectQuery(wrap("")).
			WithArgs(int64(3), int64(2)).
			WillReturnRows(rowsOf(2, 3))

		out, err := a.ListQueries(rowbudget.WithBudget(dbCtx, b), "", "")
		require.ErrorIs(t, err, dberr.ErrTooManyRows)
		require.Nil(t, out)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("total at the grant succeeds", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(2)
		mock.ExpectQuery(wrap(" AND database_alias = ? AND location = ?")).
			WithArgs("shop", "r", int64(3), int64(2)).
			WillReturnRows(rowsOf(2, 2))

		out, err := a.ListQueries(rowbudget.WithBudget(dbCtx, b), "shop", "r")
		require.NoError(t, err)
		require.Len(t, out, 2)
		require.Equal(t, "q2", out[1].Name)
		require.Equal(t, 0, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("an empty listing spends nothing", func(t *testing.T) {
		a, mock := withMock(t)
		b := rowbudget.New(2)
		mock.ExpectQuery(wrap("")).
			WithArgs(int64(3), int64(2)).
			WillReturnRows(rowsOf(0, 0))

		out, err := a.ListQueries(rowbudget.WithBudget(dbCtx, b), "", "")
		require.NoError(t, err)
		require.Empty(t, out)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// With a request budget the registry listing reserves before it reads, fetches
// at most grant rows, and refuses a listing larger than its grant.
func TestMySQLListQueriesRequestBudget(t *testing.T) {
	cols := []string{"id", "database_alias", "location", "name", "read_sql", "write_sql", "update_sql", "delete_sql", "description", "created_by", "created_at", "updated_at", "prest_total"}
	rowsOf := func(n int) *sqlmock.Rows {
		rows := sqlmock.NewRows(cols)
		for i := 1; i <= n; i++ {
			rows.AddRow(int64(i), "", "r", fmt.Sprintf("q%d", i), "select 1", nil, nil, nil, nil, nil, "2024-01-01", "2024-01-02", int64(n))
		}
		return rows
	}
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	t.Run("over the grant is refused and released", func(t *testing.T) {
		a, mock := withFlex(t)
		b := rowbudget.New(2)
		mock.ExpectQuery("WHERE 1=1 LIMIT ?) AS q LIMIT ?").
			WithArgs(int64(3), int64(2)).
			WillReturnRows(sqlmock.NewRows(cols).
				AddRow(int64(1), "", "r", "q1", "select 1", nil, nil, nil, nil, nil, "2024-01-01", "2024-01-02", int64(3)).
				AddRow(int64(2), "", "r", "q2", "select 1", nil, nil, nil, nil, nil, "2024-01-01", "2024-01-02", int64(3)))

		out, err := a.ListQueries(rowbudget.WithBudget(dbCtx, b), "", "")
		require.ErrorIs(t, err, dberr.ErrTooManyRows)
		require.Nil(t, out)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("within the grant spends the rows", func(t *testing.T) {
		a, mock := withFlex(t)
		b := rowbudget.New(2)
		mock.ExpectQuery("AND database_alias = ? AND location = ? LIMIT ?) AS q LIMIT ?").
			WithArgs("shop", "r", int64(3), int64(2)).
			WillReturnRows(rowsOf(2))

		out, err := a.ListQueries(rowbudget.WithBudget(dbCtx, b), "shop", "r")
		require.NoError(t, err)
		require.Len(t, out, 2)
		require.Equal(t, 0, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("driver errors release the grant", func(t *testing.T) {
		a, mock := withFlex(t)
		b := rowbudget.New(2)
		ctx := rowbudget.WithBudget(dbCtx, b)

		mock.ExpectQuery("AS q LIMIT ?").WillReturnError(errors.New("boom"))
		_, err := a.ListQueries(ctx, "", "")
		require.Error(t, err)
		require.Equal(t, 2, b.Remaining())

		mock.ExpectQuery("AS q LIMIT ?").WillReturnRows(rowsOf(1).RowError(0, errors.New("row boom")))
		_, err = a.ListQueries(ctx, "", "")
		require.Error(t, err)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("grant 0 asks only whether a row exists", func(t *testing.T) {
		a, mock := withFlex(t)
		ctx := rowbudget.WithBudget(dbCtx, rowbudget.New(0))

		// An outer LIMIT 0 would hide the rows and their count, so an
		// existing entry on an exhausted budget is refused.
		mock.ExpectQuery("SELECT EXISTS (SELECT id, database_alias").
			WithArgs("shop").
			WillReturnRows(sqlmock.NewRows([]string{"EXISTS"}).AddRow(int64(1)))
		out, err := a.ListQueries(ctx, "shop", "")
		require.ErrorIs(t, err, dberr.ErrTooManyRows)
		require.Nil(t, out)

		// No entry: an empty listing.
		mock.ExpectQuery("SELECT EXISTS (SELECT id, database_alias").
			WillReturnRows(sqlmock.NewRows([]string{"EXISTS"}).AddRow(int64(0)))
		out, err = a.ListQueries(ctx, "", "")
		require.NoError(t, err)
		require.Empty(t, out)

		// A failed existence check is an error.
		mock.ExpectQuery("SELECT EXISTS (SELECT id, database_alias").WillReturnError(errors.New("boom"))
		_, err = a.ListQueries(ctx, "", "")
		require.Error(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}
