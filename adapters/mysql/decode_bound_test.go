package mysql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
)

const (
	decodeBoundKeys      = batchvalues.MaxColumns
	decodeBoundAllocX    = 100
	decodeBoundLinearX   = 2.5
	decodeBoundRefuseMax = 2 << 20
)

type countingCharger struct{ total int64 }

func (c *countingCharger) Charge(n int64) error {
	c.total += n
	return nil
}

// boundShapes returns body builders of about size bytes: 4096 keys whose
// values are arrays of 1, arrays of {}, arrays of short strings, and one key
// holding one big string. These are the densest values per body byte.
func boundShapes() map[string]func(size int) []byte {
	arrays := func(elem string) func(size int) []byte {
		return func(size int) []byte {
			perKey := size/decodeBoundKeys/(len(elem)+1) + 1
			list := "[" + strings.TrimSuffix(strings.Repeat(elem+",", perKey), ",") + "]"
			var b bytes.Buffer
			b.WriteByte('{')
			for i := 0; i < decodeBoundKeys; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `"k%d":%s`, i, list)
			}
			b.WriteByte('}')
			return b.Bytes()
		}
	}
	return map[string]func(size int) []byte{
		"arrays of 1":               arrays(`1`),
		"arrays of {}":              arrays(`{}`),
		"arrays of strings":         arrays(`"a"`),
		"arrays of one-key objects": arrays(`{"":0}`),
		"arrays of nested arrays":   arrays(`[[1]]`),
		"one big string": func(size int) []byte {
			return []byte(`{"k":"` + strings.Repeat("x", size) + `"}`)
		},
	}
}

func chargedRequest(method string, body []byte, c requestbudget.Charger) *http.Request {
	r, _ := http.NewRequest(method, "/t", bytes.NewReader(body))
	return r.WithContext(requestbudget.With(context.Background(), c))
}

type allocation struct {
	total uint64
	live  int64
}

// measure runs fn and reports its total allocation and the heap it leaves
// live while its result stays reachable. Not parallel: MemStats is
// process-wide.
func measure(fn func() interface{}) allocation {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	result := fn()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(result)
	return allocation{
		total: after.TotalAlloc - before.TotalAlloc,
		live:  int64(after.HeapAlloc) - int64(before.HeapAlloc),
	}
}

var errReencodeRefused = errors.New("re-encode refused")

// recordingCharger records every charge and refuses any single charge of at
// least refuseAt bytes (0 never refuses). Like the request's body budget it
// keeps the decoder's transient window as a high-water mark apart from the
// cumulative charges, so a decoder mark is never mistaken for a re-encode
// charge and never refused here.
type recordingCharger struct {
	charges  []int64
	marks    []int64
	refuseAt int64
}

func (c *recordingCharger) ChargeTransient(n int64) error {
	c.marks = append(c.marks, n)
	return nil
}

func (c *recordingCharger) Charge(n int64) error {
	c.charges = append(c.charges, n)
	if c.refuseAt > 0 && n >= c.refuseAt {
		return errReencodeRefused
	}
	return nil
}

func (c *recordingCharger) atLeast(n int64) int {
	count := 0
	for _, got := range c.charges {
		if got >= n {
			count++
		}
	}
	return count
}

// Re-encoding a decoded JSON object is charged to the request before its
// bytes exist. A `<` re-encodes as <, six bytes, so a value of L of them
// must be charged at least AllocBound(6L) = 6L + 6L/8 + 8192 (computed here so
// the test compiles without the encoder). A charger that refuses that charge
// stops insert, update and batch with its own error before any SQL runs.
func TestReencodeCharged(t *testing.T) {
	t.Parallel()
	const size = 64 << 10
	record := `{"meta":{"k":"` + strings.Repeat("<", size) + `"}}`
	encoded := int64(6 * size)
	want := encoded + encoded/8 + 8192
	cases := []struct {
		name    string
		values  int
		perform func(a *Adapter, c requestbudget.Charger) error
	}{
		{"insert", 1, func(a *Adapter, c requestbudget.Charger) error {
			_, _, _, err := a.ParseInsertRequest(chargedRequest(http.MethodPost, []byte(record), c))
			return err
		}},
		{"update", 1, func(a *Adapter, c requestbudget.Charger) error {
			_, _, err := a.SetByRequest(chargedRequest(http.MethodPatch, []byte(record), c), 1)
			return err
		}},
		{"batch of 2", 2, func(a *Adapter, c requestbudget.Charger) error {
			body := "[" + record + "," + record + "]"
			_, _, _, err := a.ParseBatchInsertRequest(chargedRequest(http.MethodPost, []byte(body), c))
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, mock := withMock(t)

			recorder := &recordingCharger{}
			require.NoError(t, tc.perform(a, recorder))
			require.Equal(t, tc.values, recorder.atLeast(want),
				"each re-encoded value must be charged at least %d; charges %v", want, recorder.charges)
			// The decoder's buffer is metered too, as a transient mark.
			require.NotEmpty(t, recorder.marks, "the decoder window must be charged as a transient mark")

			refuser := &recordingCharger{refuseAt: want}
			err := tc.perform(a, refuser)
			require.ErrorIs(t, err, errReencodeRefused)
			require.NoError(t, mock.ExpectationsWereMet(), "no SQL may run after a refused charge")
		})
	}
}

