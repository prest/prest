package mysql

import (
	"database/sql"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	kindSigned    = "SIGNED"
	kindUnsigned  = "UNSIGNED"
	kindDecimal   = "DECIMAL"
	kindChar      = "CHAR"
	kindBinary    = "BINARY"
	kindDate      = "DATE"
	kindDatetime  = "DATETIME"
	kindTime      = "TIME"
	kindTimestamp = "TIMESTAMP"

	maxKeyLength = 255
	maxKeyHours  = 838

	uniformWeight = 4
	spaceWeight   = 2
	expandedSort  = 8

	markCut   = "!"
	markWhole = "="
)

var (
	keyKindPattern   = regexp.MustCompile(`^([A-Z]+)(?:\(([0-9]{1,8})(?:,([0-9]{1,8}))?\))?$`)
	integerPattern   = regexp.MustCompile(`^-?[0-9]+$`)
	decimalPattern   = regexp.MustCompile(`^-?([0-9]+)(?:\.([0-9]+))?$`)
	timePattern      = regexp.MustCompile(`^-?([0-9]{2,3}):[0-5][0-9]:[0-5][0-9](?:\.([0-9]+))?$`)
	timestampPattern = regexp.MustCompile(`^([0-9]{1,10})(?:\.([0-9]{1,6}))?$`)
)

var keyKindArguments = map[string]int{
	kindSigned: 0, kindUnsigned: 0, kindBinary: 0, kindDate: 0, kindTimestamp: 0,
	kindDatetime: 1, kindTime: 1, kindDecimal: 2, kindChar: 2,
}

var exactCharsets = map[string]bool{"utf8mb4": true, "utf8mb3": true, "utf8": true, "ascii": true, "latin1": true}

type keyKind struct {
	text, base       string
	precision, scale int
}

type catalogColumn struct {
	dataType, columnType, charset      sql.NullString
	length, precision, scale, fraction sql.NullInt64
	sortlen, sortLimit                 sql.NullInt64
}

func (c catalogColumn) kind() (string, bool) {
	switch c.dataType.String {
	case "tinyint", "smallint", "mediumint", "int", "bigint":
		if strings.Contains(c.columnType.String, "unsigned") {
			return kindUnsigned, true
		}
		return kindSigned, true
	case "year":
		return kindUnsigned, true
	case "decimal":
		return fmt.Sprintf("%s(%d,%d)", kindDecimal, c.precision.Int64, c.scale.Int64), true
	case "char", "varchar":
		return fmt.Sprintf("%s(%d,%d)", kindChar, c.sortLimit.Int64, c.positionLimit()),
			c.length.Int64 <= maxKeyLength && exactCharsets[c.charset.String] && c.sortlen.Valid
	case "binary", "varbinary":
		return kindBinary, c.length.Int64 <= maxKeyLength
	case "date":
		return kindDate, true
	case "datetime":
		return fmt.Sprintf("%s(%d)", kindDatetime, c.fraction.Int64), true
	case "time":
		return fmt.Sprintf("%s(%d)", kindTime, c.fraction.Int64), true
	case "timestamp":
		return kindTimestamp, true
	default:
		return "", false
	}
}

func (c catalogColumn) positionLimit() int64 {
	weight := int64(uniformWeight)
	if c.sortlen.Int64 == expandedSort {
		weight = expandedSort * spaceWeight
	}
	if c.length.Int64*weight <= c.sortLimit.Int64 {
		return 0
	}
	return c.sortLimit.Int64 - spaceWeight*c.length.Int64
}

func parseKeyKind(text string) (keyKind, bool) {
	match := keyKindPattern.FindStringSubmatch(text)
	if match == nil {
		return keyKind{}, false
	}
	kind := keyKind{text: text, base: match[1]}
	arguments := []*int{&kind.scale}
	if match[3] != "" {
		arguments = []*int{&kind.precision, &kind.scale}
	} else if match[2] == "" {
		arguments = nil
	}
	want, known := keyKindArguments[kind.base]
	if !known || want != len(arguments) {
		return keyKind{}, false
	}
	for i, argument := range arguments {
		*argument, _ = strconv.Atoi(match[2+i])
	}
	return kind, true
}

