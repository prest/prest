package mysql

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/rowbudget"
	"github.com/prest/prest/v2/template"
)

func TestMySQLQueryCtxTruncation(t *testing.T) {
	t.Parallel()
	const (
		clause = "LIMIT 3 OFFSET 0"
		sent   = "SELECT `id` FROM `shop`.`items` " + clause
		probed = "SELECT `id` FROM `shop`.`items` LIMIT 4 OFFSET 0"
	)
	errBoom := errors.New("boom")
	dbCtx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")

	testCases := []struct {
		description string
		budget      int
		rows        int
		count       int64
		dbErr       error
		wantErr     error
		wantBody    string
		wantHit     bool
		wantLeft    int
	}{
		{description: "one row more than the limit is cut to the limit", budget: 3, rows: 3, count: 4, wantBody: `[{"id":1},{"id":2},{"id":3}]`, wantHit: true},
		{description: "exactly the limit is not a cut", budget: 3, rows: 3, count: 3, wantBody: `[{"id":1},{"id":2},{"id":3}]`},
		{description: "a server that dropped the LIMIT is refused", budget: 3, rows: 4, count: 4, wantErr: dberr.ErrTooManyRows, wantLeft: 3},
		{description: "a partly spent budget still refuses", budget: 2, rows: 2, count: 3, wantErr: dberr.ErrTooManyRows, wantLeft: 2},
		{description: "a database error records no cut", budget: 3, dbErr: errBoom, wantErr: errBoom, wantLeft: 3},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			a, mock := withMock(t)
			a.cfg.HTTPMaxRows = 3
			b := rowbudget.New(tc.budget)
			truncation := rowbudget.NewTruncation(3, clause)
			ctx := rowbudget.WithTruncation(rowbudget.WithBudget(dbCtx, b), truncation)

			query := expectGuardedQuery(mock, bounded(probed, "")).
				WithArgs(int64(tc.budget+1), int64(tc.budget))
			if tc.dbErr != nil {
				query.WillReturnError(tc.dbErr)
			} else {
				query.WillReturnRows(countedRows([]string{"id"}, tc.rows, tc.count))
			}

			sc := a.QueryCtx(ctx, sent)
			if tc.wantErr != nil {
				require.ErrorIs(t, sc.Err(), tc.wantErr)
				require.Empty(t, sc.Bytes())
			} else {
				require.NoError(t, sc.Err())
				require.JSONEq(t, tc.wantBody, string(sc.Bytes()))
			}
			require.Equal(t, tc.wantHit, truncation.Hit())
			require.True(t, truncation.Probed())
			require.Equal(t, tc.wantLeft, b.Remaining())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestMySQLScriptRecordsCappedPage(t *testing.T) {
	t.Parallel()
	cfg := testCfg()
	cfg.HTTPMaxRows = 5
	a := New(cfg).(*Adapter)
	cuts := &template.PageCuts{}

	sql, _, err := a.ParseScriptTemplate("q", `SELECT 1 {{limitOffset "2" "6"}}`,
		map[string]interface{}{template.PageCutsKey: cuts})
	require.NoError(t, err)
	require.Equal(t, "SELECT 1 LIMIT 5 OFFSET 5", sql)
	require.Equal(t, []string{"LIMIT 5 OFFSET 5"}, cuts.Clauses())
}
