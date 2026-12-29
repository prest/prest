package rowjson

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type unlisted struct {
	A string `json:"a"`
}

type generator struct{ r *rand.Rand }

func (g generator) text() string {
	pieces := []string{"a", "Z", " ", "\"", "\\", "<", ">", "&", "\n", "\t", "\x00", "\x1f", "é", "\u2028", "\u2029", "\xff", "\xe2", "漢"}
	var b strings.Builder
	for range g.r.IntN(12) {
		b.WriteString(pieces[g.r.IntN(len(pieces))])
	}
	return b.String()
}

func (g generator) number() int64 { return int64(g.r.Uint64()) >> g.r.IntN(64) }

func (g generator) float() float64 {
	if g.r.IntN(8) == 0 {
		return 0
	}
	return (g.r.Float64() - 0.5) * math.Pow(10, float64(g.r.IntN(60)-30))
}

func (g generator) ints() map[string]int64 {
	if g.r.IntN(6) == 0 {
		return nil
	}
	out := map[string]int64{}
	for range g.r.IntN(3) {
		out[g.text()] = g.number()
	}
	return out
}

func (g generator) object(depth int) map[string]any {
	if g.r.IntN(8) == 0 {
		return nil
	}
	out := map[string]any{}
	for range g.r.IntN(4) {
		out[g.text()] = g.value(depth + 1)
	}
	return out
}

func (g generator) value(depth int) any {
	limit := 29
	if depth > 2 {
		limit = 21
	}
	switch g.r.IntN(limit) {
	case 0:
		return nil
	case 1:
		return g.r.IntN(2) == 0
	case 2:
		return g.text()
	case 3:
		return int(g.number())
	case 4:
		return int8(g.number())
	case 5:
		return int16(g.number())
	case 6:
		return int32(g.number())
	case 7:
		return g.number()
	case 8:
		return uint(g.r.Uint64())
	case 9:
		return uint8(g.r.Uint64())
	case 10:
		return uint16(g.r.Uint64())
	case 11:
		return uint32(g.r.Uint64())
	case 12:
		return g.r.Uint64()
	case 13:
		return float32(g.float())
	case 14:
		return g.float()
	case 15:
		return []json.Number{"", "0", "-12.5e3", "123456789012345678901234567890"}[g.r.IntN(4)]
	case 16:
		raw, _ := json.Marshal(g.text())
		return json.RawMessage(" { \"k<>&\" : [ 1 , " + string(raw) + " , \"\\\"\u2028\u2029é\" ] } \n")
	case 17:
		return json.RawMessage(nil)
	case 18:
		return []byte(g.text())
	case 19:
		return []byte(nil)
	case 20:
		return unlisted{A: g.text()}
	case 21:
		return g.object(depth)
	case 22:
		if g.r.IntN(5) == 0 {
			return []map[string]any(nil)
		}
		return []map[string]any{g.object(depth), g.object(depth)}
	case 23:
		if g.r.IntN(5) == 0 {
			return []any(nil)
		}
		return []any{g.value(depth + 1), g.value(depth + 1)}
	case 24:
		return g.ints()
	case 25:
		if g.r.IntN(5) == 0 {
			return []map[string]int64(nil)
		}
		return []map[string]int64{g.ints(), g.ints()}
	case 26:
		return []any{}
	case 27:
		return map[string]any{}
	default:
		return []map[string]any{}
	}
}

func TestMarshalMatchesEncodingJSON(t *testing.T) {
	t.Parallel()
	g := generator{r: rand.New(rand.NewPCG(240, 1))}
	for i := range 5000 {
		v := g.value(0)
		want, err := json.Marshal(v)
		require.NoError(t, err)
		var charged int64
		got, err := Marshal(v, func(n int64) error {
			charged += n
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, string(want), string(got), "case %d: %#v", i, v)
		require.GreaterOrEqual(t, charged, int64(len(got)), "case %d", i)
	}
}

func TestMarshalErrorsMatchEncodingJSON(t *testing.T) {
	t.Parallel()
	bad := map[string]any{
		"nan":              math.NaN(),
		"infinity":         []any{math.Inf(1)},
		"invalid raw":      json.RawMessage("{"),
		"invalid number":   json.Number("x"),
		"unsupported type": []map[string]any{{"c": make(chan int)}},
	}
	for name, v := range bad {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, want := json.Marshal(v)
			require.Error(t, want)
			got, err := Marshal(v, NoCharge)
			require.EqualError(t, err, want.Error())
			require.Empty(t, got)
		})
	}
}

// U+2028 and U+2029 are E2 80 A8 and E2 80 A9. Each neighbour shares some of
// those bytes and must be copied as it is.
func TestLineSeparatorNeighbours(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		description, text string
		want              bool
	}{
		{"line separator", "\u2028", true},
		{"paragraph separator", "\u2029", true},
		{"last byte one below", "\u2027", false},
		{"last byte one above", "\u202a", false},
		{"second byte one above", "\u2068", false},
		{"second byte two above", "\u20a8", false},
		{"first byte one below", "\u1028", false},
		{"first byte one above", "\u3028", false},
		{"only the first byte matches", "\u2190", false},
		{"cut after the first byte", "\xe2", false},
		{"cut after the second byte", "\xe2\x80", false},
		{"last two bytes alone", "\x80\xa8", false},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, isLineSeparator([]byte(tc.text), 0))
			require.Equal(t, tc.want, isLineSeparator([]byte("a"+tc.text+"b"), 1))

			for _, v := range []any{
				json.RawMessage(`"` + tc.text + `"`),
				json.RawMessage(`{"k` + tc.text + `":"a` + tc.text + `b"}`),
				"a" + tc.text + "b",
			} {
				want, err := json.Marshal(v)
				require.NoError(t, err)
				got, err := Marshal(v, NoCharge)
				require.NoError(t, err)
				require.Equal(t, string(want), string(got))
				require.Equal(t, int64(len(want)), measureMarshal(v).n)
			}
		})
	}
}

func TestMarshalRawNonASCIIIsLinear(t *testing.T) {
	raw := json.RawMessage(`"` + strings.Repeat("€", 128<<10) + "\u2028<" + `"`)
	want, err := json.Marshal(raw)
	require.NoError(t, err)
	start := time.Now()
	got, err := Marshal(raw, NoCharge)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))
	require.Less(t, elapsed, 5*time.Second)
}
