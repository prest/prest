package rowjson

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/prest/prest/v2/batchvalues"
)

const (
	readSizeClassMax = 32 << 10
	readSmallSlack   = 16
	readPageSlack    = 8 << 10
	marshalKeyBytes  = 16
	marshalUnlistedX = 8
	hexDigits        = "0123456789abcdef"
)

var (
	jsonASCIIEscapes  = buildJSONASCIIEscapes()
	jsonASCIISpecials = buildJSONASCIISpecials()
	jsonInvalidUTF8   = marshalledInner("\xff")
	jsonLineSepRaw    = string(rune(0x2028))
	jsonParagraphRaw  = string(rune(0x2029))
	jsonLineSep       = marshalledInner(jsonLineSepRaw)
	jsonParagraphSep  = marshalledInner(jsonParagraphRaw)
)

func marshalledInner(s string) string {
	b, err := json.Marshal(s)
	if err != nil || len(b) < 2 {
		return s
	}
	return string(b[1 : len(b)-1])
}

func buildJSONASCIIEscapes() [utf8.RuneSelf]string {
	var out [utf8.RuneSelf]string
	for c := range utf8.RuneSelf {
		esc := marshalledInner(string(rune(c)))
		if esc != string(rune(c)) {
			out[c] = esc
		}
	}
	return out
}

func buildJSONASCIISpecials() string {
	var b strings.Builder
	for c := range utf8.RuneSelf {
		if jsonASCIIEscapes[c] != "" {
			b.WriteByte(byte(c))
		}
	}
	return b.String()
}

func readAllocBound(n int64) int64 {
	if n < 0 {
		n = 0
	}
	if n <= readSizeClassMax {
		return n + n/4 + readSmallSlack
	}
	return n + readPageSlack
}

type marshalSize struct {
	n        int64
	keys     int64
	unlisted int64
	ok       bool
}

func measureMarshal(v any) marshalSize {
	m := marshalSize{ok: true}
	m.value(v)
	return m
}

func marshalCharge(m marshalSize) int64 {
	return readAllocBound(m.n) + marshalKeyBytes*m.keys + marshalUnlistedX*m.unlisted
}

func (m *marshalSize) value(v any) {
	switch x := v.(type) {
	case nil:
		m.n += 4
	case bool:
		m.n += boolLen(x)
	case string:
		m.n += stringLen(x)
	case json.Number:
		n, _, ok := batchvalues.JSONLen(x)
		m.n += n
		m.ok = m.ok && ok
	case json.RawMessage:
		m.raw(x)
	case []byte:
		m.n += bytesLen(x)
	case int:
		m.n += intLen(int64(x))
	case int8:
		m.n += intLen(int64(x))
	case int16:
		m.n += intLen(int64(x))
	case int32:
		m.n += intLen(int64(x))
	case int64:
		m.n += intLen(x)
	case uint:
		m.n += uintLen(uint64(x))
	case uint8:
		m.n += uintLen(uint64(x))
	case uint16:
		m.n += uintLen(uint64(x))
	case uint32:
		m.n += uintLen(uint64(x))
	case uint64:
		m.n += uintLen(x)
	case float32:
		m.float(float64(x), 32)
	case float64:
		m.float(x, 64)
	case map[string]any:
		m.object(x)
	case []map[string]any:
		if x == nil {
			m.n += 4
			return
		}
		m.n += 2 + separators(len(x))
		for _, e := range x {
			m.object(e)
		}
	case []any:
		if x == nil {
			m.n += 4
			return
		}
		m.n += 2 + separators(len(x))
		for _, e := range x {
			m.value(e)
		}
	case map[string]int64:
		m.intObject(x)
	case []map[string]int64:
		if x == nil {
			m.n += 4
			return
		}
		m.n += 2 + separators(len(x))
		for _, e := range x {
			m.intObject(e)
		}
	default:
		b, err := json.Marshal(x)
		if err != nil {
			m.ok = false
			return
		}
		m.n += int64(len(b))
		m.unlisted += int64(len(b))
	}
}

func (m *marshalSize) object(x map[string]any) {
	if x == nil {
		m.n += 4
		return
	}
	m.n += 2 + separators(len(x))
	m.keys += int64(len(x))
	for k, e := range x {
		m.n += stringLen(k) + 1
		m.value(e)
	}
}

func (m *marshalSize) intObject(x map[string]int64) {
	if x == nil {
		m.n += 4
		return
	}
	m.n += 2 + separators(len(x))
	m.keys += int64(len(x))
	for k, e := range x {
		m.n += stringLen(k) + 1 + intLen(e)
	}
}

