package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/prest/prest/v2/querystore"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/middlewares"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"
	"go.uber.org/mock/gomock"
)

func testQueryRegistryHandler(t *testing.T, ctrl *gomock.Controller) (*QueryRegistryHandler, *mockgen.MockQueryRegistry, *mockgen.MockDatabaseRegistry) {
	t.Helper()

	registry := mockgen.NewMockQueryRegistry(ctrl)
	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().GetDatabase().Return("prest-test").AnyTimes()

	h := NewQueryRegistryHandler(Deps{QueryRegistry: registry, DB: db}, config.QueriesConf{})
	return h, registry, db
}

func queryRegistryRequest(method, path string, body []byte, vars map[string]string) *http.Request {
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, path, bytes.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if vars != nil {
		req = mux.SetURLVars(req, vars)
	}
	return req.WithContext(withTestTimeout(req.Context()))
}

func queryRegistryRequestWithUser(method, path string, body []byte, vars map[string]string, username string) *http.Request {
	req := queryRegistryRequest(method, path, body, vars)
	if username != "" {
		ctx := context.WithValue(req.Context(), pctx.UserInfoKey, auth.User{Username: username})
		req = req.WithContext(ctx)
	}
	return req
}

func TestQueryRegistryHandler_List_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	queries := []querystore.StoredQuery{
		{Location: "fulltable", Name: "get_all", ReadSQL: "SELECT 1"},
	}
	registry.EXPECT().
		ListQueries(gomock.Any(), "", "").
		Return(queries, nil)

	rec := httptest.NewRecorder()
	h.List(rec, queryRegistryRequest(http.MethodGet, "/_QUERIES/registry", nil, nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var got []querystore.StoredQuery
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	require.Equal(t, queries, got)
}

func TestQueryRegistryHandler_List_WithFilters(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	registry.EXPECT().
		ListQueries(gomock.Any(), "other-db", "itest").
		Return([]querystore.StoredQuery{}, nil)

	rec := httptest.NewRecorder()
	h.List(rec, queryRegistryRequest(http.MethodGet, "/_QUERIES/registry?database=other-db&location=itest", nil, nil))

	require.Equal(t, http.StatusOK, rec.Code)
}

func TestQueryRegistryHandler_List_UsesContextRegistryForAlias(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	selectedDB := mockgen.NewMockAdapter(ctrl)
	selectedReg := mockgen.NewMockQueryRegistry(ctrl)
	selectedDB.EXPECT().IsRegistered("shop").Return(true)
	selectedDB.EXPECT().GetDatabase().Return("shop")
	selectedReg.EXPECT().
		ListQueries(gomock.Any(), "shop", "itest").
		Return([]querystore.StoredQuery{{DatabaseAlias: "shop", Location: "itest", Name: "sample"}}, nil)

	selected := struct {
		adapters.Adapter
		adapters.QueryRegistry
	}{Adapter: selectedDB, QueryRegistry: selectedReg}

	h := NewQueryRegistryHandler(Deps{
		QueryRegistry: mockgen.NewMockQueryRegistry(ctrl),
		DB:            mockgen.NewMockDatabaseRegistry(ctrl),
	}, config.QueriesConf{})

	req := queryRegistryRequest(http.MethodGet, "/_QUERIES/registry/shop?location=itest", nil, map[string]string{
		"database": "shop",
	})
	req = req.WithContext(context.WithValue(req.Context(), pctx.AdapterKey, selected))
	rec := httptest.NewRecorder()
	h.List(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"database":"shop"`)
}

func TestQueryRegistryHandler_List_UnregisteredRouteAlias(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, _, db := testQueryRegistryHandler(t, ctrl)
	db.EXPECT().IsRegistered("unknown").Return(false)

	rec := httptest.NewRecorder()
	h.List(rec, queryRegistryRequest(http.MethodGet, "/_QUERIES/registry/unknown", nil, map[string]string{
		"database": "unknown",
	}))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "database not registered")
}

// Connection failures answer 503 on every registry endpoint, never leaking host:port.
func TestQueryRegistryHandler_Unavailable(t *testing.T) {
	t.Parallel()

	body := []byte(`{"location":"itest","name":"sample","read_sql":"SELECT 1"}`)
	vars := map[string]string{"location": "itest", "name": "sample"}
	for _, tc := range []struct {
		name   string
		expect func(r *mockgen.MockQueryRegistry)
		call   func(h *QueryRegistryHandler, w http.ResponseWriter)
	}{
		{"list", func(r *mockgen.MockQueryRegistry) {
			r.EXPECT().ListQueries(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, dialError())
		}, func(h *QueryRegistryHandler, w http.ResponseWriter) {
			h.List(w, queryRegistryRequest(http.MethodGet, "/_QUERIES/registry", nil, nil))
		}},
		{"get", func(r *mockgen.MockQueryRegistry) {
			r.EXPECT().GetQuery(gomock.Any(), gomock.Any(), "itest", "sample").Return(querystore.StoredQuery{}, dialError())
		}, func(h *QueryRegistryHandler, w http.ResponseWriter) {
			h.Get(w, queryRegistryRequest(http.MethodGet, "/_QUERIES/registry/itest/sample", nil, vars))
		}},
		{"create", func(r *mockgen.MockQueryRegistry) {
			r.EXPECT().UpsertQuery(gomock.Any(), gomock.Any()).Return(dialError())
		}, func(h *QueryRegistryHandler, w http.ResponseWriter) {
			h.Create(w, queryRegistryRequest(http.MethodPost, "/_QUERIES/registry", body, nil))
		}},
		{"update", func(r *mockgen.MockQueryRegistry) {
			r.EXPECT().UpsertQuery(gomock.Any(), gomock.Any()).Return(dialError())
		}, func(h *QueryRegistryHandler, w http.ResponseWriter) {
			h.Update(w, queryRegistryRequest(http.MethodPut, "/_QUERIES/registry/itest/sample", body, vars))
		}},
		{"delete", func(r *mockgen.MockQueryRegistry) {
			r.EXPECT().DeleteQuery(gomock.Any(), gomock.Any(), "itest", "sample").Return(dialError())
		}, func(h *QueryRegistryHandler, w http.ResponseWriter) {
			h.Delete(w, queryRegistryRequest(http.MethodDelete, "/_QUERIES/registry/itest/sample", nil, vars))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			h, registry, _ := testQueryRegistryHandler(t, ctrl)
			tc.expect(registry)

			rec := httptest.NewRecorder()
			tc.call(h, rec)

			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Contains(t, rec.Body.String(), "database unavailable")
			requireNoAddressLeak(t, rec.Body.String())
		})
	}
}

func TestQueryRegistryHandler_List_Error(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	registry.EXPECT().
		ListQueries(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("list failed"))

	rec := httptest.NewRecorder()
	h.List(rec, queryRegistryRequest(http.MethodGet, "/_QUERIES/registry", nil, nil))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "list failed")
}

func TestQueryRegistryHandler_Get_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	q := querystore.StoredQuery{Location: "fulltable", Name: "get_all", ReadSQL: "SELECT 1"}
	registry.EXPECT().
		GetQuery(gomock.Any(), "", "fulltable", "get_all").
		Return(q, nil)

	rec := httptest.NewRecorder()
	h.Get(rec, queryRegistryRequest(http.MethodGet, "/_QUERIES/registry/fulltable/get_all", nil, map[string]string{
		"location": "fulltable",
		"name":     "get_all",
	}))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var got querystore.StoredQuery
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	require.Equal(t, q, got)
}

func TestQueryRegistryHandler_Get_UsesContextAdapter(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	selectedDB := mockgen.NewMockAdapter(ctrl)
	selectedReg := mockgen.NewMockQueryRegistry(ctrl)
	selectedDB.EXPECT().GetDatabase().Return("prest-test")
	q := querystore.StoredQuery{DatabaseAlias: "shop", Location: "fulltable", Name: "get_all", ReadSQL: "SELECT 1"}
	selectedReg.EXPECT().GetQuery(gomock.Any(), "shop", "fulltable", "get_all").Return(q, nil)

	selected := struct {
		adapters.Adapter
		adapters.QueryRegistry
	}{Adapter: selectedDB, QueryRegistry: selectedReg}

	h := NewQueryRegistryHandler(Deps{
		QueryRegistry: mockgen.NewMockQueryRegistry(ctrl),
		DB:            mockgen.NewMockDatabaseRegistry(ctrl),
	}, config.QueriesConf{})

	req := queryRegistryRequest(http.MethodGet, "/_QUERIES/registry/shop/fulltable/get_all", nil, map[string]string{
		"database": "shop",
		"location": "fulltable",
		"name":     "get_all",
	})
	req = req.WithContext(context.WithValue(req.Context(), pctx.AdapterKey, selected))
	rec := httptest.NewRecorder()
	h.Get(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"name":"get_all"`)
}

func TestQueryRegistryHandler_Get_DatabaseFromQuery(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	q := querystore.StoredQuery{DatabaseAlias: "other-db", Location: "itest", Name: "sample"}
	registry.EXPECT().
		GetQuery(gomock.Any(), "other-db", "itest", "sample").
		Return(q, nil)

	rec := httptest.NewRecorder()
	h.Get(rec, queryRegistryRequest(http.MethodGet, "/_QUERIES/registry/itest/sample?database=other-db", nil, map[string]string{
		"location": "itest",
		"name":     "sample",
	}))

	require.Equal(t, http.StatusOK, rec.Code)
}

func TestQueryRegistryHandler_Get_DatabaseFromPath(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	q := querystore.StoredQuery{DatabaseAlias: "prest-test", Location: "fulltable", Name: "get_all"}
	registry.EXPECT().
		GetQuery(gomock.Any(), "prest-test", "fulltable", "get_all").
		Return(q, nil)

	rec := httptest.NewRecorder()
	h.Get(rec, queryRegistryRequest(http.MethodGet, "/_QUERIES/registry/prest-test/fulltable/get_all", nil, map[string]string{
		"database": "prest-test",
		"location": "fulltable",
		"name":     "get_all",
	}))

	require.Equal(t, http.StatusOK, rec.Code)
}

func TestQueryRegistryHandler_Get_NotFound(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	registry.EXPECT().
		GetQuery(gomock.Any(), gomock.Any(), "missing", "nope").
		Return(querystore.StoredQuery{}, errors.New("not found"))

	rec := httptest.NewRecorder()
	h.Get(rec, queryRegistryRequest(http.MethodGet, "/_QUERIES/registry/missing/nope", nil, map[string]string{
		"location": "missing",
		"name":     "nope",
	}))

	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Contains(t, rec.Body.String(), "not found")
}

func TestQueryRegistryHandler_Create_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	body := []byte(`{"location":"itest","name":"sample","read_sql":"SELECT 1"}`)
	registry.EXPECT().
		UpsertQuery(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, q querystore.StoredQuery) error {
			require.Equal(t, "itest", q.Location)
			require.Equal(t, "sample", q.Name)
			require.Equal(t, "SELECT 1", q.ReadSQL)
			require.Equal(t, "admin@test", q.CreatedBy)
			return nil
		})

	rec := httptest.NewRecorder()
	h.Create(rec, queryRegistryRequestWithUser(http.MethodPost, "/_QUERIES/registry", body, nil, "admin@test"))

	require.Equal(t, http.StatusCreated, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var got querystore.StoredQuery
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	require.Equal(t, "itest", got.Location)
	require.Equal(t, "sample", got.Name)
	require.Equal(t, "admin@test", got.CreatedBy)
}

