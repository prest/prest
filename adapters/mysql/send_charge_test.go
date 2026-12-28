package mysql

import (
	"context"
	"database/sql"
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
	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters/mysql/statements"
	"github.com/prest/prest/v2/batchvalues"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/querystore"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/prest/prest/v2/rowbudget"
)

// sendEvents is the ordered log of what the request did: a transient charge
// ("charge:<n>") or the driver binding arguments ("bind", one per statement,
// runs folded). database/sql converts every argument right before the driver
// call that sends it.
type sendEvents struct {
	mu  sync.Mutex
	log []string
}

func (e *sendEvents) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if s == "bind" && len(e.log) > 0 && e.log[len(e.log)-1] == "bind" {
		return
	}
	e.log = append(e.log, s)
}

func (e *sendEvents) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.log...)
}

// sendCharger records every transient charge and refuses the refuseAt-th one
// (1-based; 0 never refuses). Cumulative charges (the read-back) are
// admitted and not logged.
type sendCharger struct {
	mu       sync.Mutex
	events   *sendEvents
	refuseAt int
	seen     int
}

func (c *sendCharger) Charge(int64) error { return nil }

func (c *sendCharger) ChargeTransient(n int64) error {
	c.mu.Lock()
	c.seen++
	refuse := c.refuseAt > 0 && c.seen == c.refuseAt
	c.mu.Unlock()
	c.events.add(fmt.Sprintf("charge:%d", n))
	if refuse {
		return requestbudget.ErrExhausted
	}
	return nil
}

type bindConverter struct{ events *sendEvents }

func (b bindConverter) ConvertValue(v any) (driver.Value, error) {
	b.events.add("bind")
	return driver.DefaultParameterConverter.ConvertValue(v)
}

func withSendMock(t *testing.T, prepare bool, events *sendEvents) (*Adapter, sqlmock.Sqlmock) {
	t.Helper()
	raw, mock, err := sqlmock.New(
		sqlmock.ValueConverterOption(bindConverter{events: events}),
		sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(expected, actual string) error {
			if strings.Contains(actual, strings.TrimSpace(expected)) {
				return nil
			}
			return fmt.Errorf("actual %q does not contain %q", actual, expected)
		})))
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	cfg := testCfg()
	cfg.MySQLPrepare = prepare
	a := New(cfg).(*Adapter)
	a.SetDatabase("shop")
	require.NoError(t, a.conn.InjectDBForTest(sqlx.NewDb(raw, "sqlmock")))
	return a, mock
}

func sendCtx(c requestbudget.Charger) context.Context {
	return requestbudget.With(context.WithValue(context.Background(), pctx.DBNameKey, "shop"), c)
}

func charged(prepare bool, query string, params ...any) string {
	return fmt.Sprintf("charge:%d", SendBound(query, params, prepare))
}

type mysqlSendSite struct {
	name string
	// statements mocks every statement of an accepted run in order; upTo
	// mocks the statements before the refused one, plus the rollback when the
	// adapter owns a transaction.
	statements func(m sqlmock.Sqlmock)
	upTo       map[int]func(m sqlmock.Sqlmock)
	run        func(ctx context.Context, a *Adapter) error
	want       func(prepare bool) []string
}

const (
	sendInsertSQL = "INSERT INTO `shop`.`items`(`name`,`qty`) VALUES(?,?)"
	sendBatchSQL  = "INSERT INTO `shop`.`items`(`name`,`qty`) VALUES(?,?),(?,DEFAULT)"
	sendSelectSQL = "SELECT * FROM `shop`.`items` WHERE `id`= ?"
	sendUpdateSQL = "UPDATE `shop`.`items` SET `name`=? WHERE `qty`=?"
	sendDeleteSQL = "DELETE FROM `shop`.`items` WHERE `name`=?"
)

// expectUncountedScript mocks a write script that returns no rows: its bare
// text prepares, and counting it is a syntax error, so it may then run.
func expectUncountedScript(m sqlmock.Sqlmock) {
	m.ExpectPrepare("INSERT INTO s")
	m.ExpectQuery("SELECT /*+ NO_MERGE(prest_w) */ COUNT(*)").WillReturnError(&mysql.MySQLError{Number: 1064})
}