func (m *marshalSize) float(f float64, bits int) {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		m.ok = false
		return
	}
	var buf [32]byte
	m.n += int64(len(appendJSONFloat(buf[:0], f, bits)))
}

func (m *marshalSize) raw(x json.RawMessage) {
	if x == nil {
		m.n += 4
		return
	}
	if !json.Valid(x) {
		m.ok = false
		m.n += int64(len(x))
		return
	}
	m.n += compactLen(x)
}

func separators(n int) int64 {
	if n == 0 {
		return 0
	}
	return int64(n - 1)
}

func boolLen(b bool) int64 {
	if b {
		return 4
	}
	return 5
}

func stringLen(s string) int64 {
	n, _, _ := batchvalues.JSONLen(s)
	return n
}

func bytesLen(b []byte) int64 {
	if b == nil {
		return 4
	}
	return int64(base64.StdEncoding.EncodedLen(len(b))) + 2
}

func intLen(v int64) int64 {
	if v >= 0 {
		return uintLen(uint64(v))
	}
	n := int64(2)
	for v <= -10 {
		v /= 10
		n++
	}
	return n
}

func uintLen(u uint64) int64 {
	n := int64(1)
	for u >= 10 {
		u /= 10
		n++
	}
	return n
}

func appendJSONFloat(dst []byte, f float64, bits int) []byte {
	abs := math.Abs(f)
	format := byte('f')
	if abs != 0 {
		if bits == 64 && (abs < 1e-6 || abs >= 1e21) || bits == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21) {
			format = 'e'
		}
	}
	dst = strconv.AppendFloat(dst, f, format, -1, bits)
	if format == 'e' {
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isLineSeparator(src []byte, i int) bool {
	return src[i] == 0xE2 && i+2 < len(src) && src[i+1] == 0x80 && src[i+2]&^1 == 0xA8
}

func rawStringRun(src []byte) int {
	n := bytes.IndexAny(src, "\"\\<>&")
	if n < 0 {
		n = len(src)
	}
	if k := bytes.IndexByte(src[:n], 0xE2); k >= 0 {
		n = k
	}
	return max(n, 1)
}

func compactLen(src []byte) int64 {
	var n int64
	inStr := false
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case !inStr:
			if !isJSONSpace(c) {
				n++
				inStr = c == '"'
			}
			i++
		case c == '\\':
			step := min(2, len(src)-i)
			n += int64(step)
			i += step
		case c == '"':
			n++
			inStr = false
			i++
		case c == '<' || c == '>' || c == '&':
			n += 6
			i++
		case isLineSeparator(src, i):
			n += 6
			i += 3
		default:
			run := rawStringRun(src[i:])
			n += int64(run)
			i += run
		}
	}
	return n
}

type jsonEmitter struct {
	out  []byte
	keys []string
}

func (e *jsonEmitter) value(v any) bool {
	switch x := v.(type) {
	case nil:
		e.out = append(e.out, "null"...)
	case bool:
		e.out = strconv.AppendBool(e.out, x)
	case string:
		e.str(x)
	case json.Number:
		if x == "" {
			x = "0"
		}
		e.out = append(e.out, x...)
	case json.RawMessage:
		if x == nil {
			e.out = append(e.out, "null"...)
			return true
		}
		e.compact(x)
	case []byte:
		if x == nil {
			e.out = append(e.out, "null"...)
			return true
		}
		e.out = append(e.out, '"')
		e.out = base64.StdEncoding.AppendEncode(e.out, x)
		e.out = append(e.out, '"')
	case int:
		e.out = strconv.AppendInt(e.out, int64(x), 10)
	case int8:
		e.out = strconv.AppendInt(e.out, int64(x), 10)
	case int16:
		e.out = strconv.AppendInt(e.out, int64(x), 10)
	case int32:
		e.out = strconv.AppendInt(e.out, int64(x), 10)
	case int64:
		e.out = strconv.AppendInt(e.out, x, 10)
	case uint:
		e.out = strconv.AppendUint(e.out, uint64(x), 10)
	case uint8:
		e.out = strconv.AppendUint(e.out, uint64(x), 10)
	case uint16:
		e.out = strconv.AppendUint(e.out, uint64(x), 10)
	case uint32:
		e.out = strconv.AppendUint(e.out, uint64(x), 10)
	case uint64:
		e.out = strconv.AppendUint(e.out, x, 10)
	case float32:
		e.out = appendJSONFloat(e.out, float64(x), 32)
	case float64:
		e.out = appendJSONFloat(e.out, x, 64)
	case map[string]any:
		return e.object(x)
	case []map[string]any:
		if x == nil {
			e.out = append(e.out, "null"...)
			return true
		}
		e.out = append(e.out, '[')
		for i, row := range x {
			if i > 0 {
				e.out = append(e.out, ',')
			}
			if !e.object(row) {
				return false
			}
		}
		e.out = append(e.out, ']')
	case []any:
		if x == nil {
			e.out = append(e.out, "null"...)
			return true
		}
		e.out = append(e.out, '[')
		for i, el := range x {
			if i > 0 {
				e.out = append(e.out, ',')
			}
			if !e.value(el) {
				return false
			}
		}
		e.out = append(e.out, ']')
	case map[string]int64:
		e.intObject(x)
	case []map[string]int64:
		if x == nil {
			e.out = append(e.out, "null"...)
			return true
		}
		e.out = append(e.out, '[')
		for i, row := range x {
			if i > 0 {
				e.out = append(e.out, ',')
			}
			e.intObject(row)
		}
		e.out = append(e.out, ']')
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return false
		}
		e.out = append(e.out, b...)
	}
	return true
}

