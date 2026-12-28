package postgres

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/querystore"
	"github.com/prest/prest/v2/requestbudget"
)

// sendEvents is the ordered log of what the request did: a transient charge
// ("charge:<n>") or the driver binding one argument ("bind"). database/sql
// converts every argument right before the driver call that sends it, so a
// "bind" marks that call.
type sendEvents struct {
	mu  sync.Mutex
	log []string
}

func (e *sendEvents) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.log = append(e.log, s)
}

// snapshot returns the log with each run of "bind" folded into one: the
// converter may run more than once per argument, and only the order of the
// charge and the driver call matters.
func (e *sendEvents) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, ev := range e.log {
		if ev == "bind" && len(out) > 0 && out[len(out)-1] == "bind" {
			continue
		}
		out = append(out, ev)
	}
	return out
}

// sendCharger records every transient charge. With refuse set it refuses
// them, as BodyLimit does when the budget cannot pay. Cumulative charges (the
// answer) are accepted and not logged.
type sendCharger struct {
	events *sendEvents
	refuse bool
	limit  int64
}

func (c *sendCharger) Charge(int64) error { return nil }

func (c *sendCharger) ChargeTransient(n int64) error {
	c.events.add(fmt.Sprintf("charge:%d", n))
	if c.refuse || (c.limit > 0 && n > c.limit) {
		return requestbudget.ErrExhausted
	}
	return nil
}

type bindConverter struct{ events *sendEvents }

func (b bindConverter) ConvertValue(v any) (driver.Value, error) {
	b.events.add("bind")
	return driver.DefaultParameterConverter.ConvertValue(v)
}

