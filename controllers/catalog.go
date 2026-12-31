package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/config"
)

// CatalogHandler serves database, schema, and table listing endpoints.
type CatalogHandler struct {
	catalog      adapters.CatalogQuerier
	builder      adapters.RequestQueryBuilder
	executor     adapters.QueryExecutor
	db           adapters.DatabaseRegistry
	registry     adapters.Registry
	registryMode bool
	expose       config.ExposeConf
	perms        adapters.PermissionsChecker
	pgDB         string
	restrict     bool
	maxRows      int
}

func (h *CatalogHandler) ports(r *http.Request) (catalog adapters.CatalogQuerier, builder adapters.RequestQueryBuilder, executor adapters.QueryExecutor, db adapters.DatabaseRegistry, perms adapters.PermissionsChecker) {
	if a := GetAdapterForRequest(r, nil); a != nil {
		return a, a, a, a, a
	}
	return h.catalog, h.builder, h.executor, h.db, h.perms
}

func (h *CatalogHandler) bound(r *http.Request) *CatalogHandler {
	catalog, builder, executor, db, perms := h.ports(r)
	cp := *h
	cp.catalog, cp.builder, cp.executor, cp.db, cp.perms = catalog, builder, executor, db, perms
	return &cp
}

func (h *CatalogHandler) writeReadableTables(w http.ResponseWriter, r *http.Request, database string, body []byte, query listingQuery, window rowWindow) {
	rows, err := decodeJSONRows(body)
	if err != nil {
		jsonError(w, errCatalogFilter.Error(), http.StatusInternalServerError)
		return
	}
	h.writeWindow(w, r, window, query.apply(readableTableRows(h.perms, catalogRowDatabases(database, h.db), r, rows)))
}

func catalogRowDatabases(served string, db adapters.DatabaseRegistry) rowDatabases {
	if db == nil {
		return rowDatabases{served: served}
	}
	return rowDatabases{
		served:    served,
		physical:  func() string { return db.PhysicalName(served) },
		isServed:  servedBy(db),
		scoperFor: func(string) any { return db },
	}
}

func (h *CatalogHandler) writeReadableSchemas(w http.ResponseWriter, r *http.Request, schemaBody []byte, query listingQuery, window rowWindow) {
	schemaRows, err := decodeJSONRows(schemaBody)
	if err != nil {
		jsonError(w, errCatalogFilter.Error(), http.StatusInternalServerError)
		return
	}
	if len(schemaRows) == 0 {
		writeReadableRows(w, nil)
		return
	}
	ctx, cancel := listingContext(r)
	defer cancel()
	tables := h.executor.QueryCtx(ctx, strings.Join([]string{h.catalog.TableClause(), h.catalog.TableWhere(""), h.catalog.TableOrderBy("")}, " "))
	tableBody, err := listingResult(tables)
	if err != nil {
		writeStatementError(w, err, "", "", "", "")
		return
	}
	tableRows, err := decodeJSONRows(tableBody)
	if err != nil {
		jsonError(w, errCatalogFilter.Error(), http.StatusInternalServerError)
		return
	}
	readable := readableSchemaSet(h.perms, catalogRowDatabases(servedDatabase(h.registryMode, h.pgDB, h.db), h.db), r, tableRows)
	kept := make([]map[string]any, 0, len(schemaRows))
	for _, row := range schemaRows {
		if name, ok := schemaRowName(row); ok && readable[name] {
			kept = append(kept, row)
		}
	}
	h.writeWindow(w, r, window, query.apply(kept))
}

// NewCatalogHandler creates a CatalogHandler.
func NewCatalogHandler(deps Deps) *CatalogHandler {
	return &CatalogHandler{
		catalog:      deps.Catalog,
		builder:      deps.Builder,
		executor:     deps.Executor,
		db:           deps.DB,
		registry:     deps.AdapterRegistry,
		registryMode: deps.RegistryMode,
		expose:       deps.Expose,
		perms:        deps.Perms,
		pgDB:         deps.PGDatabase,
		restrict:     deps.AccessRestrict,
		maxRows:      deps.MaxRows,
	}
}

