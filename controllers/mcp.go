package controllers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/helpers"
	"github.com/prest/prest/v2/queryguard"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/prest/prest/v2/rowbudget"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	// mcpProtocolVersion is the version reported by the GET discovery payload.
	mcpProtocolVersion = "0.1"
	// mcpLatestProtocolVersion is the newest MCP protocol revision answered by
	// initialize when the client requests one this server does not support.
	mcpLatestProtocolVersion = "2025-06-18"
	mcpServerName            = "prest"
	mcpSelectPrefix          = "prest.select."
	mcpArgsBufferPerByte     = 12
	mcpArgsBufferBase        = 64 << 10
	mcpArgsTreeFactor        = 20
	mcpMaxRows               = 100
	mcpTracerName            = "github.com/prest/prest/v2/controllers/mcp"
)

// MCPHandler serves a read-only MCP-style HTTP endpoint.
type MCPHandler struct {
	catalog      adapters.CatalogQuerier
	builder      adapters.RequestQueryBuilder
	executor     adapters.QueryExecutor
	dialect      adapters.Dialect
	registry     adapters.Registry
	db           adapters.DatabaseRegistry
	registryMode bool
	perms        adapters.PermissionsChecker
	pgDB         string
	expose       config.ExposeConf
	maxRows      int
	queryGuard   QueryGuard
}

func (h *MCPHandler) rowCap() int {
	return config.EffectiveMaxRows(h.maxRows)
}

func (h *MCPHandler) selectLimit() int {
	return min(mcpMaxRows, h.rowCap())
}

func capRows(rows []map[string]any, limit int) []map[string]any {
	if len(rows) > limit {
		return rows[:limit]
	}
	return rows
}

// NewMCPHandler creates an MCPHandler.
func NewMCPHandler(deps Deps) *MCPHandler {
	return &MCPHandler{
		catalog:      deps.Catalog,
		builder:      deps.Builder,
		executor:     deps.Executor,
		dialect:      deps.Dialect,
		registry:     deps.AdapterRegistry,
		db:           deps.DB,
		registryMode: deps.RegistryMode,
		perms:        deps.Perms,
		pgDB:         deps.PGDatabase,
		expose:       deps.Expose,
		maxRows:      deps.MaxRows,
		queryGuard:   deps.QueryGuard,
	}
}

// mcpBackend is the catalog, executor and dialect serving one database alias.
type mcpBackend struct {
	catalog  adapters.CatalogQuerier
	executor adapters.QueryExecutor
	dialect  adapters.Dialect
	perms    adapters.PermissionsChecker
}

// backend returns the adapter registered for database so mixed-engine setups
// build and run SQL on the right engine. Unregistered aliases and handlers
// without a registry fall back to the defaults from Deps.
func (h *MCPHandler) backend(database string) mcpBackend {
	if a, err := GetAdapterFromRegistry(h.registry, database); err == nil {
		// Dialect is optional; without it fall back to the default so
		// selectTable can still report errMCPDialectMissing when both are nil.
		dialect, ok := a.(adapters.Dialect)
		if !ok {
			dialect = h.dialect
		}
		return mcpBackend{catalog: a, executor: a, dialect: dialect, perms: a}
	}
	return mcpBackend{catalog: h.catalog, executor: h.executor, dialect: h.dialect, perms: h.perms}
}

// Handler returns an http.HandlerFunc for route registration.
func (h *MCPHandler) Handler() http.HandlerFunc {
	return h.ServeHTTP
}

