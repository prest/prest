package mysql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"

	"github.com/prest/prest/v2/requestbudget"
)

const (
	sendCachedMin           = 4 << 10
	sendCachedMax           = 256 << 10
	sendMaxPacket           = 64 << 20
	sendPacketHeader        = 5
	sendExecHeader          = 14
	sendLongDataHead        = 11
	sendLongDataMin         = 64
	sendNamedValue          = 40
	sendDriverValue         = 16
	sendBoxedValue          = 16
	sendIntWidth            = 20
	sendFloatWidth          = 24
	sendTimeWidth           = 40
	sendNullWidth           = 4
	sendLenEnc              = 9
	sendBinaryPrefix        = 9
	sendQuotePrefix         = 2
	sendFixedBinary         = 8
	sendFixedCost           = 16 << 10
	sendGrowThreshold       = 256
	sendUnbounded     int64 = math.MaxInt64 / 4
)

var (
	errSendCharge = errors.New("send charge refused")
	sendTimeType  = reflect.TypeOf(time.Time{})
)

type sendKind int

const (
	sendNil sendKind = iota
	sendText
	sendBytes
	sendBool
	sendInt
	sendFloat
	sendTime
)

type sendParam struct {
	kind  sendKind
	n     int64
	esc   int64
	boxed int64
}

var sendEscaped = []string{"\x00", "\n", "\r", "\x1a", "'", "\"", "\\"}

func sendEscapes(s string) int64 {
	var n int
	for _, e := range sendEscaped {
		n += strings.Count(s, e)
	}
	return int64(n)
}

func sendEscapesBytes(b []byte) int64 {
	var n int
	for _, e := range sendEscaped {
		n += bytes.Count(b, []byte(e))
	}
	return int64(n)
}

func sendParamOf(v any) (sendParam, bool) {
	switch x := v.(type) {
	case nil:
		return sendParam{kind: sendNil}, true
	case string:
		return sendParam{kind: sendText, n: int64(len(x)), esc: sendEscapes(x)}, true
	case []byte:
		return sendParam{kind: sendBytes, n: int64(len(x)), esc: sendEscapesBytes(x)}, true
	case json.RawMessage:
		return sendParam{kind: sendBytes, n: int64(len(x)), esc: sendEscapesBytes(x)}, true
	case bool:
		return sendParam{kind: sendBool}, true
	case int64:
		return sendParam{kind: sendInt}, true
	case float64:
		return sendParam{kind: sendFloat}, true
	case time.Time:
		return sendParam{kind: sendTime}, true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.String:
		return sendParam{kind: sendText, n: int64(rv.Len()), esc: sendEscapes(rv.String()), boxed: sendBoxedValue}, true
	case reflect.Bool:
		return sendParam{kind: sendBool, boxed: sendBoxedValue}, true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return sendParam{kind: sendInt, boxed: sendBoxedValue}, true
	case reflect.Float32, reflect.Float64:
		return sendParam{kind: sendFloat, boxed: sendBoxedValue}, true
	case reflect.Struct:
		if rv.Type() == sendTimeType {
			return sendParam{kind: sendTime, boxed: sendBoxedValue}, true
		}
	}
	return sendParam{}, false
}

func sendNextCap(need, old int64) int64 {
	if need > 2*old {
		return need
	}
	if old < sendGrowThreshold {
		return 2 * old
	}
	c := old
	for c < need {
		c += (c + 3*sendGrowThreshold) >> 2
	}
	return c
}

type sendBuffer struct {
	len, cap, held, peak int64
}

func (b *sendBuffer) observe(live int64) {
	b.peak = max(b.peak, live)
}

func (b *sendBuffer) replace(size, extra int64) {
	alloc := readAllocBound(size)
	b.observe(b.held + alloc + extra)
	b.held, b.cap = alloc, size
}

func (b *sendBuffer) grow(n, extra int64) {
	if b.len+n > b.cap {
		b.replace(sendNextCap(b.len+n, b.cap), extra)
	}
	b.len += n
}

