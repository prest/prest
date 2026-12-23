package controllers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/internal/logsafe"
)

const (
	listingPageParam       = "_page"
	listingPageSizeParam   = "_page_size"
	listingDefaultPageSize = 10
)

var errCatalogFilter = errors.New("could not filter catalog rows")

type rowWindow struct {
	offset int
	limit  int
	paged  bool
}

func requestRowWindow(r *http.Request) (rowWindow, error) {
	offset, limit, paged, err := pageWindow(r)
	return rowWindow{offset: offset, limit: limit, paged: paged}, err
}

func (w rowWindow) apply(rows []map[string]any) []map[string]any {
	return pageRows(rows, w.offset, w.limit, w.paged)
}

func firstStringKey(row map[string]any, keys ...string) (string, bool) {
	for _, key := range keys {
		value, present := row[key]
		if !present {
			continue
		}
		s, isString := value.(string)
		return s, isString && s != ""
	}
	return "", false
}

func tableIdentity(row map[string]any) (schema, table string, ok bool) {
	schema, schemaOK := firstStringKey(row, "schema", "schemaname", "schema_name")
	table, tableOK := firstStringKey(row, "name", "tablename", "table_name")
	if !schemaOK || !tableOK {
		return "", "", false
	}
	return schema, table, true
}

func schemaRowName(row map[string]any) (string, bool) {
	return firstStringKey(row, "schema_name", "schema", "nspname")
}

func tableReadable(perms adapters.PermissionsChecker, r *http.Request, database, schema, table string) bool {
	if perms == nil || schema == "" || table == "" {
		return false
	}
	return perms.TablePermissions(database, schema, table, "read", currentUserName(r))
}

func tableDataReadable(perms adapters.PermissionsChecker, r, permReq *http.Request, database, schema, table string) bool {
	if !tableReadable(perms, r, database, schema, table) {
		return false
	}
	fields, err := perms.FieldsPermissions(permReq, database, schema, table, "read", currentUserName(r))
	return err == nil && len(fields) > 0
}

type rowDatabases struct {
	served    string
	physical  func() string
	isServed  func(name string) bool
	scoperFor func(name string) any
}

func servedBy(db adapters.DatabaseRegistry) func(string) bool {
	return func(name string) bool {
		return db != nil && db.IsRegistered(name)
	}
}

func rowDatabaseName(row map[string]any) (string, bool) {
	for _, key := range []string{"database", "catalog_name"} {
		value, present := row[key]
		if !present {
			continue
		}
		name, isString := value.(string)
		return name, isString
	}
	return "", true
}

func (rd rowDatabases) resolve(row map[string]any) (string, bool) {
	database, ok := rowDatabaseName(row)
	if !ok {
		return "", false
	}
	if database, ok = rd.canonical(database); !ok {
		return "", false
	}
	schema, _ := firstStringKey(row, "schema", "schemaname", "schema_name")
	if !schemaScopeAllows(rd.scoper(database), database, schema) {
		return "", false
	}
	return database, true
}

func (rd rowDatabases) canonical(database string) (string, bool) {
	switch {
	case database == "" || database == rd.served:
		return rd.served, true
	case rd.physical != nil && database == rd.physical():
		return rd.served, true
	case rd.isServed != nil && rd.isServed(database):
		return database, true
	}
	return "", false
}

func (rd rowDatabases) scoper(database string) any {
	if rd.scoperFor == nil {
		return nil
	}
	return rd.scoperFor(database)
}

func readableTableRows(perms adapters.PermissionsChecker, rd rowDatabases, r *http.Request, rows []map[string]any) []map[string]any {
	kept := make([]map[string]any, 0, len(rows))
	permReq := permissionRequest(r)
	for _, row := range rows {
		schema, table, ok := tableIdentity(row)
		if !ok {
			continue
		}
		if database, ok := rd.resolve(row); ok && tableDataReadable(perms, r, permReq, database, schema, table) {
			kept = append(kept, row)
		}
	}
	return kept
}

func readableSchemaSet(perms adapters.PermissionsChecker, rd rowDatabases, r *http.Request, tableRows []map[string]any) map[string]bool {
	schemas := make(map[string]bool)
	for _, row := range readableTableRows(perms, rd, r, tableRows) {
		schema, _, _ := tableIdentity(row)
		schemas[schema] = true
	}
	return schemas
}

func pageWindow(r *http.Request) (offset, limit int, paged bool, err error) {
	values := r.URL.Query()
	pages, ok := values[listingPageParam]
	if !ok || len(pages) == 0 {
		return 0, 0, false, nil
	}
	page, err := strconv.Atoi(pages[0])
	if err != nil {
		return 0, 0, false, err
	}
	size, err := pageSizeParam(values)
	if err != nil {
		return 0, 0, false, err
	}
	return safeOffset(page, size), size, true, nil
}

func pageSizeParam(values url.Values) (int, error) {
	size := listingDefaultPageSize
	if sizes, ok := values[listingPageSizeParam]; ok && len(sizes) > 0 {
		var err error
		if size, err = strconv.Atoi(sizes[0]); err != nil {
			return 0, err
		}
	}
	if size < 0 {
		return 0, fmt.Errorf("invalid page size: %d", size)
	}
	return size, nil
}

func safeOffset(page, size int) int {
	if page < 1 {
		page = 1
	}
	skipped := page - 1
	if size > 0 && skipped > math.MaxInt/size {
		return math.MaxInt
	}
	return skipped * size
}

func pageRows(rows []map[string]any, offset, limit int, paged bool) []map[string]any {
	if !paged {
		if rows == nil {
			return []map[string]any{}
		}
		return rows
	}
	if offset < 0 || limit <= 0 || offset >= len(rows) {
		return []map[string]any{}
	}
	end := len(rows)
	if limit < end-offset {
		end = offset + limit
	}
	return rows[offset:end]
}

func listingRows(sc adapters.Scanner) []byte {
	if sc == nil {
		return []byte("[]")
	}
	if err := sc.Err(); err != nil {
		slog.Error("catalog listing query failed", "err", logsafe.Error(err))
		return []byte("[]")
	}
	return sc.Bytes()
}

func writeReadableRows(w http.ResponseWriter, rows []map[string]any) {
	if rows == nil {
		rows = []map[string]any{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rows); err != nil {
		jsonError(w, errCatalogFilter.Error(), http.StatusInternalServerError)
		return
	}
	writeBody(w, bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
}

func servedDatabase(registryMode bool, pgDB string, db adapters.DatabaseRegistry) string {
	if registryMode {
		if db == nil {
			return ""
		}
		return db.GetDatabase()
	}
	if pgDB != "" {
		return pgDB
	}
	if db != nil {
		return db.GetDatabase()
	}
	return ""
}
