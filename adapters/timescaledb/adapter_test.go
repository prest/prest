package timescaledb

import (
	"context"
	"net/http"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/postgres"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/requestquery"
	"github.com/stretchr/testify/require"
)

func testAdapter() adapters.Adapter {
	cfg := &config.Prest{}
	return New(cfg)
}

// The timescaledb adapter inherits the postgres paging cap unchanged.
func TestTimescalePaginateMaxRows(t *testing.T) {
	t.Parallel()

	a := testAdapter()

	req, err := http.NewRequest(http.MethodGet, "/db/public/metrics", nil)
	require.NoError(t, err)
	page, err := a.PaginateIfPossible(req)
	require.NoError(t, err)
	require.Equal(t, "LIMIT 10000 OFFSET 0", page)

	req, err = http.NewRequest(http.MethodGet, "/db/public/metrics?_page_size=10001", nil)
	require.NoError(t, err)
	page, err = a.PaginateIfPossible(req)
	require.Error(t, err)
	require.Empty(t, page)

	capped := New(&config.Prest{HTTPMaxRows: 25})
	req, err = http.NewRequest(http.MethodGet, "/db/public/metrics", nil)
	require.NoError(t, err)
	page, err = capped.PaginateIfPossible(req)
	require.NoError(t, err)
	require.Equal(t, "LIMIT 25 OFFSET 0", page)
}

func TestAdapterImplementsOptionalDBInterfaces(t *testing.T) {
	t.Parallel()

	a := New(&config.Prest{PGDatabase: "x"})
	_, okConn := a.(adapters.DatabaseConnector)
	_, okDB := a.(adapters.DatabaseAccessor)
	require.True(t, okConn)
	require.True(t, okDB)
}

func TestGroupByClauseValues(t *testing.T) {
	t.Parallel()

	a := New(&config.Prest{}).(*Adapter)
	req, err := http.NewRequest(http.MethodGet, "/?_groupby=status->>having:avg:age:$gt:o'brien", nil)
	require.NoError(t, err)
	clause, values := a.GroupByClauseValues(req, 3)
	require.Contains(t, clause, "$3")
	require.NotContains(t, clause, "o'brien")
	require.Equal(t, []any{"o'brien"}, values)

	fallback := &Adapter{Adapter: groupByStringOnly{clause: `GROUP BY "status"`}}
	clause, values = fallback.GroupByClauseValues(req, 3)
	require.Equal(t, `GROUP BY "status"`, clause)
	require.Nil(t, values)
}

// groupByStringOnly implements GroupByClause and not GroupByBinder.
type groupByStringOnly struct {
	adapters.Adapter
	clause string
}

func (g groupByStringOnly) GroupByClause(*http.Request) string { return g.clause }

// The embedded adapters.Adapter does not promote optional ports, so without an
// explicit delegate a bare _join target would go through search_path
// (GHSA-69h6-wm35-gwfh).
func TestJoinByRequestInSchema(t *testing.T) {
	t.Parallel()

	req, err := http.NewRequest(http.MethodGet, "/?_join=inner:customers:customers.id:$eq:orders.customer_id", nil)
	require.NoError(t, err)

	joins, err := requestquery.JoinFromRequest(testAdapter(), req, "api")
	require.NoError(t, err)
	require.Equal(t, []string{` INNER JOIN "api"."customers" ON "customers"."id" = "orders"."customer_id" `}, joins)

	fallback := &Adapter{Adapter: joinStringOnly{}}
	joins, err = fallback.JoinByRequestInSchema(req, "api")
	require.NoError(t, err)
	require.Equal(t, []string{"legacy"}, joins)
}

// joinStringOnly implements JoinByRequest and not SchemaJoinBuilder.
type joinStringOnly struct{ adapters.Adapter }

func (joinStringOnly) JoinByRequest(*http.Request) ([]string, error) { return []string{"legacy"}, nil }

