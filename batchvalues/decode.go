package batchvalues

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	MaxDepth     = 10000
	ValueCost    = 96
	KeyCost      = 80
	MapGroupCost = 320
	chargeBatch  = 32 << 10
	meterChunk   = 4 << 10
	meterFactorN = 17
	meterFactorD = 4
	meterBase    = 8 << 10
)

func decoderBound(window int64) int64 {
	return (meterFactorN*window+meterFactorD-1)/meterFactorD + meterBase
}

var (
	ErrMaxDepth     = errors.New("json: exceeded max depth")
	ErrNotObject    = errors.New("record must be a JSON object")
	errUnexpectedEl = errors.New("json: unexpected delimiter")
)

type DecodeOptions struct {
	MaxKeys int
	Charge  func(int64) error
	Stack   func(int64) error
}

const (
	StackFreeLevels = 16
	stackBase       = 64 << 10
	stackCopyFactor = 3
)

func StackBound(levels int) int64 {
	if levels <= StackFreeLevels {
		return 0
	}
	return stackCopyFactor*StackPerLevel*int64(levels) + stackBase
}

type meter struct {
	src       io.Reader
	dec       *json.Decoder
	transient func(int64) error
	peak      int64
}

func NewChargedDecoder(r io.Reader, transient func(int64) error) *json.Decoder {
	dec := NewChargedPlainDecoder(r, transient)
	dec.UseNumber()
	return dec
}

func NewChargedPlainDecoder(r io.Reader, transient func(int64) error) *json.Decoder {
	m := &meter{src: r, transient: transient}
	m.dec = json.NewDecoder(m)
	return m.dec
}

func (m *meter) Read(p []byte) (int, error) {
	held := m.held()
	if limit := max(meterChunk, held); int64(len(p)) > limit {
		p = p[:limit]
	}
	n, err := m.src.Read(p)
	if n > 0 && m.transient != nil {
		if cerr := m.charge(held + int64(n)); cerr != nil {
			return 0, cerr
		}
	}
	return n, err
}

func (m *meter) held() int64 {
	if b, ok := m.dec.Buffered().(interface{ Len() int }); ok {
		return int64(b.Len())
	}
	return 0
}

func (m *meter) charge(window int64) error {
	bound := decoderBound(window)
	if bound <= m.peak {
		return nil
	}
	if err := m.transient(bound); err != nil {
		return err
	}
	m.peak = bound
	return nil
}

func increments(charge func(int64) error) func(int64) error {
	if charge == nil {
		return nil
	}
	var held int64
	return func(n int64) error {
		if n <= held {
			return nil
		}
		if err := charge(n - held); err != nil {
			return err
		}
		held = n
		return nil
	}
}

func ChargeJSONMetered(raw []byte, charge, transient, stack func(int64) error) error {
	w := newWalker(NewChargedDecoder(bytes.NewReader(raw), transient), charge, stack, false)
	if _, err := w.next(0); err != nil {
		return err
	}
	return w.flush()
}

type walker struct {
	dec         *json.Decoder
	charge      func(int64) error
	stack       func(int64) error
	stackLevels int
	pending     int64
	build       bool
}

func newWalker(dec *json.Decoder, charge, stack func(int64) error, build bool) *walker {
	return &walker{dec: dec, charge: charge, stack: stack, stackLevels: StackFreeLevels, build: build}
}

func (w *walker) chargeStack(depth int) error {
	if depth <= w.stackLevels || w.stack == nil {
		return nil
	}
	next := min(max(2*w.stackLevels, depth), MaxDepth)
	if err := w.stack(StackBound(next)); err != nil {
		return fmt.Errorf("batchvalues: charge refused: %w", err)
	}
	w.stackLevels = next
	return nil
}

func (w *walker) add(n int) error {
	w.pending += int64(n)
	if w.pending >= chargeBatch {
		return w.flush()
	}
	return nil
}

func (w *walker) flush() error {
	n := w.pending
	w.pending = 0
	if n == 0 || w.charge == nil {
		return nil
	}
	if err := w.charge(n); err != nil {
		return fmt.Errorf("batchvalues: charge refused: %w", err)
	}
	return nil
}

