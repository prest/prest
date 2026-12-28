package mysql

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/prest/prest/v2/adapters/mysql/statements"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
)

var (
	errReadBackRefused = errors.New("read-back budget refused")
	errRowSentinel     = errors.New("row past the refusal was read")
)

// budgetCharger stands in for the request charger: it records every charge
// and refuses one that would take the total over limit (0 never refuses).
// With once set it refuses a single time and admits everything after, so a
// test can tell whether a caller swallowed the refusal and carried on.
type budgetCharger struct {
	mu       sync.Mutex
	limit    int64
	once     bool
	total    int64
	charges  []int64
	refusals int
}

func (c *budgetCharger) Charge(n int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.charges = append(c.charges, n)
	if c.limit > 0 && c.total+n > c.limit && (!c.once || c.refusals == 0) {
		c.refusals++
		return errReadBackRefused
	}
	c.total += n
	return nil
}

// ChargeTransient admits the send charge, so the limit and the charges are
// the answer charge's.
func (c *budgetCharger) ChargeTransient(int64) error { return nil }

func (c *budgetCharger) largest() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var most int64
	for _, n := range c.charges {
		most = max(most, n)
	}
	return most
}

// unlistedValue is a parameter type the marshal charge does not list: the
// driver binds it through Value, and the fallback answer marshals the struct.
type unlistedValue struct {
	A int    `json:"a"`
	B string `json:"b"`
}

func (u unlistedValue) Value() (driver.Value, error) { return u.B, nil }

func chargedCtx(c requestbudget.Charger) context.Context {
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "shop")
	return requestbudget.With(ctx, c)
}

func pkRows(names ...string) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"COLUMN_NAME", "EXTRA", "DATA_TYPE"})
	for _, n := range names {
		extra, dataType := "", "varchar"
		if n == "id" {
			extra, dataType = "auto_increment", "bigint"
		}
		rows.AddRow(n, extra, dataType)
	}
	return rows
}

func batchInsertSQL(cols string, rows, perRow int) string {
	group := "(" + strings.TrimSuffix(strings.Repeat("?,", perRow), ",") + ")"
	return "INSERT INTO `shop`.`items`(" + cols + ") VALUES" + strings.TrimSuffix(strings.Repeat(group+",", rows), ",")
}

// expectMatchCount mocks the count of matched rows that an update or delete
// with RETURNING makes, under lock, before it reads or writes any row.
func expectMatchCount(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("SELECT COUNT(*) FROM `shop`.`items`").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(1)))
}

// expectUpdateReadBack mocks an update with RETURNING over n keys: the match
// count, the key lock, the write, then the read-back SELECT that answers with rows.
func expectUpdateReadBack(mock sqlmock.Sqlmock, n int, rows *sqlmock.Rows) {
	keys := sqlmock.NewRows([]string{"id"})
	for i := 1; i <= n; i++ {
		keys.AddRow(int64(i))
	}
	mock.ExpectBegin()
	mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("id"))
	expectMatchCount(mock)
	mock.ExpectQuery("FOR UPDATE").WillReturnRows(keys)
	mock.ExpectExec("UPDATE `shop`.`items` SET").WillReturnResult(sqlmock.NewResult(0, int64(n)))
	mock.ExpectQuery("SELECT `id`, `meta` FROM `shop`.`items` WHERE").WillReturnRows(rows)
}

const updateReturningSQL = "UPDATE `shop`.`items` SET `qty`=? WHERE `qty`=? RETURNING `id`, `meta`"