func (k keyKind) read(column string) string {
	switch k.base {
	case kindBinary:
		return "HEX(" + column + ")"
	case kindTimestamp:
		return "UNIX_TIMESTAMP(" + column + ")"
	case kindDecimal:
		return fmt.Sprintf("CAST(%s AS CHAR(%d))", column, k.precision+len("-0."))
	case kindChar:
		text := "CAST(" + column + " AS CHAR)"
		if k.scale == 0 {
			return text
		}
		return fmt.Sprintf("CONCAT(IF(LENGTH(WEIGHT_STRING(%s)) >= %d, '%s', '%s'), %s)", column, k.scale, markCut, markWhole, text)
	default:
		return "CAST(" + column + " AS CHAR)"
	}
}

func (k keyKind) marked() bool { return k.base == kindChar && k.scale > 0 }

func (k keyKind) wholeSortLength() int {
	if !k.marked() {
		return k.precision
	}
	return max(k.precision, (k.precision-k.scale)*expandedSort)
}

func (k keyKind) unmarked(value string) (string, bool) {
	if !k.marked() {
		return value, true
	}
	if text, cut := strings.CutPrefix(value, markCut); cut {
		return text, true
	}
	return strings.CutPrefix(value, markWhole)
}

func (k keyKind) compared(column string) string {
	if k.base == kindTimestamp {
		return "UNIX_TIMESTAMP(" + column + ")"
	}
	return column
}

func (k keyKind) bound() string {
	switch k.base {
	case kindChar:
		return "?"
	case kindBinary:
		return "UNHEX(?)"
	case kindTimestamp:
		return "CAST(CAST(? AS CHAR) AS DECIMAL(20,6))"
	default:
		return "CAST(CAST(? AS CHAR) AS " + k.text + ")"
	}
}

func (k keyKind) valid(value string) bool {
	switch k.base {
	case kindSigned:
		_, err := strconv.ParseInt(value, 10, 64)
		return err == nil && integerPattern.MatchString(value)
	case kindUnsigned:
		_, err := strconv.ParseUint(value, 10, 64)
		return err == nil
	case kindDecimal:
		match := decimalPattern.FindStringSubmatch(value)
		return match != nil && len(match[2]) <= k.scale && len(strings.TrimLeft(match[1], "0")) <= k.precision-k.scale
	case kindChar:
		return utf8.ValidString(value)
	case kindBinary:
		_, err := hex.DecodeString(value)
		return err == nil
	case kindDate:
		return isCalendarTime(value, time.DateOnly)
	case kindDatetime:
		return isCalendarTime(value, time.DateTime+k.fraction())
	case kindTime:
		match := timePattern.FindStringSubmatch(value)
		if match == nil || len(match[2]) != k.scale {
			return false
		}
		hours, err := strconv.Atoi(match[1])
		return err == nil && hours <= maxKeyHours
	case kindTimestamp:
		_, ok := timestampSeconds(value)
		return ok
	default:
		return false
	}
}

func (k keyKind) fraction() string {
	if k.scale == 0 {
		return ""
	}
	return "." + strings.Repeat("0", k.scale)
}

func isCalendarTime(value, layout string) bool {
	t, err := time.Parse(layout, value)
	return err == nil && t.Year() > 0 && t.Format(layout) == value
}

func timestampSeconds(value string) (int64, bool) {
	match := timestampPattern.FindStringSubmatch(value)
	if match == nil || strings.Trim(value, "0.") == "" {
		return 0, false
	}
	seconds, err := strconv.ParseInt(match[1], 10, 64)
	return seconds, err == nil && seconds <= timestampMax
}
