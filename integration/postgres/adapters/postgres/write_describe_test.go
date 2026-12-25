package postgres_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/postgres"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/integration/helpers"
)

// uncountedWriteRows is the fixed refusal text of a write script that the
// database describes as returning rows the count wrap could not nest.
const uncountedWriteRows = "write script returns rows that cannot be counted"

// poolAdapter connects a dedicated adapter whose pool holds at most maxOpen
// sessions, so a test can read session-scoped state (pg_prepared_statements)
// from the very session the describe step used.
func poolAdapter(t *testing.T, maxOpen int) adapters.Adapter {
	t.Helper()
	base := helpers.LoadTestConfig(t)
	cfg := *base
	cfg.AccessConf = cloneAccessConf(base.AccessConf)
	cfg.QueriesPath = filepath.Join(helpers.TestdataDir(), "queries")
	cfg.PGMaxOpenConn = maxOpen
	cfg.PGMaxIdleConn = maxOpen
	cfg.Databases = slices.Clone(base.Databases)
	for i := range cfg.Databases {
		cfg.Databases[i].MaxOpenConn = maxOpen
		cfg.Databases[i].MaxIdleConn = maxOpen
	}
	pg := postgres.New(&cfg)
	if err := postgres.Connect(pg); err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(func() { postgres.Close(pg) })
	return pg
}

// leakedDescribes counts describe statements left on the adapter's sessions.
// With a pool of one this is the only session the describe step could use.
func leakedDescribes(t *testing.T, ctx context.Context, a adapters.Adapter) int64 {
	t.Helper()
	sc := a.QueryCtx(ctx,
		`SELECT count(*) AS n FROM pg_prepared_statements WHERE name LIKE 'prest\_describe\_%'`)
	require.NoError(t, sc.Err())
	var rows []struct {
		N int64 `json:"n"`
	}
	require.NoError(t, json.Unmarshal(sc.Bytes(), &rows), "body: %s", sc.Bytes())
	require.Len(t, rows, 1)
	return rows[0].N
}

// ownInt reads one integer through the test's own connection.
func ownInt(t *testing.T, own adapters.Adapter, query string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(ownValue(t, own, query), 10, 64)
	require.NoError(t, err)
	return n
}

// describeFixture is a test-owned schema with
//   - t (id, v): 5 rows, and a DO ALSO rule that logs every updated id into l;
//   - plain (id, v): 5 rows and no rule.
//
// The rule makes the count wrap of `UPDATE t ... RETURNING` fail at rewrite, so
// that statement reaches the fallback while still returning rows.
type describeFixture struct {
	own          adapters.Adapter
	t, l, plain  string
	schemaQuoted string
}

func newDescribeFixture(t *testing.T) describeFixture {
	t.Helper()
	own := setupTestDB(t).Adapter
	schema := pq.QuoteIdentifier(helpers.UniqueName(t, "describe"))
	ownExec(t, own, "CREATE SCHEMA "+schema)
	t.Cleanup(func() { ownExec(t, own, "DROP SCHEMA IF EXISTS "+schema+" CASCADE") })
	f := describeFixture{
		own:          own,
		t:            schema + ".t",
		l:            schema + ".l",
		plain:        schema + ".plain",
		schemaQuoted: schema,
	}
	ownExec(t, own, "CREATE TABLE "+f.t+" (id int, v int)")
	ownExec(t, own, "INSERT INTO "+f.t+" SELECT g, 0 FROM generate_series(1, 5) g")
	ownExec(t, own, "CREATE TABLE "+f.l+" (id int)")
	ownExec(t, own, "CREATE RULE r AS ON UPDATE TO "+f.t+" DO ALSO INSERT INTO "+f.l+" VALUES (NEW.id)")
	ownExec(t, own, "CREATE TABLE "+f.plain+" (id int, v int)")
	ownExec(t, own, "INSERT INTO "+f.plain+" SELECT g, 0 FROM generate_series(1, 5) g")
	return f
}