func TestQueryRegistryHandler_Create_UsesContextRegistryForAlias(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	selectedDB := mockgen.NewMockAdapter(ctrl)
	selectedReg := mockgen.NewMockQueryRegistry(ctrl)
	selectedDB.EXPECT().IsRegistered("shop").Return(true)
	selectedDB.EXPECT().GetDatabase().Return("shop")
	selectedReg.EXPECT().
		UpsertQuery(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, q querystore.StoredQuery) error {
			require.Equal(t, "shop", q.DatabaseAlias)
			require.Equal(t, "itest", q.Location)
			require.Equal(t, "sample", q.Name)
			require.Equal(t, "admin@test", q.CreatedBy)
			return nil
		})

	selected := struct {
		adapters.Adapter
		adapters.QueryRegistry
	}{Adapter: selectedDB, QueryRegistry: selectedReg}

	h := NewQueryRegistryHandler(Deps{
		QueryRegistry: mockgen.NewMockQueryRegistry(ctrl),
		DB:            mockgen.NewMockDatabaseRegistry(ctrl),
	}, config.QueriesConf{})

	body := []byte(`{"location":"itest","name":"sample","read_sql":"SELECT 1","database":"other"}`)
	req := queryRegistryRequestWithUser(http.MethodPost, "/_QUERIES/registry/shop", body, map[string]string{
		"database": "shop",
	}, "admin@test")
	req = req.WithContext(context.WithValue(req.Context(), pctx.AdapterKey, selected))
	rec := httptest.NewRecorder()
	h.Create(rec, req)

	require.Equal(t, http.StatusCreated, rec.Code)
	var got querystore.StoredQuery
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	require.Equal(t, "shop", got.DatabaseAlias)
}