func mysqlSendSites() []mysqlSendSite {
	big := strings.Repeat("x", 4096)
	itemRow := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(4), []byte("x"))
	}
	insertStart := func(m sqlmock.Sqlmock) {
		m.ExpectBegin()
		m.ExpectExec("INSERT INTO `shop`.`items`").WillReturnResult(sqlmock.NewResult(4, 1))
		m.ExpectQuery(statements.PKColumns).WillReturnRows(pkRows("id"))
	}
	return []mysqlSendSite{
		{
			name: "insert with read-back",
			statements: func(m sqlmock.Sqlmock) {
				insertStart(m)
				m.ExpectQuery(sendSelectSQL).WillReturnRows(itemRow())
				m.ExpectCommit()
			},
			upTo: map[int]func(m sqlmock.Sqlmock){
				1: func(m sqlmock.Sqlmock) { m.ExpectBegin(); m.ExpectRollback() },
				3: func(m sqlmock.Sqlmock) { insertStart(m); m.ExpectRollback() },
			},
			run: func(ctx context.Context, a *Adapter) error {
				return a.InsertCtx(ctx, sendInsertSQL, big, json.Number("2")).Err()
			},
			want: func(p bool) []string {
				return []string{
					charged(p, sendInsertSQL, big, json.Number("2")), "bind",
					charged(p, statements.PKColumns, "shop", "items"), "bind",
					charged(p, sendSelectSQL+" LIMIT 1", int64(4)), "bind",
				}
			},
		},
		{
			name: "batch with read-back",
			statements: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				m.ExpectExec("INSERT INTO `shop`.`items`").WillReturnResult(sqlmock.NewResult(0, 2))
				m.ExpectQuery(statements.PKColumns).WillReturnRows(pkRows("name"))
				m.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `name` IN (?,?)").
					WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow([]byte(big)).AddRow([]byte("y")))
				m.ExpectCommit()
			},
			upTo: map[int]func(m sqlmock.Sqlmock){
				1: func(m sqlmock.Sqlmock) { m.ExpectBegin(); m.ExpectRollback() },
				3: func(m sqlmock.Sqlmock) {
					m.ExpectBegin()
					m.ExpectExec("INSERT INTO `shop`.`items`").WillReturnResult(sqlmock.NewResult(0, 2))
					m.ExpectQuery(statements.PKColumns).WillReturnRows(pkRows("name"))
					m.ExpectRollback()
				},
			},
			run: func(ctx context.Context, a *Adapter) error {
				return a.BatchInsertValuesCtx(ctx, sendBatchSQL, big, json.Number("1"), "y", batchvalues.DefaultValue{}).Err()
			},
			want: func(p bool) []string {
				return []string{
					charged(p, sendBatchSQL, big, json.Number("1"), "y"), "bind",
					charged(p, statements.PKColumns, "shop", "items"), "bind",
					charged(p, "SELECT * FROM `shop`.`items` WHERE `name` IN (?,?) LIMIT 2", big, "y"), "bind",
				}
			},
		},
		{
			name: "update",
			statements: func(m sqlmock.Sqlmock) {
				m.ExpectExec("UPDATE `shop`.`items`").WillReturnResult(sqlmock.NewResult(0, 1))
			},
			upTo: map[int]func(m sqlmock.Sqlmock){1: func(sqlmock.Sqlmock) {}},
			run: func(ctx context.Context, a *Adapter) error {
				return a.UpdateCtx(ctx, sendUpdateSQL, big, int64(1)).Err()
			},
			want: func(p bool) []string { return []string{charged(p, sendUpdateSQL, big, int64(1)), "bind"} },
		},
		{
			name: "update returning",
			statements: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				m.ExpectQuery(statements.PKColumns).WillReturnRows(pkRows("id"))
				expectMatchCount(m)
				m.ExpectQuery("FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)))
				m.ExpectExec("UPDATE `shop`.`items`").WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)))
				m.ExpectCommit()
			},
			upTo: map[int]func(m sqlmock.Sqlmock){
				4: func(m sqlmock.Sqlmock) {
					m.ExpectBegin()
					m.ExpectQuery(statements.PKColumns).WillReturnRows(pkRows("id"))
					expectMatchCount(m)
					m.ExpectQuery("FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)))
					m.ExpectRollback()
				},
				5: func(m sqlmock.Sqlmock) {
					m.ExpectBegin()
					m.ExpectQuery(statements.PKColumns).WillReturnRows(pkRows("id"))
					expectMatchCount(m)
					m.ExpectQuery("FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)))
					m.ExpectExec("UPDATE `shop`.`items`").WillReturnResult(sqlmock.NewResult(0, 1))
					m.ExpectRollback()
				},
			},
			run: func(ctx context.Context, a *Adapter) error {
				return a.UpdateCtx(ctx, sendUpdateSQL+" RETURNING `id`", big, int64(1)).Err()
			},
			want: func(p bool) []string {
				return []string{
					charged(p, statements.PKColumns, "shop", "items"), "bind",
					charged(p, "SELECT COUNT(*) FROM `shop`.`items` WHERE `qty`=? FOR UPDATE", int64(1)), "bind",
					charged(p, "SELECT `id` FROM `shop`.`items` WHERE `qty`=? LIMIT 10000 FOR UPDATE", int64(1)), "bind",
					charged(p, sendUpdateSQL, big, int64(1)), "bind",
					charged(p, "SELECT `id` FROM `shop`.`items` WHERE `id` = ?", []byte("4")), "bind",
				}
			},
		},
		{
			name: "delete",
			statements: func(m sqlmock.Sqlmock) {
				m.ExpectExec("DELETE FROM `shop`.`items`").WillReturnResult(sqlmock.NewResult(0, 1))
			},
			upTo: map[int]func(m sqlmock.Sqlmock){1: func(sqlmock.Sqlmock) {}},
			run: func(ctx context.Context, a *Adapter) error {
				return a.DeleteCtx(ctx, sendDeleteSQL, big).Err()
			},
			want: func(p bool) []string { return []string{charged(p, sendDeleteSQL, big), "bind"} },
		},
		{
			name: "delete returning",
			statements: func(m sqlmock.Sqlmock) {
				m.ExpectBegin()
				expectMatchCount(m)
				m.ExpectQuery("FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)))
				m.ExpectExec("DELETE FROM `shop`.`items`").WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectCommit()
			},
			upTo: map[int]func(m sqlmock.Sqlmock){
				3: func(m sqlmock.Sqlmock) {
					m.ExpectBegin()
					expectMatchCount(m)
					m.ExpectQuery("FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)))
					m.ExpectRollback()
				},
			},
			run: func(ctx context.Context, a *Adapter) error {
				return a.DeleteCtx(ctx, sendDeleteSQL+" RETURNING `id`", big).Err()
			},
			want: func(p bool) []string {
				return []string{
					charged(p, "SELECT COUNT(*) FROM `shop`.`items` WHERE `name`=? FOR UPDATE", big), "bind",
					charged(p, "SELECT `id` FROM `shop`.`items` WHERE `name`=? LIMIT 10000 FOR UPDATE", big), "bind",
					charged(p, sendDeleteSQL, big), "bind",
				}
			},
		},
		{
			name: "query",
			statements: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT * FROM t WHERE a = ?").WillReturnRows(sqlmock.NewRows([]string{"a"}).AddRow([]byte("v")))
			},
			upTo: map[int]func(m sqlmock.Sqlmock){1: func(sqlmock.Sqlmock) {}},
			run: func(ctx context.Context, a *Adapter) error {
				return a.QueryCtx(ctx, "SELECT * FROM t WHERE a = ?", big).Err()
			},
			want: func(p bool) []string { return []string{charged(p, "SELECT * FROM t WHERE a = ?", big), "bind"} },
		},
		{
			name: "count",
			statements: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT COUNT(*) FROM t WHERE a = ?").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(int64(1)))
			},
			upTo: map[int]func(m sqlmock.Sqlmock){1: func(sqlmock.Sqlmock) {}},
			run: func(ctx context.Context, a *Adapter) error {
				return a.QueryCountCtx(ctx, "SELECT COUNT(*) FROM t WHERE a = ?", big).Err()
			},
			want: func(p bool) []string {
				return []string{charged(p, "SELECT COUNT(*) FROM t WHERE a = ?", big), "bind"}
			},
		},
		{
			name: "script write",
			statements: func(m sqlmock.Sqlmock) {
				expectUncountedScript(m)
				m.ExpectExec("INSERT INTO s").WillReturnResult(sqlmock.NewResult(0, 1))
			},
			upTo: map[int]func(m sqlmock.Sqlmock){
				1: func(m sqlmock.Sqlmock) { m.ExpectPrepare("INSERT INTO s") },
				2: expectUncountedScript,
			},
			run: func(ctx context.Context, a *Adapter) error {
				return a.ExecuteScriptsCtx(ctx, "POST", "INSERT INTO s(a) VALUES(?)", []any{big}).Err()
			},
			want: func(p bool) []string {
				return []string{
					charged(p, scriptCountSQL("INSERT INTO s(a) VALUES(?)", ""), big), "bind",
					charged(p, "INSERT INTO s(a) VALUES(?)", big), "bind",
				}
			},
		},
		{
			name: "registry upsert",
			statements: func(m sqlmock.Sqlmock) {
				m.ExpectExec("INSERT INTO `shop`.`prest_queries`").WillReturnResult(sqlmock.NewResult(1, 1))
			},
			upTo: map[int]func(m sqlmock.Sqlmock){1: func(sqlmock.Sqlmock) {}},
			run: func(ctx context.Context, a *Adapter) error {
				return a.UpsertQuery(ctx, querystore.StoredQuery{
					DatabaseAlias: "shop", Location: "loc", Name: "q", ReadSQL: big, Description: "d",
				})
			},
			want: func(p bool) []string {
				return []string{charged(p, sendRegistryUpsertSQL, "shop", "loc", "q", big, nil, nil, nil, "d", nil), "bind"}
			},
		},
		{
			name: "registry delete",
			statements: func(m sqlmock.Sqlmock) {
				m.ExpectExec("DELETE FROM `shop`.`prest_queries`").WillReturnResult(sqlmock.NewResult(0, 1))
			},
			upTo: map[int]func(m sqlmock.Sqlmock){1: func(sqlmock.Sqlmock) {}},
			run: func(ctx context.Context, a *Adapter) error {
				return a.DeleteQuery(ctx, "shop", "loc", "q")
			},
			want: func(p bool) []string {
				return []string{charged(p, sendRegistryDeleteSQL, "shop", "loc", "q"), "bind"}
			},
		},
		{
			name: "registry list",
			statements: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("FROM `shop`.`prest_queries` WHERE 1=1").WillReturnRows(sqlmock.NewRows(registryColumns))
			},
			upTo: map[int]func(m sqlmock.Sqlmock){1: func(sqlmock.Sqlmock) {}},
			run: func(ctx context.Context, a *Adapter) error {
				_, err := a.ListQueries(ctx, "shop", big)
				return err
			},
			want: func(p bool) []string {
				return []string{charged(p, sendRegistryListSQL+" AND database_alias = ? AND location = ? LIMIT 10000", "shop", big), "bind"}
			},
		},
		{
			name: "registry get",
			statements: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("FROM `shop`.`prest_queries` WHERE database_alias").WillReturnRows(sqlmock.NewRows(registryColumns))
				m.ExpectQuery("FROM `shop`.`prest_queries` WHERE database_alias").WillReturnRows(sqlmock.NewRows(registryColumns))
			},
			upTo: map[int]func(m sqlmock.Sqlmock){
				1: func(sqlmock.Sqlmock) {},
				2: func(m sqlmock.Sqlmock) {
					m.ExpectQuery("FROM `shop`.`prest_queries` WHERE database_alias").WillReturnRows(sqlmock.NewRows(registryColumns))
				},
			},
			run: func(ctx context.Context, a *Adapter) error {
				_, err := a.GetQuery(ctx, "shop", "loc", big)
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return err
			},
			want: func(p bool) []string {
				return []string{
					charged(p, sendRegistryGetSQL, "shop", "loc", big), "bind",
					charged(p, sendRegistryGetSQL, "", "loc", big), "bind",
				}
			},
		},
	}
}