func keyTokens(n int, key func(int) string) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%q:1`, key(i))
	}
	b.WriteByte('}')
	return b.Bytes()
}

// decodeBoundPartEnv names the one part of TestSingleRecordDecodeBound (a
// shape of boundShapes, or decodeBoundKeyCaps) a child process measures.
const (
	decodeBoundPartEnv = "PREST_MYSQL_DECODE_BOUND_PART"
	decodeBoundKeyCaps = "key caps"
)

// Single-record decoding is linear and charged: on every dense shape the heap
// kept by the builder's result stays within the bytes charged, total
// allocation stays within 100x the body, doubling the body costs at most 2.5x
// the allocation, and more than 4096 key tokens are refused early.
//
// The measurements read process-wide MemStats, so each must run alone in its
// process. Each part (one shape, or the key caps) runs in its own child
// process of this same test binary with the same code and assertions; the
// parent only runs the children, side by side and in parallel with the
// package's other tests, and fails when one does.
func TestSingleRecordDecodeBound(t *testing.T) {
	if part, ok := os.LookupEnv(decodeBoundPartEnv); ok {
		singleRecordDecodeBound(t, part)
		return
	}
	t.Parallel()
	parts := []string{decodeBoundKeyCaps}
	for name := range boundShapes() {
		parts = append(parts, name)
	}
	for _, part := range parts {
		t.Run(part, func(t *testing.T) {
			t.Parallel()
			args := []string{"-test.run=^TestSingleRecordDecodeBound$", "-test.count=1", "-test.v"}
			if deadline, ok := t.Deadline(); ok {
				args = append(args, "-test.timeout="+time.Until(deadline).String())
			}
			cmd := exec.Command(os.Args[0], args...)
			cmd.Env = append(os.Environ(), decodeBoundPartEnv+"="+part)
			out, err := cmd.CombinedOutput()
			t.Logf("measurement process output:\n%s", out)
			require.NoError(t, err, "the measurement process failed")
			require.Contains(t, string(out), "--- PASS: TestSingleRecordDecodeBound/", "the part's subtests ran and passed")
		})
	}
}

func singleRecordDecodeBound(t *testing.T, part string) {
	_, isShape := boundShapes()[part]
	require.True(t, isShape || part == decodeBoundKeyCaps, "unknown part %q", part)
	a := New(testCfg()).(*Adapter)
	calls := map[string]func(body []byte, c requestbudget.Charger) (interface{}, error){
		"ParseInsertRequest": func(body []byte, c requestbudget.Charger) (interface{}, error) {
			cols, ph, values, err := a.ParseInsertRequest(chargedRequest(http.MethodPost, body, c))
			return []interface{}{cols, ph, values}, err
		},
		"SetByRequest": func(body []byte, c requestbudget.Charger) (interface{}, error) {
			set, values, err := a.SetByRequest(chargedRequest(http.MethodPatch, body, c), 1)
			return []interface{}{set, values}, err
		},
	}
	for callName, call := range calls {
		for shapeName, shape := range boundShapes() {
			if shapeName != part {
				continue
			}
			t.Run(callName+"/"+shapeName, func(t *testing.T) {
				run := func(size int) (allocation, int64, int) {
					body := shape(size)
					c := &countingCharger{}
					var err error
					got := measure(func() interface{} {
						var out interface{}
						out, err = call(body, c)
						return out
					})
					require.NoError(t, err)
					return got, c.total, len(body)
				}
				one, charged, size := run(1 << 19)
				t.Logf("body %d: charged %d, live %d, total %d (%.1fx)",
					size, charged, one.live, one.total, float64(one.total)/float64(size))
				require.LessOrEqual(t, one.live, charged, "live heap must stay within the charge")
				require.LessOrEqual(t, one.total, uint64(decodeBoundAllocX*size))
				// Linearity is measured once per shape, on Insert: doubling the
				// body from 512 KiB to 1 MiB must not more than double the cost.
				// The bounds are per body byte, so a 512 KiB sample proves the
				// same properties as a larger one (as in the postgres twin).
				if callName == "ParseInsertRequest" {
					two, _, sizeTwo := run(1 << 20)
					t.Logf("body %d: total %d (%.2fx of 512 KiB)", sizeTwo, two.total, float64(two.total)/float64(one.total))
					require.LessOrEqual(t, float64(two.total), decodeBoundLinearX*float64(one.total))
				}
			})
		}
	}

	if part != decodeBoundKeyCaps {
		return
	}
	for callName, call := range calls {
		for keyName, key := range map[string]func(int) string{
			"4097 distinct keys":  func(i int) string { return fmt.Sprintf("k%d", i) },
			"4097 duplicate keys": func(int) string { return "k" },
		} {
			t.Run(callName+"/"+keyName, func(t *testing.T) {
				body := keyTokens(batchvalues.MaxColumns+1, key)
				var err error
				got := measure(func() interface{} {
					_, err = call(body, &countingCharger{})
					return nil
				})
				var limitErr *batchvalues.LimitError
				require.True(t, errors.As(err, &limitErr), "want *LimitError, got %v", err)
				require.Equal(t, batchvalues.KindColumns, limitErr.Kind)
				require.LessOrEqual(t, got.total, uint64(decodeBoundRefuseMax))
			})
		}
	}
}
