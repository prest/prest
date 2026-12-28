package batchvalues

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	allocSlack         = 8192
	keyHeaderBytes     = 16
	hexDigits          = "0123456789abcdef"
	lineSeparator      = rune(0x2028)
	paragraphSeparator = rune(0x2029)
	separatorEscapeLen = 6
)

var (
	errEncodedLength = errors.New("json: re-encoded length does not match its charge")
	asciiEscapes     = buildASCIIEscapes()
	safeASCII        = buildSafeASCII()
	separatorEscapes = [2]string{`\u` + "2028", `\u` + "2029"}
	invalidUTF8Quote = marshalInvalidUTF8()
)

func buildASCIIEscapes() [utf8.RuneSelf]string {
	var t [utf8.RuneSelf]string
	for c := range t {
		switch {
		case c == '"' || c == '\\':
			t[c] = `\` + string(rune(c))
		case c == '\b':
			t[c] = `\b`
		case c == '\f':
			t[c] = `\f`
		case c == '\n':
			t[c] = `\n`
		case c == '\r':
			t[c] = `\r`
		case c == '\t':
			t[c] = `\t`
		case c < 0x20 || c == '<' || c == '>' || c == '&':
			t[c] = `\u00` + hexDigits[c>>4:c>>4+1] + hexDigits[c&0xf:c&0xf+1]
		}
	}
	return t
}

func buildSafeASCII() [256]bool {
	var t [256]bool
	for c, esc := range asciiEscapes {
		t[c] = esc == ""
	}
	return t
}

func marshalInvalidUTF8() string {
	b, _ := json.Marshal("\xff")
	return strings.Trim(string(b), `"`)
}

func AllocBound(n int64) int64 {
	if n < 0 {
		n = 0
	}
	if n > (math.MaxInt64-allocSlack)/9*8 {
		return math.MaxInt64
	}
	return n + n/8 + allocSlack
}

func JSONLen(v any) (n int64, keys int64, ok bool) {
	n, keys, err := measure(v)
	return n, keys, err == nil
}

func measure(v any) (n int64, keys int64, err error) {
	var m measurer
	if !m.value(v, 0) {
		return 0, 0, m.err
	}
	return m.n, m.keys, nil
}

func EncodeJSON(v any, charge func(int64) error) (string, error) {
	n, keys, err := measure(v)
	if err != nil {
		if charge != nil {
			return "", err
		}
		return encodeFallback(v)
	}
	need := AllocBound(n)
	if keys > 0 {
		need += AllocBound(keyHeaderBytes * keys)
	}
	if err := chargeOrNoop(charge, need); err != nil {
		return "", err
	}
	var e encoder
	if keys > 0 {
		e.keys = make([]string, 0, keys)
	}
	e.b.Grow(int(n))
	e.value(v)
	if int64(e.b.Len()) != n {
		return "", errEncodedLength
	}
	return e.b.String(), nil
}

func encodeFallback(v any) (string, error) {
	bs, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(bs), nil
}

func chargeOrNoop(charge func(int64) error, n int64) error {
	if charge == nil {
		return nil
	}
	return charge(n)
}

type measurer struct {
	n    int64
	keys int64
	err  error
}

type invalidNumberError string

func (e invalidNumberError) Error() string {
	return fmt.Sprintf("json: invalid number literal %q", string(e))
}

func (m *measurer) refuse(err error) bool {
	m.err = err
	return false
}

func (m *measurer) value(v any, depth int) bool {
	switch x := v.(type) {
	case nil:
		m.n += int64(len("null"))
	case bool:
		if x {
			m.n += int64(len("true"))
		} else {
			m.n += int64(len("false"))
		}
	case string:
		m.n += quotedLen(x)
	case json.Number:
		lit := numberLiteral(x)
		if !validNumber(lit) {
			return m.refuse(invalidNumberError(lit))
		}
		m.n += int64(len(lit))
	case map[string]any:
		return m.object(x, depth)
	case []any:
		return m.array(x, depth)
	default:
		return m.refuse(&json.UnsupportedTypeError{Type: reflect.TypeOf(v)})
	}
	return true
}

func (m *measurer) object(x map[string]any, depth int) bool {
	if x == nil {
		m.n += int64(len("null"))
		return true
	}
	if depth >= MaxDepth {
		return m.refuse(ErrMaxDepth)
	}
	m.n += 2 + separators(len(x))
	m.keys += int64(len(x))
	for k, e := range x {
		m.n += quotedLen(k) + 1
		if !m.value(e, depth+1) {
			return false
		}
	}
	return true
}

func (m *measurer) array(x []any, depth int) bool {
	if x == nil {
		m.n += int64(len("null"))
		return true
	}
	if depth >= MaxDepth {
		return m.refuse(ErrMaxDepth)
	}
	m.n += 2 + separators(len(x))
	for _, e := range x {
		if !m.value(e, depth+1) {
			return false
		}
	}
	return true
}

func separators(count int) int64 {
	if count == 0 {
		return 0
	}
	return int64(count - 1)
}

func numberLiteral(x json.Number) string {
	if x == "" {
		return "0"
	}
	return string(x)
}

func validNumber(s string) bool {
	i := 0
	if i < len(s) && s[i] == '-' {
		i++
	}
	switch {
	case i < len(s) && s[i] == '0':
		i++
	case i < len(s) && s[i] >= '1' && s[i] <= '9':
		i = skipDigits(s, i+1)
	default:
		return false
	}
	if i < len(s) && s[i] == '.' {
		j := skipDigits(s, i+1)
		if j == i+1 {
			return false
		}
		i = j
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		j := skipDigits(s, i)
		if j == i {
			return false
		}
		i = j
	}
	return i == len(s)
}

func skipDigits(s string, i int) int {
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i
}

func skipSafeASCII(s string, i int) int {
	for i+8 <= len(s) && safeASCII[s[i]] && safeASCII[s[i+1]] && safeASCII[s[i+2]] && safeASCII[s[i+3]] &&
		safeASCII[s[i+4]] && safeASCII[s[i+5]] && safeASCII[s[i+6]] && safeASCII[s[i+7]] {
		i += 8
	}
	for i < len(s) && safeASCII[s[i]] {
		i++
	}
	return i
}

func quotedLen(s string) int64 {
	n := int64(len(s)) + 2
	for i := 0; i < len(s); {
		i = skipSafeASCII(s, i)
		if i == len(s) {
			break
		}
		if s[i] < utf8.RuneSelf {
			for ; i < len(s) && s[i] < utf8.RuneSelf && !safeASCII[s[i]]; i++ {
				n += int64(len(asciiEscapes[s[i]])) - 1
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			n += int64(len(invalidUTF8Quote)) - 1
		case r == lineSeparator || r == paragraphSeparator:
			n += separatorEscapeLen - int64(size)
		}
		i += size
	}
	return n
}

type encoder struct {
	b    strings.Builder
	keys []string
}

func (e *encoder) value(v any) {
	switch x := v.(type) {
	case nil:
		e.b.WriteString("null")
	case bool:
		if x {
			e.b.WriteString("true")
		} else {
			e.b.WriteString("false")
		}
	case string:
		e.str(x)
	case json.Number:
		e.b.WriteString(numberLiteral(x))
	case map[string]any:
		e.object(x)
	case []any:
		e.array(x)
	}
}

func (e *encoder) object(x map[string]any) {
	if x == nil {
		e.b.WriteString("null")
		return
	}
	start := len(e.keys)
	for k := range x {
		e.keys = append(e.keys, k)
	}
	keys := e.keys[start:]
	slices.Sort(keys)
	e.b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			e.b.WriteByte(',')
		}
		e.str(k)
		e.b.WriteByte(':')
		e.value(x[k])
	}
	e.b.WriteByte('}')
	e.keys = e.keys[:start]
}

func (e *encoder) array(x []any) {
	if x == nil {
		e.b.WriteString("null")
		return
	}
	e.b.WriteByte('[')
	for i, el := range x {
		if i > 0 {
			e.b.WriteByte(',')
		}
		e.value(el)
	}
	e.b.WriteByte(']')
}

func (e *encoder) str(s string) {
	e.b.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		i = skipSafeASCII(s, i)
		if i == len(s) {
			break
		}
		if s[i] < utf8.RuneSelf {
			e.flush(s, start, i)
			for ; i < len(s) && s[i] < utf8.RuneSelf && !safeASCII[s[i]]; i++ {
				e.b.WriteString(asciiEscapes[s[i]])
			}
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			e.flush(s, start, i)
			e.b.WriteString(invalidUTF8Quote)
			start = i + size
		case r == lineSeparator || r == paragraphSeparator:
			e.flush(s, start, i)
			e.b.WriteString(separatorEscapes[r-lineSeparator])
			start = i + size
		}
		i += size
	}
	e.flush(s, start, len(s))
	e.b.WriteByte('"')
}

func (e *encoder) flush(s string, start, end int) {
	if start < end {
		e.b.WriteString(s[start:end])
	}
}