func (b *sendBuffer) reserve(n, used int64) {
	if b.len+n > b.cap {
		b.replace(2*b.len+n, 0)
	}
	b.len += used
}

func interpolatePeak(query int64, params []sendParam, cached int64) (peak, length int64) {
	b := sendBuffer{cap: cached}
	seg := query / int64(len(params)+1)
	for _, p := range params {
		b.grow(seg, 0)
		switch p.kind {
		case sendNil:
			b.grow(sendNullWidth, 0)
		case sendText:
			b.grow(sendQuotePrefix, 0)
			b.reserve(2*p.n, p.n+p.esc)
		case sendBytes:
			b.grow(sendBinaryPrefix, 0)
			b.reserve(2*p.n, p.n+p.esc)
		case sendBool:
			b.grow(1, 0)
		case sendInt:
			b.grow(sendIntWidth, 0)
		case sendFloat:
			b.grow(sendFloatWidth, 0)
		case sendTime:
			b.grow(sendTimeWidth, 0)
		}
	}
	b.grow(query-seg*int64(len(params)), 0)
	text := readAllocBound(b.len)
	b.observe(b.held + text)
	b.observe(text + readAllocBound(b.len+sendPacketHeader))
	return b.peak, b.len
}

func preparePeak(query int64, params []sendParam, cached int64) int64 {
	count := int64(len(params))
	peak := readAllocBound(query + sendPacketHeader)
	pos := sendExecHeader + (count+7)/8 + 1 + 2*count
	dataCap, dataHeld := cached, int64(0)
	if pos >= cached {
		dataCap, dataHeld = pos, readAllocBound(pos)
		peak = max(peak, dataHeld)
	}
	values := sendBuffer{cap: dataCap - pos}
	longSize := max(sendMaxPacket/(count+1), sendLongDataMin)
	var long []int64
	for _, p := range params {
		switch p.kind {
		case sendText, sendBytes:
			if p.n >= longSize {
				long = append(long, p.n)
				continue
			}
			values.grow(sendLenEnc+p.n, dataHeld)
		case sendBool:
			values.grow(1, dataHeld)
		case sendInt, sendFloat:
			values.grow(sendFixedBinary, dataHeld)
		case sendTime:
			values.grow(1+sendTimeWidth, dataHeld)
		}
	}
	peak = max(peak, values.peak)
	if values.held > 0 {
		grown := readAllocBound(sendNextCap(pos+values.len, dataCap))
		peak = max(peak, dataHeld+values.held+grown)
		dataHeld = grown + values.held
	}
	for _, n := range long {
		peak = max(peak, dataHeld+readAllocBound(n)+readAllocBound(n+sendLongDataHead))
	}
	return peak
}

func SendBound(query string, params []any, prepare bool) int64 {
	parsed := make([]sendParam, len(params))
	var boxed int64
	for i, v := range params {
		p, ok := sendParamOf(v)
		if !ok {
			return sendUnbounded
		}
		parsed[i] = p
		boxed += p.boxed
	}
	q := int64(len(query))
	var peak int64
	for _, cached := range []int64{sendCachedMin, sendCachedMax} {
		prepared := preparePeak(q, parsed, cached)
		if prepare {
			peak = max(peak, prepared)
			continue
		}
		interp, length := interpolatePeak(q, parsed, cached)
		if length+4 > sendMaxPacket {
			interp = max(interp, prepared)
		}
		peak = max(peak, interp)
	}
	n := int64(len(params))
	total := peak + readAllocBound(sendNamedValue*n) + readAllocBound(sendDriverValue*n) + boxed + sendFixedCost
	if total >= sendUnbounded/2 {
		return sendUnbounded
	}
	return total + total/4
}

func (a *Adapter) prepares() bool {
	return a.cfg != nil && a.cfg.MySQLPrepare
}

func (a *Adapter) chargeSend(ctx context.Context, query string, params []any) error {
	if err := requestbudget.ChargeTransient(requestbudget.From(ctx), SendBound(query, params, a.prepares())); err != nil {
		return fmt.Errorf("%w: %w", errSendCharge, err)
	}
	return nil
}