func TestQueryRegistryHandler_Create_UnregisteredRouteAlias(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, _, db := testQueryRegistryHandler(t, ctrl)
	db.EXPECT().IsRegistered("unknown").Return(false)

	body := []byte(`{"location":"itest","name":"sample","read_sql":"SELECT 1"}`)
	rec := httptest.NewRecorder()
	h.Create(rec, queryRegistryRequest(http.MethodPost, "/_QUERIES/registry/unknown", body, map[string]string{
		"database": "unknown",
	}))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "database not registered")
}

func TestQueryRegistryHandler_Create_InvalidJSON(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, _, _ := testQueryRegistryHandler(t, ctrl)

	rec := httptest.NewRecorder()
	h.Create(rec, queryRegistryRequest(http.MethodPost, "/_QUERIES/registry", []byte(`{invalid`), nil))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid json body")
}

func TestQueryRegistryHandler_Create_UpsertError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	registry.EXPECT().
		UpsertQuery(gomock.Any(), gomock.Any()).
		Return(errors.New("upsert failed"))

	rec := httptest.NewRecorder()
	body := []byte(`{"location":"itest","name":"sample","read_sql":"SELECT 1"}`)
	h.Create(rec, queryRegistryRequest(http.MethodPost, "/_QUERIES/registry", body, nil))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "upsert failed")
}