// The MySQL read-back that emulates RETURNING is charged to the request as it
// is read, and its JSON encoding is charged by its exact escaped length
// before it is built. A refusal rolls the write back (S99, AC-24).
func TestReadBackCharged(t *testing.T) {
	const lt = 64 << 10

	// (a) An update whose read-back holds 300 rows of 64 KiB of "<" is refused
	// by an 8 MiB budget while the rows are read: the row-200 error is never
	// reached, the write is rolled back and nothing is committed.
	t.Run("a update read-back refused per row", func(t *testing.T) {
		a, mock := withFlex(t)
		value := []byte(strings.Repeat("<", lt))
		rows := sqlmock.NewRows([]string{"id", "meta"})
		for i := 1; i <= 300; i++ {
			rows.AddRow(int64(i), value)
		}
		rows.RowError(200, errRowSentinel)
		expectUpdateReadBack(mock, 300, rows)
		mock.ExpectRollback()

		c := &budgetCharger{limit: 8 << 20}
		sc := a.UpdateCtx(chargedCtx(c), updateReturningSQL, int64(1), int64(0))
		require.ErrorIs(t, sc.Err(), errReadBackRefused)
		require.NotErrorIs(t, sc.Err(), errRowSentinel)
		require.LessOrEqual(t, c.total, int64(8<<20))
		require.Less(t, len(c.charges), 200, "the scan stops at the refused row")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	// (b) An insert whose read-back row holds 1 MiB of "<" charges at least
	// 6 MiB before marshalling (each "<" encodes as \u003c), and a 4 MiB
	// budget refuses it: the insert is rolled back.
	t.Run("b insert read-back marshal charge", func(t *testing.T) {
		value := []byte(strings.Repeat("<", 1<<20))
		expect := func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
			mock.ExpectExec("INSERT INTO `shop`.`items`(`name`) VALUES(?)").WillReturnResult(sqlmock.NewResult(4, 1))
			mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("id"))
			mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id`= ?").
				WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(4), value))
		}
		const insertSQL = "INSERT INTO `shop`.`items`(`name`) VALUES(?)"

		a, mock := withFlex(t)
		expect(mock)
		mock.ExpectCommit()
		rec := &budgetCharger{}
		sc := a.InsertCtx(chargedCtx(rec), insertSQL, "x")
		require.NoError(t, sc.Err())
		require.GreaterOrEqual(t, rec.largest(), int64(6<<20), "charges %v", rec.charges)
		require.NoError(t, mock.ExpectationsWereMet())

		a, mock = withFlex(t)
		expect(mock)
		mock.ExpectRollback()
		sc = a.InsertCtx(chargedCtx(&budgetCharger{limit: 4 << 20}), insertSQL, "x")
		require.ErrorIs(t, sc.Err(), errReadBackRefused)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	// (c) A batch whose read-back is refused rolls back and never falls back
	// to the parameter answer: the charger refuses once and admits everything
	// after, so a fallback would commit and answer.
	t.Run("c batch read-back refusal skips the fallback", func(t *testing.T) {
		a, mock := withFlex(t)
		value := []byte(strings.Repeat("<", lt))
		params := make([]any, 100)
		rows := sqlmock.NewRows([]string{"id", "name"})
		for i := range params {
			params[i] = fmt.Sprintf("n%d", i)
			rows.AddRow(int64(i+1), value)
		}
		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO `shop`.`items`").WillReturnResult(sqlmock.NewResult(1, 100))
		mock.ExpectQuery("SELECT @@auto_increment_increment").
			WillReturnRows(sqlmock.NewRows([]string{"@@auto_increment_increment"}).AddRow(int64(1)))
		mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("id"))
		mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id` IN (").WillReturnRows(rows)
		mock.ExpectRollback()

		c := &budgetCharger{limit: 2 << 20, once: true}
		sc := a.BatchInsertValuesCtx(chargedCtx(c), batchInsertSQL("`name`", 100, 1), params...)
		require.ErrorIs(t, sc.Err(), errReadBackRefused)
		require.Equal(t, 1, c.refusals)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	// (d) Both fallbacks charge the escaped length of the bound parameters
	// before marshalling them, and a refusal rolls the write back.
	t.Run("d fallbacks charge before marshal", func(t *testing.T) {
		big := strings.Repeat("<", 1<<20)
		half := strings.Repeat("<", 512<<10)

		insertFallback := func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
			mock.ExpectExec("INSERT INTO `shop`.`items`(`name`) VALUES(?)").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("sku"))
		}
		batchFallback := func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
			mock.ExpectExec("INSERT INTO `shop`.`items`").WillReturnResult(sqlmock.NewResult(0, 2))
			mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("a", "b"))
		}
		insert := func(a *Adapter, c *budgetCharger) error {
			return a.InsertCtx(chargedCtx(c), "INSERT INTO `shop`.`items`(`name`) VALUES(?)", big).Err()
		}
		batch := func(a *Adapter, c *budgetCharger) error {
			return a.BatchInsertValuesCtx(chargedCtx(c), batchInsertSQL("`name`", 2, 1), half, half).Err()
		}
		cases := []struct {
			name    string
			expect  func(sqlmock.Sqlmock)
			perform func(*Adapter, *budgetCharger) error
		}{
			{"insertedFallback", insertFallback, insert},
			{"batchFallback", batchFallback, batch},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				a, mock := withFlex(t)
				tc.expect(mock)
				mock.ExpectCommit()
				rec := &budgetCharger{}
				require.NoError(t, tc.perform(a, rec))
				require.GreaterOrEqual(t, rec.largest(), int64(6<<20), "charges %v", rec.charges)
				require.NoError(t, mock.ExpectationsWereMet())

				a, mock = withFlex(t)
				tc.expect(mock)
				mock.ExpectRollback()
				require.ErrorIs(t, tc.perform(a, &budgetCharger{limit: 4 << 20}), errReadBackRefused)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	})

	// (e) The answer bytes are today's for small rows of every type the
	// read-back produces: integers, unsigned text, decimals, JSON, binary,
	// times, floats, NULL, and text that needs HTML and control escapes.
	t.Run("e answer bytes unchanged", func(t *testing.T) {
		a, mock := withFlex(t)
		dt := time.Date(2024, 1, 2, 3, 4, 5, 500000000, time.UTC)
		rows := sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn("id").OfType("BIGINT", int64(0)),
			sqlmock.NewColumn("big").OfType("UNSIGNED BIGINT", []byte(nil)),
			sqlmock.NewColumn("bin").OfType("BLOB", []byte(nil)),
			sqlmock.NewColumn("ctl").OfType("VARCHAR", []byte(nil)),
			sqlmock.NewColumn("dec").OfType("DECIMAL", []byte(nil)),
			sqlmock.NewColumn("dt").OfType("DATETIME", time.Time{}),
			sqlmock.NewColumn("f").OfType("DOUBLE", float64(0)),
			sqlmock.NewColumn("meta").OfType("JSON", []byte(nil)),
			sqlmock.NewColumn("name").OfType("VARCHAR", []byte(nil)),
			sqlmock.NewColumn("nul").OfType("VARCHAR", nil),
			sqlmock.NewColumn("tiny").OfType("FLOAT", float32(0)),
		).AddRow(int64(4), []byte("18446744073709551615"), []byte{0xde, 0xad}, []byte("\x01\n\"\xff"),
			[]byte("12.50"), dt, 1e21, []byte(`{"k": "<", "a": [1, 2]}`), []byte("a<b&c\u2028d"), nil, float32(0.1))
		mock.ExpectBegin()
		mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("id"))
		expectMatchCount(mock)
		mock.ExpectQuery("FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)))
		mock.ExpectExec("UPDATE `shop`.`items` SET").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE").WillReturnRows(rows)
		mock.ExpectCommit()
		sc := a.UpdateCtx(chargedCtx(&budgetCharger{}), "UPDATE `shop`.`items` SET `qty`=? WHERE `id`=? RETURNING *", int64(1), int64(4))
		require.NoError(t, sc.Err())
		// The expected bytes are json.Marshal's in this build, so the check
		// holds under encoding/json v1 and jsonv2 alike (an invalid UTF-8 byte
		// is \ufffd under v1 and the raw U+FFFD under jsonv2). The literal
		// below only pins the parts both builds agree on.
		want, err := json.Marshal([]map[string]any{{
			"big":  json.Number("18446744073709551615"),
			"bin":  `\xdead`,
			"ctl":  "\x01\n\"\xff",
			"dec":  "12.50",
			"dt":   "2024-01-02T03:04:05.5",
			"f":    1e21,
			"id":   int64(4),
			"meta": json.RawMessage(`{"k": "<", "a": [1, 2]}`),
			"name": "a<b&c\u2028d",
			"nul":  nil,
			"tiny": float64(float32(0.1)),
		}})
		require.NoError(t, err)
		require.Equal(t, string(want), string(sc.Bytes()))
		invalid, err := json.Marshal("\xff")
		require.NoError(t, err)
		require.Equal(t, `[{"big":18446744073709551615,"bin":"\\xdead","ctl":"\u0001\n\"`+string(invalid[1:len(invalid)-1])+`","dec":"12.50",`+
			`"dt":"2024-01-02T03:04:05.5","f":1e+21,"id":4,"meta":{"k":"\u003c","a":[1,2]},`+
			`"name":"a\u003cb\u0026c\u2028d","nul":null,"tiny":0.10000000149011612}]`, string(want))

		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO `shop`.`items`(`name`) VALUES(?)").WillReturnResult(sqlmock.NewResult(4, 1))
		mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id`= ?").
			WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(4), []byte("<a>")))
		mock.ExpectCommit()
		sc = a.InsertCtx(chargedCtx(&budgetCharger{}), "INSERT INTO `shop`.`items`(`name`) VALUES(?)", "<a>")
		require.NoError(t, sc.Err())
		require.Equal(t, `{"id":4,"name":"\u003ca\u003e"}`, string(sc.Bytes()))

		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO `shop`.`items`(`name`) VALUES(?)").WillReturnResult(sqlmock.NewResult(5, 1))
		mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id`= ?").
			WillReturnRows(sqlmock.NewRows([]string{"id", "name"}))
		mock.ExpectCommit()
		sc = a.InsertCtx(chargedCtx(&budgetCharger{}), "INSERT INTO `shop`.`items`(`name`) VALUES(?)", "gone")
		require.NoError(t, sc.Err())
		require.Equal(t, `null`, string(sc.Bytes()), "a vanished row answers null as today")

		mock.ExpectBegin()
		expectMatchCount(mock)
		mock.ExpectQuery("FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(4)))
		mock.ExpectExec("UPDATE `shop`.`items` SET").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery("SELECT `id` FROM `shop`.`items` WHERE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectCommit()
		sc = a.UpdateCtx(chargedCtx(&budgetCharger{}), "UPDATE `shop`.`items` SET `qty`=? WHERE `id`=? RETURNING `id`", int64(1), int64(4))
		require.NoError(t, sc.Err())
		require.Equal(t, `[]`, string(sc.Bytes()), "an empty read-back answers [] as today")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	// (h) Normal writes stay admitted at the default budget (100 MiB), on a
	// charger that already holds the body's decode charge: a 9 MiB plain-ASCII
	// insert and a batch of DefaultHTTPMaxBatchRecords small rows.
	t.Run("h normal writes admitted", func(t *testing.T) {
		budget := config.DefaultHTTPMaxInflightBodyBytes

		a, mock := withFlex(t)
		plain := strings.Repeat("a", 9<<20)
		c := &budgetCharger{limit: budget}
		body := `{"meta":{"k":"` + plain + `"},"name":"big"}`
		cols, ph, values, err := a.ParseInsertRequest(chargedRequest(http.MethodPost, []byte(body), c))
		require.NoError(t, err)
		decoded := c.total
		meta := []byte(`{"k": "` + plain + `"}`)
		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO `shop`.`items`").WillReturnResult(sqlmock.NewResult(7, 1))
		mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("id"))
		mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id`= ?").WillReturnRows(
			sqlmock.NewRowsWithColumnDefinition(
				sqlmock.NewColumn("id").OfType("BIGINT", int64(0)),
				sqlmock.NewColumn("meta").OfType("JSON", []byte(nil)),
				sqlmock.NewColumn("name").OfType("TEXT", []byte(nil)),
			).AddRow(int64(7), meta, []byte("big")))
		mock.ExpectCommit()
		sc := a.InsertCtx(chargedCtx(c), "INSERT INTO `shop`.`items`("+cols+") VALUES"+ph, values...)
		require.NoError(t, sc.Err())
		require.Zero(t, c.refusals)
		require.Equal(t, `{"id":7,"meta":{"k":"`+plain+`"},"name":"big"}`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
		t.Logf("9 MiB insert: decode %d + read-back %d = %d of %d", decoded, c.total-decoded, c.total, budget)

		a, mock = withFlex(t)
		n := config.DefaultHTTPMaxBatchRecords
		var in, want bytes.Buffer
		rows := sqlmock.NewRows([]string{"id", "name", "qty"})
		in.WriteByte('[')
		want.WriteByte('[')
		for i := 0; i < n; i++ {
			if i > 0 {
				in.WriteByte(',')
				want.WriteByte(',')
			}
			fmt.Fprintf(&in, `{"name":"row%d","qty":%d}`, i, i)
			fmt.Fprintf(&want, `{"id":%d,"name":"row%d","qty":%d}`, i+1, i, i)
			rows.AddRow(int64(i+1), []byte(fmt.Sprintf("row%d", i)), int64(i))
		}
		in.WriteByte(']')
		want.WriteByte(']')
		c = &budgetCharger{limit: budget}
		cols, ph, values, err = a.ParseBatchInsertRequest(chargedRequest(http.MethodPost, in.Bytes(), c))
		require.NoError(t, err)
		decoded = c.total
		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO `shop`.`items`").WillReturnResult(sqlmock.NewResult(1, int64(n)))
		mock.ExpectQuery("SELECT @@auto_increment_increment").
			WillReturnRows(sqlmock.NewRows([]string{"@@auto_increment_increment"}).AddRow(int64(1)))
		mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("id"))
		mock.ExpectQuery("SELECT * FROM `shop`.`items` WHERE `id` IN (").WillReturnRows(rows)
		mock.ExpectCommit()
		sc = a.BatchInsertValuesCtx(chargedCtx(c), "INSERT INTO `shop`.`items`("+cols+") VALUES"+ph, values...)
		require.NoError(t, sc.Err())
		require.Zero(t, c.refusals)
		require.Equal(t, want.String(), string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
		t.Logf("%d-row batch: decode %d + read-back %d = %d of %d", n, decoded, c.total-decoded, c.total, budget)
	})

	// (i) The fallback answers keep today's bytes for every value type the
	// binder produces, the batch DEFAULT marker, and a type the charge does
	// not list (charged by its own encoded length, never refused).
	t.Run("i fallback bytes unchanged", func(t *testing.T) {
		at := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
		a, mock := withFlex(t)
		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO `shop`.`items`").WillReturnResult(sqlmock.NewResult(9, 1))
		mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("sku"))
		mock.ExpectCommit()
		c := &budgetCharger{}
		sc := a.InsertCtx(chargedCtx(c), "INSERT INTO `shop`.`items`(`b`, `f`, `i`, `j`, `n`, `nul`, `s`, `t`, `u`) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)",
			true, 1.5, int64(-3), `{"k":"<"}`, json.Number("12345678901234567890"), nil, "a<\u2028", at, unlistedValue{A: 1, B: "&"})
		require.NoError(t, sc.Err())
		require.Equal(t, `{"b":true,"f":1.5,"i":-3,"j":"{\"k\":\"\u003c\"}","last_insert_id":9,`+
			`"n":12345678901234567890,"nul":null,"s":"a\u003c\u2028","t":"2024-05-06T07:08:09Z","u":{"a":1,"b":"\u0026"}}`, string(sc.Bytes()))
		require.NotEmpty(t, c.charges)
		require.NoError(t, mock.ExpectationsWereMet())

		a, mock = withFlex(t)
		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO `shop`.`items`").WillReturnResult(sqlmock.NewResult(20, 2))
		mock.ExpectQuery("SELECT @@auto_increment_increment").
			WillReturnRows(sqlmock.NewRows([]string{"@@auto_increment_increment"}).AddRow(int64(2)))
		mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("a", "b"))
		mock.ExpectCommit()
		c = &budgetCharger{}
		sc = a.BatchInsertValuesCtx(chargedCtx(c), "INSERT INTO `shop`.`items`(`n`, `s`) VALUES(?,?),(DEFAULT,?)",
			json.Number("7"), "x>", batchvalues.DefaultValue{}, "")
		require.NoError(t, sc.Err())
		require.Equal(t, `[{"last_insert_id":20,"n":7,"s":"x\u003e"},{"last_insert_id":22,"s":""}]`, string(sc.Bytes()))
		require.NotEmpty(t, c.charges)
		require.NoError(t, mock.ExpectationsWereMet())

		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO nowhere").WillReturnResult(sqlmock.NewResult(0, 3))
		mock.ExpectCommit()
		sc = a.BatchInsertValuesCtx(chargedCtx(&budgetCharger{}), "INSERT INTO nowhere VALUES(1),(2),(3)")
		require.NoError(t, sc.Err())
		require.Equal(t, `[{"rows_affected":3}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// S34 on the read-back paths that emulate RETURNING: an integrity
// *mysql.MySQLError raised by any statement of the transaction reaches the
// client as its dberr.Integrity kind, the transaction is rolled back, and the
// server text (constraint, table and key value) is dropped.
func TestReadBackWritePathsKeepIntegrityError(t *testing.T) {
	t.Parallel()

	const (
		insertSQL = "INSERT INTO `shop`.`items`(`name`) VALUES(?)"
		updateSQL = "UPDATE `shop`.`items` SET `qty`=? WHERE `qty`=? RETURNING `id`, `meta`"
		hidden    = "Duplicate entry 'secret-key' for key 'items.hidden_uq' on table `hidden_items`"
	)
	sqlState := [5]byte{'2', '3', '0', '0', '0'}
	codes := []struct {
		number uint16
		want   dberr.IntegrityKind
	}{
		{1062, dberr.IntegrityUnique},
		{1452, dberr.IntegrityForeignKey},
	}
	paths := []struct {
		name string
		run  func(a *Adapter, mock sqlmock.Sqlmock, driverErr error) error
	}{
		// The INSERT itself fails: nothing is read back.
		{"insert write statement", func(a *Adapter, mock sqlmock.Sqlmock, driverErr error) error {
			mock.ExpectBegin()
			mock.ExpectExec(insertSQL).WillReturnError(driverErr)
			mock.ExpectRollback()
			return a.InsertCtx(chargedCtx(&budgetCharger{}), insertSQL, "x").Err()
		}},
		// The key lock (SELECT ... FOR UPDATE) of the update read-back fails.
		{"update FOR UPDATE lock", func(a *Adapter, mock sqlmock.Sqlmock, driverErr error) error {
			mock.ExpectBegin()
			mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("id"))
			expectMatchCount(mock)
			mock.ExpectQuery("FOR UPDATE").WillReturnError(driverErr)
			mock.ExpectRollback()
			return a.UpdateCtx(chargedCtx(&budgetCharger{}), updateSQL, int64(1), int64(0)).Err()
		}},
		// The UPDATE fails after the keys are locked.
		{"update write statement", func(a *Adapter, mock sqlmock.Sqlmock, driverErr error) error {
			mock.ExpectBegin()
			mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("id"))
			expectMatchCount(mock)
			mock.ExpectQuery("FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(1)))
			mock.ExpectExec("UPDATE `shop`.`items` SET").WillReturnError(driverErr)
			mock.ExpectRollback()
			return a.UpdateCtx(chargedCtx(&budgetCharger{}), updateSQL, int64(1), int64(0)).Err()
		}},
		// The read-back SELECT after the UPDATE fails.
		{"update read-back select", func(a *Adapter, mock sqlmock.Sqlmock, driverErr error) error {
			mock.ExpectBegin()
			mock.ExpectQuery(statements.PKColumns).WithArgs("shop", "items").WillReturnRows(pkRows("id"))
			expectMatchCount(mock)
			mock.ExpectQuery("FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(int64(1)))
			mock.ExpectExec("UPDATE `shop`.`items` SET").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery("SELECT `id`, `meta` FROM `shop`.`items` WHERE").WillReturnError(driverErr)
			mock.ExpectRollback()
			return a.UpdateCtx(chargedCtx(&budgetCharger{}), updateSQL, int64(1), int64(0)).Err()
		}},
		// The multi-row INSERT of a batch fails.
		{"batch write statement", func(a *Adapter, mock sqlmock.Sqlmock, driverErr error) error {
			mock.ExpectBegin()
			mock.ExpectExec("INSERT INTO `shop`.`items`").WillReturnError(driverErr)
			mock.ExpectRollback()
			return a.BatchInsertValuesCtx(chargedCtx(&budgetCharger{}), batchInsertSQL("`name`", 2, 1), "a", "b").Err()
		}},
	}
	for _, p := range paths {
		for _, c := range codes {
			t.Run(fmt.Sprintf("%s/%d", p.name, c.number), func(t *testing.T) {
				t.Parallel()
				a, mock := withFlex(t)
				err := p.run(a, mock, &mysql.MySQLError{Number: c.number, SQLState: sqlState, Message: hidden})
				require.Error(t, err)
				require.Equal(t, c.want, dberr.Integrity(err), "%v", err)
				for _, leak := range []string{"secret-key", "hidden_uq", "hidden_items", "Duplicate entry"} {
					require.NotContains(t, err.Error(), leak)
				}
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}
}
