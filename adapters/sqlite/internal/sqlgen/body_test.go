package sqlgen

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/requestbudget"
)

func jsonObject(key string) string {
	k, err := json.Marshal(key)
	if err != nil {
		panic(err)
	}
	return "{" + string(k) + ":1}"
}

func TestSetAndInsertRequests(t *testing.T) {
	t.Parallel()
	b := testBuilder()
	const body = `{"b":"z","a":1,"list":[1,"x"],"obj":{"n":9007199254740993},"t":true,"nil":null}`
	want := []any{int64(1), "z", `[1,"x"]`, nil, `{"n":9007199254740993}`, true}

	set, values, err := b.SetByRequest(bodyRequest(body), 4)
	require.NoError(t, err)
	require.Equal(t, `"a"=?, "b"=?, "list"=?, "nil"=?, "obj"=?, "t"=?`, set)
	require.Equal(t, want, values)

	names, placeholders, values, err := b.ParseInsertRequest(bodyRequest(body))
	require.NoError(t, err)
	require.Equal(t, `"a", "b", "list", "nil", "obj", "t"`, names)
	require.Equal(t, "(?,?,?,?,?,?)", placeholders)
	require.Equal(t, want, values)
}

func TestBodyNumbers(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for _, tc := range []struct {
		number string
		want   any
	}{
		{"1", int64(1)},
		{"9007199254740993", int64(9007199254740993)},
		{"-9223372036854775808", int64(-9223372036854775808)},
		{"1.50", 1.5},
		{"0.00001", 0.00001},
		{"1e3", 1000.0},
		{"123456789012345e2", 12345678901234500.0},
		{"123456.789012345", 123456.789012345},
		{"0", int64(0)},
		{"0.0", 0.0},
		{"18446744073709551615", "18446744073709551615"},
		{"1.234567890123456", "1.234567890123456"},
		{"1e999", "1e999"},
		{"1e-999", "1e-999"},
	} {
		t.Run(tc.number, func(t *testing.T) {
			t.Parallel()
			_, _, values, err := b.ParseInsertRequest(bodyRequest(`{"n":` + tc.number + `}`))
			require.NoError(t, err)
			require.Equal(t, []any{tc.want}, values)
		})
	}
}

func TestBodyRefusals(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	parsers := map[string]func(record string) error{
		"set": func(record string) error {
			_, _, err := b.SetByRequest(bodyRequest(record), 1)
			return err
		},
		"insert": func(record string) error {
			_, _, _, err := b.ParseInsertRequest(bodyRequest(record))
			return err
		},
		"batch": func(record string) error {
			if record == "{}" {
				record = ""
			}
			_, _, _, err := b.ParseBatchInsertRequest(bodyRequest("[" + record + "]"))
			return err
		},
	}
	for name, parse := range parsers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.ErrorIs(t, parse(`{}`), errBodyEmpty)
			require.ErrorIs(t, parse(`{"bad name":1}`), errInvalidIdentifier)
			// SQLite takes no qualified name in SET or in an insert column list.
			require.ErrorIs(t, parse(`{"items.id":1}`), errInvalidIdentifier)
			// SQLite folds column case: INSERT would keep one value and UPDATE the
			// other, without an error.
			err := parse(`{"name":"first","b":1,"NAME":"second"}`)
			require.ErrorIs(t, err, errRepeatedColumn)
			require.ErrorContains(t, err, `"NAME" and "name"`)
			require.Error(t, parse(`{"a":`))
		})
	}
}

