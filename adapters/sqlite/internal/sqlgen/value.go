package sqlgen

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/prest/prest/v2/batchvalues"
)

const (
	maxTextDigits  = 13
	minTextDecimal = 1e-3
	maxFloatDigits = 15
)

var (
	canonicalIntRe     = regexp.MustCompile(`^(0|-?[1-9][0-9]*)$`)
	canonicalDecimalRe = regexp.MustCompile(`^-?(0|[1-9][0-9]*)\.[0-9]*[1-9]$`)
	plainDecimalRe     = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
	numberRe           = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)
)

func bindText(s string) any { return s }

func bindFilter(s string) any {
	if canonicalIntRe.MatchString(s) {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
		return s
	}
	if !canonicalDecimalRe.MatchString(s) || significantDigits(s) > maxTextDigits {
		return s
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.Abs(f) < minTextDecimal {
		return s
	}
	return f
}

func bindHaving(s string) any {
	if n, ok := parseNumber(s); ok {
		return n
	}
	return s
}

func inlineHaving(s string) string {
	if plainDecimalRe.MatchString(s) {
		return s
	}
	return QuoteLiteral(s)
}

func bindBody(value any, charge func(int64) error) (any, error) {
	switch v := value.(type) {
	case json.Number:
		return bindBodyNumber(v.String()), nil
	case map[string]any, []any:
		text, err := batchvalues.EncodeJSON(v, charge)
		if err != nil {
			return nil, err
		}
		return text, nil
	default:
		return value, nil
	}
}

func bindBodyNumber(s string) any {
	n, ok := parseNumber(s)
	if !ok {
		return s
	}
	if _, isFloat := n.(float64); isFloat && significantDigits(s) > maxFloatDigits {
		return s
	}
	return n
}

func parseNumber(s string) (any, bool) {
	if !numberRe.MatchString(s) {
		return nil, false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f == 0 && significantDigits(s) > 0 {
		return nil, false
	}
	return f, true
}

func significantDigits(number string) int {
	if i := strings.IndexAny(number, "eE"); i >= 0 {
		number = number[:i]
	}
	digits := strings.ReplaceAll(strings.TrimLeft(number, "+-"), ".", "")
	return len(strings.TrimLeft(digits, "0"))
}