func (e *jsonEmitter) object(x map[string]any) bool {
	if x == nil {
		e.out = append(e.out, "null"...)
		return true
	}
	start := len(e.keys)
	for k := range x {
		e.keys = append(e.keys, k)
	}
	keys := e.keys[start:]
	slices.Sort(keys)
	e.out = append(e.out, '{')
	for i, k := range keys {
		if i > 0 {
			e.out = append(e.out, ',')
		}
		e.str(k)
		e.out = append(e.out, ':')
		if !e.value(x[k]) {
			return false
		}
	}
	e.out = append(e.out, '}')
	e.keys = e.keys[:start]
	return true
}

func (e *jsonEmitter) intObject(x map[string]int64) {
	if x == nil {
		e.out = append(e.out, "null"...)
		return
	}
	start := len(e.keys)
	for k := range x {
		e.keys = append(e.keys, k)
	}
	keys := e.keys[start:]
	slices.Sort(keys)
	e.out = append(e.out, '{')
	for i, k := range keys {
		if i > 0 {
			e.out = append(e.out, ',')
		}
		e.str(k)
		e.out = append(e.out, ':')
		e.out = strconv.AppendInt(e.out, x[k], 10)
	}
	e.out = append(e.out, '}')
	e.keys = e.keys[:start]
}

func (e *jsonEmitter) str(s string) {
	e.out = append(e.out, '"')
	for len(s) > 0 {
		j := strings.IndexAny(s, jsonASCIISpecials)
		if j < 0 {
			j = len(s)
		}
		e.text(s[:j])
		s = s[j:]
		for len(s) > 0 && s[0] < utf8.RuneSelf && jsonASCIIEscapes[s[0]] != "" {
			e.out = append(e.out, jsonASCIIEscapes[s[0]]...)
			s = s[1:]
		}
	}
	e.out = append(e.out, '"')
}

func (e *jsonEmitter) text(s string) {
	if utf8.ValidString(s) && !strings.Contains(s, jsonLineSepRaw) && !strings.Contains(s, jsonParagraphRaw) {
		e.out = append(e.out, s...)
		return
	}
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		var esc string
		switch {
		case r == utf8.RuneError && size == 1:
			esc = jsonInvalidUTF8
		case r == 0x2028:
			esc = jsonLineSep
		case r == 0x2029:
			esc = jsonParagraphSep
		default:
			i += size
			continue
		}
		e.out = append(e.out, s[start:i]...)
		e.out = append(e.out, esc...)
		i += size
		start = i
	}
	e.out = append(e.out, s[start:]...)
}

func (e *jsonEmitter) compact(src []byte) {
	inStr := false
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case !inStr:
			if !isJSONSpace(c) {
				e.out = append(e.out, c)
				inStr = c == '"'
			}
			i++
		case c == '\\':
			step := min(2, len(src)-i)
			e.out = append(e.out, src[i:i+step]...)
			i += step
		case c == '"':
			e.out = append(e.out, c)
			inStr = false
			i++
		case c == '<' || c == '>' || c == '&':
			e.out = append(e.out, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xF])
			i++
		case isLineSeparator(src, i):
			e.out = append(e.out, '\\', 'u', '2', '0', '2', hexDigits[src[i+2]&0xF])
			i += 3
		default:
			run := rawStringRun(src[i:])
			e.out = append(e.out, src[i:i+run]...)
			i += run
		}
	}
}
