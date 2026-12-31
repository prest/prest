package timescaledb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/postgres"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/requestbudget"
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

	req, err = http.NewRequest(http.MethodGet, "/db/public/metrics?_page=2&_page_size=12000", nil)
	require.NoError(t, err)
	page, err = a.PaginateIfPossible(req)
	require.NoError(t, err)
	require.Equal(t, "LIMIT 10000 OFFSET 10000", page)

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

// TimescaleDB inherits ParseBatchInsertRequest from postgres, so the record cap
// set on its config applies without a database.
func TestBatchRecordCapInherited(t *testing.T) {
	t.Parallel()
	a := New(&config.Prest{HTTPMaxBatchRecords: 2})
	req, err := http.NewRequest(http.MethodPost, "/", strings.NewReader(`[{"a":1},{"a":2},{"a":3}]`))
	require.NoError(t, err)
	_, _, values, err := a.ParseBatchInsertRequest(req)
	var limitErr *batchvalues.LimitError
	require.True(t, errors.As(err, &limitErr), "want *batchvalues.LimitError, got %v", err)
	require.Equal(t, batchvalues.KindRecords, limitErr.Kind)
	require.Equal(t, 2, limitErr.Max)
	require.Nil(t, values)
}

const inheritedMaxRows = 10000

// cappedInsert is the pattern of the capped statement an INSERT on table t is
// wrapped in, and insertedRow the counted row it answers.
func cappedInsert(insert string) string {
	return regexp.QuoteMeta("WITH prest_insert AS (" + insert + ` RETURNING row_to_json("t") AS j)`)
}

func insertedRow(v string) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"n", "j"}).AddRow(int64(1), []byte(v))
}

// expectCappedRead expects the bare text of a read to be checked and closed,
// then its capped aggregate to be prepared.
func expectCappedRead(mock sqlmock.Sqlmock, q string) *sqlmock.ExpectedPrepare {
	mock.ExpectPrepare("^" + regexp.QuoteMeta(q) + "$").WillBeClosed()
	return mock.ExpectPrepare(regexp.QuoteMeta(fmt.Sprintf(
		"SELECT json_agg(s.*) FROM (SELECT * FROM (%s) s LIMIT %d) s", q, inheritedMaxRows)))
}

// TimescaleDB inherits the postgres write path, so with pg.cache on its
// insert, batch and update statements are closed after use and never cached,
// while a repeated read is prepared once. The connect hook hands back a
// sqlmock pool, so no database is opened. No t.Parallel: the hook is global.
func TestBodyDerivedSQLNotCachedInherited(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	restore := postgres.SetDBConnectForTest(func(_, _ string) (*sqlx.DB, error) {
		return sqlx.NewDb(db, "sqlmock"), nil
	})
	t.Cleanup(restore)

	// One idle connection keeps sqlmock's single driver connection open.
	a := New(&config.Prest{PGDatabase: "tsdb", PGCache: true, JSONAggType: "json_agg", PGMaxIdleConn: 1, PGMaxOpenConn: 1})
	t.Cleanup(func() { postgres.ClearStmtExported(a.(*Adapter).Adapter) })
	ctx := context.Background()

	insertAB := `INSERT INTO "public"."t"("a","b") VALUES($1,$2)`
	insertBA := `INSERT INTO "public"."t"("b","a") VALUES($1,$2)`
	batch := `INSERT INTO "public"."t"("a") VALUES($1),($2)`
	update := `UPDATE "public"."t" SET "a"=$1`

	// Each write is prepared for its own call and closed once read; a write
	// with an answer runs in its own adapter-owned transaction.
	for _, sql := range []string{insertAB, insertBA, batch} {
		mock.ExpectBegin()
		mock.ExpectPrepare(cappedInsert(sql)).WillBeClosed().ExpectQuery().WillReturnRows(insertedRow(`{"a":1}`))
		mock.ExpectCommit()
	}
	mock.ExpectBegin()
	mock.ExpectPrepare(cappedInsert(batch)).WillBeClosed().ExpectQuery().WillReturnRows(insertedRow(`{"a":2}`))
	mock.ExpectCommit()
	mock.ExpectPrepare(regexp.QuoteMeta(update)).WillBeClosed().ExpectExec().WillReturnResult(sqlmock.NewResult(0, 1))
	// The same read twice is prepared once.
	selectPrep := expectCappedRead(mock, "SELECT 1")
	selectPrep.ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))
	selectPrep.ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))

	require.NoError(t, a.InsertCtx(ctx, insertAB, 1, 2).Err())
	require.NoError(t, a.InsertCtx(ctx, insertBA, 2, 1).Err())
	require.NoError(t, a.BatchInsertValuesCtx(ctx, batch, 1, 2).Err())
	require.NoError(t, a.BatchInsertValuesCtx(ctx, batch, 3, 4).Err())
	require.NoError(t, a.UpdateCtx(ctx, update, 1).Err())
	require.NoError(t, a.(adapters.QueryExecutor).Query("SELECT 1").Err())
	require.NoError(t, a.(adapters.QueryExecutor).Query("SELECT 1").Err())

	stmts := postgres.GetStmtExported(a.(*Adapter).Adapter)
	require.NotNil(t, stmts)
	cached := 0
	for _, dbMap := range stmts.PrepareMap {
		for sql := range dbMap {
			cached++
			require.NotContains(t, strings.ToUpper(sql), "INSERT")
			require.NotContains(t, strings.ToUpper(sql), "UPDATE")
		}
	}
	require.Equal(t, 1, cached, "only the read is cached")
	require.NoError(t, mock.ExpectationsWereMet())
}

