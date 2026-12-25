package postgres_test

import (
	"context"
	"encoding/json"
	"testing"

	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/rowbudget"

	"github.com/stretchr/testify/require"
)

// TestBudgetedQueryRealEngine runs the budgeted QueryCtx shape on the stack
// database: the statement is a CTE limited by a bound grant+1, its count and
// an aggregate of at most the grant come back in one row. The statement joins
// two sets on a shared column name, so the select list repeats "id", and it
// carries an ORDER BY whose order must survive the CTE.
func TestBudgetedQueryRealEngine(t *testing.T) {
	t.Parallel()
	cfg := setupTestDB(t)
	db := helpers.Databases()[0]

	// Five rows, highest v first, with "id" twice in every row.
	const stmt = `SELECT a.n AS id, b.n AS id, a.n AS v
		FROM generate_series(1, $1::int) AS a(n)
		JOIN generate_series(1, $1::int) AS b(n) ON a.n = b.n
		ORDER BY a.n DESC`
	budgetCtx := func(n int) (context.Context, *rowbudget.Budget) {
		b := rowbudget.New(n)
		return rowbudget.WithBudget(context.WithValue(context.Background(), pctx.DBNameKey, db), b), b
	}

	t.Run("exactly the grant succeeds in the statement's order", func(t *testing.T) {
		t.Parallel()
		// A budget of five for a five-row statement: the database counts five,
		// so the body comes back and the whole budget is spent.
		ctx, b := budgetCtx(5)
		sc := cfg.Adapter.QueryCtx(ctx, stmt, 5)
		require.NoError(t, sc.Err())
		var rows []struct {
			V int `json:"v"`
		}
		require.NoError(t, json.Unmarshal(sc.Bytes(), &rows), "body: %s", sc.Bytes())
		got := make([]int, 0, len(rows))
		for _, r := range rows {
			got = append(got, r.V)
		}
		require.Equal(t, []int{5, 4, 3, 2, 1}, got)
		require.Equal(t, 0, b.Remaining())
	})

	t.Run("grant+1 rows are refused", func(t *testing.T) {
		t.Parallel()
		// A budget of four for the same five-row statement: the database counts
		// five in the limited set, so the read is refused and nothing is spent.
		ctx, b := budgetCtx(4)
		sc := cfg.Adapter.QueryCtx(ctx, stmt, 5)
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 4, b.Remaining())
	})

	t.Run("an exhausted budget still sees a row", func(t *testing.T) {
		t.Parallel()
		// Grant 0: the count comes from the CTE, not from the sent rows, so a
		// one-row statement is refused and an empty one answers [].
		ctx, _ := budgetCtx(0)
		sc := cfg.Adapter.QueryCtx(ctx, stmt, 1)
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)

		sc = cfg.Adapter.QueryCtx(ctx, stmt, 0)
		require.NoError(t, sc.Err())
		require.Equal(t, "[]", string(sc.Bytes()))
	})
}