func (f describeFixture) sumV(t *testing.T, table string) int64 {
	t.Helper()
	return ownInt(t, f.own, "SELECT COALESCE(sum(v), 0)::text FROM "+table)
}

func (f describeFixture) logged(t *testing.T) int64 {
	t.Helper()
	return ownInt(t, f.own, "SELECT count(*)::text FROM "+f.l)
}

// TestWriteFallbackDescribeRealEngine: on the write-script fallback, the
// statement is described with PREPARE and pg_prepared_statements.result_types
// before it runs. A statement that returns rows is refused and nothing
// executes; one that does not runs today's Exec; one PostgreSQL cannot PREPARE
// keeps today's path. No describe statement is ever left on a session.
func TestWriteFallbackDescribeRealEngine(t *testing.T) {
	f := newDescribeFixture(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, helpers.Databases()[0])
	a := poolAdapter(t, 1)

	// (e) after every case: the single session of the adapter holds no
	// describe statement, so DEALLOCATE ran on every path.
	noLeak := func(t *testing.T) {
		t.Helper()
		require.Zero(t, leakedDescribes(t, ctx, a), "a describe statement leaked")
	}

	t.Run("a: UPDATE RETURNING on a table with a DO ALSO rule is refused and does not run", func(t *testing.T) {
		// Expected: the fixed refusal; t.v keeps its sum and the rule logged
		// nothing, so the UPDATE never executed.
		sc := postgres.WriteSQLCtxExported(ctx, a, "UPDATE "+f.t+" SET v = v + 1 RETURNING id", nil)
		require.EqualError(t, sc.Err(), uncountedWriteRows)
		require.Zero(t, f.sumV(t, f.t))
		require.Zero(t, f.logged(t))
		noLeak(t)
	})

	t.Run("b: a leading WITH holding DML whose outer SELECT returns rows is refused", func(t *testing.T) {
		// Expected: the fixed refusal; plain.v keeps its sum. The table has no
		// rule, because PostgreSQL refuses DML in WITH on a DO ALSO rule table
		// while parsing (b2).
		sc := postgres.WriteSQLCtxExported(ctx, a,
			"WITH x AS (UPDATE "+f.plain+" SET v = v + 1 RETURNING id) SELECT * FROM x", nil)
		require.EqualError(t, sc.Err(), uncountedWriteRows)
		require.Zero(t, f.sumV(t, f.plain))
		noLeak(t)
	})

	t.Run("b2: the same WITH on the rule table fails to prepare and does not run", func(t *testing.T) {
		// Expected: today's prepare error; t.v is unchanged and nothing logged.
		sc := postgres.WriteSQLCtxExported(ctx, a,
			"WITH x AS (UPDATE "+f.t+" SET v = v + 1 RETURNING id) SELECT * FROM x", nil)
		require.Error(t, sc.Err())
		require.True(t, strings.HasPrefix(sc.Err().Error(), "could not prepare sql:"), sc.Err().Error())
		require.Zero(t, f.sumV(t, f.t))
		require.Zero(t, f.logged(t))
		noLeak(t)
	})

	t.Run("c: UPDATE without RETURNING runs today's Exec", func(t *testing.T) {
		// Expected: rows_affected 5 (the original UPDATE's tag under a DO ALSO
		// rule), every v incremented, and the rule logged 5 ids.
		sc := postgres.WriteSQLCtxExported(ctx, a, "UPDATE "+f.t+" SET v = v + 1", nil)
		require.Equal(t, int64(5), rowsAffected(t, sc))
		require.Equal(t, int64(5), f.sumV(t, f.t))
		require.Equal(t, int64(5), f.logged(t))
		noLeak(t)
	})

	t.Run("d: DDL cannot be prepared and keeps today's path", func(t *testing.T) {
		// Expected: rows_affected 0 and the table exists afterwards.
		created := f.schemaQuoted + "." + pq.QuoteIdentifier(helpers.UniqueName(t, "ddl"))
		sc := postgres.WriteSQLCtxExported(ctx, a, "CREATE TABLE "+created+" (id int)", nil)
		require.Equal(t, int64(0), rowsAffected(t, sc))
		require.Equal(t, "true", ownValue(t, f.own, "SELECT (to_regclass($1) IS NOT NULL)::text", created))
		noLeak(t)
	})

	t.Run("f: in a request transaction a refusal commits nothing and Exec commits", func(t *testing.T) {
		txCtx := pctx.WithRequestSettings(ctx, pctx.RequestSettings{pctx.RequestMethodSetting: "PUT"})
		sumBefore, loggedBefore := f.sumV(t, f.t), f.logged(t)

		// Refused inside the request tx: the tx rolls back, nothing changes.
		sc := postgres.WriteSQLCtxExported(txCtx, a, "UPDATE "+f.t+" SET v = v + 1 RETURNING id", nil)
		require.EqualError(t, sc.Err(), uncountedWriteRows)
		require.Equal(t, sumBefore, f.sumV(t, f.t))
		require.Equal(t, loggedBefore, f.logged(t))
		noLeak(t)

		// No RETURNING: the describe step releases its savepoint, Exec runs
		// and the request tx commits, so the writes are visible to another
		// session.
		sc = postgres.WriteSQLCtxExported(txCtx, a, "UPDATE "+f.t+" SET v = v + 1", nil)
		require.Equal(t, int64(5), rowsAffected(t, sc))
		require.Equal(t, sumBefore+5, f.sumV(t, f.t))
		require.Equal(t, loggedBefore+5, f.logged(t))
		noLeak(t)
	})

	t.Run("g: parallel fallbacks on a pool of 5 never share a statement name", func(t *testing.T) {
		// Expected: 20 concurrent UPDATEs all succeed with rows_affected 5,
		// none reports "already exists", and no describe statement is left.
		pool := poolAdapter(t, 5)
		loggedBefore := f.logged(t)
		const runs = 20
		errs := make(chan error, runs)
		bodies := make(chan string, runs)
		var wg sync.WaitGroup
		for range runs {
			wg.Go(func() {
				sc := postgres.WriteSQLCtxExported(ctx, pool, "UPDATE "+f.t+" SET v = v + 1", nil)
				errs <- sc.Err()
				bodies <- string(sc.Bytes())
			})
		}
		wg.Wait()
		close(errs)
		close(bodies)
		for err := range errs {
			require.NoError(t, err)
		}
		for body := range bodies {
			require.JSONEq(t, `{"rows_affected":5}`, body)
		}
		require.Equal(t, loggedBefore+runs*5, f.logged(t))
		// A spot check only: the strict per-session leak proof is (e) on the
		// pool of one.
		require.Zero(t, leakedDescribes(t, ctx, pool), "a describe statement leaked")
	})
}

