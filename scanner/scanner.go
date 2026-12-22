package scanner

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
)

var (
	errPtr      = errors.New("item to input data is not a pointer")
	errUnsupTyp = errors.New("item to input data has an unsupported type")
	errLength   = errors.New("rows returned is not 1")
	supType     = map[reflect.Kind]bool{
		reflect.Slice:  true,
		reflect.Struct: true,
		reflect.Map:    true,
	}
)

func validateType(i interface{}) (ref reflect.Value, err error) {
	ref = reflect.ValueOf(i)
	if ref.Kind() != reflect.Ptr {
		err = errPtr
		return
	}
	if _, ok := supType[ref.Elem().Kind()]; !ok {
		err = errUnsupTyp
		return
	}
	return
}

// PrestScanner is a default implementation of adapter.Scanner
type PrestScanner struct {
	Buff    *bytes.Buffer
	Error   error
	IsQuery bool
}

// Scan put prest response into a struct or map
func (p *PrestScanner) Scan(i interface{}) (l int, err error) {
	var ref reflect.Value
	slog.Debug("database return", "buff", p.Buff.String())
	if ref, err = validateType(i); err != nil {
		return
	}
	if p.IsQuery {
		l, err = p.scanQuery(ref, i)
		return
	}
	l, err = p.scanNotQuery(ref, i)
	return
}

func (p *PrestScanner) scanQuery(ref reflect.Value, i interface{}) (l int, err error) {
	decoder := json.NewDecoder(p.Buff)
	if ref.Elem().Kind() == reflect.Slice {
		err = decoder.Decode(&i)
		l = ref.Elem().Len()
		return
	}
	decoder.UseNumber()
	ret := make([]map[string]interface{}, 0)
	if err = decoder.Decode(&ret); err != nil {
		return
	}
	l = len(ret)
	if len(ret) == 0 {
		return
	}
	if len(ret) != 1 {
		err = errLength
		return
	}
	for k, v := range ret[0] {
		ret[0][k] = floatUnlessInt64(v)
	}
	var byt []byte
	byt, err = json.Marshal(ret[0])
	if err != nil {
		return
	}
	err = json.Unmarshal(byt, &i)
	return
}

// floatUnlessInt64 keeps a json.Number only when it is an exact int64, so large
// integers survive the round trip. Any other number goes back to a float64, as
// before UseNumber, so values like 1.0 or 1e3 still scan into integer fields.
func floatUnlessInt64(v interface{}) interface{} {
	switch t := v.(type) {
	case json.Number:
		if _, err := t.Int64(); err == nil {
			return t
		}
		if f, err := t.Float64(); err == nil {
			return f
		}
	case map[string]interface{}:
		for k, e := range t {
			t[k] = floatUnlessInt64(e)
		}
	case []interface{}:
		for idx, e := range t {
			t[idx] = floatUnlessInt64(e)
		}
	}
	return v
}

func (p *PrestScanner) scanNotQuery(ref reflect.Value, i interface{}) (l int, err error) {
	const notQueryReturnLen = 1
	l = notQueryReturnLen
	if ref.Elem().Kind() == reflect.Slice {
		err = errUnsupTyp
		return
	}
	err = json.NewDecoder(p.Buff).Decode(&i)
	return
}

// Bytes return prest response in bytes
func (p *PrestScanner) Bytes() (byt []byte) {
	if p.Buff != nil {
		byt = p.Buff.Bytes()
	}
	return
}

// Err return prest response error
func (p *PrestScanner) Err() (err error) {
	err = p.Error
	return
}