// withSendMock is withSQLMock with a converter that logs each bound argument.
func withSendMock(t *testing.T, cfg *config.Prest, events *sendEvents) (*postgres, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.ValueConverterOption(bindConverter{events: events}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	pg := New(cfg).(*postgres)
	pg.conn.SetDatabase(defaultMockDB)
	pg.conn.InjectDBForTest(pg.conn.GetURI(defaultMockDB), sqlx.NewDb(db, "sqlmock"))
	t.Cleanup(func() { pg.conn.ResetPoolForTest() })
	pg.ClearStmt()
	t.Cleanup(pg.ClearStmt)
	return pg, mock
}

// chargedThenBound is the log of one statement whose params were charged
// before the driver bound them.
func chargedThenBound(params ...any) []string {
	return []string{fmt.Sprintf("charge:%d", SendBound(params)), "bind"}
}

type sendSite struct {
	name string
	cfg  func() *config.Prest
	// expect sets the mock up for an accepted run; refused for a refused one.
	expect  func(mock sqlmock.Sqlmock)
	refused func(mock sqlmock.Sqlmock)
	run     func(ctx context.Context, pg *postgres) error
	// before is what the driver binds ahead of the charge: describing a
	// script binds only the adapter's own statement name.
	before []string
	want   []string
}

func sendJSONRows(v string) *sqlmock.Rows {
	return insertRows(v)
}

// expectDescribedScript expects a write script that returns no rows: counting
// it fails, so it is prepared and described before it may run.
func expectDescribedScript(m sqlmock.Sqlmock, pattern string) *sqlmock.ExpectedPrepare {
	m.ExpectPrepare(`WITH w AS MATERIALIZED`).WillReturnError(errors.New("no RETURNING clause"))
	run := m.ExpectPrepare(`^` + pattern).WillBeClosed()
	m.ExpectPrepare(`PREPARE prest_describe_`).WillBeClosed().ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectQuery(`SELECT result_types`).WillReturnRows(sqlmock.NewRows([]string{"result_types"}).AddRow(nil))
	m.ExpectExec(`DEALLOCATE prest_describe_`).WillReturnResult(sqlmock.NewResult(0, 0))
	return run
}

func sendSites() []sendSite {
	insertSQL := `INSERT INTO "db"."public"."t"("a","b") VALUES($1,$2)`
	big := strings.Repeat("x", 4096)
	stored := querystore.StoredQuery{Location: "loc", Name: "q", ReadSQL: big}
	return []sendSite{
		{
			name: "insert",
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				m.ExpectPrepare(`INSERT INTO`).ExpectQuery().WithArgs(big, "7").WillReturnRows(sendJSONRows(`{"a":1}`))
				m.ExpectCommit()
			},
			refused: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				m.ExpectPrepare(`INSERT INTO`)
				m.ExpectRollback()
			},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.InsertCtx(ctx, insertSQL, big, json.Number("7")).Err()
			},
			want: chargedThenBound(big, json.Number("7")),
		},
		{
			name: "batch values",
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				m.ExpectPrepare(`INSERT INTO`).ExpectQuery().WithArgs(big, "b").WillReturnRows(sendJSONRows(`{"a":1}`))
				m.ExpectCommit()
			},
			refused: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				m.ExpectPrepare(`INSERT INTO`)
				m.ExpectRollback()
			},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.BatchInsertValuesCtx(ctx, `INSERT INTO "db"."public"."t"("a","b") VALUES($1,DEFAULT),($2,DEFAULT)`,
					big, batchvalues.DefaultValue{}, "b").Err()
			},
			want: chargedThenBound(big, "b"),
		},
		{
			name: "copy per row",
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				p := m.ExpectPrepare(`COPY`)
				p.ExpectExec().WithArgs(big, "1").WillReturnResult(sqlmock.NewResult(0, 0))
				p.ExpectExec().WithArgs("x", "2").WillReturnResult(sqlmock.NewResult(0, 0))
				p.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 2))
				m.ExpectCommit()
			},
			refused: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				m.ExpectPrepare(`COPY`)
				m.ExpectRollback()
			},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.BatchInsertCopyCtx(ctx, "db", "public", "t", []string{`"a"`, `"b"`},
					big, json.Number("1"), "x", json.Number("2")).Err()
			},
			want: []string{
				fmt.Sprintf("charge:%d", CopyRowBound([]any{big, json.Number("1")})), "bind",
				fmt.Sprintf("charge:%d", CopyRowBound([]any{"x", json.Number("2")})), "bind",
			},
		},
		{
			name: "update",
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(`UPDATE`).ExpectExec().WithArgs(big, "1").WillReturnResult(sqlmock.NewResult(0, 1))
			},
			refused: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(`UPDATE`)
			},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.UpdateCtx(ctx, `UPDATE "db"."public"."t" SET "a"=$1 WHERE "id"=$2`, big, "1").Err()
			},
			want: chargedThenBound(big, "1"),
		},
		{
			name: "update returning",
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				m.ExpectPrepare(`UPDATE`).ExpectQuery().WithArgs(big, "1").
					WillReturnRows(sqlmock.NewRows([]string{"n", "a"}).AddRow(1, "v"))
				m.ExpectCommit()
			},
			refused: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				m.ExpectPrepare(`UPDATE`)
				m.ExpectRollback()
			},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.UpdateCtx(ctx, `UPDATE "db"."public"."t" SET "a"=$1 WHERE "id"=$2 RETURNING *`, big, "1").Err()
			},
			want: chargedThenBound(big, "1"),
		},
		{
			name: "delete",
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(`DELETE`).ExpectExec().WithArgs(big).WillReturnResult(sqlmock.NewResult(0, 1))
			},
			refused: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(`DELETE`)
			},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.DeleteCtx(ctx, `DELETE FROM "db"."public"."t" WHERE "a"=$1`, big).Err()
			},
			want: chargedThenBound(big),
		},
		{
			name: "delete returning",
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				m.ExpectPrepare(`DELETE`).ExpectQuery().WithArgs(big).
					WillReturnRows(sqlmock.NewRows([]string{"n", "a"}).AddRow(1, "v"))
				m.ExpectCommit()
			},
			refused: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				m.ExpectPrepare(`DELETE`)
				m.ExpectRollback()
			},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.DeleteCtx(ctx, `DELETE FROM "db"."public"."t" WHERE "a"=$1 RETURNING *`, big).Err()
			},
			want: chargedThenBound(big),
		},
		{
			name: "query with params",
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(`^SELECT \* FROM t`).WillBeClosed()
				m.ExpectPrepare(`SELECT json_agg`).ExpectQuery().WithArgs(big).
					WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[]`)))
			},
			refused: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(`^SELECT \* FROM t`).WillBeClosed()
				m.ExpectPrepare(`SELECT json_agg`)
			},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.QueryCtx(ctx, `SELECT * FROM t WHERE a = $1`, big).Err()
			},
			want: chargedThenBound(big),
		},
		{
			name: "count with params",
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(`SELECT COUNT`).ExpectQuery().WithArgs(big).
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
			},
			refused: func(m sqlmock.Sqlmock) {
				m.ExpectPrepare(`SELECT COUNT`)
			},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.QueryCountCtx(ctx, `SELECT COUNT(*) FROM t WHERE a = $1`, big).Err()
			},
			want: chargedThenBound(big),
		},
		{
			name: "script write",
			expect: func(m sqlmock.Sqlmock) {
				expectDescribedScript(m, `INSERT INTO s`).ExpectExec().WithArgs(big).WillReturnResult(sqlmock.NewResult(0, 1))
			},
			refused: func(m sqlmock.Sqlmock) {
				expectDescribedScript(m, `INSERT INTO s`)
			},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.WriteSQLCtx(ctx, `INSERT INTO s(a) VALUES($1)`, []any{big}).Err()
			},
			before: []string{"bind"},
			want:   chargedThenBound(big),
		},
		{
			name: "registry upsert",
			cfg:  queryRegistryTestConf,
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectExec(`INSERT INTO `).WillReturnResult(sqlmock.NewResult(1, 1))
			},
			refused: func(sqlmock.Sqlmock) {},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.UpsertQuery(ctx, stored)
			},
			want: chargedThenBound("", "loc", "q", big, nil, nil, nil, nil, nil),
		},
		{
			name: "registry patch",
			cfg:  queryRegistryTestConf,
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectExec(`UPDATE `).WillReturnResult(sqlmock.NewResult(0, 1))
			},
			refused: func(sqlmock.Sqlmock) {},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.patchQuery(ctx, stored, []string{"read_sql"})
			},
			want: chargedThenBound(big, "", "loc", "q"),
		},
		{
			name: "registry delete",
			cfg:  queryRegistryTestConf,
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectExec(`DELETE FROM `).WillReturnResult(sqlmock.NewResult(0, 1))
			},
			refused: func(sqlmock.Sqlmock) {},
			run: func(ctx context.Context, pg *postgres) error {
				return pg.DeleteQuery(ctx, "", "loc", "q")
			},
			want: chargedThenBound("", "loc", "q"),
		},
		{
			name: "registry list",
			cfg:  queryRegistryTestConf,
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(`SELECT id`).WillReturnRows(sqlmock.NewRows(storedQueryColumns))
			},
			refused: func(sqlmock.Sqlmock) {},
			run: func(ctx context.Context, pg *postgres) error {
				_, err := pg.ListQueries(ctx, "a", "loc")
				return err
			},
			want: chargedThenBound("a", "loc"),
		},
		{
			name: "registry get",
			cfg:  queryRegistryTestConf,
			expect: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(`SELECT id`).WillReturnRows(sampleStoredQueryRow())
			},
			refused: func(sqlmock.Sqlmock) {},
			run: func(ctx context.Context, pg *postgres) error {
				_, err := pg.GetQuery(ctx, "", "fulltable", "get_all")
				return err
			},
			want: chargedThenBound("", "fulltable", "get_all"),
		},
	}
}

// TestBoundValuesCharged checks every driver call that sends params: the
// send bound of exactly the params the driver receives is charged as a
// transient before the driver binds them, and a refused charge returns
// ErrExhausted with no driver call and, where a transaction is open, a
// rollback (so nothing is committed).
func TestBoundValuesCharged(t *testing.T) {
	t.Parallel()
	for _, site := range sendSites() {
		cfg := defaultTestConf
		if site.cfg != nil {
			cfg = site.cfg
		}
		t.Run(site.name+"/accepted", func(t *testing.T) {
			t.Parallel()
			events := &sendEvents{}
			pg, mock := withSendMock(t, cfg(), events)
			site.expect(mock)
			ctx := requestbudget.With(context.Background(), &sendCharger{events: events})
			require.NoError(t, site.run(ctx, pg))
			require.Equal(t, append(site.before, site.want...), events.snapshot())
			require.NoError(t, mock.ExpectationsWereMet())
		})
		t.Run(site.name+"/refused", func(t *testing.T) {
			t.Parallel()
			events := &sendEvents{}
			pg, mock := withSendMock(t, cfg(), events)
			site.refused(mock)
			ctx := requestbudget.With(context.Background(), &sendCharger{events: events, refuse: true})
			err := site.run(ctx, pg)
			require.ErrorIs(t, err, requestbudget.ErrExhausted)
			require.Equal(t, append(site.before, site.want[0]), events.snapshot(), "no argument may be bound after a refused charge")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// TestBoundValuesChargedUnderRequestSettings: with request settings the
// statement runs in a transaction that set_config opens; a refused send
// charge rolls it back.
func TestBoundValuesChargedUnderRequestSettings(t *testing.T) {
	t.Parallel()
	events := &sendEvents{}
	pg, mock := withSendMock(t, defaultTestConf(), events)
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT set_config`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectPrepare(`DELETE`)
	mock.ExpectRollback()
	ctx := pctx.WithRequestSettings(context.Background(), pctx.RequestSettings{"app.user": "u"})
	ctx = requestbudget.With(ctx, &sendCharger{events: events, refuse: true})
	err := pg.DeleteCtx(ctx, `DELETE FROM "db"."public"."t" WHERE "a"=$1`, "v").Err()
	require.ErrorIs(t, err, requestbudget.ErrExhausted)
	require.NoError(t, mock.ExpectationsWereMet())
}