func TestQueryRegistryHandler_Update_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	body := []byte(`{"read_sql":"SELECT 2"}`)
	registry.EXPECT().
		UpsertQuery(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, q querystore.StoredQuery) error {
			require.Equal(t, "itest", q.Location)
			require.Equal(t, "sample", q.Name)
			require.Equal(t, "SELECT 2", q.ReadSQL)
			require.Equal(t, "admin@test", q.CreatedBy)
			return nil
		})

	rec := httptest.NewRecorder()
	h.Update(rec, queryRegistryRequestWithUser(http.MethodPut, "/_QUERIES/registry/itest/sample", body, map[string]string{
		"location": "itest",
		"name":     "sample",
	}, "admin@test"))

	require.Equal(t, http.StatusOK, rec.Code)

	var got querystore.StoredQuery
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	require.Equal(t, "itest", got.Location)
	require.Equal(t, "sample", got.Name)
	require.Equal(t, "SELECT 2", got.ReadSQL)
}

func TestQueryRegistryHandler_Update_OverridesPathVars(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	body := []byte(`{"location":"ignored","name":"ignored","read_sql":"SELECT 3"}`)
	registry.EXPECT().
		UpsertQuery(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, q querystore.StoredQuery) error {
			require.Equal(t, "itest", q.Location)
			require.Equal(t, "sample", q.Name)
			return nil
		})

	rec := httptest.NewRecorder()
	h.Update(rec, queryRegistryRequest(http.MethodPut, "/_QUERIES/registry/itest/sample", body, map[string]string{
		"location": "itest",
		"name":     "sample",
	}))

	require.Equal(t, http.StatusOK, rec.Code)
}

func TestQueryRegistryHandler_Update_DatabaseFromPath(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	body := []byte(`{"read_sql":"SELECT 4"}`)
	registry.EXPECT().
		UpsertQuery(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, q querystore.StoredQuery) error {
			require.Equal(t, "other-db", q.DatabaseAlias)
			return nil
		})

	rec := httptest.NewRecorder()
	h.Update(rec, queryRegistryRequest(http.MethodPut, "/_QUERIES/registry/other-db/itest/sample", body, map[string]string{
		"database": "other-db",
		"location": "itest",
		"name":     "sample",
	}))

	require.Equal(t, http.StatusOK, rec.Code)
}