func (w *walker) value(tok json.Token, depth, maxKeys int) (interface{}, error) {
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			return w.object(depth+1, maxKeys)
		case '[':
			return w.array(depth + 1)
		}
		return nil, errUnexpectedEl
	case string:
		return t, w.add(ValueCost + len(t))
	case json.Number:
		return t, w.add(ValueCost + len(t))
	default:
		return t, w.add(ValueCost)
	}
}

func (w *walker) next(depth int) (interface{}, error) {
	tok, err := w.dec.Token()
	if err != nil {
		return nil, err
	}
	return w.value(tok, depth, 0)
}

func (w *walker) object(depth, maxKeys int) (interface{}, error) {
	if depth > MaxDepth {
		return nil, ErrMaxDepth
	}
	if err := w.chargeStack(depth); err != nil {
		return nil, err
	}
	if err := w.add(ValueCost); err != nil {
		return nil, err
	}
	var record map[string]interface{}
	if w.build {
		record = map[string]interface{}{}
	}
	keys := 0
	for w.dec.More() {
		keys++
		if maxKeys > 0 && keys > maxKeys {
			return nil, &LimitError{Kind: KindColumns, Max: maxKeys}
		}
		tok, err := w.dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errUnexpectedEl
		}
		cost := KeyCost + len(key)
		if keys == 1 {
			cost += MapGroupCost
		}
		if err := w.add(cost); err != nil {
			return nil, err
		}
		v, err := w.next(depth)
		if err != nil {
			return nil, err
		}
		if w.build {
			record[key] = v
		}
	}
	if _, err := w.dec.Token(); err != nil {
		return nil, err
	}
	if !w.build {
		return nil, nil
	}
	return record, nil
}

func (w *walker) array(depth int) (interface{}, error) {
	if depth > MaxDepth {
		return nil, ErrMaxDepth
	}
	if err := w.chargeStack(depth); err != nil {
		return nil, err
	}
	if err := w.add(ValueCost); err != nil {
		return nil, err
	}
	var items []interface{}
	if w.build {
		items = []interface{}{}
	}
	for w.dec.More() {
		v, err := w.next(depth)
		if err != nil {
			return nil, err
		}
		if w.build {
			items = append(items, v)
		}
	}
	if _, err := w.dec.Token(); err != nil {
		return nil, err
	}
	if !w.build {
		return nil, nil
	}
	return items, nil
}

func (w *walker) record(depth, maxKeys int) (map[string]interface{}, error) {
	tok, err := w.dec.Token()
	if err != nil {
		return nil, err
	}
	switch tok {
	case nil:
		return map[string]interface{}{}, w.add(ValueCost)
	case json.Delim('{'):
		v, err := w.object(depth+1, maxKeys)
		if err != nil {
			return nil, err
		}
		return v.(map[string]interface{}), nil
	}
	return nil, ErrNotObject
}

func DecodeValue(dec *json.Decoder, opts DecodeOptions) (interface{}, error) {
	w := newWalker(dec, opts.Charge, opts.Stack, true)
	v, err := w.next(0)
	if err != nil {
		return nil, err
	}
	if err := w.flush(); err != nil {
		return nil, err
	}
	return v, nil
}

func DecodeObject(dec *json.Decoder, opts DecodeOptions) (map[string]interface{}, error) {
	w := newWalker(dec, opts.Charge, opts.Stack, true)
	record, err := w.record(0, opts.MaxKeys)
	if err != nil {
		return nil, err
	}
	if err := w.flush(); err != nil {
		return nil, err
	}
	return record, nil
}

func DecodeArray(dec *json.Decoder, maxRecords int, opts DecodeOptions) ([]map[string]interface{}, error) {
	if maxRecords <= 0 {
		return nil, &LimitError{Kind: KindRecords, Max: maxRecords}
	}
	w := newWalker(dec, opts.Charge, opts.Stack, true)
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return []map[string]interface{}{}, nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return nil, ErrNotArray
	}
	if err := w.add(ValueCost); err != nil {
		return nil, err
	}
	records := make([]map[string]interface{}, 0)
	for dec.More() {
		if len(records) == maxRecords {
			return nil, &LimitError{Kind: KindRecords, Max: maxRecords}
		}
		record, err := w.record(1, opts.MaxKeys)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if err := w.flush(); err != nil {
		return nil, err
	}
	return records, nil
}

func ChargeJSON(raw []byte, charge func(int64) error) error {
	return ChargeJSONMetered(raw, charge, increments(charge), charge)
}
