package batchvalues

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBoundValues(t *testing.T) {
	t.Parallel()

	require.Nil(t, BoundValues(nil))
	require.False(t, HasDefaults(nil))

	plain := []interface{}{1, "a"}
	require.Equal(t, plain, BoundValues(plain))
	require.False(t, HasDefaults(plain))

	mixed := []interface{}{1, DefaultValue{}, DefaultValue{}, 2}
	require.True(t, HasDefaults(mixed))
	require.Equal(t, []interface{}{1, 2}, BoundValues(mixed))

	all := []interface{}{DefaultValue{}, DefaultValue{}}
	require.Empty(t, BoundValues(all))
}

func numberDecoder(body string) *json.Decoder {
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	return dec
}

func decodeRecords(dec *json.Decoder, max int) ([]map[string]interface{}, error) {
	return DecodeArray(dec, max, DecodeOptions{})
}

func requireLimit(t *testing.T, err error, kind string, max int) {
	t.Helper()
	var limitErr *LimitError
	require.True(t, errors.As(err, &limitErr), "want *LimitError, got %v", err)
	require.Equal(t, kind, limitErr.Kind)
	require.Equal(t, max, limitErr.Max)
}

// DecodeArray keeps the accepted batch decode semantics (null and [] decode to
// an empty set, trailing bytes are ignored, numbers stay json.Number) and
// refuses a record past the cap before decoding it.
func TestDecodeArray(t *testing.T) {
	t.Parallel()

	t.Run("null decodes to an empty non-nil set", func(t *testing.T) {
		t.Parallel()
		got, err := decodeRecords(numberDecoder(`null`), 3)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Empty(t, got)
	})

	t.Run("empty array decodes to an empty set", func(t *testing.T) {
		t.Parallel()
		got, err := decodeRecords(numberDecoder(` [ ] `), 3)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("records up to the cap decode with json.Number", func(t *testing.T) {
		t.Parallel()
		got, err := decodeRecords(numberDecoder(`[{"a":9007199254740993},{"b":"x"},{}]`), 3)
		require.NoError(t, err)
		require.Equal(t, []map[string]interface{}{
			{"a": json.Number("9007199254740993")},
			{"b": "x"},
			{},
		}, got)
	})

	t.Run("one record over the cap is refused", func(t *testing.T) {
		t.Parallel()
		_, err := decodeRecords(numberDecoder(`[{},{},{},{}]`), 3)
		requireLimit(t, err, KindRecords, 3)
		require.EqualError(t, err, "batch exceeds the limit of 3 records")
	})

	t.Run("the element past the cap is never decoded", func(t *testing.T) {
		t.Parallel()
		_, err := decodeRecords(numberDecoder(`[{},{},{},{"a":`), 3)
		requireLimit(t, err, KindRecords, 3)
	})

	t.Run("trailing bytes after the array are not read", func(t *testing.T) {
		t.Parallel()
		got, err := decodeRecords(numberDecoder(`[{"a":1}] garbage {`), 3)
		require.NoError(t, err)
		require.Len(t, got, 1)
	})

	t.Run("non-array bodies are errors", func(t *testing.T) {
		t.Parallel()
		for _, body := range []string{`{"a":1}`, `"x"`, `1`, `true`, ``, `]`} {
			_, err := decodeRecords(numberDecoder(body), 3)
			require.Error(t, err, body)
			var limitErr *LimitError
			require.False(t, errors.As(err, &limitErr), body)
		}
	})

	t.Run("malformed arrays are errors", func(t *testing.T) {
		t.Parallel()
		for _, body := range []string{`[`, `[{}`, `[{},]`, `[{} {}]`, `[{}}`, `[{"a":}]`} {
			_, err := decodeRecords(numberDecoder(body), 3)
			require.Error(t, err, body)
		}
	})

	t.Run("element type errors are errors", func(t *testing.T) {
		t.Parallel()
		_, err := decodeRecords(numberDecoder(`[{"a":1},2]`), 3)
		require.ErrorIs(t, err, ErrNotObject)
	})

	t.Run("a cap of zero or less refuses every body", func(t *testing.T) {
		t.Parallel()
		for _, max := range []int{0, -1} {
			_, err := decodeRecords(numberDecoder(`[]`), max)
			requireLimit(t, err, KindRecords, max)
		}
	})
}

// CheckCells refuses records x columns above maxRecords x CellsPerRecord, and
// the multiply saturates instead of wrapping around.
func TestCheckCells(t *testing.T) {
	t.Parallel()

	require.NoError(t, CheckCells(0, 0, 3))
	require.NoError(t, CheckCells(3, 100, 3))
	require.NoError(t, CheckCells(1, 300, 3))
	require.NoError(t, CheckCells(300, 1, 3))

	err := CheckCells(1, 301, 3)
	requireLimit(t, err, KindCells, 300)
	require.EqualError(t, err, "batch exceeds the limit of 300 cells (records x columns)")

	requireLimit(t, CheckCells(4, 76, 3), KindCells, 300)

	requireLimit(t, CheckCells(math.MaxInt, math.MaxInt, 3), KindCells, 300)
	requireLimit(t, CheckCells(math.MaxInt/2+1, 2, 3), KindCells, 300)
	require.NoError(t, CheckCells(math.MaxInt, 1, math.MaxInt))
	require.NoError(t, CheckCells(math.MaxInt, math.MaxInt, math.MaxInt))

	requireLimit(t, CheckCells(1, 1, 0), KindCells, 0)
	require.NoError(t, CheckCells(0, 5, 0))
	require.NoError(t, CheckCells(-1, 5, 3))
}

// FuzzDecodeArray checks DecodeArray against a full json.Decoder.Decode with
// UseNumber: equal at or under the cap, *LimitError above it, and an error
// whenever the full decode errors.
func FuzzDecodeArray(f *testing.F) {
	seeds := []string{
		`null`, `[]`, `[1]`, `[1,2,3]`, `[1,2,3,4]`, `[{"a":1},{"b":[1,2]}]`,
		`[1,2,3,4,5,6,7,8,9]`, `{}`, `"x"`, ``, `[`, `[1,]`, `[1 2]`, `[1}`,
		`[1] trailing`, `[9007199254740993]`, `[null,true,false,"s"]`, ` [ {} ] `,
		`[{},{},{},{}]`, `[{"a":1},null,{"a":{"b":[1]}}]`, `[{"a":1,"a":2}]`, `[{"a"}]`, `[{},2]`,
	}
	for _, s := range seeds {
		f.Add([]byte(s), uint8(3))
	}
	f.Fuzz(func(t *testing.T, data []byte, rawMax uint8) {
		max := int(rawMax%10) + 1

		var want []map[string]interface{}
		full := json.NewDecoder(bytes.NewReader(data))
		full.UseNumber()
		fullErr := full.Decode(&want)
		for i, record := range want {
			if record == nil {
				want[i] = map[string]interface{}{}
			}
		}

		got, err := DecodeArray(NewChargedDecoder(bytes.NewReader(data), nil), max, DecodeOptions{})

		if fullErr != nil {
			if err == nil {
				t.Fatalf("full decode failed (%v) but DecodeArray returned %v", fullErr, got)
			}
			return
		}
		if len(want) > max {
			var limitErr *LimitError
			if !errors.As(err, &limitErr) || limitErr.Kind != KindRecords || limitErr.Max != max {
				t.Fatalf("%d records over cap %d: want *LimitError, got %v", len(want), max, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("full decode ok with %d records, DecodeArray failed: %v", len(want), err)
		}
		if got == nil {
			t.Fatalf("DecodeArray returned a nil slice without error")
		}
		if len(want) == 0 && len(got) == 0 {
			return
		}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("mismatch: full %#v, DecodeArray %#v", want, got)
		}
	})
}