func TestTimeBucketClause(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	testCases := []struct {
		name      string
		url       string
		expected  string
		hasError  bool
		errorText string
	}{
		{
			name:     "5 minute bucket with default time column",
			url:      "/?_time_bucket=5m",
			expected: `GROUP BY time_bucket('5 minutes', "time")`,
		},
		{
			name:     "1 hour bucket with default time column",
			url:      "/?_time_bucket=1h",
			expected: `GROUP BY time_bucket('1 hour', "time")`,
		},
		{
			name:     "1 day bucket with custom column",
			url:      "/?_time_bucket=1d,created_at",
			expected: `GROUP BY time_bucket('1 day', "created_at")`,
		},
		{
			name:     "6 hour bucket",
			url:      "/?_time_bucket=6h",
			expected: `GROUP BY time_bucket('6 hours', "time")`,
		},
		{
			name:     "7 day bucket",
			url:      "/?_time_bucket=7d",
			expected: `GROUP BY time_bucket('7 days', "time")`,
		},
		{
			name:     "30 day bucket",
			url:      "/?_time_bucket=30d",
			expected: `GROUP BY time_bucket('30 days', "time")`,
		},
		{
			name:     "1 year bucket",
			url:      "/?_time_bucket=1y",
			expected: `GROUP BY time_bucket('1 year', "time")`,
		},
		{
			name:     "15 minute bucket with spaces in parameter",
			url:      "/?_time_bucket= 15m , created_at ",
			expected: `GROUP BY time_bucket('15 minutes', "created_at")`,
		},
		{
			name:     "empty _time_bucket",
			url:      "/",
			expected: "",
			hasError: false,
		},
		{
			name:      "invalid interval",
			url:       "/?_time_bucket=2h",
			hasError:  true,
			errorText: "invalid time_bucket interval",
		},
		{
			name:      "invalid column name",
			url:       "/?_time_bucket=1h,0invalid",
			hasError:  true,
			errorText: "invalid column name",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tc.url, nil)
			require.NoError(t, err)
			clause, err := adapter.TimeBucketClause(req)
			if tc.hasError {
				require.Error(t, err)
				if tc.errorText != "" {
					require.Contains(t, err.Error(), tc.errorText)
				}
				return
			}
			require.NoError(t, err)
			if tc.expected == "" {
				require.Empty(t, clause)
			} else {
				require.Equal(t, tc.expected, clause)
			}
		})
	}
}

func TestNewWrapsAdapterWithRegistryPorts(t *testing.T) {
	// The wrapped postgres adapter must provide the ports the wrapper forwards,
	// or database-stored queries would be denied in production.
	inner := New(&config.Prest{}).(*Adapter).Adapter
	_, isRegistry := inner.(adapters.QueryRegistry)
	_, isChecker := inner.(adapters.ScriptPermissionsChecker)
	require.True(t, isRegistry)
	require.True(t, isChecker)
}

func TestTimescaleStmtBounded(t *testing.T) {
	// TimescaleDB wraps the postgres adapter, so its queries share the bounded
	// process-wide statement cache. Not parallel: it changes the capacity.
	restoreEmpty := postgres.SetStmtCacheCapacityExported(0)
	restore := postgres.SetStmtCacheCapacityExported(2)
	t.Cleanup(func() {
		restore()
		restoreEmpty()
	})

	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	ts := New(&config.Prest{
		PGDatabase:  "tsdb",
		PGHost:      "localhost",
		PGPort:      5432,
		PGUser:      "u",
		PGSSLMode:   "disable",
		PGCache:     true,
		JSONAggType: "json_agg",
	}).(*Adapter)
	require.NoError(t, postgres.InjectDBExported(ts.Adapter, sqlx.NewDb(db, "sqlmock")))
	t.Cleanup(func() { postgres.Close(ts.Adapter) })

	texts := []string{"SELECT 1", "SELECT 2", "SELECT 3"}
	for i, q := range texts {
		mock.ExpectPrepare(q).WillBeClosed()
		prep := mock.ExpectPrepare("SELECT json_agg(s.*) FROM (SELECT * FROM (" + q + ") s LIMIT 10000) s")
		if i == 0 {
			prep.WillBeClosed()
		}
		prep.ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[]`)))
	}
	for _, q := range texts {
		require.NoError(t, ts.QueryCtx(context.Background(), q).Err())
		require.LessOrEqual(t, postgres.StmtCacheLenExported(), 2)
	}
	require.Equal(t, 2, postgres.StmtCacheLenExported())
	require.NoError(t, mock.ExpectationsWereMet())
}
