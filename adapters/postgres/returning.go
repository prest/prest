package postgres

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strconv"
	"time"

	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/dberr"
)

const (
	rowSizeClassMax     = 32 << 10
	rowSmallSlack       = 16
	rowPageSlack        = 8 << 10
	answerListMin       = 8
	sliceHeaderBytes    = 24
	anyHeaderBytes      = 16
	returningRowCost    = 128
	returningColumnCost = 112
	returningIntCost    = 48
	returningFloatCost  = 64
	returningTimeCost   = 128
	insertAnswerColumns = 2
)

var errUnsupportedReturningValue = errors.New("unsupported value type in returned row")

type rowSource interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}

type insertReader func(rows rowSource, charge func(int64) error) ([]byte, error)

type returningEncoder func(rows rowSource, cols []string) ([]byte, error)

type skipColumn struct{}

func (skipColumn) Scan(any) error { return nil }

type countedRows struct {
	rows    rowSource
	width   int
	maxRows int64
	started bool
	err     error
	dest    []any
}

func newCountedRows(rows rowSource, width, maxRows int) *countedRows {
	return &countedRows{rows: rows, width: width, maxRows: int64(maxRows)}
}

func (c *countedRows) Next() bool {
	if c.err != nil || !c.rows.Next() {
		return false
	}
	if c.started {
		return true
	}
	c.started = true
	var count int64
	c.dest = append(make([]any, 0, c.width), &count)
	for len(c.dest) < c.width {
		c.dest = append(c.dest, skipColumn{})
	}
	if c.err = c.rows.Scan(c.dest...); c.err != nil {
		return false
	}
	if count > c.maxRows {
		c.err = dberr.ErrTooManyRows
	}
	return c.err == nil && count > 0
}

func (c *countedRows) Scan(dest ...any) error {
	c.dest = append(append(c.dest[:0], skipColumn{}), dest...)
	return c.rows.Scan(c.dest...)
}

func (c *countedRows) Err() error {
	if c.err != nil {
		return c.err
	}
	return c.rows.Err()
}

func rowAllocBound(n int64) int64 {
	if n < 0 {
		n = 0
	}
	if n <= rowSizeClassMax {
		return n + n/4 + rowSmallSlack
	}
	return n + rowPageSlack
}

func appendCharged[T any](list []T, v T, elemBytes int64, charge func(int64) error) ([]T, error) {
	if len(list) == cap(list) {
		grown := max(2*cap(list), answerListMin)
		if err := charge(rowAllocBound(elemBytes * int64(grown))); err != nil {
			return list, err
		}
		next := make([]T, len(list), grown)
		copy(next, list)
		list = next
	}
	return append(list, v), nil
}

func firstRowAnswer(rows rowSource, charge func(int64) error) ([]byte, error) {
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, sql.ErrNoRows
	}
	var raw sql.RawBytes
	if err := rows.Scan(&raw); err != nil {
		return nil, err
	}
	if err := charge(rowAllocBound(int64(len(raw)))); err != nil {
		return nil, err
	}
	return bytes.Clone(raw), nil
}

func collectAnswer(rows rowSource, charge func(int64) error) ([]byte, error) {
	var (
		held   [][]byte
		raw    sql.RawBytes
		total  int64
		commas int64
		err    error
	)
	for rows.Next() {
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = charge(rowAllocBound(int64(len(raw)))); err != nil {
			return nil, err
		}
		if held, err = appendCharged(held, bytes.Clone(raw), sliceHeaderBytes, charge); err != nil {
			return nil, err
		}
		if total > 0 {
			commas++
		}
		total += int64(len(raw))
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	size := total + commas + 2
	if err = charge(batchvalues.AllocBound(size)); err != nil {
		return nil, err
	}
	out := make([]byte, 0, size)
	out = append(out, '[')
	for _, row := range held {
		if len(out) > 1 {
			out = append(out, ',')
		}
		out = append(out, row...)
	}
	return append(out, ']'), nil
}

func chargedReturning(charge func(int64) error) returningEncoder {
	return func(rows rowSource, cols []string) ([]byte, error) {
		var (
			data []any
			err  error
		)
		for rows.Next() {
			values := make([]any, len(cols))
			pointers := make([]any, len(cols))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err = rows.Scan(pointers...); err != nil {
				return nil, err
			}
			need := int64(returningRowCost) + returningColumnCost*int64(len(cols))
			for _, v := range values {
				need += returningValueCost(v)
			}
			if err = charge(need); err != nil {
				return nil, err
			}
			m := make(map[string]any, len(cols))
			for i, col := range cols {
				if m[col], err = returningValue(values[i]); err != nil {
					return nil, err
				}
			}
			if data, err = appendCharged(data, any(m), anyHeaderBytes, charge); err != nil {
				return nil, err
			}
		}
		if err = rows.Err(); err != nil {
			return nil, err
		}
		out, err := batchvalues.EncodeJSON(data, charge)
		if err != nil {
			return nil, err
		}
		if err = charge(rowAllocBound(int64(len(out)))); err != nil {
			return nil, err
		}
		return []byte(out), nil
	}
}

func returningValueCost(v any) int64 {
	switch x := v.(type) {
	case []byte:
		return rowAllocBound(int64(len(x))) + anyHeaderBytes
	case string:
		return rowAllocBound(int64(len(x))) + anyHeaderBytes
	case int64:
		return returningIntCost
	case float64:
		return returningFloatCost
	case time.Time:
		return returningTimeCost
	}
	return 0
}

func returningValue(v any) (any, error) {
	switch x := v.(type) {
	case nil, bool, string:
		return x, nil
	case []byte:
		return string(x), nil
	case int64:
		return json.Number(strconv.FormatInt(x, 10)), nil
	case float64:
		return jsonFloat(x)
	case time.Time:
		b, err := x.MarshalJSON()
		if err != nil {
			return nil, err
		}
		return string(b[1 : len(b)-1]), nil
	}
	return nil, errUnsupportedReturningValue
}

func jsonFloat(f float64) (any, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, &json.UnsupportedValueError{Value: reflect.ValueOf(f), Str: strconv.FormatFloat(f, 'g', -1, 64)}
	}
	format := byte('f')
	if abs := math.Abs(f); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	var buf [32]byte
	b := strconv.AppendFloat(buf[:0], f, format, -1, 64)
	if n := len(b); format == 'e' && n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
		b[n-2] = b[n-1]
		b = b[:n-1]
	}
	return json.Number(b), nil
}

func marshalReturning(rows rowSource, cols []string) ([]byte, error) {
	var data []map[string]interface{}
	for rows.Next() {
		columns := make([]interface{}, len(cols))
		columnPointers := make([]interface{}, len(cols))
		for i := range columns {
			columnPointers[i] = &columns[i]
		}
		if err := rows.Scan(columnPointers...); err != nil {
			return nil, err
		}
		m := make(map[string]interface{})
		for i, colName := range cols {
			if b, ok := columns[i].([]byte); ok {
				m[colName] = string(b)
				continue
			}
			m[colName] = columns[i]
		}
		data = append(data, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return json.Marshal(data)
}
