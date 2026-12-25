package postgres_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/postgres"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/integration/helpers"
)

// ownTx opens a transaction on an adapter that only the calling test uses, so
// the test can create, read and check state without going through WriteSQLCtx.
func ownTx(t *testing.T, a adapters.Adapter) *sql.Tx {
	t.Helper()
	tx, err := a.(adapters.TransactionManager).GetTransaction()
	require.NoError(t, err)
	return tx
}

// ownExec runs one statement on the test's own connection and commits it.
func ownExec(t *testing.T, a adapters.Adapter, query string, args ...any) int64 {
	t.Helper()
	tx := ownTx(t, a)
	res, err := tx.Exec(query, args...)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("own statement failed: %v", err)
	}
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	return n
}

// ownErr runs one statement on the test's own connection, expects it to fail,
// and returns the driver error so a test can compare error texts.
func ownErr(t *testing.T, a adapters.Adapter, query string) error {
	t.Helper()
	tx := ownTx(t, a)
	defer func() { _ = tx.Rollback() }()
	_, err := tx.Exec(query)
	require.Error(t, err)
	return err
}

// nestedOnly is a predicate a statement can carry to prove, from inside the
// database, how it ran: current_query() is the text of the statement being
// executed, which is the count wrap when the script nested and the bare text
// when it fell back. No backend state is read afterwards, so the proof does not
// depend on which pooled connection ran the statement or whether it is still
// open.
const nestedOnly = "position('WITH w AS MATERIALIZED (' in current_query()) = 1"

// ownValue reads one text column of one row through the test's own connection.
func ownValue(t *testing.T, own adapters.Adapter, query string, args ...any) string {
	t.Helper()
	tx := ownTx(t, own)
	defer func() { _ = tx.Rollback() }()
	var v string
	require.NoError(t, tx.QueryRow(query, args...).Scan(&v))
	return v
}

func rowsAffected(t *testing.T, sc adapters.Scanner) int64 {
	t.Helper()
	require.NoError(t, sc.Err())
	var body struct {
		RowsAffected int64 `json:"rows_affected"`
	}
	require.NoError(t, json.Unmarshal(sc.Bytes(), &body), "body: %s", sc.Bytes())
	return body.RowsAffected
}

// TestWriteSQLCountRealEngine runs the write-script count on the stack
// database. Row-returning statements are counted inside the database and keep
// today's rows_affected; statements that cannot nest run today's Exec. How a
// statement ran is proven from inside it with current_query() (nestedOnly, or
// a column set to current_query()), never by reading backend state later.
func TestWriteSQLCountRealEngine(t *testing.T) {
	own := setupTestDB(t).Adapter
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, helpers.Databases()[0])

	table := helpers.UniqueName(t, "write_count")
	quoted := pq.QuoteIdentifier(table)
	ownExec(t, own, "CREATE TABLE public."+quoted+" (id int PRIMARY KEY, v text)")
	t.Cleanup(func() { ownExec(t, own, "DROP TABLE IF EXISTS public."+quoted) })
	const seeded = 7
	ownExec(t, own, "INSERT INTO public."+quoted+" (id) SELECT g FROM generate_series(1, $1::int) g", seeded)

	t.Run("a: a SELECT of 5000 rows is counted in the database", func(t *testing.T) {
		// Expected: rows_affected 5000, as the SELECT 5000 tag reported before.
		// The rows pass the filter only when the statement runs inside the
		// materialized count wrap; run bare, it would count 0.
		a := setupTestDB(t).Adapter
		sc := postgres.WriteSQLCtxExported(ctx, a,
			"SELECT g FROM generate_series(1, 5000) g WHERE "+nestedOnly, nil)
		require.Equal(t, int64(5000), rowsAffected(t, sc), "the statement was not nested")
	})

	t.Run("b: UPDATE RETURNING reports the tag's row count", func(t *testing.T) {
		// Expected: the count of returned rows equals the RowsAffected that the
		// same UPDATE without RETURNING reports on a plain connection.
		a := setupTestDB(t).Adapter
		sc := postgres.WriteSQLCtxExported(ctx, a, "UPDATE public."+quoted+" SET id = id RETURNING id", nil)
		got := rowsAffected(t, sc)
		require.Equal(t, int64(seeded), got)
		require.Equal(t, ownExec(t, own, "UPDATE public."+quoted+" SET id = id"), got)
	})

	t.Run("c: INSERT ... SELECT ... RETURNING reports the inserted count", func(t *testing.T) {
		// Expected: 5 inserted rows, counted from the RETURNING rows.
		a := setupTestDB(t).Adapter
		sc := postgres.WriteSQLCtxExported(ctx, a,
			"INSERT INTO public."+quoted+" (id) SELECT g FROM generate_series(100, 104) g RETURNING id", nil)
		require.Equal(t, int64(5), rowsAffected(t, sc))
	})

	t.Run("d: DML without RETURNING falls back to today's tag", func(t *testing.T) {
		// Expected: the wrap cannot prepare (no RETURNING), so today's Exec runs
		// once and its UPDATE tag is the answer. The rows record the text that
		// wrote them, which is the bare statement, not the wrap.
		a := setupTestDB(t).Adapter
		stmt := "UPDATE public." + quoted + " SET v = current_query() WHERE id <= 3"
		sc := postgres.WriteSQLCtxExported(ctx, a, stmt, nil)
		require.Equal(t, int64(3), rowsAffected(t, sc))
		require.Equal(t, stmt, ownValue(t, own, "SELECT v FROM public."+quoted+" WHERE id = 1"))
	})

	t.Run("e: a leading WITH holding DML is described and refused (v13)", func(t *testing.T) {
		// Expected: data-modifying WITH must be at the top level, so the wrap is
		// refused. The describe step then finds that the outer SELECT returns
		// rows, so the script is refused with the neutral text and never runs:
		// every row keeps the v it had before. Session and transaction cases
		// live in write_describe_test.go.
		stmt := "WITH x AS (UPDATE public." + quoted + " SET v = current_query() RETURNING id) SELECT * FROM x"
		snapshot := "SELECT string_agg(id || ':' || COALESCE(v, ''), ',' ORDER BY id) FROM public." + quoted
		before := ownValue(t, own, snapshot)
		a := setupTestDB(t).Adapter
		sc := postgres.WriteSQLCtxExported(ctx, a, stmt, nil)
		require.EqualError(t, sc.Err(), "write script returns rows that cannot be counted")
		require.Equal(t, before, ownValue(t, own, snapshot), "the refused statement wrote rows")
	})

	t.Run("f: in a request transaction the fallback commits", func(t *testing.T) {
		// Expected: SAVEPOINT, refused wrap, ROLLBACK TO SAVEPOINT, then today's
		// UPDATE in the same transaction, which commits and is visible after.
		a := setupTestDB(t).Adapter
		marker := helpers.UniqueName(t, "wc_f")
		txCtx := pctx.WithRequestSettings(ctx, pctx.RequestSettings{pctx.RequestMethodSetting: "POST"})
		sc := postgres.WriteSQLCtxExported(txCtx, a,
			"UPDATE public."+quoted+" SET v = $1 WHERE id = 1", []any{marker})
		require.Equal(t, int64(1), rowsAffected(t, sc))

		tx := ownTx(t, own)
		defer func() { _ = tx.Rollback() }()
		var v string
		require.NoError(t, tx.QueryRow("SELECT v FROM public."+quoted+" WHERE id = 1").Scan(&v))
		require.Equal(t, marker, v)

		// A nesting statement in a request transaction commits too.
		sc = postgres.WriteSQLCtxExported(txCtx, a,
			"UPDATE public."+quoted+" SET v = 'nested' WHERE id = 2 RETURNING id", nil)
		require.Equal(t, int64(1), rowsAffected(t, sc))
	})

	t.Run("g: runtime and cast errors keep today's text", func(t *testing.T) {
		// Expected: MATERIALIZED evaluates every select-list value, so division
		// by zero fails as before, with today's prefix and driver text.
		a := setupTestDB(t).Adapter
		const div = "SELECT 1/(g-3) FROM generate_series(1, 5) g"
		sc := postgres.WriteSQLCtxExported(ctx, a, div, nil)
		require.Error(t, sc.Err())
		require.Equal(t, "could not peform sql: "+ownErr(t, own, div).Error(), sc.Err().Error())

		// A literal cast fails while parsing: the wrap and the bare prepare both
		// fail, nothing executes, and the error is today's prepare error.
		const cast = "SELECT 'x'::int"
		sc = postgres.WriteSQLCtxExported(ctx, a, cast, nil)
		require.Error(t, sc.Err())
		require.Equal(t, "could not prepare sql: "+ownErr(t, own, cast).Error(), sc.Err().Error())
	})

	t.Run("h: a trailing comment after the terminator still nests", func(t *testing.T) {
		// Expected: the comment tail and ';' are cut, so the wrap prepares and
		// the count is 50; run bare, the nestedOnly filter would count 0.
		a := setupTestDB(t).Adapter
		sc := postgres.WriteSQLCtxExported(ctx, a,
			"SELECT g FROM generate_series(1, 50) g WHERE "+nestedOnly+"; -- trailing note", nil)
		require.Equal(t, int64(50), rowsAffected(t, sc), "the statement was not nested")
	})
}

