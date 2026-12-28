package formatters

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// FormatArray format slice to a postgres array format
// today support a slice of string, int, float64, bool, json.Number and fmt.Stringer, with nil as NULL
func FormatArray(value interface{}) string {
	var b strings.Builder
	writeArrayValue(&b, value)
	return b.String()
}

func writeArrayValue(b *strings.Builder, value interface{}) {
	switch value := value.(type) {
	case []fmt.Stringer:
		writeArrayElems(b, value)
	case []interface{}:
		writeArrayElems(b, value)
	case []string:
		writeArrayElems(b, value)
	case []int:
		writeArrayElems(b, value)
	case string:
		b.WriteByte('"')
		for i := 0; i < len(value); i++ {
			switch c := value[i]; c {
			case '\\', '"':
				b.WriteByte('\\')
				b.WriteByte(c)
			default:
				b.WriteByte(c)
			}
		}
		b.WriteByte('"')
	case bool:
		b.WriteString(strconv.FormatBool(value))
	case int:
		b.WriteString(strconv.Itoa(value))
	case float64:
		b.WriteString(strconv.FormatFloat(value, 'f', -1, 64))
	case json.Number:
		b.WriteString(string(value))
	case fmt.Stringer:
		writeArrayValue(b, value.String())
	}
}

func writeArrayElems[T any](b *strings.Builder, elems []T) {
	b.WriteByte('{')
	start := b.Len()
	for _, elem := range elems {
		if b.Len() > start {
			b.WriteByte(',')
		}
		v := any(elem)
		if v == nil {
			b.WriteString("NULL")
			continue
		}
		writeArrayValue(b, v)
	}
	b.WriteByte('}')
}
