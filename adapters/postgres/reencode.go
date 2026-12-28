package postgres

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/prest/prest/v2/batchvalues"
)

const (
	goBoolBound    = 15
	goNilBound     = 10
	goScalarBound  = 64
	goPrintGrowth  = 4
	goKeyHeader    = 16
	goNilNested    = "<nil>"
	goNilTop       = "%!s(<nil>)"
	goTrueString   = "%!s(bool=true)"
	goFalseString  = "%!s(bool=false)"
	goMapPrefix    = "map["
	goListSep      = ", "
	goMapPrefixLen = int64(len(goMapPrefix)) + 1
)

var errSliceBound = errors.New("slice re-encoding exceeded its charged bound")

func sliceToJSONList(ifaceSlice interface{}, charge func(int64) error) (string, error) {
	elems, ok := ifaceSlice.([]any)
	if !ok {
		v := reflect.ValueOf(ifaceSlice)
		if v.Kind() == reflect.Invalid {
			return "[]", ErrEmptyOrInvalidSlice
		}
		elems = make([]any, v.Len())
		for i := range elems {
			elems[i] = v.Index(i).Interface()
		}
	}
	bound, printed, keys := sliceJSONListBound(elems)
	need := batchvalues.AllocBound(bound) + goPrintGrowth*printed
	if keys > 0 {
		need += batchvalues.AllocBound(goKeyHeader * keys)
	}
	if charge != nil {
		if err := charge(need); err != nil {
			return "", err
		}
	}
	var w goWriter
	w.b.Grow(int(bound))
	w.b.WriteByte('[')
	for i, e := range elems {
		if i > 0 {
			w.b.WriteString(goListSep)
		}
		w.top(e)
	}
	w.b.WriteByte(']')
	if int64(w.b.Len()) > bound {
		return "", errSliceBound
	}
	return w.b.String(), nil
}

func sliceJSONListBound(elems []any) (bound, printed, keys int64) {
	var m goMeasurer
	bound = 2 + separatorBytes(len(elems), int64(len(goListSep)))
	for _, e := range elems {
		switch x := e.(type) {
		case string:
			bound += int64(len(x)) + 2
		case json.Number:
			bound += int64(len(x)) + 2
		case int, float64:
			m.printed += goScalarBound
			bound += goScalarBound
		default:
			bound += m.value(x) + 2
		}
	}
	return bound, m.printed, m.keys
}

func separatorBytes(count int, width int64) int64 {
	if count < 2 {
		return 0
	}
	return int64(count-1) * width
}

type goMeasurer struct {
	printed int64
	keys    int64
}

func (m *goMeasurer) value(v any) int64 {
	switch x := v.(type) {
	case nil:
		return goNilBound
	case string:
		return int64(len(x))
	case json.Number:
		return int64(len(x))
	case bool:
		return goBoolBound
	case []any:
		n := 2 + separatorBytes(len(x), 1)
		for _, e := range x {
			n += m.value(e)
		}
		return n
	case map[string]any:
		m.keys += int64(len(x))
		n := goMapPrefixLen + separatorBytes(len(x), 1)
		for k, e := range x {
			n += int64(len(k)) + 1 + m.value(e)
		}
		return n
	default:
		m.printed += goScalarBound
		return goScalarBound
	}
}

type goWriter struct {
	b strings.Builder
}

func (w *goWriter) top(v any) {
	switch x := v.(type) {
	case string:
		w.quoted(x)
	case json.Number:
		w.quoted(string(x))
	case int, float64:
		fmt.Fprint(&w.b, x)
	case nil:
		w.quoted(goNilTop)
	default:
		w.b.WriteByte('"')
		w.nested(x)
		w.b.WriteByte('"')
	}
}

func (w *goWriter) quoted(s string) {
	w.b.WriteByte('"')
	w.b.WriteString(s)
	w.b.WriteByte('"')
}

func (w *goWriter) nested(v any) {
	switch x := v.(type) {
	case nil:
		w.b.WriteString(goNilNested)
	case string:
		w.b.WriteString(x)
	case json.Number:
		w.b.WriteString(string(x))
	case bool:
		if x {
			w.b.WriteString(goTrueString)
		} else {
			w.b.WriteString(goFalseString)
		}
	case []any:
		w.b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				w.b.WriteByte(' ')
			}
			w.nested(e)
		}
		w.b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		w.b.WriteString(goMapPrefix)
		for i, k := range keys {
			if i > 0 {
				w.b.WriteByte(' ')
			}
			w.b.WriteString(k)
			w.b.WriteByte(':')
			w.nested(x[k])
		}
		w.b.WriteByte(']')
	default:
		fmt.Fprintf(&w.b, "%s", x)
	}
}