// TestWriteSQLCountForms records, for each statement form, whether it nested
// or fell back, and the SQLSTATE the count wrap was refused with. The verdict
// is asserted where it is certain on PostgreSQL 12 and later; the rest is
// logged for the report (run with -v).
func TestWriteSQLCountForms(t *testing.T) {
	own := setupTestDB(t).Adapter
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, helpers.Databases()[0])

	table := helpers.UniqueName(t, "write_forms")
	quoted := "public." + pq.QuoteIdentifier(table)
	ownExec(t, own, "CREATE TABLE "+quoted+" (id int PRIMARY KEY, v text)")
	t.Cleanup(func() { ownExec(t, own, "DROP TABLE IF EXISTS "+quoted) })
	ownExec(t, own, "INSERT INTO "+quoted+" (id) SELECT g FROM generate_series(1, 4) g")

	// refusedFallback: the wrap cannot nest the form, and the fallback refuses
	// it (v14 R1 for COPY, R2 for keywords outside the allowlist), so nothing
	// runs and the fixed refusal text is returned.
	const nested, fallback, refusedFallback, either = "nested", "fallback", "refused fallback", ""
	forms := []struct {
		description string
		stmt        func(marker string) string
		want        string
	}{
		{"VALUES", func(m string) string { return "VALUES (1 /* " + m + " */), (2)" }, nested},
		{"TABLE", func(m string) string { return "TABLE " + quoted + " /* " + m + " */" }, nested},
		{"SELECT FOR UPDATE", func(m string) string { return "SELECT id /* " + m + " */ FROM " + quoted + " FOR UPDATE" }, nested},
		{"SELECT with LIMIT, OFFSET and ORDER BY", func(m string) string {
			return "SELECT id /* " + m + " */ FROM " + quoted + " ORDER BY id LIMIT 2 OFFSET 1"
		}, nested},
		{"leading WITH without DML", func(m string) string {
			return "WITH x AS (SELECT id FROM " + quoted + ") SELECT id /* " + m + " */ FROM x"
		}, nested},
		{"set-returning function", func(m string) string { return "SELECT generate_series(1, 9) /* " + m + " */" }, nested},
		{"DELETE RETURNING", func(m string) string { return "DELETE FROM " + quoted + " WHERE id > 100 /* " + m + " */ RETURNING id" }, nested},
		{"INSERT without RETURNING", func(m string) string {
			return "INSERT INTO " + quoted + " (id, v) VALUES (200, '" + m + "')"
		}, fallback},
		{"DDL", func(m string) string { return "COMMENT ON TABLE " + quoted + " IS '" + m + "'" }, fallback},
		// SELECT INTO cannot nest, but PREPARE accepts it and the describe step
		// reports no result columns (result_types is NULL: it is planned as
		// CREATE TABLE AS and returns no rows), so today's Exec runs. The extra
		// checks below pin rows_affected 5 and the created table. The target is
		// a regular table so any session can see it after the Exec's session
		// is gone.
		{"SELECT INTO", func(m string) string {
			return "SELECT id /* " + m + " */ INTO public." + pq.QuoteIdentifier(m) + " FROM " + quoted
		}, fallback},
		{"EXPLAIN", func(m string) string { return "EXPLAIN SELECT id /* " + m + " */ FROM " + quoted }, refusedFallback},
		{"SHOW ALL", func(m string) string { return "SHOW ALL /* " + m + " */" }, refusedFallback},
		{"COPY TO STDOUT", func(m string) string { return "COPY (SELECT id /* " + m + " */ FROM " + quoted + ") TO STDOUT" }, refusedFallback},
		{"MERGE RETURNING", func(m string) string {
			return "MERGE INTO " + quoted + " t USING (VALUES (1)) s(id) ON t.id = s.id " +
				"WHEN MATCHED THEN UPDATE SET v = '" + m + "' RETURNING t.id"
		}, either},
	}
	for _, form := range forms {
		t.Run(form.description, func(t *testing.T) {
			marker := helpers.UniqueName(t, "wf")
			stmt := form.stmt(marker)
			dedicated := setupTestDB(t).Adapter
			sc := postgres.WriteSQLCtxExported(ctx, dedicated, stmt, nil)

			// A form nests exactly when its count wrap prepares (the bare text
			// already ran above, so it prepares too); TestWriteSQLCountRealEngine
			// a and h prove from inside the statement that a prepared wrap is
			// what runs. No backend state is read.
			code := wrapRefusal(t, own, stmt)
			verdict := fallback
			if code == "" {
				verdict = nested
			}
			t.Logf("form %q: %s; wrap refusal SQLSTATE %q; err %v; body %s",
				form.description, verdict, code, sc.Err(), sc.Bytes())
			if form.want == refusedFallback {
				require.EqualError(t, sc.Err(), uncountedWriteRows)
				require.Equal(t, fallback, verdict)
				require.NotEmpty(t, code)
				return
			}
			if form.want != either {
				require.NoError(t, sc.Err())
				require.Equal(t, form.want, verdict)
				require.Equal(t, form.want == nested, code == "", "SQLSTATE %q", code)
			}
			if form.description == "SELECT INTO" {
				// Expected: the tag of the 5 copied rows (4 seeded plus the
				// INSERT form's row 200), and a permanent table under the
				// marker name, visible to the test's own connection.
				target := "public." + pq.QuoteIdentifier(marker)
				t.Cleanup(func() { ownExec(t, own, "DROP TABLE IF EXISTS "+target) })
				require.Equal(t, int64(5), rowsAffected(t, sc))
				require.Equal(t, "p", ownValue(t, own,
					"SELECT relpersistence::text FROM pg_class WHERE oid = to_regclass($1)", target))
			}
		})
	}
}

// wrapRefusal prepares the count wrap of stmt on the test's own connection,
// inside a transaction that is rolled back, and returns the SQLSTATE of the
// refusal, or "" when the wrap prepares.
func wrapRefusal(t *testing.T, own adapters.Adapter, stmt string) string {
	t.Helper()
	tx := ownTx(t, own)
	defer func() { _ = tx.Rollback() }()
	plain := strings.TrimRight(stmt, " \t\n\r\f\v;")
	p, err := tx.Prepare("WITH w AS MATERIALIZED (" + plain + "\n) SELECT count(*) FROM w")
	if err == nil {
		_ = p.Close()
		return ""
	}
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return string(pqErr.Code)
	}
	return err.Error()
}
