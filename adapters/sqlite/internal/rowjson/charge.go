package rowjson

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/prest/prest/v2/requestbudget"
)

const (
	readScanCost       = 512
	readScanColumnCost = 256
	readRowCost        = 48
	readColumnCost     = 112
	readHeaderBytes    = 16
	readFixedCost      = 64
	readJSONScanCost   = 256

	sendQueryCopies = 2
	sendValueCopies = 3
	sendParamCost   = 64
	sendFixedCost   = 16 << 10
)

var (
	errReadBackCharge = errors.New("read-back charge refused")
	errSendCharge     = errors.New("send charge refused")
)

func NoCharge(int64) error { return nil }

func ReadBack(ctx context.Context) func(int64) error {
	c := requestbudget.From(ctx)
	return func(n int64) error {
		if err := c.Charge(n); err != nil {
			return fmt.Errorf("%w: %w", errReadBackCharge, err)
		}
		return nil
	}
}

func ChargeSend(ctx context.Context, query string, params []any) error {
	if err := requestbudget.ChargeTransient(requestbudget.From(ctx), sendBound(query, params)); err != nil {
		return fmt.Errorf("%w: %w", errSendCharge, err)
	}
	return nil
}

func sendBound(query string, params []any) int64 {
	total := int64(sendFixedCost) + sendQueryCopies*int64(len(query)) + sendParamCost*int64(len(params))
	for _, p := range params {
		total += sendValueCopies * payloadLen(p)
	}
	return total
}

func payloadLen(v any) int64 {
	switch x := v.(type) {
	case string:
		return int64(len(x))
	case []byte:
		return int64(len(x))
	case json.Number:
		return int64(len(x))
	case json.RawMessage:
		return int64(len(x))
	default:
		return 0
	}
}

func valueCost(v any, kind string) int64 {
	switch x := v.(type) {
	case []byte:
		n := int64(len(x))
		return readAllocBound(n) + 2*readAllocBound(2*n+2) + readHeaderBytes
	case string:
		cost := 2*readAllocBound(int64(len(x))) + readHeaderBytes
		if isJSONType(kind) {
			cost += readJSONScanCost
		}
		return cost
	default:
		return readFixedCost
	}
}

func rowCost(vals []any, kinds []string) int64 {
	need := int64(readRowCost) + readColumnCost*int64(len(vals))
	for i, v := range vals {
		need += valueCost(v, kinds[i])
	}
	return need
}