var registryColumns = []string{"id", "database_alias", "location", "name", "read_sql", "write_sql",
	"update_sql", "delete_sql", "description", "created_by", "created_at", "updated_at"}

const (
	sendRegistryColumns = "SELECT id, database_alias, location, name, read_sql, write_sql, update_sql, delete_sql,\n" +
		"\t\tdescription, created_by, CAST(created_at AS CHAR), CAST(updated_at AS CHAR)\n" +
		"\t\tFROM `shop`.`prest_queries` WHERE "
	sendRegistryListSQL   = sendRegistryColumns + "1=1"
	sendRegistryGetSQL    = sendRegistryColumns + "database_alias = ? AND location = ? AND name = ?"
	sendRegistryDeleteSQL = "DELETE FROM `shop`.`prest_queries` WHERE database_alias = ? AND location = ? AND name = ?"
	sendRegistryUpsertSQL = "INSERT INTO `shop`.`prest_queries`\n" +
		"(database_alias, location, name, read_sql, write_sql, update_sql, delete_sql, description, created_by)\n" +
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) AS new\n" +
		"ON DUPLICATE KEY UPDATE\n" +
		"  read_sql = new.read_sql,\n" +
		"  write_sql = new.write_sql,\n" +
		"  update_sql = new.update_sql,\n" +
		"  delete_sql = new.delete_sql,\n" +
		"  description = new.description,\n" +
		"  updated_at = CURRENT_TIMESTAMP(6)"
)

