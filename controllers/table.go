package controllers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/config"
)

var errNoPermittedFields = errors.New("you don't have permission for this action, please check the permitted fields for this table")

// TableHandler serves table metadata endpoints.
type TableHandler struct {
	expose   config.ExposeConf
	executor adapters.QueryExecutor
	perms    adapters.PermissionsChecker
	db       adapters.DatabaseRegistry
}

func (h *TableHandler) ports(r *http.Request) (executor adapters.QueryExecutor, perms adapters.PermissionsChecker, db adapters.DatabaseRegistry) {
	if a := GetAdapterForRequest(r, nil); a != nil {
		return a, a, a
	}
	return h.executor, h.perms, h.db
}

func (h *TableHandler) bound(r *http.Request) *TableHandler {
	executor, perms, db := h.ports(r)
	cp := *h
	cp.executor, cp.perms, cp.db = executor, perms, db
	return &cp
}

// NewTableHandler creates a TableHandler.
func NewTableHandler(executor adapters.QueryExecutor, perms adapters.PermissionsChecker, db adapters.DatabaseRegistry) *TableHandler {
	return &TableHandler{
		executor: executor,
		perms:    perms,
		db:       db,
	}
}

// Show returns information about a table.
func (h *TableHandler) Show(w http.ResponseWriter, r *http.Request) {
	if !h.expose.TableListingAllowed() {
		jsonError(w, errUnauthorizedListing.Error(), http.StatusUnauthorized)
		return
	}
	h = h.bound(r)
	vars := pathVars(r)
	database := vars["database"]
	schema := vars["schema"]
	table := vars["table"]

	if err := validateDatabase(database, h.db); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	if err := validateSchema(r, database, schema); err != nil {
		jsonError(w, err.Error(), http.StatusNotFound)
		return
	}

	if !validatePathSegments(database, schema, table) {
		jsonError(w, "invalid identifier in path", http.StatusBadRequest)
		return
	}

	fields, err := h.perms.FieldsPermissions(permissionRequest(r), database, schema, table, "read", currentUserName(r))
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(fields) == 0 {
		jsonError(w, errNoPermittedFields.Error(), http.StatusBadRequest)
		return
	}

	ctx, cancel := requestContext(r, database)
	defer cancel()

	sc := h.executor.ShowTableCtx(ctx, schema, table)
	if err := sc.Err(); err != nil {
		const prefix = "error to execute query, schema error "
		if status, msg := statusFor(err, schema, table); status == http.StatusNotFound {
			// /show keeps its historical 400 for a missing table; only CRUD routes answer 404.
			jsonError(w, prefix+msg, http.StatusBadRequest)
			return
		}
		writeStatementError(w, err, schema, table, prefix, prefix)
		return
	}
	body, err := permittedColumnRows(sc.Bytes(), fields)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeBody(w, body)
}

func permittedColumnRows(raw []byte, fields []string) ([]byte, error) {
	body, err := fieldFilteredRows(raw, fields)
	if err != nil {
		return nil, err
	}
	return redactColumnDefaults(body)
}

func redactColumnDefaults(body []byte) ([]byte, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("decode table columns: %w", err)
	}
	changed := false
	for i, row := range rows {
		redacted, ok, err := redactRowDefault(row)
		if err != nil {
			return nil, err
		}
		if ok {
			rows[i] = redacted
			changed = true
		}
	}
	if !changed {
		return body, nil
	}
	return json.Marshal(rows)
}

func redactRowDefault(row json.RawMessage) (json.RawMessage, bool, error) {
	var column map[string]json.RawMessage
	if err := json.Unmarshal(row, &column); err != nil {
		return nil, false, fmt.Errorf("decode table column: %w", err)
	}
	value, ok := column["default_value"]
	if !ok || !defaultValueRedacted(value) {
		return row, false, nil
	}
	column["default_value"] = json.RawMessage(strconv.Quote(redactedDefault))
	encoded, err := json.Marshal(column)
	return encoded, true, err
}

func defaultValueRedacted(raw json.RawMessage) bool {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return true
	}
	if value == nil {
		return false
	}
	text, ok := value.(string)
	return !ok || columnDefault(text) != text
}

func fieldFilteredRows(raw []byte, fields []string) ([]byte, error) {
	if slices.Contains(fields, "*") {
		return raw, nil
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("decode table columns: %w", err)
	}
	permitted := make([]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		var column struct {
			Name string `json:"column_name"`
		}
		if err := json.Unmarshal(row, &column); err != nil {
			return nil, fmt.Errorf("decode table column: %w", err)
		}
		if slices.Contains(fields, column.Name) {
			permitted = append(permitted, row)
		}
	}
	return json.Marshal(permitted)
}
