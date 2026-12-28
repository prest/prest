package mysql

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/prest/prest/v2/batchvalues"
	"github.com/stretchr/testify/require"
)

// Columns missing from the first record must not be dropped; absent slots
// render DEFAULT and carry a DefaultValue marker to keep values aligned.
func TestParseBatchInsertUnionOfKeys(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)
	names, ph, vals, err := a.ParseBatchInsertRequest(bodyReq("/t", `[{"a":1},{"b":2}]`))
	require.NoError(t, err)
	require.Equal(t, "`a`,`b`", names)
	require.Equal(t, "(?,DEFAULT),(DEFAULT,?)", ph)
	require.Equal(t, []interface{}{json.Number("1"), batchvalues.DefaultValue{}, batchvalues.DefaultValue{}, json.Number("2")}, vals)
}

// Uniform records keep the plain placeholder shape with no markers.
func TestParseBatchInsertUniformRecords(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)
	names, ph, vals, err := a.ParseBatchInsertRequest(bodyReq("/t", `[{"b":"z","a":1},{"a":2,"b":"y"}]`))
	require.NoError(t, err)
	require.Equal(t, "`a`,`b`", names)
	require.Equal(t, "(?,?),(?,?)", ph)
	require.Equal(t, []interface{}{json.Number("1"), "z", json.Number("2"), "y"}, vals)
	require.False(t, batchvalues.HasDefaults(vals))
}

// Every record's keys are validated, not only the first record's.
func TestParseBatchInsertInvalidKeyInLaterRecord(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)
	_, _, _, err := a.ParseBatchInsertRequest(bodyReq("/t", `[{"a":1},{"bad name":2}]`))
	require.ErrorIs(t, err, errInvalidIdentifier)
}

func recordsBody(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"a":%d}`, i)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// sparseBody returns records with disjoint keys: each record is small, but the
// union of columns times the record count is what the builder allocates.
func sparseBody(records, keysPerRecord int) string {
	parts := make([]string, records)
	for r := range parts {
		keys := make([]string, keysPerRecord)
		for k := range keys {
			keys[k] = fmt.Sprintf(`"c%d_%d":1`, r, k)
		}
		parts[r] = "{" + strings.Join(keys, ",") + "}"
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func requireBatchLimit(t *testing.T, err error, kind string) {
	t.Helper()
	var limitErr *batchvalues.LimitError
	require.True(t, errors.As(err, &limitErr), "want *batchvalues.LimitError, got %v", err)
	require.Equal(t, kind, limitErr.Kind)
}

// The record cap is enforced while decoding and the cell cap before the values
// slice is allocated; a nil config falls back to the default cap.
func TestBatchRecordCap(t *testing.T) {
	t.Parallel()
	cfg := testCfg()
	cfg.HTTPMaxBatchRecords = 3
	a := New(cfg).(*Adapter)

	// Exactly the cap: three records parse as before.
	_, ph, vals, err := a.ParseBatchInsertRequest(bodyReq("/t", recordsBody(3)))
	require.NoError(t, err)
	require.Equal(t, "(?),(?),(?)", ph)
	require.Len(t, vals, 3)

	// One record over the cap is refused with the typed limit error.
	_, _, vals, err = a.ParseBatchInsertRequest(bodyReq("/t", recordsBody(4)))
	requireBatchLimit(t, err, batchvalues.KindRecords)
	require.Nil(t, vals)

	// A malformed 4th element still yields the limit error: it was never decoded.
	_, _, _, err = a.ParseBatchInsertRequest(bodyReq("/t", `[{"a":1},{"a":2},{"a":3},{"a":`))
	requireBatchLimit(t, err, batchvalues.KindRecords)

	// Three sparse records of 51 keys each: 3 x 153 union columns = 459 cells > 300.
	names, _, vals, err := a.ParseBatchInsertRequest(bodyReq("/t", sparseBody(3, 51)))
	requireBatchLimit(t, err, batchvalues.KindCells)
	require.Nil(t, vals)
	require.Empty(t, names)

	// An adapter without config uses the default cap of 10000 records.
	bare := &Adapter{}
	_, _, vals, err = bare.ParseBatchInsertRequest(bodyReq("/t", recordsBody(4)))
	require.NoError(t, err)
	require.Len(t, vals, 4)
}

// Integers above 2^53 must keep every digit through decode and bind.
func TestBodyDecodingKeepsLargeIntegers(t *testing.T) {
	t.Parallel()
	a := New(testCfg()).(*Adapter)

	_, _, vals, err := a.ParseInsertRequest(bodyReq("/t", `{"n":9007199254740993}`))
	require.NoError(t, err)
	require.Equal(t, []interface{}{json.Number("9007199254740993")}, vals)

	_, _, vals, err = a.ParseInsertRequest(bodyReq("/t", `{"o":{"n":9007199254740993}}`))
	require.NoError(t, err)
	require.Equal(t, []interface{}{`{"n":9007199254740993}`}, vals)

	_, vals, err = a.SetByRequest(bodyReq("/t", `{"n":18446744073709551615}`), 1)
	require.NoError(t, err)
	require.Equal(t, []interface{}{json.Number("18446744073709551615")}, vals)

	_, _, vals, err = a.ParseBatchInsertRequest(bodyReq("/t", `[{"n":9007199254740993}]`))
	require.NoError(t, err)
	require.Equal(t, []interface{}{json.Number("9007199254740993")}, vals)
}