type freeCharger struct{}

func (freeCharger) Charge(int64) error { return nil }

// TimescaleDB inherits the postgres read path, so during a request with a
// body (one that carries a charger) a read is prepared per call, closed and
// never cached, while the same read without a body is cached and reused.
// No t.Parallel: the connect hook is global.
func TestBodyRequestReadsNotCachedInherited(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	restore := postgres.SetDBConnectForTest(func(_, _ string) (*sqlx.DB, error) {
		return sqlx.NewDb(db, "sqlmock"), nil
	})
	t.Cleanup(restore)

	a := New(&config.Prest{PGDatabase: "tsdb", PGCache: true, JSONAggType: "json_agg", PGMaxIdleConn: 1, PGMaxOpenConn: 1})
	t.Cleanup(func() { postgres.ClearStmtExported(a.(*Adapter).Adapter) })
	bodyCtx := requestbudget.With(context.Background(), freeCharger{})
	const q5 = "SELECT * FROM t LIMIT 5"
	rows := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)) }

	// Two body-request reads: each prepares its own statement and closes it.
	expectCappedRead(mock, q5).WillBeClosed().ExpectQuery().WillReturnRows(rows())
	expectCappedRead(mock, q5).WillBeClosed().ExpectQuery().WillReturnRows(rows())
	// Two bodiless reads: one prepare, cached and reused.
	cached := expectCappedRead(mock, q5)
	cached.ExpectQuery().WillReturnRows(rows())
	cached.ExpectQuery().WillReturnRows(rows())

	q := a.(adapters.QueryExecutor)
	require.NoError(t, q.QueryCtx(bodyCtx, q5).Err())
	require.NoError(t, q.QueryCtx(bodyCtx, q5).Err())
	countEntries := func() int {
		n := 0
		for _, dbMap := range postgres.GetStmtExported(a.(*Adapter).Adapter).PrepareMap {
			n += len(dbMap)
		}
		return n
	}
	require.Zero(t, countEntries(), "a body request must leave no cache entry")

	require.NoError(t, q.QueryCtx(context.Background(), q5).Err())
	require.NoError(t, q.QueryCtx(context.Background(), q5).Err())
	require.Equal(t, 1, countEntries())
	require.NoError(t, mock.ExpectationsWereMet())
}

var errInheritedRefused = errors.New("answer refused")

// totalCharger sums every charge and refuses any once refuse is set.
type totalCharger struct {
	total  int64
	refuse bool
}

func (c *totalCharger) Charge(n int64) error {
	c.total += n
	if c.refuse {
		return errInheritedRefused
	}
	return nil
}

// ChargeTransient admits the driver send charge, so this charger keeps
// measuring the answer; TestSendChargeInherited covers the send charge.
func (c *totalCharger) ChargeTransient(int64) error { return nil }

// sendRecorder records the transient charges a request makes and refuses
// them when refuse is set.
type sendRecorder struct {
	transient []int64
	refuse    bool
}

func (c *sendRecorder) Charge(int64) error { return nil }

func (c *sendRecorder) ChargeTransient(n int64) error {
	c.transient = append(c.transient, n)
	if c.refuse {
		return requestbudget.ErrExhausted
	}
	return nil
}

