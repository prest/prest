package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/internal/logsafe"
	"github.com/prest/prest/v2/requestbudget"

	"github.com/structy/log"
)

// errUnexpectedResponseShape is returned when a write response is neither a row
// object nor an array of row objects, so its columns cannot be filtered.
var errUnexpectedResponseShape = errors.New("unexpected write response shape")

var errInvalidResponseJSON = errors.New("write response is not valid JSON")

const (
	filterChargeQuarters int64 = 5
	filterChargeSlack    int64 = 16 << 10
)

type filterReserve struct {
	mu       sync.Mutex
	inner    requestbudget.Charger
	largest  int64
	reserved int64
}

func filterChargeBound(n int64) int64 {
	if n <= 0 {
		return filterChargeSlack
	}
	if n > (math.MaxInt64-filterChargeSlack)/filterChargeQuarters*4 {
		return math.MaxInt64
	}
	return n/4*filterChargeQuarters + (n%4*filterChargeQuarters+3)/4 + filterChargeSlack
}

func saturatingAdd(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func (f *filterReserve) Charge(n int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n <= f.largest {
		return f.inner.Charge(n)
	}
	bound := filterChargeBound(n)
	if err := f.inner.Charge(saturatingAdd(n, bound-f.reserved)); err != nil {
		return err
	}
	f.largest = n
	f.reserved = bound
	return nil
}

func (f *filterReserve) ChargeTransient(n int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return requestbudget.ChargeTransient(f.inner, n)
}

func (f *filterReserve) ChargeStack(n int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return requestbudget.ChargeStack(f.inner, n)
}

func (f *filterReserve) covers(n int) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reserved >= filterChargeBound(int64(n))
}

func reserveFilter(ctx context.Context, r *http.Request, all bool) (context.Context, *filterReserve) {
	if all {
		return ctx, nil
	}
	inner, ok := requestbudget.Lookup(r.Context())
	if !ok {
		return ctx, nil
	}
	res := &filterReserve{inner: inner}
	return requestbudget.With(ctx, res), res
}

// rejectUnwritableFields writes 400 and returns true when the request body sets
// a column outside the caller's write allowlist (GHSA-h25q-9rmj-646h). An empty
// allowlist (no fields configured) or "*" leaves the write unrestricted. batch
// selects the BatchInsert body (an array of records).
func (h *CRUDHandler) rejectUnwritableFields(w http.ResponseWriter, r *http.Request, database, schema, table string, batch bool) bool {
	// permissionRequest strips the query so _select/_join cannot change the allowlist.
	allowed, err := h.perms.FieldsPermissions(permissionRequest(r), database, schema, table, "write", currentUserName(r))
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return true
	}
	if len(allowed) == 0 || containsString(allowed, "*") {
		return false
	}
	keys, err := bodyKeys(r, batch, h.maxBatchRecords)
	if writeBatchLimit(w, err) {
		return true
	}
	if err != nil {
		jsonError(w, fmt.Sprintf("could not parse request body: %v", err), http.StatusBadRequest)
		return true
	}
	for _, key := range keys {
		if !containsString(allowed, key) {
			jsonError(w, fmt.Sprintf("column %q is not writable on this table", key), http.StatusBadRequest)
			return true
		}
	}
	return false
}

// bodyKeys returns the sorted top-level keys of the JSON body (every record's
// for a batch) and restores r.Body so the query builder decodes the same bytes.
// It decodes only the first JSON value, exactly like the builders, so no key the
// builder sees can be skipped here.
func bodyKeys(r *http.Request, batch bool, maxRecords int) ([]string, error) {
	charger := requestbudget.From(r.Context())
	buf, err := batchvalues.ReadAllCharged(r.Body, charger.Charge, requestbudget.TransientFunc(charger))
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(buf))

	opts := batchvalues.DecodeOptions{MaxKeys: batchvalues.MaxColumns, Charge: charger.Charge, Stack: requestbudget.StackFunc(charger)}
	var records []map[string]interface{}
	dec := batchvalues.NewChargedDecoder(bytes.NewReader(buf), requestbudget.TransientFunc(charger))
	if batch {
		records, err = batchvalues.DecodeArray(dec, maxRecords, opts)
	} else {
		var record map[string]interface{}
		record, err = batchvalues.DecodeObject(dec, opts)
		records = append(records, record)
	}
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var keys []string
	for _, record := range records {
		for key := range record {
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	sort.Strings(keys) // deterministic error message
	return keys, nil
}

func writeBatchLimit(w http.ResponseWriter, err error) bool {
	var limitErr *batchvalues.LimitError
	if !errors.As(err, &limitErr) {
		return false
	}
	jsonError(w, limitErr.Error(), http.StatusRequestEntityTooLarge)
	return true
}

// readableColumns returns the columns a write response may echo. all is true
// when nothing needs filtering (restrict off, or read fields "*"). A caller with
// no read grant gets an empty list: FieldsFor returns "*" for an op the rule does
// not grant, so the table-level read check must come first.
func (h *CRUDHandler) readableColumns(r *http.Request, database, schema, table string) (columns []string, all bool, err error) {
	user := currentUserName(r)
	if !h.perms.TablePermissions(database, schema, table, "read", user) {
		return nil, false, nil
	}
	fields, err := h.perms.FieldsPermissions(permissionRequest(r), database, schema, table, "read", user)
	if err != nil {
		return nil, false, err
	}
	if containsString(fields, "*") {
		return nil, true, nil
	}
	return fields, false, nil
}

// returningColumns is readableColumns for Update and Delete: only a RETURNING
// response carries row data, a bare rows_affected count needs no filtering.
func (h *CRUDHandler) returningColumns(r *http.Request, database, schema, table, returningSyntax string) (columns []string, all bool, err error) {
	if returningSyntax == "" {
		return nil, true, nil
	}
	return h.readableColumns(r, database, schema, table)
}

// writeFiltered writes body with status, first removing every column outside
// columns from the row object(s) it carries unless all is set. A body that
// cannot be filtered is never sent: the write already ran, so this answers 500
// rather than risk echoing an unreadable column.
func writeFiltered(w http.ResponseWriter, status int, body []byte, columns []string, all bool, res *filterReserve) {
	if !all {
		if !res.covers(len(body)) {
			slog.Debug("write answer filtered without a reserve", "bytes", len(body))
		}
		filtered, err := filterColumns(body, columns)
		if err != nil {
			log.Errorln(logsafe.Error(err))
			jsonError(w, "could not filter response columns", http.StatusInternalServerError)
			return
		}
		body = filtered
	}
	w.WriteHeader(status)
	writeBody(w, body)
}

// filterColumns keeps only the listed keys of a row object or an array of row
// objects, preserving key order and each value's exact bytes (numbers, nested
// JSON). Empty input and JSON null pass through; any other shape is an error.
func filterColumns(body []byte, columns []string) ([]byte, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return body, nil
	}
	if !json.Valid(body) {
		return nil, errInvalidResponseJSON
	}
	i := skipSpace(body, 0)
	switch body[i] {
	case 'n', '{', '[':
	default:
		return nil, errUnexpectedResponseShape
	}
	out := make([]byte, 0, len(body))
	var scratch []byte
	switch body[i] {
	case 'n':
		out = append(out, "null"...)
	case '{':
		filterObject(body, i+1, &out, columns, &scratch)
	case '[':
		out = append(out, '[')
		i = skipSpace(body, i+1)
		for n := 0; body[i] != ']'; n++ {
			if body[i] != '{' {
				return nil, errUnexpectedResponseShape
			}
			if n > 0 {
				out = append(out, ',')
			}
			i = skipSpace(body, filterObject(body, i+1, &out, columns, &scratch))
			if body[i] == ',' {
				i = skipSpace(body, i+1)
			}
		}
		out = append(out, ']')
	}
	return out, nil
}

