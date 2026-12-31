package mysql

import (
	"bytes"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

func scanCountedRows(rows *sql.Rows, names []string, maxRows int, keys *hiddenKeys) ([]byte, int, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, 0, err
	}
	if names == nil {
		names = cols[:max(len(cols)-1, 0)]
	}
	width := len(cols) - 1 - keys.count()
	if width < 0 || len(names) != len(cols)-1 {
		return nil, 0, errBoundedRead
	}
	names = names[:width]
	types, err := columnTypeNames(rows, width)
	if err != nil {
		return nil, 0, err
	}
	out := make([]map[string]any, 0)
	count := 0
	for rows.Next() {
		if len(out) >= maxRows {
			return nil, maxRows + 1, nil
		}
		vals := make([]any, width)
		var total int64
		if err := rows.Scan(append(append(pointersTo(vals), keys.pointers()...), &total)...); err != nil {
			return nil, 0, err
		}
		keys.scanned()
		count = int(total)
		out = append(out, rowMap(names, types, vals))
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if count < len(out) {
		count = len(out)
	}
	buf, err := json.Marshal(out)
	return buf, count, err
}

func columnTypeNames(rows *sql.Rows, n int) ([]string, error) {
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	names := make([]string, n)
	for i := range names {
		if i < len(types) && types[i] != nil {
			names[i] = strings.ToUpper(types[i].DatabaseTypeName())
		}
	}
	return names, nil
}

func pointersTo(vals []any) []any {
	ptrs := make([]any, len(vals))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	return ptrs
}

func rowMap(names, types []string, vals []any) map[string]any {
	row := make(map[string]any, len(names))
	for i, name := range names {
		row[name] = normalizeScanned(vals[i], types[i])
	}
	return row
}

func normalizeScanned(v any, typeName string) any {
	if v == nil {
		return nil
	}
	kind := strings.ToUpper(typeName)
	switch t := v.(type) {
	case time.Time:
		return formatTime(t, kind)
	case int64, int32, int, int16, int8, uint64, uint32, uint16, uint8, float64, float32:
		return t
	case json.Number:
		return t
	case []byte:
		return normalizeBytes(t, kind)
	case string:
		if isDecimal(kind) {
			return t
		}
		if isJSONType(kind) && json.Valid([]byte(t)) {
			return json.RawMessage(t)
		}
		return t
	default:
		return t
	}
}

func normalizeBytes(b []byte, kind string) any {
	if b == nil {
		return nil
	}
	if isDecimal(kind) {
		return string(b)
	}
	if isJSONType(kind) {
		if json.Valid(b) {
			return json.RawMessage(append([]byte(nil), b...))
		}
		return string(b)
	}
	if isBinary(kind) {
		// Postgres bytea JSON form; raw bytes are not valid UTF-8 text.
		out := make([]byte, 2+hex.EncodedLen(len(b)))
		out[0], out[1] = '\\', 'x'
		hex.Encode(out[2:], b)
		return string(out)
	}
	if isInteger(kind) && isIntegerText(b) {
		// Binary protocol (prepare mode) returns BIGINT UNSIGNED as text.
		return json.Number(string(b))
	}
	// Column type is unavailable (sqlmock). Objects and arrays are embedded;
	// numbers and other text, including DECIMAL, stay strings.
	trim := bytes.TrimSpace(b)
	if len(trim) != 0 && (trim[0] == '{' || trim[0] == '[') && json.Valid(b) {
		return json.RawMessage(append([]byte(nil), b...))
	}
	return string(b)
}

// formatTime renders values MySQL accepts back on write: no 'Z' suffix,
// DATE without a time part. TIMESTAMP is stored in UTC.
func formatTime(t time.Time, kind string) string {
	switch kind {
	case "DATE":
		return t.Format("2006-01-02")
	case "DATETIME":
		return t.Format("2006-01-02T15:04:05.999999")
	case "TIMESTAMP":
		return t.UTC().Format("2006-01-02T15:04:05.999999-07:00")
	default:
		return t.Format(time.RFC3339Nano)
	}
}

func isBinary(kind string) bool {
	switch kind {
	case "BLOB", "BINARY", "VARBINARY", "BIT", "GEOMETRY":
		return true
	default:
		return false
	}
}

func isInteger(kind string) bool {
	switch strings.TrimPrefix(kind, "UNSIGNED ") {
	case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "BIGINT":
		return true
	default:
		return false
	}
}

func isIntegerText(b []byte) bool {
	if len(b) > 0 && b[0] == '-' {
		b = b[1:]
	}
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isDecimal(kind string) bool {
	switch kind {
	case "DECIMAL", "NUMERIC", "NEWDECIMAL":
		return true
	default:
		return false
	}
}

func isJSONType(kind string) bool {
	return kind == "JSON"
}