// TestWriteFallbackMultiStatementNeverPrepared: a script of two statements is
// rejected by the bare extended-protocol prepare, so neither the describe
// PREPARE nor the script ever runs.
func TestWriteFallbackMultiStatementNeverPrepared(t *testing.T) {
	f := newDescribeFixture(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, helpers.Databases()[0])
	a := poolAdapter(t, 1)

	// Expected: today's prepare error; l still exists and t is unchanged.
	sc := postgres.WriteSQLCtxExported(ctx, a, "UPDATE "+f.t+" SET v = 1; DROP TABLE "+f.l, nil)
	require.Error(t, sc.Err())
	require.True(t, strings.HasPrefix(sc.Err().Error(), "could not prepare sql:"), sc.Err().Error())
	require.Equal(t, "true", ownValue(t, f.own, "SELECT (to_regclass($1) IS NOT NULL)::text", f.l))
	require.Zero(t, f.sumV(t, f.t))
	require.Zero(t, leakedDescribes(t, ctx, a))
}

// boundedRead is the fixed refusal text of a read script that cannot run as
// a bounded read; a COPY-prefixed script gets it before any driver call.
const boundedRead = "statement cannot run as a bounded read"

// testSequence creates a sequence in a test-owned schema and returns its
// quoted, schema-qualified name. nextval is not transactional, so a sequence
// that is still uncalled proves a statement calling it never executed, even
// inside a transaction that rolled back.
func testSequence(t *testing.T, own adapters.Adapter, prefix string) string {
	t.Helper()
	schema := pq.QuoteIdentifier(helpers.UniqueName(t, prefix))
	ownExec(t, own, "CREATE SCHEMA "+schema)
	t.Cleanup(func() { ownExec(t, own, "DROP SCHEMA IF EXISTS "+schema+" CASCADE") })
	seq := schema + ".s"
	ownExec(t, own, "CREATE SEQUENCE "+seq)
	return seq
}