// TestBoundValuesCharged checks every MySQL driver call that sends params, in
// both interpolateParams modes: the send bound of exactly the statement and
// params the driver receives is charged as a transient before it binds them.
// A refused charge returns ErrExhausted with no driver call; inside the
// adapter's transaction it rolls back, including a refusal of a read-back
// statement after the write ran, so nothing refused is ever committed.
func TestBoundValuesCharged(t *testing.T) {
	t.Parallel()
	for _, prepare := range []bool{false, true} {
		for _, site := range mysqlSendSites() {
			t.Run(fmt.Sprintf("%s/prepare=%v/accepted", site.name, prepare), func(t *testing.T) {
				t.Parallel()
				events := &sendEvents{}
				a, mock := withSendMock(t, prepare, events)
				site.statements(mock)
				require.NoError(t, site.run(sendCtx(&sendCharger{events: events}), a))
				require.Equal(t, site.want(prepare), events.snapshot())
				require.NoError(t, mock.ExpectationsWereMet())
			})
			for k, expect := range site.upTo {
				t.Run(fmt.Sprintf("%s/prepare=%v/refused-at-%d", site.name, prepare, k), func(t *testing.T) {
					t.Parallel()
					events := &sendEvents{}
					a, mock := withSendMock(t, prepare, events)
					expect(mock)
					err := site.run(sendCtx(&sendCharger{events: events, refuseAt: k}), a)
					require.ErrorIs(t, err, requestbudget.ErrExhausted)
					log := events.snapshot()
					require.Equal(t, site.want(prepare)[:2*k-1], log, "nothing is bound after the refused charge")
					require.NoError(t, mock.ExpectationsWereMet())
				})
			}
		}
	}
}

