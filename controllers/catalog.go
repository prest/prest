package controllers

import (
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
	writeReadableRows(w, window.apply(query.apply(readableTableRows(h.perms, catalogRowDatabases(database, h.db), r, rows))))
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
	tables := h.executor.Query(strings.Join([]string{h.catalog.TableClause(), h.catalog.TableWhere(""), h.catalog.TableOrderBy("")}, " "))
	tableRows, err := decodeJSONRows(listingRows(tables))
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
	writeReadableRows(w, window.apply(query.apply(kept)))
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
func (h *CatalogHandler) listRegistryDatabases(w http.ResponseWriter) {
	aliases := append([]string(nil), h.registry.GetAll()...)
	sort.Strings(aliases)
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
	writeBody(w, body)
}

// ListDatabases lists all (or filter) databases.
func (h *CatalogHandler) ListDatabases(w http.ResponseWriter, r *http.Request) {
	if h.registryMode && h.registry != nil {
		h.listRegistryDatabases(w)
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

	sqlDatabases = fmt.Sprint(sqlDatabases, " ", page)
	sc := h.executor.Query(sqlDatabases, values...)
	if err := sc.Err(); err != nil {
		writeStatementError(w, err, "", "", "", "")
		return
	}
	writeBody(w, sc.Bytes())
}

// ListSchemas lists all (or filter) schemas.
func (h *CatalogHandler) ListSchemas(w http.ResponseWriter, r *http.Request) {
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

	sc := h.executor.Query(fmt.Sprint(sqlSchemas, " ", page), values...)
	if err := sc.Err(); err != nil {
		writeStatementError(w, err, "", "", "", "")
		return
	}
	writeBody(w, sc.Bytes())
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
	sc := h.executor.Query(fmt.Sprint(sqlSchemas, h.catalog.SchemaOrderBy("", hasCount)))
	h.writeReadableSchemas(w, r, listingRows(sc), query, window)
}

// ListTables lists all (or filter) tables.
func (h *CatalogHandler) ListTables(w http.ResponseWriter, r *http.Request) {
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
	sc := h.executor.Query(sqlTables)
	h.writeReadableTables(w, r, servedDatabase(h.registryMode, h.pgDB, h.db), listingRows(sc), query, window)
}

func (h *CatalogHandler) listingWindow(r *http.Request) (rowWindow, error) {
	if _, err := h.builder.PaginateIfPossible(r); err != nil {
		return rowWindow{}, err
	}
	return requestRowWindow(r)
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
	h.writeReadableTables(w, r, database, listingRows(sc), query, window)
}