// sequenceUntouched asserts that nextval was never called on seq.
func sequenceUntouched(t *testing.T, own adapters.Adapter, seq string) {
	t.Helper()
	require.Equal(t, "1 false", ownValue(t, own, "SELECT last_value || ' ' || is_called FROM "+seq))
}

// TestCopyPrefixedTextNeverRuns: lib/pq runs a COPY-prefixed text at Prepare
// inside a transaction, so a COPY script under request settings used to run
// (and stream copy data) during the bare guard prepare. The adapter now
// refuses such text before any driver call: the sequence the COPY would call
// stays uncalled, and the single pooled session still answers a plain query,
// so no copy data was left on the wire.
func TestCopyPrefixedTextNeverRuns(t *testing.T) {
	own := setupTestDB(t).Adapter
	seq := testSequence(t, own, "copyguard")
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, helpers.Databases()[0])
	txCtx := pctx.WithRequestSettings(ctx, pctx.RequestSettings{pctx.RequestMethodSetting: "GET"})
	a := poolAdapter(t, 1)
	copyText := "COPY (SELECT nextval('" + seq + "') FROM generate_series(1, 100000)) TO STDOUT"

	healthy := func(t *testing.T, c context.Context) {
		t.Helper()
		sc := a.QueryCtx(c, "SELECT 1 AS one")
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"one":1}]`, string(sc.Bytes()))
	}

	for _, c := range []struct {
		description string
		ctx         context.Context
	}{
		{"under request settings (a request transaction)", txCtx},
		{"without request settings", ctx},
	} {
		t.Run("QueryCtx "+c.description, func(t *testing.T) {
			// Expected: the bounded-read refusal, nextval never called, and the
			// same single session still serves a SELECT.
			sc := a.QueryCtx(c.ctx, copyText)
			require.EqualError(t, sc.Err(), boundedRead)
			sequenceUntouched(t, own, seq)
			healthy(t, c.ctx)
		})

		t.Run("QueryCtx after a comment "+c.description, func(t *testing.T) {
			// Expected: the same, with the keyword after a nested comment and
			// a form feed, which only the server's lexer skips.
			sc := a.QueryCtx(c.ctx, "/* a /* b */ */\f"+copyText)
			require.EqualError(t, sc.Err(), boundedRead)
			sequenceUntouched(t, own, seq)
			healthy(t, c.ctx)
		})

		t.Run("WriteSQLCtx "+c.description, func(t *testing.T) {
			// Expected: the write refusal before the count wrap, the bare
			// prepare and the describe PREPARE; nextval never called.
			sc := postgres.WriteSQLCtxExported(c.ctx, a, copyText, nil)
			require.EqualError(t, sc.Err(), uncountedWriteRows)
			sequenceUntouched(t, own, seq)
			healthy(t, c.ctx)
		})
	}
}

// TestWriteFallbackRefusesSessionStatements: a statement the count wrap cannot
// nest and PostgreSQL cannot PREPARE runs only when its leading keyword is on
// the allowlist. Session objects set up by one script (a prepared statement, a
// WITH HOLD cursor) can therefore no longer be used by a later write script to
// stream rows, and the setup statements themselves are refused too. CALL stays
// allowed: a procedure returns at most one row of OUT parameters.
func TestWriteFallbackRefusesSessionStatements(t *testing.T) {
	own := setupTestDB(t).Adapter
	seq := testSequence(t, own, "session")
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, helpers.Databases()[0])
	txCtx := pctx.WithRequestSettings(ctx, pctx.RequestSettings{pctx.RequestMethodSetting: "POST"})
	// One open and one idle connection: the setup and every script share the
	// same session, as with pg.maxidleconn > 0 in production.
	a := poolAdapter(t, 1)

	// Setup on the adapter's own session through the test hook: a session
	// prepared statement that would advance the sequence, and a WITH HOLD
	// cursor over 1000 rows.
	require.NoError(t, postgres.SessionExecExported(ctx, a,
		"PREPARE p AS SELECT nextval('"+seq+"') FROM generate_series(1, 1000)"))
	require.NoError(t, postgres.SessionExecExported(ctx, a,
		"BEGIN; DECLARE c CURSOR WITH HOLD FOR SELECT g FROM generate_series(1, 1000) g; COMMIT"))
	t.Cleanup(func() {
		_ = postgres.SessionExecExported(ctx, a, "DEALLOCATE ALL; CLOSE ALL")
	})

	fetchOne := func(t *testing.T) string {
		t.Helper()
		v, err := postgres.SessionValueExported(ctx, a, "FETCH 1 FROM c")
		require.NoError(t, err)
		return v
	}
	sessionCount := func(t *testing.T, query string) string {
		t.Helper()
		v, err := postgres.SessionValueExported(ctx, a, query)
		require.NoError(t, err)
		return v
	}

	t.Run("EXECUTE of a session prepared statement is refused and does not run", func(t *testing.T) {
		// Expected: the write refusal; the sequence is still uncalled.
		sc := postgres.WriteSQLCtxExported(ctx, a, "EXECUTE p", nil)
		require.EqualError(t, sc.Err(), uncountedWriteRows)
		sequenceUntouched(t, own, seq)
	})

	t.Run("FETCH ALL from a WITH HOLD cursor is refused and does not move it", func(t *testing.T) {
		// Expected: the write refusal; the next FETCH 1 still returns row 1.
		sc := postgres.WriteSQLCtxExported(ctx, a, "FETCH ALL FROM c", nil)
		require.EqualError(t, sc.Err(), uncountedWriteRows)
		require.Equal(t, "1", fetchOne(t))
	})

	t.Run("under request settings the same statements are refused", func(t *testing.T) {
		// Expected: both refused inside the request transaction; the sequence
		// is uncalled and the cursor moved only by the hook's FETCH 1 above.
		sc := postgres.WriteSQLCtxExported(txCtx, a, "EXECUTE p", nil)
		require.EqualError(t, sc.Err(), uncountedWriteRows)
		sequenceUntouched(t, own, seq)

		sc = postgres.WriteSQLCtxExported(txCtx, a, "FETCH ALL FROM c", nil)
		require.EqualError(t, sc.Err(), uncountedWriteRows)
		require.Equal(t, "2", fetchOne(t))
	})

	t.Run("the setup statements are refused on the fallback", func(t *testing.T) {
		// Expected: PREPARE and DECLARE are refused, and neither q nor d exists
		// on the session afterwards, with and without request settings.
		for _, c := range []context.Context{ctx, txCtx} {
			sc := postgres.WriteSQLCtxExported(c, a, "PREPARE q AS SELECT 1", nil)
			require.EqualError(t, sc.Err(), uncountedWriteRows)
			sc = postgres.WriteSQLCtxExported(c, a, "DECLARE d CURSOR WITH HOLD FOR SELECT 1", nil)
			require.EqualError(t, sc.Err(), uncountedWriteRows)
		}
		require.Equal(t, "0", sessionCount(t, "SELECT count(*)::text FROM pg_prepared_statements WHERE name = 'q'"))
		require.Equal(t, "0", sessionCount(t, "SELECT count(*)::text FROM pg_cursors WHERE name = 'd'"))
	})

	t.Run("CALL of a procedure with an OUT parameter is not refused", func(t *testing.T) {
		// Expected: the call runs (CALL is allowlisted) and reports
		// rows_affected 0. A procedure returns at most one row, so it cannot
		// stream. PostgreSQL needs a placeholder argument for the OUT
		// parameter, which cannot have a default, so the call passes NULL.
		proc := strings.TrimSuffix(seq, ".s") + ".p_out"
		require.NoError(t, postgres.SessionExecExported(ctx, a,
			"CREATE PROCEDURE "+proc+"(OUT x int) LANGUAGE plpgsql AS $$BEGIN x := 1; END$$"))
		for _, c := range []context.Context{ctx, txCtx} {
			sc := postgres.WriteSQLCtxExported(c, a, "CALL "+proc+"(NULL)", nil)
			require.Equal(t, int64(0), rowsAffected(t, sc))
		}
	})

	t.Run("an allowlisted utility statement still runs", func(t *testing.T) {
		// Expected: SET runs on the fallback and reports rows_affected 0.
		sc := postgres.WriteSQLCtxExported(ctx, a, "SET application_name TO 'prest_w1g'", nil)
		require.Equal(t, int64(0), rowsAffected(t, sc))
	})
}

// TestDescribeIgnoresShadowedCatalog: a pooled session can put a user schema
// before pg_catalog on its search_path (SET and CREATE are allowlisted write
// scripts). A view named pg_prepared_statements there that reports NULL
// result_types for every statement would make a row-returning statement look
// rowless to an unqualified catalog read. The describe step reads
// pg_catalog.pg_prepared_statements, so the shadow view is never consulted.
func TestDescribeIgnoresShadowedCatalog(t *testing.T) {
	f := newDescribeFixture(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, helpers.Databases()[0])
	// One connection: the shadowing setup and the write script share the
	// session, as a pooled session reused across requests would.
	a := poolAdapter(t, 1)

	shadow := pq.QuoteIdentifier(helpers.UniqueName(t, "prest_shadow"))
	ownExec(t, f.own, "CREATE SCHEMA "+shadow)
	t.Cleanup(func() { ownExec(t, f.own, "DROP SCHEMA IF EXISTS "+shadow+" CASCADE") })
	// The shadow view lists every prepared statement of the session under its
	// real name, with result_types always NULL ("returns no rows").
	ownExec(t, f.own, "CREATE VIEW "+shadow+".pg_prepared_statements (name, result_types) AS "+
		"SELECT name, NULL::regtype[] FROM pg_catalog.pg_prepared_statements")
	require.NoError(t, postgres.SessionExecExported(ctx, a, "SET search_path TO "+shadow+", pg_catalog"))
	t.Cleanup(func() { _ = postgres.SessionExecExported(ctx, a, "RESET search_path") })

	// Sanity: on this session an unqualified pg_prepared_statements now
	// resolves to the shadow view, so the attack is live.
	resolved, err := postgres.SessionValueExported(ctx, a,
		"SELECT n.nspname FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace "+
			"WHERE c.oid = 'pg_prepared_statements'::regclass")
	require.NoError(t, err)
	require.Equal(t, strings.Trim(shadow, `"`), resolved)

	// Expected: UPDATE ... RETURNING on the rule table (whose count wrap fails
	// at rewrite) is still refused with the fixed text; t.v keeps its sum and
	// the rule logged nothing, so the UPDATE never executed.
	sc := postgres.WriteSQLCtxExported(ctx, a, "UPDATE "+f.t+" SET v = v + 1 RETURNING id", nil)
	require.EqualError(t, sc.Err(), uncountedWriteRows)
	require.Zero(t, f.sumV(t, f.t))
	require.Zero(t, f.logged(t))
}
