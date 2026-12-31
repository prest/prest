package sqlite

import (
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/prest/prest/v2/keyset"
)

const maxValueBytes = 2 * keyset.MaxCursor

func taggedValue(column string) string {
	return fmt.Sprintf("CASE WHEN typeof(%[1]s) NOT IN ('text', 'blob') THEN %[1]s WHEN octet_length(%[1]s) > %[2]d THEN ''"+
		" WHEN typeof(%[1]s) = 'text' THEN 't' || %[1]s ELSE 'b' || hex(%[1]s) END", column, maxValueBytes)
}

func positionOf(row []any) keyset.Position {
	var position keyset.Position
	for _, value := range row {
		if value == nil {
			position = append(position, nil)
			continue
		}
		text, ok := positionText(value)
		if !ok {
			return nil
		}
		position = append(position, &text)
	}
	return position
}

func positionText(value any) (string, bool) {
	switch v := value.(type) {
	case int64:
		return "i:" + strconv.FormatInt(v, 10), true
	case float64:
		return "r:" + formatReal(v), !math.IsNaN(v)
	case string:
		if v == "" || (v[0] != 't' && v[0] != 'b') {
			return "", false
		}
		return v[:1] + ":" + v[1:], utf8.ValidString(v)
	default:
		return "", false
	}
}

func bindPosition(position keyset.Position) ([]any, error) {
	bound := make([]any, len(position))
	for i, text := range position {
		if text == nil {
			continue
		}
		value, ok := parseValue(*text)
		if !ok {
			return nil, keyset.ErrInvalid
		}
		bound[i] = value
	}
	return bound, nil
}

func parseValue(text string) (any, bool) {
	class, raw, tagged := strings.Cut(text, ":")
	if !tagged {
		return nil, false
	}
	switch class {
	case "i":
		n, err := strconv.ParseInt(raw, 10, 64)
		return n, err == nil && strconv.FormatInt(n, 10) == raw
	case "r":
		f, err := strconv.ParseFloat(raw, 64)
		return f, err == nil && !math.IsNaN(f) && formatReal(f) == raw
	case "t":
		return raw, utf8.ValidString(raw)
	case "b":
		blob, err := hex.DecodeString(raw)
		return blob, err == nil && strings.ToUpper(raw) == raw
	default:
		return nil, false
	}
}

func formatReal(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }
