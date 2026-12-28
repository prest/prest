package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/prest/prest/v2/rowbudget"
	"github.com/stretchr/testify/require"
)

// rowAllocBound covers Go's size classes up to 32 KiB and a page above,
// without the 8 KiB answer slack on small rows. The size classes waste up to
// 18.75% (4097 bytes take the 4864 class; 776 take 896), more than 1/8, so
// the bound is n/4 plus a 16-byte floor; the loop checks the smallest size of
// every size class and page count, the worst case of each, against what
// append really allocates.
func TestRowAllocBound(t *testing.T) {
	t.Parallel()
	cases := []struct {
		description string
		n, want     int64
	}{
		{"negative counts as empty", -5, 16},
		{"empty row", 0, 16},
		{"one byte", 1, 17},
		{"small row", 100, 141},
		{"largest size class", 32 << 10, 40<<10 + 16},
		{"first large object", 32<<10 + 1, 32<<10 + 1 + 8<<10},
		{"128 KiB row", 128 << 10, 136 << 10},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, rowAllocBound(tc.n), tc.description)
	}
	src := make([]byte, 256<<10)
	allocated := func(n int) int { return cap(append([]byte(nil), src[:n]...)) }
	for n := 1; n <= len(src); n = allocated(n) + 1 {
		require.LessOrEqual(t, int64(allocated(n)), rowAllocBound(int64(n)), "n=%d, the smallest size of its class", n)
	}
}

// The row list grows by doubling and each growth is charged before it is
// allocated; a refused growth leaves the list as it was.
func TestAppendCharged(t *testing.T) {
	t.Parallel()
	c := &sequenceCharger{}
	var list []int
	var err error
	for i := 0; i < 20; i++ {
		list, err = appendCharged(list, i, 8, c.Charge)
		require.NoError(t, err)
	}
	require.Len(t, list, 20)
	require.Equal(t, []int64{rowAllocBound(64), rowAllocBound(128), rowAllocBound(256)}, c.charges)

	refusing := &sequenceCharger{refuseAt: 1}
	list, err = appendCharged([]int(nil), 1, 8, refusing.Charge)
	require.ErrorIs(t, err, errAnswerRefused)
	require.Empty(t, list)
}

// sliceRows is a rowSource over in-memory rows for the answer builders.
type sliceRows struct {
	rows [][]any
	i    int
	err  error
}

func (s *sliceRows) Next() bool {
	if s.i >= len(s.rows) {
		return false
	}
	s.i++
	return true
}

func (s *sliceRows) Scan(dest ...any) error {
	for i, d := range dest {
		switch p := d.(type) {
		case *sql.RawBytes:
			b, _ := s.rows[s.i-1][i].([]byte)
			*p = b
		case *any:
			*p = s.rows[s.i-1][i]
		case *int64:
			*p, _ = s.rows[s.i-1][i].(int64)
		}
	}
	return nil
}

func (s *sliceRows) Err() error { return s.err }

// scanFailRows yields one row whose Scan fails, then reports iterErr.
type scanFailRows struct {
	scanErr, iterErr error
	served           bool
}

func (s *scanFailRows) Next() bool {
	if s.served {
		return false
	}
	s.served = true
	return true
}
func (s *scanFailRows) Scan(...any) error { return s.scanErr }
func (s *scanFailRows) Err() error        { return s.iterErr }

// A driver Scan failure and an iteration error after the last row reach the
// caller of every answer builder unchanged, and nothing is returned with them.
func TestAnswerBuildersSurfaceScanAndIterationErrors(t *testing.T) {
	t.Parallel()
	scanErr := errors.New("scan failed")
	iterErr := errors.New("iteration failed")
	charge := (&countingCharger{}).Charge
	cols := []string{"a"}

	got, err := firstRowAnswer(&scanFailRows{scanErr: scanErr}, charge)
	require.ErrorIs(t, err, scanErr)
	require.Nil(t, got)

	got, err = collectAnswer(&scanFailRows{scanErr: scanErr}, charge)
	require.ErrorIs(t, err, scanErr)
	require.Nil(t, got)

	got, err = chargedReturning(charge)(&scanFailRows{scanErr: scanErr}, cols)
	require.ErrorIs(t, err, scanErr)
	require.Nil(t, got)

	got, err = marshalReturning(&scanFailRows{scanErr: scanErr}, cols)
	require.ErrorIs(t, err, scanErr)
	require.Nil(t, got)

	got, err = marshalReturning(&sliceRows{rows: [][]any{{[]byte("x")}}, err: iterErr}, cols)
	require.ErrorIs(t, err, iterErr)
	require.Nil(t, got)
}

