package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/postgres"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/integration/helpers"
)

// insertCapMaxRows is the http.max_rows of the dedicated adapter the insert
// cap tests run on, the same cap as the budget server.
const insertCapMaxRows = 20

// maxRowsAdapter connects a dedicated adapter whose http.max_rows is maxRows,
// so the insert paths cap their RETURNING rows at that value.
func maxRowsAdapter(t *testing.T, maxRows int) adapters.Adapter {
	t.Helper()
	base := helpers.LoadTestConfig(t)
	cfg := *base
	cfg.AccessConf = cloneAccessConf(base.AccessConf)
	cfg.QueriesPath = filepath.Join(helpers.TestdataDir(), "queries")
	cfg.HTTPMaxRows = maxRows
	pg := postgres.New(&cfg)
	if err := postgres.Connect(pg); err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(func() { postgres.Close(pg) })
	return pg
}

// insertObjects decodes a batch insert body, a JSON array of row objects.
func insertObjects(t *testing.T, sc adapters.Scanner) []map[string]any {
	t.Helper()
	require.NoError(t, sc.Err())
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(sc.Bytes(), &rows), "body: %s", sc.Bytes())
	return rows
}

// TestInsertRuleFanOutCapped (attack r10, S32 and S35): an unconditional
// PostgreSQL rule ON INSERT DO INSTEAD INSERT ... SELECT ... RETURNING turns
// one posted record into thousands of RETURNING rows. The insert paths now
// run INSERT ... RETURNING in a CTE that the database counts: above
// http.max_rows the insert is refused with ErrTooManyRows and rolled back, so
// the rule's rows are never committed and never reach prestd.
func TestInsertRuleFanOutCapped(t *testing.T) {
	t.Parallel()
	a := maxRowsAdapter(t, insertCapMaxRows)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, helpers.Databases()[0])

	// A test-owned schema, dropped with every table and rule when the test ends.
	schemaName := helpers.UniqueName(t, "insert_cap")
	schema := pq.QuoteIdentifier(schemaName)
	ownExec(t, a, "CREATE SCHEMA "+schema)
	t.Cleanup(func() { ownExec(t, a, "DROP SCHEMA IF EXISTS "+schema+" CASCADE") })

	// fan: every inserted record becomes 5000 rows of shadow, all returned.
	ownExec(t, a, "CREATE TABLE "+schema+".fan (id int, v text)")
	ownExec(t, a, "CREATE TABLE "+schema+".shadow (id int, v text)")
	ownExec(t, a, "CREATE RULE fan_out AS ON INSERT TO "+schema+".fan DO INSTEAD "+
		"INSERT INTO "+schema+".shadow SELECT g, NEW.v FROM generate_series(1, 5000) g "+
		"RETURNING shadow.id, shadow.v")
	// fan3: every inserted record becomes 3 rows of shadow3, within the cap.
	ownExec(t, a, "CREATE TABLE "+schema+".fan3 (id int, v text)")
	ownExec(t, a, "CREATE TABLE "+schema+".shadow3 (id int, v text)")
	ownExec(t, a, "CREATE RULE fan_three AS ON INSERT TO "+schema+".fan3 DO INSTEAD "+
		"INSERT INTO "+schema+".shadow3 SELECT g, NEW.v FROM generate_series(1, 3) g "+
		"RETURNING shadow3.id, shadow3.v")
	// also: a DO ALSO rule, which PostgreSQL refuses inside WITH.
	ownExec(t, a, "CREATE TABLE "+schema+".also (id int, v text)")
	ownExec(t, a, "CREATE TABLE "+schema+".also_log (id int)")
	ownExec(t, a, "CREATE RULE also_log AS ON INSERT TO "+schema+".also DO ALSO "+
		"INSERT INTO "+schema+".also_log VALUES (NEW.id)")
	// plain: no rule.
	ownExec(t, a, "CREATE TABLE "+schema+".plain (id int, v text)")

	insertInto := func(table string, records int) string {
		values := make([]string, records)
		for i := range values {
			values[i] = fmt.Sprintf("($%d,$%d)", 2*i+1, 2*i+2)
		}
		return fmt.Sprintf(`INSERT INTO "%s"."%s"."%s"("id","v") VALUES%s`,
			helpers.Databases()[0], schemaName, table, strings.Join(values, ","))
	}
	recordArgs := func(records int) []any {
		args := make([]any, 0, 2*records)
		for i := 1; i <= records; i++ {
			args = append(args, i, fmt.Sprintf("r%d", i))
		}
		return args
	}
	count := func(table string) int64 {
		return ownInt(t, a, "SELECT count(*)::text FROM "+schema+"."+table)
	}

	t.Run("a single insert fanned out above the cap is refused and rolled back", func(t *testing.T) {
		// One record, 5000 RETURNING rows: the database counts 5000 > 20, the
		// statement answers only the count row and the insert rolls back.
		sc := a.InsertCtx(ctx, insertInto("fan", 1), recordArgs(1)...)
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Empty(t, sc.Bytes())
		require.Zero(t, count("shadow"), "the rule's rows must not be committed")
	})

	t.Run("a batch insert fanned out above the cap is refused and rolled back", func(t *testing.T) {
		// The attack r10 vector: one posted record returned 5000 objects.
		sc := a.BatchInsertValuesCtx(ctx, insertInto("fan", 1), recordArgs(1)...)
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Zero(t, count("shadow"), "the rule's rows must not be committed")
	})

	t.Run("a fan-out of three stays within the cap", func(t *testing.T) {
		// Single insert: the body is the first returned object, as today.
		sc := a.InsertCtx(ctx, insertInto("fan3", 1), recordArgs(1)...)
		require.NoError(t, sc.Err())
		var obj map[string]any
		require.NoError(t, json.Unmarshal(sc.Bytes(), &obj), "body: %s", sc.Bytes())
		require.Equal(t, "r1", obj["v"])
		require.EqualValues(t, 3, count("shadow3"))

		// Batch insert of one record: all three returned objects.
		rows := insertObjects(t, a.BatchInsertValuesCtx(ctx, insertInto("fan3", 1), recordArgs(1)...))
		require.Len(t, rows, 3)
		require.EqualValues(t, 6, count("shadow3"))
	})

	t.Run("a DO ALSO rule is refused inside WITH and inserts nothing", func(t *testing.T) {
		// PostgreSQL rejects DO ALSO rules in data-modifying CTEs (0A000);
		// the error is returned and neither table gets a row.
		sc := a.InsertCtx(ctx, insertInto("also", 1), recordArgs(1)...)
		require.Error(t, sc.Err())
		var pqErr *pq.Error
		require.ErrorAs(t, sc.Err(), &pqErr)
		require.EqualValues(t, "0A000", pqErr.Code)

		sc = a.BatchInsertValuesCtx(ctx, insertInto("also", 2), recordArgs(2)...)
		require.ErrorAs(t, sc.Err(), &pqErr)
		require.EqualValues(t, "0A000", pqErr.Code)

		require.Zero(t, count("also"))
		require.Zero(t, count("also_log"))
	})

	t.Run("a plain table behaves as today", func(t *testing.T) {
		// Single insert: one object with the posted values.
		sc := a.InsertCtx(ctx, insertInto("plain", 1), recordArgs(1)...)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `{"id":1,"v":"r1"}`, string(sc.Bytes()))

		// A 20-row batch, exactly the cap: 20 objects.
		rows := insertObjects(t, a.BatchInsertValuesCtx(ctx, insertInto("plain", 20), recordArgs(20)...))
		require.Len(t, rows, 20)
		require.EqualValues(t, 21, count("plain"))

		// A 21-row batch is over the cap even without a request budget, and
		// rolls back.
		sc = a.BatchInsertValuesCtx(ctx, insertInto("plain", 21), recordArgs(21)...)
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.EqualValues(t, 21, count("plain"))
	})
}
