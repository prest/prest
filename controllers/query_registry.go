package controllers

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/querystore"
	"io"
	"net/http"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/middlewares"
	"github.com/prest/prest/v2/requestbudget"

	"github.com/gorilla/mux"
)

const (
	maxQueryRegistryBody  = 1 << 20 // 1 MiB
	registryChargePerByte = 5
	registryChargeBase    = 16 << 10
)

// QueryRegistryHandler manages prest_queries via HTTP.
type QueryRegistryHandler struct {
	registry adapters.QueryRegistry
	db       adapters.DatabaseRegistry
	cfg      config.QueriesConf
}

func (h *QueryRegistryHandler) ports(r *http.Request) (adapters.QueryRegistry, adapters.DatabaseRegistry) {
	reg, db := h.registry, h.db
	a := GetAdapterForRequest(r, nil)
	if a == nil {
		return reg, db
	}
	if qr, ok := a.(adapters.QueryRegistry); ok {
		reg = qr
	}
	if d, ok := a.(adapters.DatabaseRegistry); ok {
		db = d
	}
	return reg, db
}

func (h *QueryRegistryHandler) bound(r *http.Request) *QueryRegistryHandler {
	reg, db := h.ports(r)
	cp := *h
	cp.registry, cp.db = reg, db
	return &cp
}

// NewQueryRegistryHandler creates a QueryRegistryHandler.
func NewQueryRegistryHandler(deps Deps, cfg config.QueriesConf) *QueryRegistryHandler {
	return &QueryRegistryHandler{
		registry: deps.QueryRegistry,
		db:       deps.DB,
		cfg:      cfg,
	}
}

// List handles GET /_QUERIES/registry.
func (h *QueryRegistryHandler) List(w http.ResponseWriter, r *http.Request) {
	h = h.bound(r)
	if database := mux.Vars(r)["database"]; database != "" {
		if err := validateDatabase(database, h.db); err != nil {
			jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	vars := mux.Vars(r)
	database := vars["database"]
	if database == "" {
		database = r.URL.Query().Get("database")
	}
	location := r.URL.Query().Get("location")

	ctx, cancel := requestContext(r, h.db.GetDatabase())
	defer cancel()

	queries, err := h.registry.ListQueries(ctx, database, location)
	if err != nil {
		writeStatementError(w, err, "", "", "", "")
		return
	}
	writeJSON(w, queries)
}

// Get handles GET /_QUERIES/registry/{location}/{name}.
func (h *QueryRegistryHandler) Get(w http.ResponseWriter, r *http.Request) {
	h = h.bound(r)
	vars := mux.Vars(r)
	database := vars["database"]
	if database == "" {
		database = r.URL.Query().Get("database")
	}

	ctx, cancel := requestContext(r, h.db.GetDatabase())
	defer cancel()

	q, err := h.registry.GetQuery(ctx, database, vars["location"], vars["name"])
	if err != nil {
		if dberr.IsUnavailable(err) {
			writeStatementError(w, err, "", "", "", "")
			return
		}
		jsonError(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, q)
}

// Create handles POST /_QUERIES/registry.
func (h *QueryRegistryHandler) Create(w http.ResponseWriter, r *http.Request) {
	h = h.bound(r)
	if database := mux.Vars(r)["database"]; database != "" {
		if err := validateDatabase(database, h.db); err != nil {
			jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	q, err := h.decodeBody(w, r)
	if err != nil {
		writeRegistryDecodeError(w, err)
		return
	}
	if vars := mux.Vars(r); vars["database"] != "" {
		q.DatabaseAlias = vars["database"]
	}
	q.CreatedBy = middlewares.AdminUsernameFromContext(r.Context())

	ctx, cancel := requestContext(r, h.db.GetDatabase())
	defer cancel()

	if err := h.registry.UpsertQuery(ctx, q); err != nil {
		writeStatementError(w, err, "", "", "", "")
		return
	}
	writeJSONStatus(w, http.StatusCreated, q)
}

// Update handles PUT /_QUERIES/registry/{location}/{name}.
func (h *QueryRegistryHandler) Update(w http.ResponseWriter, r *http.Request) {
	h = h.bound(r)
	vars := mux.Vars(r)
	q, err := h.decodeBody(w, r)
	if err != nil {
		writeRegistryDecodeError(w, err)
		return
	}
	q.Location = vars["location"]
	q.Name = vars["name"]
	if vars["database"] != "" {
		q.DatabaseAlias = vars["database"]
	}
	q.CreatedBy = middlewares.AdminUsernameFromContext(r.Context())

	ctx, cancel := requestContext(r, h.db.GetDatabase())
	defer cancel()

	if err := h.registry.UpsertQuery(ctx, q); err != nil {
		writeStatementError(w, err, "", "", "", "")
		return
	}
	writeJSON(w, q)
}

// Delete handles DELETE /_QUERIES/registry/{location}/{name}.
func (h *QueryRegistryHandler) Delete(w http.ResponseWriter, r *http.Request) {
	h = h.bound(r)
	vars := mux.Vars(r)
	database := vars["database"]
	if database == "" {
		database = r.URL.Query().Get("database")
	}

	ctx, cancel := requestContext(r, h.db.GetDatabase())
	defer cancel()

	if err := h.registry.DeleteQuery(ctx, database, vars["location"], vars["name"]); err != nil {
		if dberr.IsUnavailable(err) {
			writeStatementError(w, err, "", "", "", "")
			return
		}
		jsonError(w, err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func registryReadLimit(contentLength int64) int64 {
	if contentLength < 0 || contentLength > maxQueryRegistryBody {
		contentLength = maxQueryRegistryBody
	}
	return contentLength + 1
}

func registryDecodeCharge(limit int64) int64 {
	return registryChargePerByte*limit + registryChargeBase
}

func writeRegistryDecodeError(w http.ResponseWriter, err error) {
	if errors.Is(err, requestbudget.ErrExhausted) {
		jsonError(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	jsonError(w, err.Error(), http.StatusBadRequest)
}

func (h *QueryRegistryHandler) decodeBody(w http.ResponseWriter, r *http.Request) (querystore.StoredQuery, error) {
	limit := registryReadLimit(r.ContentLength)
	if err := requestbudget.From(r.Context()).Charge(registryDecodeCharge(limit)); err != nil {
		return querystore.StoredQuery{}, requestbudget.ErrExhausted
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxQueryRegistryBody)
	defer r.Body.Close()

	buf := make([]byte, limit)
	n, err := io.ReadFull(r.Body, buf)
	if err == nil || (!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)) {
		return querystore.StoredQuery{}, fmt.Errorf("invalid request body")
	}
	var q querystore.StoredQuery
	if err := json.Unmarshal(buf[:n], &q); err != nil {
		return querystore.StoredQuery{}, fmt.Errorf("invalid json body")
	}
	return q, nil
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	writeJSONStatus(w, http.StatusOK, v)
}

func writeJSONStatus(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