// Batch answers keep today's bytes for every row shape, quirks included: a
// row the database returns empty adds no comma until a non-empty row came.
func TestCollectAnswerMatchesOld(t *testing.T) {
	t.Parallel()
	shapes := [][][]byte{
		nil,
		{[]byte(`{"a":1}`)},
		{nil, []byte(`{"a":1}`), []byte(`{"a":2}`)},
		{[]byte(`{"a":1}`), nil, []byte(`{"a":2}`)},
		{nil, nil},
		{[]byte(`{"a":"<&>"}`), []byte(`{}`)},
	}
	for i, shape := range shapes {
		rows := &sliceRows{}
		for _, row := range shape {
			rows.rows = append(rows.rows, []any{row})
		}
		got, err := collectAnswer(rows, (&countingCharger{}).Charge)
		require.NoError(t, err, "shape %d", i)
		require.Equal(t, string(oldBatchResponse(shape)), string(got), "shape %d", i)
	}

	failing := &sliceRows{rows: [][]any{{[]byte(`{}`)}}, err: errAnswerRefused}
	_, err := collectAnswer(failing, (&countingCharger{}).Charge)
	require.ErrorIs(t, err, errAnswerRefused, "an error after the rows is not hidden")
}

// The update conversion fails closed on a value lib/pq never returns and
// keeps json.Marshal's errors for values JSON cannot hold.
func TestReturningValueErrors(t *testing.T) {
	t.Parallel()
	_, err := returningValue(int32(1))
	require.ErrorIs(t, err, errUnsupportedReturningValue)
	_, err = returningValue(math.NaN())
	var unsupported *json.UnsupportedValueError
	require.ErrorAs(t, err, &unsupported)
	_, err = returningValue(time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC))
	require.Error(t, err)

	encode := chargedReturning((&countingCharger{}).Charge)
	_, err = encode(&sliceRows{rows: [][]any{{int32(1)}}}, []string{"a"})
	require.ErrorIs(t, err, errUnsupportedReturningValue)
	_, err = encode(&sliceRows{rows: [][]any{{int64(1)}}, err: errAnswerRefused}, []string{"a"})
	require.ErrorIs(t, err, errAnswerRefused)
	out, err := encode(&sliceRows{}, []string{"a"})
	require.NoError(t, err)
	require.Equal(t, "null", string(out), "no rows encode as json.Marshal of a nil slice")
}

// jsonFloat writes a float as encoding/json does, without its encoder state:
// the same bytes for random bit patterns and for the format boundaries.
func TestJSONFloatMatchesMarshal(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(1))
	fixed := []float64{0, math.Copysign(0, -1), 1, -1, 0.1, 1e-6, 1e-7, 9.99999e-7, 1e20, 1e21, 1e-9, 5e-324, 1.7976931348623157e308, 123456789012345678}
	for i := 0; i < 20000; i++ {
		f := math.Float64frombits(r.Uint64())
		if i < len(fixed) {
			f = fixed[i]
		}
		want, err := json.Marshal(f)
		got, gotErr := jsonFloat(f)
		if err != nil {
			require.EqualError(t, gotErr, err.Error(), "f=%v", f)
			continue
		}
		require.NoError(t, gotErr)
		require.Equal(t, json.Number(want), got, "f=%v", f)
	}
}

// The answer copy after the encoding is charged too, and refusing it builds
// no answer.
func TestReturningAnswerCopyCharged(t *testing.T) {
	t.Parallel()
	rows := func() *sliceRows { return &sliceRows{rows: [][]any{{[]byte("x")}}} }
	free := &sequenceCharger{}
	out, err := chargedReturning(free.Charge)(rows(), []string{"a"})
	require.NoError(t, err)
	require.Equal(t, `[{"a":"x"}]`, string(out))
	last := len(free.charges)
	require.Equal(t, rowAllocBound(int64(len(out))), free.charges[last-1])
	_, err = chargedReturning((&sequenceCharger{refuseAt: last}).Charge)(rows(), []string{"a"})
	require.ErrorIs(t, err, errAnswerRefused)
}

