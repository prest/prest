package controllers

import (
	"net/http"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/config"
)

// TableHandler serves table metadata endpoints.
type TableHandler struct {
	expose   config.ExposeConf
	executor adapters.QueryExecutor
	db       adapters.DatabaseRegistry
}

func (h *TableHandler) ports(r *http.Request) (executor adapters.QueryExecutor, db adapters.DatabaseRegistry) {
	if a := GetAdapterForRequest(r, nil); a != nil {
		return a, a
	}
	return h.executor, h.db
}

func (h *TableHandler) bound(r *http.Request) *TableHandler {
	executor, db := h.ports(r)
	cp := *h
	cp.executor, cp.db = executor, db
	return &cp
}

// NewTableHandler creates a TableHandler.
func NewTableHandler(executor adapters.QueryExecutor, db adapters.DatabaseRegistry) *TableHandler {
	return &TableHandler{
		executor: executor,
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
	writeBody(w, sc.Bytes())
}