func TestQueryRegistryHandler_Update_InvalidJSON(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, _, _ := testQueryRegistryHandler(t, ctrl)

	rec := httptest.NewRecorder()
	h.Update(rec, queryRegistryRequest(http.MethodPut, "/_QUERIES/registry/itest/sample", []byte(`not-json`), map[string]string{
		"location": "itest",
		"name":     "sample",
	}))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid json body")
}

func TestQueryRegistryHandler_Update_UpsertError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	registry.EXPECT().
		UpsertQuery(gomock.Any(), gomock.Any()).
		Return(errors.New("update failed"))

	rec := httptest.NewRecorder()
	body := []byte(`{"read_sql":"SELECT 2"}`)
	h.Update(rec, queryRegistryRequest(http.MethodPut, "/_QUERIES/registry/itest/sample", body, map[string]string{
		"location": "itest",
		"name":     "sample",
	}))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "update failed")
}

func TestQueryRegistryHandler_Delete_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	registry.EXPECT().
		DeleteQuery(gomock.Any(), "", "itest", "sample").
		Return(nil)

	rec := httptest.NewRecorder()
	h.Delete(rec, queryRegistryRequest(http.MethodDelete, "/_QUERIES/registry/itest/sample", nil, map[string]string{
		"location": "itest",
		"name":     "sample",
	}))

	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Empty(t, rec.Body.String())
}

func TestQueryRegistryHandler_Delete_DatabaseFromQuery(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	registry.EXPECT().
		DeleteQuery(gomock.Any(), "other-db", "itest", "sample").
		Return(nil)

	rec := httptest.NewRecorder()
	h.Delete(rec, queryRegistryRequest(http.MethodDelete, "/_QUERIES/registry/itest/sample?database=other-db", nil, map[string]string{
		"location": "itest",
		"name":     "sample",
	}))

	require.Equal(t, http.StatusNoContent, rec.Code)
}

func TestQueryRegistryHandler_Delete_DatabaseFromPath(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	registry.EXPECT().
		DeleteQuery(gomock.Any(), "prest-test", "itest", "sample").
		Return(nil)

	rec := httptest.NewRecorder()
	h.Delete(rec, queryRegistryRequest(http.MethodDelete, "/_QUERIES/registry/prest-test/itest/sample", nil, map[string]string{
		"database": "prest-test",
		"location": "itest",
		"name":     "sample",
	}))

	require.Equal(t, http.StatusNoContent, rec.Code)
}

func TestQueryRegistryHandler_Delete_NotFound(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, registry, _ := testQueryRegistryHandler(t, ctrl)
	registry.EXPECT().
		DeleteQuery(gomock.Any(), gomock.Any(), "missing", "nope").
		Return(errors.New("not found"))

	rec := httptest.NewRecorder()
	h.Delete(rec, queryRegistryRequest(http.MethodDelete, "/_QUERIES/registry/missing/nope", nil, map[string]string{
		"location": "missing",
		"name":     "nope",
	}))

	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Contains(t, rec.Body.String(), "not found")
}

func TestQueryRegistryHandler_decodeBody_ValidJSON(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, _, _ := testQueryRegistryHandler(t, ctrl)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/_QUERIES/registry", bytes.NewReader([]byte(`{"location":"itest","name":"sample"}`)))

	q, err := h.decodeBody(rec, req)
	require.NoError(t, err)
	require.Equal(t, "itest", q.Location)
	require.Equal(t, "sample", q.Name)
}