type panicStringer struct{}

func (panicStringer) String() string { panic("a send bound must never format a value") }

// TestSendBoundUnlistedTypeRefused: a param type the bound does not list is
// unbounded. It is never formatted, and the charge it asks for is larger than
// any budget, so the request is refused before the driver call.
func TestSendBoundUnlistedTypeRefused(t *testing.T) {
	t.Parallel()
	for _, v := range []any{panicStringer{}, &struct{}{}, []string{"a"}, map[string]any{}} {
		require.Equal(t, sendUnbounded, SendBound([]any{"a", v}))
		require.Equal(t, sendUnbounded, CopyRowBound([]any{v}))
	}

	events := &sendEvents{}
	pg, mock := withSendMock(t, defaultTestConf(), events)
	mock.ExpectBegin()
	mock.ExpectPrepare(`INSERT INTO`)
	mock.ExpectRollback()
	ctx := requestbudget.With(context.Background(), &sendCharger{events: events, limit: 100 << 20})
	err := pg.InsertCtx(ctx, `INSERT INTO "db"."public"."t"("a") VALUES($1)`, panicStringer{}).Err()
	require.ErrorIs(t, err, requestbudget.ErrExhausted)
	require.Equal(t, []string{fmt.Sprintf("charge:%d", sendUnbounded)}, events.snapshot())
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestSendBoundModel pins the shape of the live-peak model: a text value may
// target a bytea column, so its hex form (2n+2) is on the wire; the growing
// protocol buffer holds its old and new backing arrays at once; and every
// listed type has a bound with no formatting.
func TestSendBoundModel(t *testing.T) {
	t.Parallel()
	const n = 10 << 20
	str := strings.Repeat("a", n)
	one := SendBound([]any{str})
	require.GreaterOrEqual(t, one, int64(4*n), "hex text plus the buffer that receives it")
	require.Less(t, one, int64(6*n))
	require.Equal(t, one, SendBound([]any{json.Number(str)})-sendBoxedValue-sendBoxedValue/4)
	require.GreaterOrEqual(t, SendBound([]any{[]byte(str)}), int64(4*n))

	many := make([]any, 65535)
	for i := range many {
		many[i] = strings.Repeat("b", 160)
	}
	wire := int64(len(many)) * (sendLenPrefix + 2*160 + 2)
	require.GreaterOrEqual(t, SendBound(many), 2*wire, "old and new buffer during growth")
	require.Less(t, SendBound(many), 4*wire)

	for _, v := range []any{nil, true, 1, int8(1), int16(1), int32(1), int64(math.MinInt64), uint(1), uint8(1), uint16(1), uint32(1), uint64(math.MaxUint64),
		float32(1), -math.MaxFloat64, time.Now()} {
		b := SendBound([]any{v})
		require.Positive(t, b, "%T", v)
		require.Less(t, b, sendUnbounded, "%T", v)
		require.Less(t, CopyRowBound([]any{v}), sendUnbounded, "%T", v)
	}
	require.Less(t, SendBound(nil), SendBound([]any{"a"}))

	row := []any{str, []byte(str)}
	require.GreaterOrEqual(t, CopyRowBound(row), int64(2*n+4*n), "escaped text plus hex text that is escaped again")
}