// databaseRow is one /databases entry in registry mode; same shape as the
// MCP list_databases tool.
type databaseRow struct {
	Datname      string `json:"datname"`
	Name         string `json:"name"`
	PhysicalName string `json:"physical_name"`
}

// listRegistryDatabases answers /databases from the configured aliases: a
// server catalog query would list databases no alias serves.
func (h *CatalogHandler) listRegistryDatabases(w http.ResponseWriter, r *http.Request) {
	window, err := h.listingWindow(r)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	aliases := append([]string(nil), h.registry.GetAll()...)
	sort.Strings(aliases)
	total := len(aliases)
	if window.offset < 0 || window.limit <= 0 || window.offset >= len(aliases) {
		aliases = nil
	} else {
		aliases = aliases[window.offset:min(len(aliases), window.offset+window.limit)]
	}
	rows := make([]databaseRow, 0, len(aliases))
	for _, alias := range aliases {
		var db adapters.DatabaseRegistry
		if a, err := h.registry.Get(alias); err == nil {
			db = a
		}
		rows = append(rows, databaseRow{Datname: alias, Name: alias, PhysicalName: physicalName(db, alias)})
	}
	body, err := json.Marshal(rows)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	h.markWindow(w, r, window, total)
	writeBody(w, body)
}

// ListDatabases lists all (or filter) databases.
func (h *CatalogHandler) ListDatabases(w http.ResponseWriter, r *http.Request) {
	if refuseCursor(w, r.URL.Query()) {
		return
	}
	if h.registryMode && h.registry != nil {
		h.listRegistryDatabases(w, r)
		return
	}
	h = h.bound(r)
	requestWhere, values, err := h.builder.WhereByRequest(r, 1)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	requestWhere = h.catalog.DatabaseWhere(requestWhere)

	query, hasCount := h.catalog.DatabaseClause(r)
	sqlDatabases := fmt.Sprint(query, requestWhere)

	distinct, err := h.builder.DistinctClause(r)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if distinct != "" {
		sqlDatabases = strings.Replace(sqlDatabases, "SELECT", distinct, 1)
	}

	order, err := h.builder.OrderByRequest(r)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	order = h.catalog.DatabaseOrderBy(order, hasCount)

	sqlDatabases = fmt.Sprint(sqlDatabases, order)

	page, err := h.builder.PaginateIfPossible(r)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	h.writePagedListing(w, r, fmt.Sprint(sqlDatabases, " ", page), values)
}

// ListSchemas lists all (or filter) schemas.
func (h *CatalogHandler) ListSchemas(w http.ResponseWriter, r *http.Request) {
	if refuseCursor(w, r.URL.Query()) {
		return
	}
	h = h.bound(r)
	if h.restrict {
		h.listReadableSchemas(w, r)
		return
	}
	sqlSchemas, values, err := h.schemaListingSQL(r)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	page, err := h.builder.PaginateIfPossible(r)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	h.writePagedListing(w, r, fmt.Sprint(sqlSchemas, " ", page), values)
}

func (h *CatalogHandler) writePagedListing(w http.ResponseWriter, r *http.Request, sql string, values []interface{}) {
	ctx, cancel := listingContext(r)
	defer cancel()
	read := pageRead{query: r.URL.Query(), maxRows: h.maxRows, run: func(ctx context.Context) adapters.Scanner {
		return h.executor.QueryCtx(ctx, sql, values...)
	}}
	page, err := read.probed(ctx)
	if err != nil {
		writeStatementError(w, err, "", "", "", "")
		return
	}
	if page.cut.more(page.body) {
		markTruncated(w, page.cut.capped)
		markNext(w, pageNumberLink(r.URL.Query(), h.maxRows))
	}
	writeBody(w, page.body)
}