// ServeHTTP returns discovery data on GET and handles JSON-RPC style calls on POST.
func (h *MCPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		payload, err := h.discover(r)
		if errors.Is(err, dberr.ErrTooManyRows) {
			jsonError(w, dberr.ErrTooManyRows.Error(), http.StatusBadRequest)
			return
		}
		h.writeJSON(w, http.StatusOK, payload)
	case http.MethodPost:
		h.handleRPC(w, r)
	default:
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

type mcpDiscoveryPayload struct {
	Name         string    `json:"name"`
	Protocol     string    `json:"protocol"`
	Endpoint     string    `json:"endpoint"`
	Description  string    `json:"description"`
	Tools        []mcpTool `json:"tools"`
	Capabilities any       `json:"capabilities,omitempty"`
}

type mcpJSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpJSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpError       `json:"error,omitempty"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpSelectArgs struct {
	Database string         `json:"database"`
	Schema   string         `json:"schema"`
	Table    string         `json:"table"`
	Limit    int            `json:"limit"`
	Offset   int            `json:"offset"`
	Columns  []string       `json:"columns"`
	OrderBy  []string       `json:"order_by"`
	Filters  map[string]any `json:"filters"`
}

type mcpDescribeArgs struct {
	Database string `json:"database"`
	Schema   string `json:"schema"`
	Table    string `json:"table"`
}

type mcpListSchemasArgs struct {
	Database string `json:"database"`
}

type mcpListTablesArgs struct {
	Database string `json:"database"`
	Schema   string `json:"schema"`
}

type mcpColumn struct {
	Name         string `json:"name"`
	DataType     string `json:"data_type,omitempty"`
	Nullable     bool   `json:"nullable"`
	MaxLength    string `json:"max_length,omitempty"`
	Generated    bool   `json:"generated,omitempty"`
	Updatable    bool   `json:"updatable,omitempty"`
	DefaultValue string `json:"default_value,omitempty"`
	Position     int    `json:"position,omitempty"`
}

type mcpTableRef struct {
	Database string
	Schema   string
	Table    string
	Type     string
}

type mcpSelectResult struct {
	Database string           `json:"database"`
	Schema   string           `json:"schema"`
	Table    string           `json:"table"`
	Columns  []string         `json:"columns,omitempty"`
	Rows     []map[string]any `json:"rows"`
	Count    int              `json:"count"`
}

func (h *MCPHandler) handleRPC(w http.ResponseWriter, r *http.Request) {
	charger := requestbudget.From(r.Context())
	var chargeErr error
	charge := func(n int64) error {
		if err := charger.Charge(n); err != nil {
			chargeErr = err
			return err
		}
		return nil
	}
	transient := func(n int64) error {
		if err := requestbudget.ChargeTransient(charger, n); err != nil {
			chargeErr = err
			return err
		}
		return nil
	}
	stack := func(n int64) error {
		if err := requestbudget.ChargeStack(charger, n); err != nil {
			chargeErr = err
			return err
		}
		return nil
	}
	raw, err := batchvalues.ReadAllCharged(r.Body, charge, transient)
	if err != nil {
		if chargeErr != nil {
			h.writeRPCError(w, nil, http.StatusServiceUnavailable, "request budget exhausted", nil)
			return
		}
		h.writeRPCError(w, nil, http.StatusBadRequest, "invalid request", err.Error())
		return
	}
	if err := batchvalues.ChargeJSONMetered(raw, charge, transient, stack); err != nil {
		if chargeErr != nil {
			h.writeRPCError(w, nil, http.StatusServiceUnavailable, "request budget exhausted", nil)
			return
		}
		h.writeRPCError(w, nil, http.StatusBadRequest, "invalid request", err.Error())
		return
	}
	if err := charge(3 * int64(len(raw))); err != nil {
		h.writeRPCError(w, nil, http.StatusServiceUnavailable, "request budget exhausted", nil)
		return
	}
	dec := batchvalues.NewChargedPlainDecoder(bytes.NewReader(raw), transient)

	var req mcpJSONRPCRequest
	if err := dec.Decode(&req); err != nil {
		if chargeErr != nil {
			h.writeRPCError(w, nil, http.StatusServiceUnavailable, "request budget exhausted", nil)
			return
		}
		h.writeRPCError(w, nil, http.StatusBadRequest, "invalid request", err.Error())
		return
	}
	if req.Method == "" {
		h.writeRPCError(w, req.ID, http.StatusBadRequest, "invalid request", "missing method")
		return
	}
	// JSON-RPC notification (no id): accept with empty body; do not dispatch a response.
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	result, err := h.dispatchRPC(r, req.Method, req.Params)
	if err != nil {
		if errors.Is(err, requestbudget.ErrExhausted) {
			h.writeRPCError(w, req.ID, http.StatusServiceUnavailable, "request budget exhausted", nil)
			return
		}
		if rejection, ok := queryguard.Rejection(err); ok {
			h.writeRPCError(w, req.ID, http.StatusUnprocessableEntity, err.Error(), newGuardRejection(rejection))
			return
		}
		msg, unavailable := publicError(err)
		status := http.StatusBadRequest
		if unavailable {
			status = http.StatusServiceUnavailable
		}
		h.writeRPCError(w, req.ID, status, msg, nil)
		return
	}

	h.writeJSON(w, http.StatusOK, mcpJSONRPCResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result:  result,
	})
}

// endSpan records an error (if any) and ends the span. It is a no-op-safe
// helper for the non-recording spans returned when telemetry is disabled.
func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

func (h *MCPHandler) dispatchRPC(r *http.Request, method string, params json.RawMessage) (result any, err error) {
	ctx, span := otel.Tracer(mcpTracerName).Start(r.Context(), "mcp.rpc/"+method,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String("rpc.system", "jsonrpc"),
			attribute.String("rpc.method", method),
		))
	defer func() { endSpan(span, err) }()
	r = r.WithContext(ctx)

	switch method {
	case "initialize":
		return map[string]any{
			"protocolVersion": negotiateMCPProtocolVersion(params),
			"serverInfo":      map[string]any{"name": mcpServerName, "version": helpers.PrestReleaseVersion()},
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"instructions": "Read-only tools are exposed through pREST auth and ACL.",
		}, nil
	case "tools/list":
		tools, err := h.tools(r)
		if err != nil {
			return nil, err
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		return h.callTool(r, params)
	case "ping":
		return map[string]any{}, nil
	default:
		return nil, fmt.Errorf("unsupported method: %s", method)
	}
}

// mcpSupportedProtocolVersions lists the MCP protocol revisions initialize accepts.
var mcpSupportedProtocolVersions = []string{mcpLatestProtocolVersion, "2025-03-26", "2024-11-05"}

// negotiateMCPProtocolVersion returns the protocol version requested by the
// client when it is supported, and the latest supported version otherwise.
func negotiateMCPProtocolVersion(params json.RawMessage) string {
	var payload struct {
		ProtocolVersion any `json:"protocolVersion"`
	}
	if len(params) > 0 && json.Unmarshal(params, &payload) == nil {
		if requested, ok := payload.ProtocolVersion.(string); ok {
			for _, v := range mcpSupportedProtocolVersions {
				if v == requested {
					return v
				}
			}
		}
	}
	return mcpLatestProtocolVersion
}

func (h *MCPHandler) discover(r *http.Request) (mcpDiscoveryPayload, error) {
	tools, err := h.tools(r)
	if err != nil {
		msg, _ := publicError(err)
		return mcpDiscoveryPayload{
			Name:        mcpServerName,
			Protocol:    mcpProtocolVersion,
			Endpoint:    r.URL.Path,
			Description: msg,
		}, err
	}

	return mcpDiscoveryPayload{
		Name:        mcpServerName,
		Protocol:    mcpProtocolVersion,
		Endpoint:    r.URL.Path,
		Description: "Read-only MCP endpoint backed by pREST catalog and query execution.",
		Tools:       tools,
		Capabilities: map[string]any{
			"tools": map[string]any{"listChanged": false},
		},
	}, nil
}

func (h *MCPHandler) callTool(r *http.Request, params json.RawMessage) (result any, err error) {
	var payload struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := decodeWithNumbers(params, &payload); err != nil {
		return nil, fmt.Errorf("invalid tool call arguments: %w", err)
	}
	if payload.Name == "" {
		return nil, fmt.Errorf("tool name is required")
	}

	ctx, span := otel.Tracer(mcpTracerName).Start(r.Context(), "mcp.tool/"+payload.Name,
		trace.WithAttributes(attribute.String("mcp.tool.name", payload.Name)))
	defer func() { endSpan(span, err) }()
	r = r.WithContext(ctx)
	charger := requestbudget.From(ctx)
	charge, stack := charger.Charge, requestbudget.StackFunc(charger)

	switch payload.Name {
	case "prest.list_databases":
		return h.listDatabases(r)
	case "prest.list_schemas":
		var args mcpListSchemasArgs
		if err := decodeArgsCharged(payload.Arguments, &args, charge, stack); err != nil {
			return nil, fmt.Errorf("invalid list schemas arguments: %w", err)
		}
		return h.listSchemas(r, args)
	case "prest.list_tables":
		var args mcpListTablesArgs
		if err := decodeArgsCharged(payload.Arguments, &args, charge, stack); err != nil {
			return nil, fmt.Errorf("invalid list tables arguments: %w", err)
		}
		return h.listTables(r, args)
	case "prest.describe_table":
		var args mcpDescribeArgs
		if err := decodeArgsCharged(payload.Arguments, &args, charge, stack); err != nil {
			return nil, fmt.Errorf("invalid describe arguments: %w", err)
		}
		return h.describeTable(r, args)
	case "prest.select_table":
		var args mcpSelectArgs
		if err := decodeArgsCharged(payload.Arguments, &args, charge, stack); err != nil {
			return nil, fmt.Errorf("invalid select arguments: %w", err)
		}
		return h.selectTable(r, args)
	default:
		if !strings.HasPrefix(payload.Name, mcpSelectPrefix) {
			return nil, fmt.Errorf("unsupported tool: %s", payload.Name)
		}
		args, err := parseSelectToolName(payload.Name, h.selectLimit())
		if err != nil {
			return nil, err
		}
		if len(payload.Arguments) > 0 && string(payload.Arguments) != "null" {
			var override mcpSelectArgs
			if err := decodeArgsCharged(payload.Arguments, &override, charge, stack); err != nil {
				return nil, fmt.Errorf("invalid select arguments: %w", err)
			}
			override.Database = args.Database
			override.Schema = args.Schema
			override.Table = args.Table
			if override.Limit == 0 {
				override.Limit = args.Limit
			}
			args = override
		}
		return h.selectTable(r, args)
	}
}

// errUnauthorizedListing mirrors the message ExposureMiddleware returns for the
// REST catalog routes, so a caller denied at /databases sees the same refusal
// through /_mcp.
var (
	errUnauthorizedListing = fmt.Errorf("unauthorized listing")
	errMCPDialectMissing   = fmt.Errorf("mcp: no SQL dialect configured")
)

func (h *MCPHandler) listDatabases(r *http.Request) (any, error) {
	if !h.expose.DatabaseListingAllowed() {
		return nil, errUnauthorizedListing
	}
	aliases := h.databaseAliases()
	if len(aliases) > 0 {
		rows := make([]map[string]any, 0, len(aliases))
		for _, alias := range aliases[:min(len(aliases), h.rowCap())] {
			rows = append(rows, map[string]any{
				"name":          alias,
				"datname":       alias,
				"physical_name": h.physicalDatabase(alias),
			})
		}
		return rows, nil
	}

	database := h.defaultDatabase()
	catalog := h.backend(database).catalog
	query, hasCount := catalog.DatabaseClause(httptest.NewRequest(http.MethodGet, "/databases", nil))
	query = fmt.Sprint(query, " ", catalog.DatabaseWhere(""), " ", catalog.DatabaseOrderBy("", hasCount))
	return h.queryRows(r, query, database)
}

func (h *MCPHandler) listSchemas(r *http.Request, args mcpListSchemasArgs) (any, error) {
	if !h.expose.SchemaListingAllowed() {
		return nil, errUnauthorizedListing
	}
	if args.Database == "" {
		args.Database = h.defaultDatabase()
	}
	if err := validateDatabase(args.Database, h.db); err != nil {
		return nil, err
	}

	catalog := h.backend(args.Database).catalog
	query, hasCount := catalog.SchemaClause(httptest.NewRequest(http.MethodGet, "/schemas", nil))
	query = fmt.Sprint(query, " ", catalog.SchemaOrderBy("", hasCount))

	result, err := h.queryRows(r, query, args.Database)
	if err != nil {
		return nil, err
	}
	schemas, err := h.accessibleSchemas(r, args.Database)
	if err != nil {
		return nil, err
	}

	rows, ok := result.([]map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected schema discovery result")
	}

	filtered := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		schema := firstString(row, "schema", "schema_name", "nspname")
		if schema == "" {
			continue
		}
		if schemas[schema] {
			filtered = append(filtered, row)
		}
	}
	return filtered, nil
}

func (h *MCPHandler) listTables(r *http.Request, args mcpListTablesArgs) (any, error) {
	if !h.expose.TableListingAllowed() {
		return nil, errUnauthorizedListing
	}
	if args.Database == "" {
		args.Database = h.defaultDatabase()
	}
	if err := validateDatabase(args.Database, h.db); err != nil {
		return nil, err
	}
	if args.Schema != "" && !validatePathSegments(args.Schema) {
		return nil, fmt.Errorf("invalid identifier in path")
	}
	if args.Schema != "" {
		// Same pin as validateToolTarget: a MySQL entry lists only its own
		// database's tables.
		if a, err := GetAdapterFromRegistry(h.registry, args.Database); err == nil {
			if err := checkSchemaScope(a, args.Database, args.Schema); err != nil {
				return nil, err
			}
		}
	}
	return h.tableRows(r, args.Database, args.Schema)
}

func (h *MCPHandler) describeTable(r *http.Request, args mcpDescribeArgs) (any, error) {
	if !h.expose.TableListingAllowed() {
		return nil, errUnauthorizedListing
	}
	if args.Database == "" {
		args.Database = h.defaultDatabase()
	}
	if err := h.validateToolTarget(args.Database, args.Schema, args.Table); err != nil {
		return nil, err
	}

	columns, err := h.selectableColumns(r, args.Database, args.Schema, args.Table)
	if err != nil {
		return nil, err
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("you don't have permission for this action, please check the permitted fields for this table")
	}

	return map[string]any{
		"database": args.Database,
		"schema":   args.Schema,
		"table":    args.Table,
		"columns":  columns,
		"count":    len(columns),
	}, nil
}

func (h *MCPHandler) selectTable(r *http.Request, args mcpSelectArgs) (any, error) {
	if args.Database == "" {
		args.Database = h.defaultDatabase()
	}
	if limit := h.selectLimit(); args.Limit <= 0 || args.Limit > limit {
		args.Limit = limit
	}
	if args.Offset < 0 {
		args.Offset = 0
	}
	if err := h.validateToolTarget(args.Database, args.Schema, args.Table); err != nil {
		return nil, err
	}

	columns, err := h.selectableColumns(r, args.Database, args.Schema, args.Table)
	if err != nil {
		return nil, err
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("you don't have permission for this action, please check the permitted fields for this table")
	}
	if budget, ok := rowbudget.FromContext(r.Context()); ok {
		args.Limit = min(args.Limit, budget.Remaining())
	}

	columnSet := make(map[string]mcpColumn, len(columns))
	selectedColumns := make([]string, 0, len(columns))
	for _, col := range columns {
		columnSet[col.Name] = col
		selectedColumns = append(selectedColumns, col.Name)
	}
	if len(args.Columns) > 0 {
		selectedColumns = nil
		seen := make(map[string]struct{}, len(args.Columns))
		for _, name := range args.Columns {
			if _, ok := columnSet[name]; !ok {
				return nil, fmt.Errorf("unsupported column: %s", name)
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			selectedColumns = append(selectedColumns, name)
		}
	}

	b := h.backend(args.Database)
	if b.dialect == nil {
		return nil, errMCPDialectMissing
	}
	quotedColumns := make([]string, 0, len(selectedColumns))
	for _, name := range selectedColumns {
		quoted, err := b.dialect.QuoteIdentifier(name)
		if err != nil {
			return nil, err
		}
		quotedColumns = append(quotedColumns, quoted)
	}
	tableRef, err := b.dialect.QuoteIdentifier(args.Schema + "." + args.Table)
	if err != nil {
		return nil, err
	}

	query := fmt.Sprintf("SELECT %s FROM %s", strings.Join(quotedColumns, ", "), tableRef)
	whereClause, values, err := buildFilterClause(b.dialect, args.Filters, columnSet)
	if err != nil {
		return nil, err
	}
	if whereClause != "" {
		query = fmt.Sprintf("%s WHERE %s", query, whereClause)
	}
	orderClause, err := buildOrderClause(b.dialect, args.OrderBy, columnSet)
	if err != nil {
		return nil, err
	}
	if orderClause != "" {
		query = fmt.Sprintf("%s %s", query, orderClause)
	}
	query = fmt.Sprintf("%s LIMIT %d OFFSET %d", query, args.Limit, args.Offset)

	ctx, cancel := requestContext(r, args.Database)
	defer cancel()

	sc := guardedExecutor(h.queryGuard, b.executor).QueryCtx(ctx, query, values...)
	if err := sc.Err(); err != nil {
		return nil, statementFailure("select table failed", err)
	}

	rows, err := decodeJSONRows(sc.Bytes())
	if err != nil {
		return nil, err
	}

	if !h.expose.TableListingAllowed() {
		selectedColumns = nil
	}
	return mcpSelectResult{
		Database: args.Database,
		Schema:   args.Schema,
		Table:    args.Table,
		Columns:  selectedColumns,
		Rows:     rows,
		Count:    len(rows),
	}, nil
}

func (h *MCPHandler) tools(r *http.Request) ([]mcpTool, error) {
	tools := []mcpTool{
		{Name: "prest.describe_table", Description: "Describe a table and return its columns.", InputSchema: mcpDescribeSchema()},
		{Name: "prest.select_table", Description: "Read rows from a table in a read-only way.", InputSchema: mcpSelectSchema(h.selectLimit())},
	}
	// A listing tool the caller is not allowed to invoke is not advertised.
	if h.expose.DatabaseListingAllowed() {
		tools = append(tools, mcpTool{Name: "prest.list_databases", Description: "List accessible databases.", InputSchema: emptyObjectSchema()})
	}
	if h.expose.SchemaListingAllowed() {
		tools = append(tools, mcpTool{Name: "prest.list_schemas", Description: "List readable schemas for a database alias.", InputSchema: mcpListSchemasSchema()})
	}
	if h.expose.TableListingAllowed() {
		tools = append(tools, mcpTool{Name: "prest.list_tables", Description: "List readable tables for a database alias and optional schema.", InputSchema: mcpListTablesSchema()})
	}

	// The per-table select tools below are themselves a catalog dump: each name
	// carries database.schema.table and each description carries the column
	// names, so a bare GET /_mcp discloses everything [expose] was set to hide
	// without a single tools/call. Only enumerate them when the catalog is
	// listable; the generic prest.select_table tool still serves callers that
	// already know the target.
	if !h.expose.DatabaseListingAllowed() || !h.expose.SchemaListingAllowed() || !h.expose.TableListingAllowed() {
		sort.SliceStable(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
		return tools, nil
	}

	aliases := h.databaseAliases()
	if len(aliases) == 0 {
		sort.SliceStable(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
		return tools, nil
	}

	seen := make(map[string]struct{})
	for _, database := range aliases {
		rd := h.listingDatabases(database)
		rows, columnsByTable, err := h.catalogFetch(r, database, "")
		if errors.Is(err, dberr.ErrTooManyRows) {
			return nil, dberr.ErrTooManyRows
		}
		if err != nil || len(rows) == 0 {
			continue
		}
		for _, row := range rows {
			ref, columns, err := h.readableRowColumns(r, rd, row, columnsByTable)
			if err != nil || len(columns) == 0 {
				continue
			}
			name := strings.Join([]string{strings.TrimSuffix(mcpSelectPrefix, "."), ref.Database, ref.Schema, ref.Table}, ".")
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			tools = append(tools, mcpTool{
				Name:        name,
				Description: describeToolDescription(ref, columns),
				InputSchema: mcpTableSelectSchema(columns, h.selectLimit()),
			})
		}
	}

	sort.SliceStable(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	return tools, nil
}

func (h *MCPHandler) columnsByTable(r *http.Request, database string) (map[string][]mcpColumn, error) {
	ctx, cancel := requestContext(r, database)
	defer cancel()

	sc := h.backend(database).executor.ShowColumnsCtx(ctx)
	if err := sc.Err(); err != nil {
		return nil, statementFailure("list columns failed", err)
	}
	rows, err := decodeJSONRows(sc.Bytes())
	if err != nil {
		return nil, err
	}
	rows = capRows(rows, h.rowCap())

	groupedRows := make(map[string][]map[string]any)
	for _, row := range rows {
		schema := firstString(row, "table_schema", "schema")
		table := firstString(row, "table_name", "name")
		if schema == "" || table == "" {
			continue
		}
		key := tableColumnsKey(schema, table)
		groupedRows[key] = append(groupedRows[key], row)
	}

	columns := make(map[string][]mcpColumn, len(groupedRows))
	for key, rows := range groupedRows {
		columns[key] = columnsFromRows(rows)
	}
	return columns, nil
}

func tableColumnsKey(schema, table string) string {
	return schema + "." + table
}

func (h *MCPHandler) describeColumns(r *http.Request, database, schema, table string) ([]mcpColumn, error) {
	ctx, cancel := requestContext(r, database)
	defer cancel()

	sc := h.backend(database).executor.ShowTableCtx(ctx, schema, table)
	if err := sc.Err(); err != nil {
		return nil, statementFailure("describe table failed", err)
	}

	rows, err := decodeJSONRows(sc.Bytes())
	if err != nil {
		return nil, err
	}
	return columnsFromRows(capRows(rows, h.rowCap())), nil
}

func (h *MCPHandler) catalogFetch(r *http.Request, database, schema string) ([]map[string]any, map[string][]mcpColumn, error) {
	rows, err := h.rawTableRows(r, database, schema)
	if err != nil {
		return nil, nil, err
	}
	columnsByTable, err := h.columnsByTable(r, database)
	if err != nil {
		return nil, nil, err
	}
	return rows, columnsByTable, nil
}

func (h *MCPHandler) tableRows(r *http.Request, database, schema string) ([]map[string]any, error) {
	rows, columnsByTable, err := h.catalogFetch(r, database, schema)
	if err != nil {
		return nil, err
	}
	return h.filterAccessibleTablesWithColumns(r, database, rows, columnsByTable)
}

func statementFailure(prefix string, err error) error {
	if errors.Is(err, dberr.ErrTooManyRows) {
		return dberr.ErrTooManyRows
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

func (h *MCPHandler) rawTableRows(r *http.Request, database, schema string) ([]map[string]any, error) {
	var (
		query  string
		values []interface{}
	)
	catalog := h.backend(database).catalog
	if schema != "" {
		query = fmt.Sprint(catalog.SchemaTablesClause(), catalog.SchemaTablesWhere(""), catalog.SchemaTablesOrderBy(""))
		values = []interface{}{database, schema}
	} else {
		query = fmt.Sprint(catalog.TableClause(), " ", catalog.TableWhere(""), " ", catalog.TableOrderBy(""))
	}
	result, err := h.queryRows(r, query, database, values...)
	if err != nil {
		return nil, err
	}
	rows, ok := result.([]map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected table discovery result")
	}
	return rows, nil
}

func (h *MCPHandler) queryRows(r *http.Request, query string, database string, values ...interface{}) (any, error) {
	ctx, cancel := requestContext(r, database)
	defer cancel()

	sc := h.backend(database).executor.QueryCtx(ctx, query, values...)
	if err := sc.Err(); err != nil {
		return nil, err
	}
	rows, err := decodeJSONRows(sc.Bytes())
	if err != nil {
		return nil, err
	}
	return capRows(rows, h.rowCap()), nil
}

func (h *MCPHandler) filterAccessibleTables(r *http.Request, database string, rows []map[string]any) ([]map[string]any, error) {
	if len(rows) == 0 {
		return []map[string]any{}, nil
	}

	columnsByTable, err := h.columnsByTable(r, database)
	if err != nil {
		return nil, err
	}
	return h.filterAccessibleTablesWithColumns(r, database, rows, columnsByTable)
}

func (h *MCPHandler) filterAccessibleTablesWithColumns(r *http.Request, database string, rows []map[string]any, columnsByTable map[string][]mcpColumn) ([]map[string]any, error) {
	if len(rows) == 0 {
		return []map[string]any{}, nil
	}

	rd := h.listingDatabases(database)
	filtered := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		_, columns, err := h.readableRowColumns(r, rd, row, columnsByTable)
		if err != nil {
			return nil, err
		}
		if len(columns) == 0 {
			continue
		}
		filtered = append(filtered, row)
	}
	return filtered, nil
}

func (h *MCPHandler) listingDatabases(alias string) rowDatabases {
	return rowDatabases{
		served:    alias,
		physical:  func() string { return h.aliasPhysicalName(alias) },
		isServed:  servedBy(h.db),
		scoperFor: h.registryAdapter,
	}
}

func (h *MCPHandler) registryAdapter(database string) any {
	if a, err := GetAdapterFromRegistry(h.registry, database); err == nil {
		return a
	}
	if h.db == nil {
		return nil
	}
	return h.db
}

func (h *MCPHandler) aliasPhysicalName(alias string) string {
	if a, err := GetAdapterFromRegistry(h.registry, alias); err == nil {
		return a.PhysicalName(alias)
	}
	return physicalName(h.db, alias)
}

func (h *MCPHandler) readableRowColumns(r *http.Request, rd rowDatabases, row map[string]any, columnsByTable map[string][]mcpColumn) (mcpTableRef, []mcpColumn, error) {
	ref, ok := tableRefFromRow(rd.served, row)
	if !ok || !isQueryableTableType(ref.Type) {
		return ref, nil, nil
	}
	database, ok := rd.resolve(row)
	if !ok {
		return ref, nil, nil
	}
	ref.Database = database
	columns, err := h.filterColumnsByPermissions(r, database, ref.Schema, ref.Table, columnsByTable[tableColumnsKey(ref.Schema, ref.Table)])
	return ref, columns, err
}

func (h *MCPHandler) accessibleSchemas(r *http.Request, database string) (map[string]bool, error) {
	tables, err := h.tableRows(r, database, "")
	if err != nil {
		return nil, err
	}
	schemas := make(map[string]bool, len(tables))
	for _, row := range tables {
		schema := firstString(row, "schema", "schema_name", "nspname")
		if schema != "" {
			schemas[schema] = true
		}
	}
	return schemas, nil
}

func (h *MCPHandler) selectableColumns(r *http.Request, database, schema, table string) ([]mcpColumn, error) {
	fields, err := h.readFields(r, database, schema, table)
	if err != nil || len(fields) == 0 {
		return nil, err
	}
	columns, err := h.describeColumns(r, database, schema, table)
	if err != nil {
		return nil, err
	}
	return permittedColumns(columns, fields), nil
}

func (h *MCPHandler) filterColumnsByPermissions(r *http.Request, database, schema, table string, columns []mcpColumn) ([]mcpColumn, error) {
	fields, err := h.readFields(r, database, schema, table)
	if err != nil || len(fields) == 0 {
		return nil, err
	}
	return permittedColumns(columns, fields), nil
}

func (h *MCPHandler) readFields(r *http.Request, database, schema, table string) ([]string, error) {
	checker := h.backend(database).perms
	if !tableReadable(checker, r, database, schema, table) {
		return nil, nil
	}
	fields, err := checker.FieldsPermissions(permissionRequest(r), database, schema, table, "read", currentUserName(r))
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return nil, nil
	}
	return fields, nil
}

func permittedColumns(columns []mcpColumn, fields []string) []mcpColumn {
	if containsString(fields, "*") {
		return columns
	}
	allowed := make(map[string]bool, len(fields))
	for _, field := range fields {
		allowed[field] = true
	}
	filtered := make([]mcpColumn, 0, len(columns))
	for _, col := range columns {
		if allowed[col.Name] {
			filtered = append(filtered, col)
		}
	}
	return filtered
}

func (h *MCPHandler) validateToolTarget(database, schema, table string) error {
	if database == "" {
		database = h.defaultDatabase()
	}
	if err := validateDatabase(database, h.db); err != nil {
		return err
	}
	if !validatePathSegments(database, schema, table) {
		return fmt.Errorf("invalid identifier in path")
	}
	if a, err := GetAdapterFromRegistry(h.registry, database); err == nil {
		return checkSchemaScope(a, database, schema)
	}
	return nil
}

func (h *MCPHandler) physicalDatabase(alias string) string {
	return physicalName(h.db, alias)
}

func (h *MCPHandler) databaseAliases() []string {
	return registryAliases(h.db, h.defaultDatabase())
}

func (h *MCPHandler) defaultDatabase() string {
	return servedDatabase(h.registryMode, h.pgDB, h.db)
}

func (h *MCPHandler) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (h *MCPHandler) writeRPCError(w http.ResponseWriter, id json.RawMessage, status int, message string, data any) {
	h.writeJSON(w, status, mcpJSONRPCResponse{JSONRPC: "2.0", ID: id, Error: &mcpError{Code: status, Message: message, Data: data}})
}

func decodeJSONRows(raw []byte) ([]map[string]any, error) {
	if len(raw) == 0 {
		return []map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var rows []map[string]any
	if err := dec.Decode(&rows); err != nil {
		return nil, fmt.Errorf("decode query result: %w", err)
	}
	return rows, nil
}

func mcpArgsBufferBound(n int) int64 {
	return mcpArgsBufferPerByte*int64(n) + mcpArgsBufferBase
}

func decodeArgsCharged(raw []byte, dst any, charge, stack func(int64) error) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var refused error
	tracked := func(n int64) error {
		if err := charge(n); err != nil {
			refused = err
			return err
		}
		return nil
	}
	if err := tracked(mcpArgsBufferBound(len(raw))); err != nil {
		return requestbudget.ErrExhausted
	}
	if err := batchvalues.ChargeJSONMetered(raw, func(n int64) error { return tracked(mcpArgsTreeFactor * n) }, nil, func(n int64) error {
		if err := stack(n); err != nil {
			refused = err
			return err
		}
		return nil
	}); err != nil {
		if refused != nil {
			return requestbudget.ErrExhausted
		}
		return err
	}
	return decodeWithNumbers(raw, dst)
}

func decodeWithNumbers(raw []byte, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dst)
}

func columnNames(rows []map[string]any) []string {
	cols := make([]string, 0, len(rows))
	for _, row := range rows {
		name := firstString(row, "column_name", "name", "field")
		if name != "" {
			cols = append(cols, name)
		}
	}
	return cols
}

func columnsFromRows(rows []map[string]any) []mcpColumn {
	columns := make([]mcpColumn, 0, len(rows))
	for _, row := range rows {
		name := firstString(row, "column_name", "name", "field")
		if name == "" {
			continue
		}
		columns = append(columns, mcpColumn{
			Name:         name,
			DataType:     firstString(row, "data_type"),
			Nullable:     yesNoBool(firstString(row, "is_nullable")),
			MaxLength:    firstString(row, "max_length"),
			Generated:    yesNoBool(firstString(row, "is_generated")),
			Updatable:    yesNoBool(firstString(row, "is_updatable")),
			DefaultValue: columnDefaultValue(row["default_value"]),
			Position:     intValue(row["position"]),
		})
	}
	sort.SliceStable(columns, func(i, j int) bool { return columns[i].Position < columns[j].Position })
	return columns
}

func firstString(row map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := row[key]; ok {
			switch v := value.(type) {
			case string:
				return v
			case json.Number:
				return v.String()
			case fmt.Stringer:
				return v.String()
			}
		}
	}
	return ""
}

func yesNoBool(value string) bool {
	switch strings.ToUpper(value) {
	case "YES", "ALWAYS", "TRUE":
		return true
	default:
		return false
	}
}

func intValue(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	case float64:
		return int(v)
	case json.Number:
		i, _ := v.Int64()
		return int(i)
	case string:
		i, _ := strconv.Atoi(v)
		return i
	default:
		return 0
	}
}

func emptyObjectSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func mcpListSchemasSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"database": map[string]any{"type": "string"},
		},
	}
}

func mcpListTablesSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"database": map[string]any{"type": "string"},
			"schema":   map[string]any{"type": "string"},
		},
	}
}

func mcpDescribeSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"database": map[string]any{"type": "string"},
			"schema":   map[string]any{"type": "string"},
			"table":    map[string]any{"type": "string"},
		},
		"required": []string{"database", "schema", "table"},
	}
}

func mcpSelectSchema(limit int) map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"database": map[string]any{"type": "string"},
			"schema":   map[string]any{"type": "string"},
			"table":    map[string]any{"type": "string"},
			"limit":    map[string]any{"type": "integer", "minimum": 1, "maximum": limit},
			"offset":   map[string]any{"type": "integer", "minimum": 0},
			"columns":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "uniqueItems": true},
			"order_by": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "uniqueItems": true},
			"filters":  genericFilterSchema(),
		},
		"required": []string{"database", "schema", "table"},
	}
}

func genericFilterSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"additionalProperties": map[string]any{
			"anyOf": []any{
				map[string]any{"type": "string"},
				map[string]any{"type": "number"},
				map[string]any{"type": "integer"},
				map[string]any{"type": "boolean"},
				map[string]any{"type": "null"},
				map[string]any{
					"type": "array",
					"items": map[string]any{
						"anyOf": []any{
							map[string]any{"type": "string"},
							map[string]any{"type": "number"},
							map[string]any{"type": "integer"},
							map[string]any{"type": "boolean"},
						},
					},
				},
			},
		},
	}
}

func mcpTableSelectSchema(columns []mcpColumn, limit int) map[string]any {
	columnNames := make([]string, 0, len(columns))
	orderValues := make([]string, 0, len(columns)*2)
	filterProperties := make(map[string]any, len(columns))
	for _, col := range columns {
		columnNames = append(columnNames, col.Name)
		orderValues = append(orderValues, col.Name, "-"+col.Name)
		filterProperties[col.Name] = nullableSchema(filterSchemaForColumn(col))
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": limit},
			"offset": map[string]any{"type": "integer", "minimum": 0},
			"columns": map[string]any{
				"type":        "array",
				"uniqueItems": true,
				"items":       map[string]any{"type": "string", "enum": columnNames},
			},
			"order_by": map[string]any{
				"type":        "array",
				"uniqueItems": true,
				"items":       map[string]any{"type": "string", "enum": orderValues},
			},
			"filters": map[string]any{
				"type":                 "object",
				"properties":           filterProperties,
				"additionalProperties": false,
			},
		},
	}
}

func filterSchemaForColumn(col mcpColumn) map[string]any {
	base := valueSchemaForColumn(col)
	return map[string]any{
		"anyOf": []any{
			base,
			map[string]any{"type": "array", "items": base},
		},
	}
}

func valueSchemaForColumn(col mcpColumn) map[string]any {
	// Postgres and MySQL report different data_type names for the same kinds
	// of column (MySQL: int, tinyint, double, datetime, ...), so map both.
	switch strings.ToLower(col.DataType) {
	case "smallint", "integer", "bigint", "serial", "bigserial",
		"tinyint", "mediumint", "int":
		return map[string]any{"type": "integer"}
	case "numeric", "decimal", "real", "double precision",
		"float", "double":
		return map[string]any{"type": "number"}
	case "boolean":
		return map[string]any{"type": "boolean"}
	case "json", "jsonb":
		return map[string]any{"type": "object"}
	case "date":
		return map[string]any{"type": "string", "format": "date"}
	case "timestamp without time zone", "timestamp with time zone",
		"timestamp":
		return map[string]any{"type": "string", "format": "date-time"}
	case "time without time zone", "time with time zone":
		return map[string]any{"type": "string", "format": "time"}
	// MySQL DATETIME is returned without a timezone offset and MySQL TIME is a
	// duration (e.g. "36:00:00" or "-12:00:00"), so neither matches the
	// JSON Schema date-time/time formats; advertise them as plain strings.
	case "datetime", "time":
		return map[string]any{"type": "string"}
	default:
		return map[string]any{"type": "string"}
	}
}

func nullableSchema(schema map[string]any) map[string]any {
	return map[string]any{"anyOf": []any{schema, map[string]any{"type": "null"}}}
}

func buildFilterClause(dialect adapters.Dialect, filters map[string]any, columns map[string]mcpColumn) (string, []interface{}, error) {
	if len(filters) == 0 {
		return "", nil, nil
	}
	keys := make([]string, 0, len(filters))
	for key := range filters {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	clauses := make([]string, 0, len(keys))
	values := make([]interface{}, 0, len(keys))
	index := 1
	for _, key := range keys {
		col, ok := columns[key]
		if !ok {
			return "", nil, fmt.Errorf("unsupported filter column: %s", key)
		}
		quoted, err := dialect.QuoteIdentifier(col.Name)
		if err != nil {
			return "", nil, err
		}
		value := filters[key]
		if value == nil {
			clauses = append(clauses, fmt.Sprintf("%s IS NULL", quoted))
			continue
		}
		if arr, ok := value.([]any); ok {
			if len(arr) == 0 {
				return "", nil, fmt.Errorf("filter array cannot be empty: %s", key)
			}
			placeholders := make([]string, 0, len(arr))
			for _, item := range arr {
				placeholders = append(placeholders, dialect.Placeholder(index))
				values = append(values, item)
				index++
			}
			clauses = append(clauses, fmt.Sprintf("%s IN (%s)", quoted, strings.Join(placeholders, ", ")))
			continue
		}
		clauses = append(clauses, fmt.Sprintf("%s = %s", quoted, dialect.Placeholder(index)))
		values = append(values, value)
		index++
	}
	return strings.Join(clauses, " AND "), values, nil
}

func buildOrderClause(dialect adapters.Dialect, orderBy []string, columns map[string]mcpColumn) (string, error) {
	if len(orderBy) == 0 {
		return "", nil
	}
	parts := make([]string, 0, len(orderBy))
	for _, item := range orderBy {
		direction := "ASC"
		name := item
		if strings.HasPrefix(name, "-") {
			direction = "DESC"
			name = strings.TrimPrefix(name, "-")
		}
		if _, ok := columns[name]; !ok {
			return "", fmt.Errorf("unsupported order column: %s", name)
		}
		quoted, err := dialect.QuoteIdentifier(name)
		if err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprintf("%s %s", quoted, direction))
	}
	return "ORDER BY " + strings.Join(parts, ", "), nil
}

func describeToolDescription(ref mcpTableRef, columns []mcpColumn) string {
	if len(columns) == 0 {
		return fmt.Sprintf("Read rows from %s.%s.%s.", ref.Database, ref.Schema, ref.Table)
	}
	parts := make([]string, 0, len(columns))
	for _, col := range columns {
		if col.DataType == "" {
			parts = append(parts, col.Name)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", col.Name, col.DataType))
	}
	return fmt.Sprintf("Read rows from %s.%s.%s. Readable columns: %s.", ref.Database, ref.Schema, ref.Table, strings.Join(parts, ", "))
}

func tableRefFromRow(database string, row map[string]any) (mcpTableRef, bool) {
	schema, table, ok := tableIdentity(row)
	if !ok {
		return mcpTableRef{}, false
	}
	rowDB := firstString(row, "database", "catalog_name")
	if rowDB == "" {
		rowDB = database
	}
	return mcpTableRef{
		Database: rowDB,
		Schema:   schema,
		Table:    table,
		Type:     firstString(row, "type"),
	}, true
}

func isQueryableTableType(kind string) bool {
	if kind == "" {
		return true
	}
	switch kind {
	case "table", "view", "materialized_view", "foreign_table":
		return true
	default:
		return false
	}
}

func permissionRequest(r *http.Request) *http.Request {
	req := r.Clone(r.Context())
	copyURL := *req.URL
	copyURL.RawQuery = ""
	req.URL = &copyURL
	return req
}

func currentUserName(r *http.Request) string {
	userInfo := r.Context().Value(pctx.UserInfoKey)
	if user, ok := userInfo.(auth.User); ok {
		return user.Username
	}
	return ""
}

func containsString(items []string, needle string) bool {
	for _, item := range items {
		if item == needle {
			return true
		}
	}
	return false
}

func uniqueStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	uniq := make([]string, 0, len(items))
	for _, item := range items {
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		uniq = append(uniq, item)
	}
	sort.Strings(uniq)
	return uniq
}

func parseSelectToolName(name string, limit int) (mcpSelectArgs, error) {
	trimmed := strings.TrimPrefix(name, mcpSelectPrefix)
	parts := strings.Split(trimmed, ".")
	if len(parts) != 3 {
		return mcpSelectArgs{}, fmt.Errorf("invalid select tool name: %s", name)
	}
	if !validatePathSegments(parts...) {
		return mcpSelectArgs{}, fmt.Errorf("invalid select tool name: %s", name)
	}
	if limit < 1 {
		limit = mcpMaxRows
	}
	return mcpSelectArgs{Database: parts[0], Schema: parts[1], Table: parts[2], Limit: limit}, nil
}