func TestQueryRegistryHandler_decodeBody_InvalidJSON(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h, _, _ := testQueryRegistryHandler(t, ctrl)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/_QUERIES/registry", bytes.NewReader([]byte(`{bad`)))

	_, err := h.decodeBody(rec, req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid json body")
}

func TestWriteJSON(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	payload := map[string]string{
		"message": "ok <html>",
		"status":  "done",
	}
	writeJSON(rec, payload)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Equal(t, `{"message":"ok <html>","status":"done"}`+"\n", rec.Body.String())
}

type registryShape struct {
	name string
	body func(size int) []byte
}

// registryShapes build registry bodies of an exact size: one large read_sql,
// all four SQL fields, escapes that decode to fewer bytes, and many unknown
// fields the decoder skips.
func registryShapes() []registryShape {
	exact := func(prefix, suffix string, fill func(n int) string) func(int) []byte {
		return func(size int) []byte {
			body := prefix + fill(size-len(prefix)-len(suffix)) + suffix
			if len(body) != size {
				panic(fmt.Sprintf("registry body of %d bytes, want %d", len(body), size))
			}
			return []byte(body)
		}
	}
	const head = `{"location":"l","name":"n",`
	return []registryShape{
		{"one large read_sql", exact(head+`"read_sql":"`, `"}`, func(n int) string { return padJSONString(n, 'S', false) })},
		{"all four SQL fields", func(size int) []byte {
			const frame = head + `"read_sql":"","write_sql":"","update_sql":"","delete_sql":""}`
			n := size - len(frame)
			q := n / 4
			parts := []string{strings.Repeat("r", q), strings.Repeat("w", q), strings.Repeat("u", q), strings.Repeat("d", n-3*q)}
			return []byte(head + `"read_sql":"` + parts[0] + `","write_sql":"` + parts[1] + `","update_sql":"` + parts[2] + `","delete_sql":"` + parts[3] + `"}`)
		}},
		{"escaped read_sql", exact(head+`"read_sql":"`, `"}`, func(n int) string { return padJSONString(n, 'S', true) })},
		{"many unknown fields", exact(head, `"x":0}`, func(n int) string {
			const field = `"k":0,`
			return strings.Repeat(field, n/len(field)) + strings.Repeat(" ", n%len(field))
		})},
	}
}

// The registry decode (S74) is charged before it reads: a refused charge
// stops with no read and no store call, a normal write at the default limits
// is answered as before, a budget below the charge gets the body layer's 413,
// and the sweep checks that the charge covers everything decodeBody allocates
// (ReadAll's growth and the decoded strings) up to and past the 1 MiB cap.
// Not parallel: the sweep sets the process-wide GC percent.
func TestRegistryBodyCharged(t *testing.T) {
	normal := []byte(`{"location":"itest","name":"sample","read_sql":"SELECT 1"}`)

	t.Run("the charge comes before the body is read", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h, registry, _ := testQueryRegistryHandler(t, ctrl)
		registry.EXPECT().UpsertQuery(gomock.Any(), gomock.Any()).Return(nil)
		spy := &readSpy{r: bytes.NewReader(normal)}
		readsAtCharge := -1
		c := &stepCharger{}
		c.onCharge = func() {
			if readsAtCharge < 0 {
				readsAtCharge = spy.reads
			}
		}
		req := httptest.NewRequest(http.MethodPost, "/_QUERIES/registry", spy)
		req.ContentLength = int64(len(normal))
		rec := httptest.NewRecorder()

		h.Create(rec, req.WithContext(requestbudget.With(withTestTimeout(req.Context()), c)))

		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		require.Zero(t, readsAtCharge, "the charge must come before the first read")
		require.Equal(t, 1, c.calls)
		require.Positive(t, c.total)
	})

	t.Run("a refused charge stops with no read and no store call", func(t *testing.T) {
		for _, method := range []string{http.MethodPost, http.MethodPut} {
			ctrl := gomock.NewController(t)
			// No UpsertQuery EXPECT: any store call fails the test.
			h, _, _ := testQueryRegistryHandler(t, ctrl)
			spy := &readSpy{r: bytes.NewReader(normal)}
			req := httptest.NewRequest(method, "/_QUERIES/registry/itest/sample", spy)
			req = mux.SetURLVars(req, map[string]string{"location": "itest", "name": "sample"})
			req = req.WithContext(requestbudget.With(withTestTimeout(req.Context()), &stepCharger{failAt: 1}))
			rec := httptest.NewRecorder()

			if method == http.MethodPost {
				h.Create(rec, req)
			} else {
				h.Update(rec, req)
			}

			require.Equal(t, http.StatusServiceUnavailable, rec.Code, method)
			require.JSONEq(t, `{"error":"request budget exhausted"}`, rec.Body.String())
			require.Zero(t, spy.reads, method)
			ctrl.Finish()
		}
	})

	t.Run("a body longer than its declared length is refused as invalid", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h, _, _ := testQueryRegistryHandler(t, ctrl)
		req := httptest.NewRequest(http.MethodPost, "/_QUERIES/registry", bytes.NewReader(normal))
		// net/http never delivers more than Content-Length; a body that does is not trusted.
		req.ContentLength = 10
		rec := httptest.NewRecorder()

		h.Create(rec, req.WithContext(withTestTimeout(req.Context())))

		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.JSONEq(t, `{"error":"invalid request body"}`, rec.Body.String())
	})

	t.Run("a normal registry write at the default limits is answered as before", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h, registry, _ := testQueryRegistryHandler(t, ctrl)
		registry.EXPECT().UpsertQuery(gomock.Any(), gomock.Any()).Return(nil)
		n := negroni.New(middlewares.BodyLimit(config.DefaultHTTPMaxBodyBytes, config.DefaultHTTPMaxInflightBodyBytes, time.Second))
		n.UseHandlerFunc(h.Create)
		rec := httptest.NewRecorder()

		n.ServeHTTP(rec, queryRegistryRequest(http.MethodPost, "/_QUERIES/registry", normal, nil))

		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	})

	t.Run("a body near the cap at the default limits is answered as before", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h, registry, _ := testQueryRegistryHandler(t, ctrl)
		registry.EXPECT().UpsertQuery(gomock.Any(), gomock.Any()).Return(nil)
		n := negroni.New(middlewares.BodyLimit(config.DefaultHTTPMaxBodyBytes, config.DefaultHTTPMaxInflightBodyBytes, time.Second))
		n.UseHandlerFunc(h.Create)
		rec := httptest.NewRecorder()

		n.ServeHTTP(rec, queryRegistryRequest(http.MethodPost, "/_QUERIES/registry", registryShapes()[0].body(maxQueryRegistryBody), nil))

		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	})

	t.Run("behind the body layer, a budget below the charge gets its 413 with no store call", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h, _, _ := testQueryRegistryHandler(t, ctrl)
		// The body layer raises the budget to max_body, so both are set below the charge.
		n := negroni.New(middlewares.BodyLimit(512<<10, 512<<10, time.Second))
		n.UseHandlerFunc(h.Create)
		rec := httptest.NewRecorder()

		n.ServeHTTP(rec, queryRegistryRequest(http.MethodPost, "/_QUERIES/registry", registryShapes()[0].body(256<<10), nil))

		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.JSONEq(t, `{"error":"request body is too large to process"}`, rec.Body.String())
	})

	t.Run("the charge covers ReadAll and the decode at every size", func(t *testing.T) {
		sweepGCOff(t)
		ctrl := gomock.NewController(t)
		h, _, _ := testQueryRegistryHandler(t, ctrl)
		for _, shape := range registryShapes() {
			for _, contentLength := range []string{"declared", "chunked"} {
				worst, worstCharge := int64(0), int64(0)
				minHeadroom := 0.0
				for i, size := range append([]int{256}, chargeSweepSizes(8, 16, 20, maxQueryRegistryBody+1)...) {
					body := shape.body(size)
					c := &stepCharger{amounts: make([]int64, 0, 4)}
					req := httptest.NewRequest(http.MethodPost, "/_QUERIES/registry", bytes.NewReader(body))
					if contentLength == "chunked" {
						req.ContentLength = -1
					}
					req = req.WithContext(requestbudget.With(req.Context(), c))
					rec := httptest.NewRecorder()
					var err error

					delta := coldAllocs(func() { _, err = h.decodeBody(rec, req) })
					if i == 0 {
						continue // warm-up: one-off lazy initialisation is not per request
					}
					if size <= maxQueryRegistryBody {
						require.NoError(t, err, "%s %s %d", shape.name, contentLength, size)
					}
					require.GreaterOrEqual(t, c.total, delta, "%s %s body %d: charge %d, allocated %d", shape.name, contentLength, size, c.total, delta)
					if delta > worst {
						worst, worstCharge = delta, c.total
					}
					if headroom := float64(c.total) / float64(delta); minHeadroom == 0 || headroom < minHeadroom {
						minHeadroom = headroom
					}
				}
				t.Logf("%-20s %-8s worst allocated %8d, its charge %8d, least charge/allocated %.2f",
					shape.name, contentLength, worst, worstCharge, minHeadroom)
			}
		}
	})
}