func (h *CatalogHandler) schemaListingSQL(r *http.Request) (string, []interface{}, error) {
	requestWhere, values, err := h.builder.WhereByRequest(r, 1)
	if err != nil {
		return "", nil, err
	}

	sqlSchemas, hasCount := h.catalog.SchemaClause(r)
	if requestWhere != "" {
		sqlSchemas = fmt.Sprint(sqlSchemas, " WHERE ", requestWhere)
	}

	distinct, err := h.builder.DistinctClause(r)
	if err != nil {
		return "", nil, err
	}
	if distinct != "" {
		sqlSchemas = strings.Replace(sqlSchemas, "SELECT", distinct, 1)
	}

	order, err := h.builder.OrderByRequest(r)
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprint(sqlSchemas, h.catalog.SchemaOrderBy(order, hasCount)), values, nil
}

func (h *CatalogHandler) listReadableSchemas(w http.ResponseWriter, r *http.Request) {
	window, err := h.listingWindow(r)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	query, err := parseListingQuery(r.URL.Query(), columnsFor(listingSchemasRoute))
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	sqlSchemas, hasCount := h.catalog.SchemaClause(permissionRequest(r))
	ctx, cancel := listingContext(r)
	defer cancel()
	sc := h.executor.QueryCtx(ctx, fmt.Sprint(sqlSchemas, h.catalog.SchemaOrderBy("", hasCount)))
	body, err := listingResult(sc)
	if err != nil {
		writeStatementError(w, err, "", "", "", "")
		return
	}
	h.writeReadableSchemas(w, r, body, query, window)
}

// ListTables lists all (or filter) tables.
func (h *CatalogHandler) ListTables(w http.ResponseWriter, r *http.Request) {
	if refuseCursor(w, r.URL.Query()) {
		return
	}
	h = h.bound(r)
	window, err := h.listingWindow(r)
	if err != nil {
		err = fmt.Errorf("could not perform PaginateIfPossible: %v", err)
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	query, err := parseListingQuery(r.URL.Query(), columnsFor(listingTablesRoute))
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	sqlTables := strings.Join([]string{h.catalog.TableClause(), h.catalog.TableWhere(""), h.catalog.TableOrderBy("")}, " ")
	ctx, cancel := listingContext(r)
	defer cancel()
	sc := h.executor.QueryCtx(ctx, sqlTables)
	body, err := listingResult(sc)
	if err != nil {
		writeStatementError(w, err, "", "", "", "")
		return
	}
	h.writeReadableTables(w, r, servedDatabase(h.registryMode, h.pgDB, h.db), body, query, window)
}

func (h *CatalogHandler) listingWindow(r *http.Request) (rowWindow, error) {
	return requestRowWindow(r, config.EffectiveMaxRows(h.maxRows))
}

// ListTablesByDatabaseAndSchema lists tables for a database and schema.
func (h *CatalogHandler) ListTablesByDatabaseAndSchema(w http.ResponseWriter, r *http.Request) {
	if !h.expose.TableListingAllowed() {
		jsonError(w, errUnauthorizedListing.Error(), http.StatusUnauthorized)
		return
	}
	h = h.bound(r)
	vars := pathVars(r)
	database := vars["database"]
	schema := vars["schema"]

	if err := validateDatabase(database, h.db); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	if err := validateSchema(r, database, schema); err != nil {
		jsonError(w, err.Error(), http.StatusNotFound)
		return
	}

	if !validatePathSegments(database, schema) {
		jsonError(w, "invalid identifier in path", http.StatusBadRequest)
		return
	}
	if refuseCursor(w, r.URL.Query()) {
		return
	}

	window, err := h.listingWindow(r)
	if err != nil {
		err = fmt.Errorf("could not perform PaginateIfPossible: %v", err)
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	query, err := parseListingQuery(r.URL.Query(), columnsFor(listingSchemaTablesRoute))
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	sqlSchemaTables := fmt.Sprint(h.catalog.SchemaTablesClause(), h.catalog.SchemaTablesWhere(""), h.catalog.SchemaTablesOrderBy(""))

	ctx, cancel := requestContext(r, database)
	defer cancel()

	sc := h.executor.QueryCtx(ctx, sqlSchemaTables, database, schema)
	body, err := listingResult(sc)
	if err != nil {
		writeStatementError(w, err, "", "", "", "")
		return
	}
	h.writeReadableTables(w, r, database, body, query, window)
}