// The controllers count records in this text, and executors drop the markers.
func TestParseBatchInsertRequest(t *testing.T) {
	t.Parallel()
	b := testBuilder()
	absent := batchvalues.DefaultValue{}

	for _, tc := range []struct {
		name, body, names, placeholders string
		values                          []any
	}{
		{"uniform", `[{"b":"z","a":1},{"a":2,"b":"y"}]`, `"a","b"`, "(?,?),(?,?)", []any{int64(1), "z", int64(2), "y"}},
		{"union of keys", `[{"a":1},{"b":2}]`, `"a","b"`, "(?,DEFAULT),(DEFAULT,?)", []any{int64(1), absent, absent, int64(2)}},
		{"record without keys", `[{},{"a":[1]}]`, `"a"`, "(DEFAULT),(?)", []any{absent, "[1]"}},
		{"records may spell a key differently", `[{"a":1},{"A":2}]`, `"A","a"`, "(DEFAULT,?),(?,DEFAULT)", []any{absent, int64(1), int64(2), absent}},
		{"no keys at all", `[{},{}]`, "", "(),()", []any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			names, placeholders, values, err := b.ParseBatchInsertRequest(bodyRequest(tc.body))
			require.NoError(t, err)
			require.Equal(t, tc.names, names)
			require.Equal(t, tc.placeholders, placeholders)
			require.Equal(t, tc.values, values)
		})
	}
}

func TestBatchRefusesRepeatedColumnInLaterRecord(t *testing.T) {
	t.Parallel()
	_, _, values, err := testBuilder().ParseBatchInsertRequest(bodyRequest(`[{"a":1},{"A":1,"b":1},{"b":1,"a":2,"A":3}]`))
	require.ErrorIs(t, err, errRepeatedColumn)
	require.Nil(t, values)
}

func TestBatchLimits(t *testing.T) {
	t.Parallel()
	b := New(&config.Prest{HTTPMaxBatchRecords: 3})

	records := func(n, keys int) string {
		parts := make([]string, n)
		for r := range parts {
			fields := make([]string, keys)
			for k := range fields {
				fields[k] = fmt.Sprintf(`"c%d_%d":1`, r, k)
			}
			parts[r] = "{" + strings.Join(fields, ",") + "}"
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	requireLimit := func(kind, body string) {
		t.Helper()
		_, _, values, err := b.ParseBatchInsertRequest(bodyRequest(body))
		var limit *batchvalues.LimitError
		require.ErrorAs(t, err, &limit)
		require.Equal(t, kind, limit.Kind)
		require.Nil(t, values)
	}
	_, _, values, err := b.ParseBatchInsertRequest(bodyRequest(records(3, 1)))
	require.NoError(t, err)
	require.Len(t, values, 9)
	requireLimit(batchvalues.KindRecords, records(4, 1))
	// 3 records x 153 columns in the union is over the cell cap.
	requireLimit(batchvalues.KindCells, records(3, 51))

	// Without a config the default cap applies.
	_, _, _, err = New(nil).ParseBatchInsertRequest(bodyRequest(records(4, 1)))
	require.NoError(t, err)
}

type refusingCharger struct{ after int64 }

var errOverBudget = errors.New("over budget")

func (c *refusingCharger) Charge(n int64) error {
	if c.after -= n; c.after < 0 {
		return errOverBudget
	}
	return nil
}

// A refused memory charge at any point of the decode or the encode surfaces.
func TestBodyChargesTheRequestBudget(t *testing.T) {
	t.Parallel()
	b := testBuilder()
	record := `{"a":[` + strings.Repeat(`"xxxxxxxx",`, 200) + `1]}`

	parsers := map[string]func(after int64) error{
		"set": func(after int64) error {
			r := bodyRequest(record)
			_, _, err := b.SetByRequest(r.WithContext(requestbudget.With(r.Context(), &refusingCharger{after})), 1)
			return err
		},
		"insert": func(after int64) error {
			r := bodyRequest(record)
			_, _, _, err := b.ParseInsertRequest(r.WithContext(requestbudget.With(r.Context(), &refusingCharger{after})))
			return err
		},
		"batch": func(after int64) error {
			r := bodyRequest("[" + record + "]")
			_, _, _, err := b.ParseBatchInsertRequest(r.WithContext(requestbudget.With(r.Context(), &refusingCharger{after})))
			return err
		},
	}
	for name, parse := range parsers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			refused := 0
			for after := int64(0); ; after += 512 {
				err := parse(after)
				if err == nil {
					break
				}
				require.ErrorIs(t, err, errOverBudget)
				refused++
			}
			require.Greater(t, refused, 2)
		})
	}
}
