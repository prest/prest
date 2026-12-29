package sqlgen

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/requestbudget"
)

func (b *Builder) SetByRequest(r *http.Request, _ int) (string, []any, error) {
	columns, values, err := decodeRecord(r)
	if err != nil {
		return "", nil, err
	}
	return strings.Join(columns, "=?, ") + "=?", values, nil
}

func (b *Builder) ParseInsertRequest(r *http.Request) (string, string, []any, error) {
	columns, values, err := decodeRecord(r)
	if err != nil {
		return "", "", nil, err
	}
	return strings.Join(columns, ", "), placeholders(len(columns)), values, nil
}

func (b *Builder) ParseBatchInsertRequest(r *http.Request) (string, string, []any, error) {
	defer closeBody(r.Body)
	maxRecords := b.cfg.MaxBatchRecords()
	decoder, opts := bodyDecoder(r)
	records, err := batchvalues.DecodeArray(decoder, maxRecords, opts)
	if err != nil {
		return "", "", nil, err
	}
	if len(records) == 0 {
		return "", "", nil, errBodyEmpty
	}
	keys := unionKeys(records)
	if err := batchvalues.CheckCells(len(records), len(keys), maxRecords); err != nil {
		return "", "", nil, err
	}
	if err := batchvalues.ChargeCells(opts.Charge, len(records), len(keys)); err != nil {
		return "", "", nil, err
	}
	columns, err := quoteColumns(keys)
	if err != nil {
		return "", "", nil, err
	}
	if refuseRepeatedColumns(keys) != nil {
		for _, record := range records {
			if err := refuseRepeatedColumns(slices.Sorted(maps.Keys(record))); err != nil {
				return "", "", nil, err
			}
		}
	}
	values := make([]any, 0, len(records)*len(keys))
	rows := make([]string, len(records))
	slots := make([]string, len(keys))
	for n, record := range records {
		for i, key := range keys {
			value, present := record[key]
			if !present {
				values = append(values, batchvalues.DefaultValue{})
				slots[i] = "DEFAULT"
				continue
			}
			bound, err := bindBody(value, opts.Charge)
			if err != nil {
				return "", "", nil, err
			}
			values = append(values, bound)
			slots[i] = "?"
		}
		rows[n] = "(" + strings.Join(slots, ",") + ")"
	}
	return strings.Join(columns, ","), strings.Join(rows, ","), values, nil
}

func decodeRecord(r *http.Request) (columns []string, values []any, err error) {
	defer closeBody(r.Body)
	decoder, opts := bodyDecoder(r)
	record, err := batchvalues.DecodeObject(decoder, opts)
	if err != nil {
		return nil, nil, err
	}
	if len(record) == 0 {
		return nil, nil, errBodyEmpty
	}
	keys := slices.Sorted(maps.Keys(record))
	if columns, err = quoteColumns(keys); err != nil {
		return nil, nil, err
	}
	if err := refuseRepeatedColumns(keys); err != nil {
		return nil, nil, err
	}
	values = make([]any, len(keys))
	for i, key := range keys {
		if values[i], err = bindBody(record[key], opts.Charge); err != nil {
			return nil, nil, err
		}
	}
	return columns, values, nil
}

func bodyDecoder(r *http.Request) (*json.Decoder, batchvalues.DecodeOptions) {
	budget := requestbudget.From(r.Context())
	return batchvalues.NewChargedDecoder(r.Body, requestbudget.TransientFunc(budget)), batchvalues.DecodeOptions{
		MaxKeys: batchvalues.MaxColumns,
		Charge:  budget.Charge,
		Stack:   requestbudget.StackFunc(budget),
	}
}

func quoteColumns(keys []string) ([]string, error) {
	columns := make([]string, len(keys))
	for i, key := range keys {
		if strings.Contains(key, ".") {
			return nil, invalidIdentifier(key)
		}
		quoted, err := quoteRequestName(key)
		if err != nil {
			return nil, err
		}
		columns[i] = quoted
	}
	return columns, nil
}

func refuseRepeatedColumns(keys []string) error {
	seen := make(map[string]string, len(keys))
	for _, key := range keys {
		folded := strings.ToLower(key)
		if first, repeated := seen[folded]; repeated {
			return fmt.Errorf("%q and %q: %w", first, key, errRepeatedColumn)
		}
		seen[folded] = key
	}
	return nil
}

func unionKeys(records []map[string]any) []string {
	seen := map[string]struct{}{}
	for _, record := range records {
		for key := range record {
			seen[key] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func closeBody(body io.Closer) {
	if err := body.Close(); err != nil {
		slog.Error("close body", "err", err)
	}
}