// filterObject copies the members of the object whose opening brace dec has
// just read, keeping only the listed keys, and consumes its closing brace.
func filterObject(body []byte, i int, out *[]byte, columns []string, scratch *[]byte) int {
	*out = append(*out, '{')
	first := true
	for i = skipSpace(body, i); body[i] != '}'; i = skipSpace(body, i) {
		keyStart := i
		i = skipString(body, i)
		key := body[keyStart:i]
		valueStart := skipSpace(body, skipSpace(body, i)+1)
		i = skipValue(body, valueStart)
		value := body[valueStart:i]
		if i = skipSpace(body, i); body[i] == ',' {
			i++
		}
		if !keyListed(key, columns, scratch) {
			continue
		}
		if !first {
			*out = append(*out, ',')
		}
		first = false
		*out = append(*out, key...)
		*out = append(*out, ':')
		*out = append(*out, value...)
	}
	*out = append(*out, '}')
	return i + 1
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

func skipString(b []byte, i int) int {
	for i++; b[i] != '"'; i++ {
		if b[i] == '\\' {
			i++
		}
	}
	return i + 1
}

func skipValue(b []byte, i int) int {
	switch b[i] {
	case '"':
		return skipString(b, i)
	case '{', '[':
		depth := 0
		for {
			switch b[i] {
			case '"':
				i = skipString(b, i)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
			i++
			if depth == 0 {
				return i
			}
		}
	}
	for i < len(b) && b[i] != ',' && b[i] != '}' && b[i] != ']' && skipSpace(b, i) == i {
		i++
	}
	return i
}

func keyListed(raw []byte, columns []string, scratch *[]byte) bool {
	key := raw[1 : len(raw)-1]
	if bytes.IndexByte(key, '\\') >= 0 || !utf8.Valid(key) {
		*scratch = appendUnquoted((*scratch)[:0], key)
		key = *scratch
	}
	for _, c := range columns {
		if string(key) == c {
			return true
		}
	}
	return false
}

func appendUnquoted(dst, s []byte) []byte {
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\':
			e := s[i+1]
			i += 2
			switch e {
			case 'b':
				dst = append(dst, '\b')
			case 'f':
				dst = append(dst, '\f')
			case 'n':
				dst = append(dst, '\n')
			case 'r':
				dst = append(dst, '\r')
			case 't':
				dst = append(dst, '\t')
			case 'u':
				r := hex4(s[i:])
				i += 4
				if utf16.IsSurrogate(r) {
					if i+6 <= len(s) && s[i] == '\\' && s[i+1] == 'u' {
						if d := utf16.DecodeRune(r, hex4(s[i+2:])); d != utf8.RuneError {
							dst = utf8.AppendRune(dst, d)
							i += 6
							continue
						}
					}
					r = utf8.RuneError
				}
				dst = utf8.AppendRune(dst, r)
			default:
				dst = append(dst, e)
			}
		case c < utf8.RuneSelf:
			dst = append(dst, c)
			i++
		default:
			r, size := utf8.DecodeRune(s[i:])
			if r == utf8.RuneError && size == 1 {
				dst = utf8.AppendRune(dst, utf8.RuneError)
			} else {
				dst = append(dst, s[i:i+size]...)
			}
			i += size
		}
	}
	return dst
}

func hex4(s []byte) rune {
	var r rune
	for _, c := range s[:4] {
		switch {
		case c >= '0' && c <= '9':
			c -= '0'
		case c >= 'a' && c <= 'f':
			c = c - 'a' + 10
		default:
			c = c - 'A' + 10
		}
		r = r<<4 | rune(c)
	}
	return r
}