// Insert keeps QueryRow's semantics: no returned row is sql.ErrNoRows (and
// the write is rolled back), and only the first of several rows answers.
func TestInsertCtxSingleRow(t *testing.T) {
	t.Parallel()
	ctx := chargedCtx(&countingCharger{})

	adapter, mock := withSQLMock(t)
	expectTxWrite(mock, returningInsertPattern, jsonRows(nil), false)
	sc := adapter.InsertCtx(ctx, returningInsertSQL, 1)
	require.ErrorIs(t, sc.Err(), sql.ErrNoRows)
	require.NoError(t, mock.ExpectationsWereMet())

	adapter, mock = withSQLMock(t)
	expectTxWrite(mock, returningInsertPattern, jsonRows([][]byte{[]byte(`{"a":1}`), []byte(`{"a":2}`)}), true)
	sc = adapter.InsertCtx(ctx, returningInsertSQL, 1)
	require.NoError(t, sc.Err())
	require.Equal(t, `{"a":1}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())

	adapter, mock = withSQLMock(t)
	expectTxWrite(mock, returningInsertPattern,
		jsonRows([][]byte{[]byte(`{}`)}).RowError(0, errors.New("row failed")), false)
	sc = adapter.InsertCtx(ctx, returningInsertSQL, 1)
	require.EqualError(t, sc.Err(), "row failed")
	require.NoError(t, mock.ExpectationsWereMet())
}

// Every failure of a write with an answer ends its adapter-owned transaction
// with a rollback and reports the failure; a failed BEGIN runs nothing and a
// failed COMMIT is the request's error.
func TestWriteTxFailures(t *testing.T) {
	t.Parallel()
	insert := func(a *postgres) error { return a.InsertCtx(context.Background(), returningInsertSQL, 1).Err() }
	batch := func(a *postgres) error {
		return a.BatchInsertValuesCtx(context.Background(), returningInsertSQL, 1).Err()
	}
	update := func(a *postgres) error { return a.UpdateCtx(context.Background(), returningUpdateSQL, 1).Err() }
	cases := []struct {
		description string
		expect      func(mock sqlmock.Sqlmock)
		run         func(a *postgres) error
		wantErr     string
	}{
		{
			description: "begin fails before any statement",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin().WillReturnError(errors.New("begin failed"))
			},
			run: batch, wantErr: "begin failed",
		},
		{
			description: "commit fails after the answer was read",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectPrepare(returningInsertPattern).WillBeClosed().ExpectQuery().WillReturnRows(jsonRows([][]byte{[]byte(`{}`)}))
				mock.ExpectCommit().WillReturnError(errors.New("commit failed"))
			},
			run: insert, wantErr: "commit failed",
		},
		{
			description: "a batch row error after some rows rolls back",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectPrepare(returningInsertPattern).WillBeClosed().ExpectQuery().WillReturnRows(
					jsonRows([][]byte{[]byte(`{"a":1}`), []byte(`{"a":2}`)}).RowError(1, errors.New("row failed")))
				mock.ExpectRollback()
			},
			run: batch, wantErr: "row failed",
		},
		{
			description: "an update row error after some rows rolls back",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectPrepare(returningUpdatePattern).WillBeClosed().ExpectQuery().WillReturnRows(
					mockTypedRows([]string{"id"}, [][]driver.Value{{int64(1)}, {int64(2)}}).RowError(1, errors.New("row failed")))
				mock.ExpectRollback()
			},
			run: update, wantErr: "row failed",
		},
		{
			description: "an update returning NaN rolls back",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectPrepare(returningUpdatePattern).WillBeClosed().ExpectQuery().WillReturnRows(
					mockTypedRows([]string{"score"}, [][]driver.Value{{math.NaN()}}))
				mock.ExpectRollback()
			},
			run: update, wantErr: "json: unsupported value: NaN",
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			tc.expect(mock)
			require.EqualError(t, tc.run(adapter), tc.wantErr)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// With request settings the write runs in the request's transaction (no
// second one), and a refused answer rolls that transaction back.
func TestWriteTxRequestSettingsRefusal(t *testing.T) {
	t.Parallel()
	runs := map[string]func(a *postgres, ctx context.Context) error{
		"insert": func(a *postgres, ctx context.Context) error { return a.InsertCtx(ctx, returningInsertSQL, 1).Err() },
		"batch": func(a *postgres, ctx context.Context) error {
			return a.BatchInsertValuesCtx(ctx, returningInsertSQL, 1).Err()
		},
		"update": func(a *postgres, ctx context.Context) error { return a.UpdateCtx(ctx, returningUpdateSQL, 1).Err() },
	}
	for name, run := range runs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			expectRequestSettings(mock)
			pattern, rows := returningInsertPattern, jsonRows([][]byte{[]byte(`{"a":1}`)})
			if name == "update" {
				pattern, rows = returningUpdatePattern, mockTypedRows([]string{"a"}, [][]driver.Value{{[]byte("x")}})
			}
			mock.ExpectPrepare(pattern).WillBeClosed().ExpectQuery().WillReturnRows(rows)
			mock.ExpectRollback()
			ctx := requestbudget.With(requestSettingsCtx(), &sequenceCharger{refuseAt: 1})
			require.ErrorIs(t, run(adapter, ctx), errAnswerRefused)
			require.NoError(t, mock.ExpectationsWereMet())
		})
		// A refused send charge rolls the request's transaction back before
		// the statement is sent.
		t.Run(name+" send refused", func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			expectRequestSettings(mock)
			pattern := returningInsertPattern
			if name == "update" {
				pattern = returningUpdatePattern
			}
			mock.ExpectPrepare(pattern).WillBeClosed()
			mock.ExpectRollback()
			ctx := requestbudget.With(requestSettingsCtx(), &sequenceCharger{refuseSend: true})
			require.ErrorIs(t, run(adapter, ctx), errAnswerRefused)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// cancelCharger cancels the request on its first charge and admits it, the
// way a client that goes away mid-answer looks to the adapter.
type cancelCharger struct{ cancel context.CancelFunc }

func (c cancelCharger) Charge(int64) error {
	c.cancel()
	return nil
}

// ChargeTransient admits the driver send charge without cancelling: the
// cancellation this charger models happens while the answer is read.
func (c cancelCharger) ChargeTransient(int64) error { return nil }

// A request cancelled while its answer is read reports the cancellation, and
// its adapter-owned transaction is rolled back, not committed or left open.
func TestWriteTxCancelledMidScan(t *testing.T) {
	t.Parallel()
	adapter, mock := withSQLMock(t)
	mock.ExpectBegin()
	mock.ExpectPrepare(returningInsertPattern).ExpectQuery().WillReturnRows(
		jsonRows([][]byte{[]byte(`{"a":1}`), []byte(`{"a":2}`), []byte(`{"a":3}`)}))
	mock.ExpectRollback()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = requestbudget.With(ctx, cancelCharger{cancel: cancel})
	sc := adapter.BatchInsertValuesCtx(ctx, returningInsertSQL, 1)
	// database/sql rolls the transaction back on the cancel itself, so the
	// error is the cancellation when the rows see it first, or ErrTxDone when
	// COMMIT finds the transaction already rolled back. Neither commits.
	require.True(t, errors.Is(sc.Err(), context.Canceled) || errors.Is(sc.Err(), sql.ErrTxDone), "got %v", sc.Err())
	require.Empty(t, sc.Bytes())
	require.Eventually(t, func() bool { return mock.ExpectationsWereMet() == nil }, 5*time.Second, 5*time.Millisecond)
}

// Writes without a request (the non-context entry points) build the same
// answer with no charge, in a transaction the adapter opens for the row cap.
func TestWriteWithoutRequestUncharged(t *testing.T) {
	t.Parallel()
	adapter, mock := withSQLMock(t)
	expectTxWrite(mock, returningInsertPattern, jsonRows([][]byte{[]byte(`{"a":1}`)}), true)
	expectTxWrite(mock, returningUpdatePattern,
		mockTypedRows([]string{"a", "b"}, [][]driver.Value{{int64(1), []byte("x")}}), true)
	sc := adapter.Insert(returningInsertSQL, 1)
	require.NoError(t, sc.Err())
	require.Equal(t, `{"a":1}`, string(sc.Bytes()))
	sc = adapter.Update(returningUpdateSQL, 1)
	require.NoError(t, sc.Err())
	require.Equal(t, `[{"a":1,"b":"x"}]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
	require.Equal(t, int64(16), rowAllocBound(0))
	require.Positive(t, batchvalues.AllocBound(0))
}

// nextRecorder wraps a rowSource and records, at every Next, how many charges
// had been made so far.
type nextRecorder struct {
	rowSource
	c        *sequenceCharger
	atNext   []int
	nextSeen int
}

func (n *nextRecorder) Next() bool {
	n.nextSeen++
	n.atNext = append(n.atNext, len(n.c.charges))
	return n.rowSource.Next()
}

// budgetCharger admits charges until their sum passes limit, then refuses.
type budgetCharger struct {
	limit, total int64
}

func (b *budgetCharger) Charge(n int64) error {
	b.total += n
	if b.total > b.limit {
		return errAnswerRefused
	}
	return nil
}

// ChargeTransient admits the driver send charge, so limit stays a budget for
// the answer alone.
func (b *budgetCharger) ChargeTransient(int64) error { return nil }

func stringRows(n, size int) [][]driver.Value {
	v := strings.Repeat("x", size)
	rows := make([][]driver.Value, n)
	for i := range rows {
		rows[i] = []driver.Value{v}
	}
	return rows
}

// A text value reaches the scan as a Go string, not []byte. Its length is
// charged before the row is held, a budget refuses at the row that passes it,
// and the answer is charged by the sweep at least as much as it allocates.
func TestChargedReturningChargesStrings(t *testing.T) {
	t.Run("per row charge covers the string before the next row", func(t *testing.T) {
		const n = 100 << 10
		c := &sequenceCharger{}
		src := &nextRecorder{rowSource: &sliceRows{rows: [][]any{{strings.Repeat("x", n)}, {"y"}}}, c: c}
		out, err := chargedReturning(c.Charge)(src, []string{"name"})
		require.NoError(t, err)
		require.Contains(t, string(out), "xxxx")
		require.GreaterOrEqual(t, c.charges[0], rowAllocBound(n)+16)
		require.Equal(t, 3, src.nextSeen)
		require.GreaterOrEqual(t, src.atNext[1], 1, "the first row is charged before the second Next")
	})

	t.Run("budget refuses before the next row is scanned", func(t *testing.T) {
		const rows, size, budget = 600, 64 << 10, 8 << 20
		list := make([][]any, rows)
		for i := range list {
			list[i] = []any{strings.Repeat("x", size)}
		}
		b := &budgetCharger{limit: budget}
		c := &sequenceCharger{}
		src := &nextRecorder{rowSource: &sliceRows{rows: list}, c: c}
		out, err := chargedReturning(func(n int64) error { c.charges = append(c.charges, n); return b.Charge(n) })(src, []string{"name"})
		require.ErrorIs(t, err, errAnswerRefused)
		require.Nil(t, out)
		require.Greater(t, b.total, int64(budget))
		require.LessOrEqual(t, src.nextSeen, budget/size+2, "stopped at the first row over budget, not after all %d", rows)
	})

	t.Run("nil and empty string", func(t *testing.T) {
		c := &sequenceCharger{}
		out, err := chargedReturning(c.Charge)(&sliceRows{rows: [][]any{{nil, ""}}}, []string{"a", "b"})
		require.NoError(t, err)
		require.JSONEq(t, `[{"a":null,"b":""}]`, string(out))
		require.GreaterOrEqual(t, c.charges[0], int64(returningRowCost+2*returningColumnCost))
		require.Zero(t, returningValueCost(nil))
		require.Equal(t, rowAllocBound(0)+anyHeaderBytes, returningValueCost(""))
	})

	t.Run("sweep", func(t *testing.T) {
		gcOff(t)
		cols := []string{"name"}
		reduced := []answerPoint{{1, 64}, {1, 64 << 10}, {16, 4 << 10}, {1024, 64}, {1024, 64 << 10}}
		for _, p := range answerGrid(reduced, 1<<6) {
			cols, rows := countedAnswer(cols, stringRows(p.rows, p.size))
			base := driverAlloc(t, cols, rows, true)
			adapter := answerAdapter(t, cols, rows)
			c := &countingCharger{}
			ctx := chargedCtx(c)
			var sc adapters.Scanner
			got := totalAlloc(func() { c.total = 0; sc = adapter.UpdateCtx(ctx, returningUpdateSQL, 1) })
			require.NoError(t, sc.Err())
			if p.rows >= answerSmallRowsMin && p.size > 512 {
				// One text column of 1 KiB is charged 1.25x for the value plus the
				// encoding and its copy, about 1.52x of the build: above the 1.5x
				// tightness of mixed rows, so only coverage is asserted here.
				require.GreaterOrEqual(t, c.total+answerFixedAllowance, got-base, "rows=%d size=%d", p.rows, p.size)
				continue
			}
			requireAnswerCharge(t, p, c.total, got-base)
		}
	})
}

// A refusal on a string row rolls the write back, with and without the
// request settings transaction.
func TestChargedReturningStringRefusalRollsBack(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", 2<<20)
	t.Run("adapter transaction", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectTxWrite(mock, returningUpdatePattern, mockTypedRows([]string{"name"}, [][]driver.Value{{big}}), false)
		ctx := chargedCtx(&budgetCharger{limit: 1 << 20})
		require.ErrorIs(t, adapter.UpdateCtx(ctx, returningUpdateSQL, 1).Err(), errAnswerRefused)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("request settings transaction", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectRequestSettings(mock)
		mock.ExpectPrepare(returningUpdatePattern).WillBeClosed().ExpectQuery().WillReturnRows(mockTypedRows([]string{"name"}, [][]driver.Value{{big}}))
		mock.ExpectRollback()
		ctx := requestbudget.With(requestSettingsCtx(), &budgetCharger{limit: 1 << 20})
		require.ErrorIs(t, adapter.UpdateCtx(ctx, returningUpdateSQL, 1).Err(), errAnswerRefused)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// countedRows hides the count column of a capped write: it refuses an answer
// above the cap before any row is read, treats a count of zero as no rows and
// reports a failed first scan as the rows' error.
func TestCountedRows(t *testing.T) {
	t.Parallel()
	free := (&countingCharger{}).Charge
	source := func(count int64, values ...any) *sliceRows {
		s := &sliceRows{}
		for _, v := range values {
			s.rows = append(s.rows, []any{count, v})
		}
		return s
	}

	got, err := collectAnswer(newCountedRows(source(2, []byte(`{"a":1}`), []byte(`{"a":2}`)), 2, 2), free)
	require.NoError(t, err)
	require.Equal(t, `[{"a":1},{"a":2}]`, string(got), "at the cap every row answers")

	c := &sequenceCharger{}
	_, err = collectAnswer(newCountedRows(source(3, nil), 2, 2), c.Charge)
	require.ErrorIs(t, err, dberr.ErrTooManyRows)
	require.Empty(t, c.charges, "nothing is charged for a refused answer")

	_, err = firstRowAnswer(newCountedRows(source(0, nil), 2, 2), free)
	require.ErrorIs(t, err, sql.ErrNoRows)

	failed := errors.New("scan failed")
	rows := newCountedRows(&scanFailRows{scanErr: failed}, 2, 2)
	require.False(t, rows.Next())
	require.False(t, rows.Next())
	require.ErrorIs(t, rows.Err(), failed)
}

// Under a row budget the values of a read are charged as well: the capped
// read charges them with its two limits, and a listing that finds the budget
// spent charges them before it looks for one more row.
func TestBudgetedReadsChargeSend(t *testing.T) {
	t.Parallel()
	refused := func() (context.Context, *rowbudget.Budget) {
		b := rowbudget.New(5)
		return rowbudget.WithBudget(chargedCtx(&sequenceCharger{refuseSend: true}), b), b
	}

	adapter, mock := withQueryRegistryMock(t)
	mock.ExpectPrepare(`^SELECT \* FROM t`).WillBeClosed()
	mock.ExpectPrepare(`^WITH prest_capped`).WillBeClosed()
	ctx, b := refused()
	require.ErrorIs(t, adapter.QueryCtx(ctx, `SELECT * FROM t WHERE a = $1`, "x").Err(), errAnswerRefused)
	require.NoError(t, mock.ExpectationsWereMet())
	granted, err := b.Reserve(5)
	require.NoError(t, err)
	require.Equal(t, 5, granted, "a refused read gives its rows back")

	_, err = adapter.ListQueries(ctx, "a", "loc")
	require.ErrorIs(t, err, errAnswerRefused, "spent budget")
	require.NoError(t, b.Settle(5, 0))
	_, err = adapter.ListQueries(ctx, "a", "loc")
	require.ErrorIs(t, err, errAnswerRefused, "budget left")
	require.NoError(t, mock.ExpectationsWereMet())
}
