package postgres

import (
	"context"
	"math"
	"reflect"
	"time"

	"github.com/prest/prest/v2/requestbudget"
)

const (
	sendScratchCap         = 512
	sendFrameBytes         = 64
	sendLenPrefix          = 4
	sendNamedValue         = 40
	sendBoxedValue         = 16
	sendIntWidth           = 20
	sendIntAlloc           = 24
	sendFloatWidth         = 344
	sendFloatAlloc         = 1024
	sendTimeWidth          = 64
	sendTimeAlloc          = 256
	sendFixedCost          = 16 << 10
	sendSmallMax           = 32 << 10
	sendPageSlack          = 8 << 10
	sendGrowThresh         = 256
	sendUnbounded    int64 = math.MaxInt64 / 4
	copyBufferCap          = 64 << 10
	copyFlushPending       = 63 << 10
	copyNullWidth          = 2
)

var timeType = reflect.TypeOf(time.Time{})

type sendValue struct {
	wire   int64
	encode int64
	piece  int64
	extra  int64
}

type sendBuffer struct {
	len, cap, peak int64
}

func sendAllocBound(n int64) int64 {
	if n <= 0 {
		return 0
	}
	if n <= sendSmallMax {
		return n + n/4 + 16
	}
	return n + sendPageSlack
}

func nextCap(need, old int64) int64 {
	if need > 2*old {
		return need
	}
	if old < sendGrowThresh {
		return 2 * old
	}
	c := old
	for c < need {
		c += (c + 3*sendGrowThresh) >> 2
	}
	return c
}

func (b *sendBuffer) observe(live int64) {
	b.peak = max(b.peak, live)
}

func (b *sendBuffer) appendOnce(n, live int64) {
	if b.len+n > b.cap {
		grown := sendAllocBound(nextCap(b.len+n, b.cap))
		b.observe(b.cap + grown + live)
		b.cap = grown
	}
	b.len += n
	b.observe(b.cap + live)
}

func (b *sendBuffer) appendBytewise(n, live int64) {
	for b.len+n > b.cap {
		grown := sendAllocBound(nextCap(b.cap+1, b.cap))
		b.observe(b.cap + grown + live)
		b.cap = grown
	}
	b.len += n
	b.observe(b.cap + live)
}

func sendValueOf(v any) (sendValue, bool) {
	if v == nil {
		return sendValue{}, true
	}
	switch x := v.(type) {
	case string:
		return textValue(int64(len(x)), 0), true
	case []byte:
		hex := sendAllocBound(2*int64(len(x)) + 2)
		return sendValue{wire: 2*int64(len(x)) + 2, encode: hex, piece: hex}, true
	case bool:
		return sendValue{wire: 5, encode: 8, piece: 8}, true
	case int64:
		return sendValue{wire: sendIntWidth, encode: sendIntAlloc, piece: sendIntAlloc}, true
	case float64:
		return sendValue{wire: sendFloatWidth, encode: sendFloatAlloc, piece: sendFloatAlloc}, true
	case time.Time:
		return sendValue{wire: sendTimeWidth, encode: sendTimeAlloc, piece: sendTimeAlloc}, true
	}
	return reflectValueOf(reflect.ValueOf(v))
}

func reflectValueOf(rv reflect.Value) (sendValue, bool) {
	switch rv.Kind() {
	case reflect.String:
		return textValue(int64(rv.Len()), sendBoxedValue), true
	case reflect.Bool:
		return sendValue{wire: 5, encode: 8, piece: 8, extra: sendBoxedValue}, true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return sendValue{wire: sendIntWidth, encode: sendIntAlloc, piece: sendIntAlloc, extra: sendBoxedValue}, true
	case reflect.Float32, reflect.Float64:
		return sendValue{wire: sendFloatWidth, encode: sendFloatAlloc, piece: sendFloatAlloc, extra: sendBoxedValue}, true
	case reflect.Struct:
		if rv.Type() == timeType {
			return sendValue{wire: sendTimeWidth, encode: sendTimeAlloc, piece: sendTimeAlloc, extra: sendBoxedValue}, true
		}
	}
	return sendValue{}, false
}

func textValue(n, extra int64) sendValue {
	hex := sendAllocBound(2*n + 2)
	return sendValue{wire: 2*n + 2, encode: sendAllocBound(n) + hex, piece: hex, extra: extra}
}

func withHeadroom(peak int64) int64 {
	if peak >= sendUnbounded/2 {
		return sendUnbounded
	}
	return peak + peak/4
}

func SendBound(params []any) int64 {
	b := sendBuffer{len: sendFrameBytes, cap: sendScratchCap}
	var extra int64
	for _, p := range params {
		v, ok := sendValueOf(p)
		if !ok {
			return sendUnbounded
		}
		b.observe(b.cap + v.encode)
		b.appendOnce(sendLenPrefix, 0)
		b.appendOnce(v.wire, v.piece)
		extra += v.extra
	}
	b.appendOnce(sendFrameBytes, 0)
	n := int64(len(params))
	return withHeadroom(b.peak + sendAllocBound(sendNamedValue*n) + extra + sendFixedCost)
}

func CopyRowBound(row []any) int64 {
	b := sendBuffer{len: copyFlushPending, cap: copyBufferCap}
	var extra int64
	for _, p := range row {
		v, ok := sendValueOf(p)
		if !ok {
			return sendUnbounded
		}
		switch x := p.(type) {
		case nil:
			b.appendOnce(copyNullWidth, 0)
		case []byte:
			b.observe(b.cap + 2*v.piece)
			b.appendBytewise(v.wire+1, 2*v.piece)
		default:
			if rv := reflect.ValueOf(x); rv.Kind() == reflect.String {
				b.appendBytewise(2*int64(rv.Len()), 0)
			} else {
				b.appendBytewise(v.wire, v.piece)
			}
		}
		b.appendOnce(1, 0)
		extra += v.extra
	}
	n := int64(len(row))
	return withHeadroom(b.peak + sendAllocBound(sendNamedValue*n) + extra + sendFixedCost)
}

func chargeSend(ctx context.Context, params []any) error {
	return requestbudget.ChargeTransient(requestbudget.From(ctx), SendBound(params))
}

func chargeCopyRow(ctx context.Context, row []any) error {
	return requestbudget.ChargeTransient(requestbudget.From(ctx), CopyRowBound(row))
}
