package rowjson

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"
)

func Array(rows *sql.Rows, maxRows int, charge func(int64) error) (buf []byte, n int, more bool, err error) {
	buf, _, n, more, err = Keyed(rows, maxRows, 0, charge)
	return buf, n, more, err
}

func Keyed(rows *sql.Rows, maxRows, hidden int, charge func(int64) error) (buf []byte, last []any, n int, more bool, err error) {
	out, last, more, err := scan(rows, maxRows, hidden, headerOnce(charge), charge)
	if err != nil {
		return nil, nil, 0, false, err
	}
	buf, err = Marshal(out, charge)
	if err != nil {
		return nil, nil, 0, false, err
	}
	return buf, last, len(out), more, nil
}

func Object(rows *sql.Rows, charge func(int64) error) ([]byte, error) {
	out, _, _, err := scan(rows, 1, 0, headerOnce(charge), charge)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return []byte("null"), nil
	}
	return Marshal(out[0], charge)
}

func headerCost(columns int) int64 { return readScanCost + readScanColumnCost*int64(columns) }

func headerOnce(charge func(int64) error) func([]string) error {
	return func(cols []string) error { return charge(headerCost(len(cols))) }
}

func scan(rows *sql.Rows, maxRows, hidden int, header func([]string) error, charge func(int64) error) (out []map[string]any, last []any, more bool, err error) {
	names, err := rows.Columns()
	if err != nil {
		return nil, nil, false, err
	}
	cols := slices.Clone(names)
	if err := header(cols); err != nil {
		return nil, nil, false, err
	}
	kinds, err := columnKinds(rows)
	if err != nil {
		return nil, nil, false, err
	}
	shown := len(cols) - hidden
	out = make([]map[string]any, 0)
	for rows.Next() {
		if len(out) >= maxRows {
			return out, last, true, nil
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, false, err
		}
		if err := charge(rowCost(vals, kinds)); err != nil {
			return nil, nil, false, err
		}
		row := make(map[string]any, shown)
		for i, name := range cols[:shown] {
			row[name] = normalize(vals[i], kinds[i])
		}
		out = append(out, row)
		if hidden > 0 {
			last = vals[shown:]
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, err
	}
	return out, last, false, nil
}

func columnKinds(rows *sql.Rows) ([]string, error) {
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	kinds := make([]string, len(types))
	for i, t := range types {
		kinds[i] = strings.ToUpper(t.DatabaseTypeName())
	}
	return kinds, nil
}

func isJSONType(kind string) bool { return kind == "JSON" || kind == "JSONB" }

func normalize(v any, kind string) any {
	switch x := v.(type) {
	case float64:
		if math.IsInf(x, 1) {
			return "Infinity"
		}
		if math.IsInf(x, -1) {
			return "-Infinity"
		}
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case []byte:
		return `\x` + hex.EncodeToString(x)
	case string:
		if isJSONType(kind) && json.Valid([]byte(x)) {
			return json.RawMessage(x)
		}
	}
	return v
}

func Marshal(v any, charge func(int64) error) ([]byte, error) {
	m := measureMarshal(v)
	if err := charge(marshalCharge(m)); err != nil {
		return nil, err
	}
	if !m.ok {
		return json.Marshal(v)
	}
	e := jsonEmitter{out: make([]byte, 0, m.n)}
	if !e.value(v) {
		return json.Marshal(v)
	}
	return e.out, nil
}