// TimescaleDB inherits the postgres send charge (S108): an insert charges the
// send bound of its params as a transient before the driver call, and a
// refused charge rolls the write back with no driver call. No t.Parallel: the
// connect hook is global.
func TestSendChargeInherited(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	restore := postgres.SetDBConnectForTest(func(_, _ string) (*sqlx.DB, error) {
		return sqlx.NewDb(db, "sqlmock"), nil
	})
	t.Cleanup(restore)

	a := New(&config.Prest{PGDatabase: "tsdb", JSONAggType: "json_agg", PGMaxIdleConn: 1, PGMaxOpenConn: 1})
	insert := `INSERT INTO "public"."t"("a") VALUES($1)`
	pattern := cappedInsert(insert)
	value := strings.Repeat("v", 1<<20)

	// Admitted: one transient charge of the bound, then the insert commits.
	mock.ExpectBegin()
	mock.ExpectPrepare(pattern).WillBeClosed().ExpectQuery().WithArgs(value).
		WillReturnRows(insertedRow(`{"a":1}`))
	mock.ExpectCommit()
	admit := &sendRecorder{}
	sc := a.InsertCtx(requestbudget.With(context.Background(), admit), insert, value)
	require.NoError(t, sc.Err())
	require.Equal(t, []int64{postgres.SendBound([]any{value})}, admit.transient)
	require.NoError(t, mock.ExpectationsWereMet())

	// Refused: ErrExhausted, no query reaches the driver, and a rollback.
	mock.ExpectBegin()
	mock.ExpectPrepare(pattern).WillBeClosed()
	mock.ExpectRollback()
	sc = a.InsertCtx(requestbudget.With(context.Background(), &sendRecorder{refuse: true}), insert, value)
	require.ErrorIs(t, sc.Err(), requestbudget.ErrExhausted)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TimescaleDB inherits the postgres write answers (S95, S97, S51): the rows
// an insert, a batch or an update with RETURNING give back are charged to the
// request's budget inside a transaction the adapter owns, which commits when
// the budget admits them and rolls back when it refuses. No t.Parallel: the
// connect hook is global.
func TestReturningChargedInherited(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	restore := postgres.SetDBConnectForTest(func(_, _ string) (*sqlx.DB, error) {
		return sqlx.NewDb(db, "sqlmock"), nil
	})
	t.Cleanup(restore)

	a := New(&config.Prest{PGDatabase: "tsdb", JSONAggType: "json_agg", PGMaxIdleConn: 1, PGMaxOpenConn: 1})
	insert := `INSERT INTO "public"."t"("a") VALUES($1)`
	update := `UPDATE "public"."t" SET "a"=$1 RETURNING *`
	digits := strings.Repeat("9", 64<<10)
	jsonRow := func() *sqlmock.Rows {
		return insertedRow(`{"a":` + digits + `}`)
	}
	typedRow := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"n", "id", "a"}).AddRow(int64(1), int64(1), []byte(digits))
	}
	writes := []struct {
		name    string
		pattern string
		rows    func() *sqlmock.Rows
		run     func(ctx context.Context) adapters.Scanner
		want    string
	}{
		{"insert", cappedInsert(insert), jsonRow,
			func(ctx context.Context) adapters.Scanner { return a.InsertCtx(ctx, insert, 1) }, `{"a":` + digits + `}`},
		{"batch", cappedInsert(insert), jsonRow,
			func(ctx context.Context) adapters.Scanner { return a.BatchInsertValuesCtx(ctx, insert, 1) }, `[{"a":` + digits + `}]`},
		{"update", regexp.QuoteMeta(update), typedRow,
			func(ctx context.Context) adapters.Scanner { return a.UpdateCtx(ctx, update, 1) }, `[{"a":"` + digits + `","id":1}]`},
	}
	for _, w := range writes {
		// A budget that admits the answer: the row is charged at least its
		// size and the write commits with the answer unchanged.
		mock.ExpectBegin()
		mock.ExpectPrepare(w.pattern).WillBeClosed().ExpectQuery().WillReturnRows(w.rows())
		mock.ExpectCommit()
		admit := &totalCharger{}
		sc := w.run(requestbudget.With(context.Background(), admit))
		require.NoError(t, sc.Err(), w.name)
		require.Equal(t, w.want, string(sc.Bytes()), w.name)
		require.GreaterOrEqual(t, admit.total, int64(len(digits)), w.name)
		require.NoError(t, mock.ExpectationsWereMet(), w.name)

		// A budget that refuses: the refusal comes back and the write rolls
		// back.
		mock.ExpectBegin()
		mock.ExpectPrepare(w.pattern).WillBeClosed().ExpectQuery().WillReturnRows(w.rows())
		mock.ExpectRollback()
		sc = w.run(requestbudget.With(context.Background(), &totalCharger{refuse: true}))
		require.ErrorIs(t, sc.Err(), errInheritedRefused, w.name)
		require.NoError(t, mock.ExpectationsWereMet(), w.name)
	}
}
