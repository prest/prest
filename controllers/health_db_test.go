package controllers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/registry"

	"github.com/stretchr/testify/require"
)

// stubAdapter answers Adapter for registry bookkeeping and records the pings
// this test makes; every other port is unused, so it stays nil.
type stubAdapter struct {
	adapters.Adapter
	pinged int
	err    error
}

func (s *stubAdapter) Ping(context.Context) error {
	s.pinged++
	return s.err
}

// stubReadiness reports whatever the default adapter would have said.
type stubReadiness struct {
	pingAlls int
	err      error
}

func (s *stubReadiness) PingAll(context.Context) error {
	s.pingAlls++
	return s.err
}

// TestCheckRegistryHealth_PingsEachAlias covers the mixed-engine registry from
// the report: the PostgreSQL and the MySQL alias are checked through their own
// adapter, so neither engine is asked to open the other one's database.
func TestCheckRegistryHealth_PingsEachAlias(t *testing.T) {
	t.Parallel()

	pgdb, shop := &stubAdapter{}, &stubAdapter{}
	reg := registry.NewRegistry()
	require.NoError(t, reg.Register("pgdb", pgdb))
	require.NoError(t, reg.Register("shop", shop))

	require.NoError(t, CheckRegistryHealth(reg)(context.Background()))
	require.Equal(t, 1, pgdb.pinged)
	require.Equal(t, 1, shop.pinged)
}

// TestCheckRegistryHealth_ReportsFailingAlias pins that one unreachable alias
// fails the check and names it, so an operator can see which database the probe
// is complaining about.
func TestCheckRegistryHealth_ReportsFailingAlias(t *testing.T) {
	t.Parallel()

	up, down := &stubAdapter{}, &stubAdapter{err: errors.New("dial tcp 127.0.0.1:3306: connect: connection refused")}
	reg := registry.NewRegistry()
	require.NoError(t, reg.Register("pgdb", up))
	require.NoError(t, reg.Register("shop", down))

	err := CheckRegistryHealth(reg)(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), `"shop"`)
	require.Contains(t, err.Error(), "connection refused")
}

// TestNewHandlers_ReadyUsesRegistryInRegistryMode is the regression test for
// /_ready: the default adapter reports itself healthy while one registered alias
// is down, and the probe must still answer 503.
func TestNewHandlers_ReadyUsesRegistryInRegistryMode(t *testing.T) {
	t.Parallel()

	reg := registry.NewRegistry()
	require.NoError(t, reg.Register("pgdb", &stubAdapter{}))
	require.NoError(t, reg.Register("shop", &stubAdapter{err: errors.New("database unavailable")}))

	readiness := &stubReadiness{}
	h := NewHandlers(Deps{Readiness: readiness, AdapterRegistry: reg, RegistryMode: true}, nil)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/_ready", nil)
	h.Ready.ServeHTTP(rec, req.WithContext(withTestTimeout(req.Context())))

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.JSONEq(t, `{"error":"database unavailable"}`, rec.Body.String())
	require.Zero(t, readiness.pingAlls, "readiness must not fall back to the default adapter in registry mode")
}

// TestNewHandlers_ReadyUsesPingAllWithoutRegistry keeps single-database and
// served-alias setups on the default adapter.
func TestNewHandlers_ReadyUsesPingAllWithoutRegistry(t *testing.T) {
	t.Parallel()

	readiness := &stubReadiness{}
	h := NewHandlers(Deps{Readiness: readiness, AdapterRegistry: registry.NewRegistry()}, nil)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/_ready", nil)
	h.Ready.ServeHTTP(rec, req.WithContext(withTestTimeout(req.Context())))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, readiness.pingAlls)
}

// TestNewHandlers_ReadyAllAliasesUp answers 200 when every alias of a mixed
// registry is reachable.
func TestNewHandlers_ReadyAllAliasesUp(t *testing.T) {
	t.Parallel()

	reg := registry.NewRegistry()
	require.NoError(t, reg.Register("pgdb", &stubAdapter{}))
	require.NoError(t, reg.Register("shop", &stubAdapter{}))

	h := NewHandlers(Deps{Readiness: &stubReadiness{err: errors.New("must not be called")}, AdapterRegistry: reg, RegistryMode: true}, nil)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/_ready", nil)
	h.Ready.ServeHTTP(rec, req.WithContext(withTestTimeout(req.Context())))

	require.Equal(t, http.StatusOK, rec.Code)
}