// Under a row budget the values of a read are charged as well, on every
// statement a bounded read may send: the counted read, the column lookup after
// a duplicate name, the EXISTS check of a spent budget and the listing. A
// refusal is the read's error and gives its rows back.
func TestBudgetedReadsChargeSend(t *testing.T) {
	t.Parallel()
	const read = "SELECT * FROM t WHERE a = ?"
	query := func(ctx context.Context, a *Adapter) error { return a.QueryCtx(ctx, read, "x").Err() }
	list := func(ctx context.Context, a *Adapter) error {
		_, err := a.ListQueries(ctx, "shop", "loc")
		return err
	}
	duplicate := func(m sqlmock.Sqlmock) {
		m.ExpectPrepare(read)
		m.ExpectQuery("COUNT(*) OVER ()").WillReturnError(&mysql.MySQLError{Number: 1060})
	}
	cases := []struct {
		name     string
		spent    bool
		refuseAt int
		expect   func(m sqlmock.Sqlmock)
		run      func(ctx context.Context, a *Adapter) error
	}{
		{"counted read", false, 1, func(m sqlmock.Sqlmock) { m.ExpectPrepare(read) }, query},
		{"column lookup", false, 2, duplicate, query},
		{"exists", true, 1, func(m sqlmock.Sqlmock) { m.ExpectPrepare(read) }, query},
		{"listing", false, 1, func(sqlmock.Sqlmock) {}, list},
		{"listing exists", true, 1, func(sqlmock.Sqlmock) {}, list},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			events := &sendEvents{}
			a, mock := withSendMock(t, false, events)
			tc.expect(mock)
			b := rowbudget.New(5)
			if tc.spent {
				_, err := b.Reserve(5)
				require.NoError(t, err)
			}
			left := b.Remaining()
			ctx := rowbudget.WithBudget(sendCtx(&sendCharger{events: events, refuseAt: tc.refuseAt}), b)
			require.ErrorIs(t, tc.run(ctx, a), requestbudget.ErrExhausted)
			require.Equal(t, left, b.Remaining())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

type panicStringer struct{}

func (panicStringer) String() string { panic("a send bound must never format a value") }

// TestSendBoundUnlistedTypeRefused: a param type the bound does not list is
// unbounded without being formatted, so the request is refused before the
// driver call.
func TestSendBoundUnlistedTypeRefused(t *testing.T) {
	t.Parallel()
	for _, v := range []any{panicStringer{}, &struct{}{}, []string{"a"}, map[string]any{}, unlistedValue{}} {
		require.Equal(t, sendUnbounded, SendBound("SELECT ?", []any{v}, false))
		require.Equal(t, sendUnbounded, SendBound("SELECT ?", []any{v}, true))
	}
	events := &sendEvents{}
	a, mock := withSendMock(t, false, events)
	err := a.QueryCtx(sendCtx(&sendCharger{events: events, refuseAt: 1}), "SELECT ?", panicStringer{}).Err()
	require.ErrorIs(t, err, requestbudget.ErrExhausted)
	require.Equal(t, []string{fmt.Sprintf("charge:%d", sendUnbounded)}, events.snapshot())
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestSendBoundModel pins the shape of the live-peak model in both modes.
func TestSendBoundModel(t *testing.T) {
	t.Parallel()
	const n = 10 << 20
	str := strings.Repeat("a", n)
	q := "INSERT INTO t(a) VALUES(?)"

	interp := SendBound(q, []any{str}, false)
	require.GreaterOrEqual(t, interp, int64(3*n), "the 2n escape reservation and its n string copy")
	require.Less(t, interp, int64(4*n))
	escaped := SendBound(q, []any{strings.Repeat("'\\\x00\n\r\x1a\"", n/7)}, false)
	require.GreaterOrEqual(t, escaped, int64(4*n), "every byte escaped: the 2n reservation and its 2n string copy")
	require.Less(t, escaped, int64(6*n))
	prepared := SendBound(q, []any{str}, true)
	require.GreaterOrEqual(t, prepared, int64(2*n), "values buffer and the packet it is copied into")
	require.Less(t, prepared, interp)

	many := make([]any, 65535)
	for i := range many {
		many[i] = strings.Repeat("b", 160)
	}
	manyQ := "INSERT INTO t(a) VALUES" + strings.TrimSuffix(strings.Repeat("(?),", len(many)), ",")
	require.Greater(t, SendBound(manyQ, many, false), SendBound(manyQ, many[:1000], false))
	require.Greater(t, SendBound(manyQ, many, true), int64(2*160*len(many)))

	huge := strings.Repeat("'", 33<<20)
	require.GreaterOrEqual(t, SendBound(q, []any{huge}, false), SendBound(q, []any{huge}, true),
		"past max_allowed_packet the interpolation falls back to a prepared statement")

	for _, v := range []any{nil, true, 1, int8(1), int64(math.MinInt64), uint(1), uint64(math.MaxUint64),
		float32(1), -math.MaxFloat64, time.Now(), json.RawMessage(`{}`), []byte("x"), json.Number("1")} {
		for _, p := range []bool{false, true} {
			b := SendBound(q, []any{v}, p)
			require.Positive(t, b, "%T", v)
			require.Less(t, b, sendUnbounded, "%T", v)
		}
	}
}
