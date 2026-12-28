package controllers

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prest/prest/v2/adapters/mock"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/cache"
	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestNewDepsFromConfig(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	adapter := mockgen.NewMockAdapter(ctrl)
	p := &config.Prest{
		Adapter:      adapter,
		PGDatabase:   "prest-test",
		AuthEnabled:  true,
		AuthType:     "body",
		JWTKey:       "test-jwt-hmac-secret-key-32bytes",
		AuthSchema:   "public",
		AuthTable:    "users",
		AuthUsername: "username",
		AuthPassword: "password",
		AuthEncrypt:  "MD5",
		AuthTokenTTL: 30 * time.Minute,
		Cache:        cache.Config{Enabled: true},
		AccessConf:   config.AccessConf{AllowUnscopedWrites: true, Restrict: true},
	}

	deps := NewDepsFromConfig(p)
	require.Equal(t, adapter, deps.Catalog)
	require.Equal(t, adapter, deps.DB)
	require.Equal(t, adapter, deps.Executor)
	require.Equal(t, "prest-test", deps.PGDatabase)
	require.NotNil(t, deps.Cache)
	require.True(t, deps.Auth.Enabled)
	require.Equal(t, "body", deps.Auth.AuthType)
	require.Equal(t, "test-jwt-hmac-secret-key-32bytes", deps.Auth.JWTKey)
	require.Equal(t, 30*time.Minute, deps.Auth.TokenTTL)
	require.True(t, deps.AllowUnscopedWrites)
	require.True(t, deps.AccessRestrict)
	require.True(t, NewCatalogHandler(deps).restrict)
	require.Equal(t, config.DefaultHTTPMaxBatchRecords, deps.MaxBatchRecords)

	// A configured record cap is carried into Deps.
	p.HTTPMaxBatchRecords = 42
	require.Equal(t, 42, NewDepsFromConfig(p).MaxBatchRecords)
}

func TestNewDepsFromConfigMaxRows(t *testing.T) {
	t.Parallel()

	require.Equal(t, 7, NewDepsFromConfig(&config.Prest{HTTPMaxRows: 7}).MaxRows)
	require.Equal(t, 10000, NewDepsFromConfig(&config.Prest{}).MaxRows)
	require.Equal(t, 10000, NewDepsFromConfig(&config.Prest{HTTPMaxRows: -3}).MaxRows)
}

func TestNewDepsFromConfig_CacheDisabled(t *testing.T) {
	t.Parallel()

	p := &config.Prest{Cache: cache.Config{Enabled: false}}
	deps := NewDepsFromConfig(p)
	require.Nil(t, deps.Cache)
}

func TestNewHandlers(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	adapter := mockgen.NewMockAdapter(ctrl)
	h := NewHandlers(Deps{
		Catalog:  adapter,
		Builder:  adapter,
		Executor: adapter,
		SQL:      adapter,
		Perms:    adapter,
		Scripts:  adapter,
		DB:       adapter,
	}, nil)

	require.NotNil(t, h.Auth)
	require.NotNil(t, h.Catalog)
	require.NotNil(t, h.MCP)
	require.NotNil(t, h.Table)
	require.NotNil(t, h.CRUD)
	require.NotNil(t, h.Script)
	require.NotNil(t, h.Health)
}

func TestNewHandlersFromConfig(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	adapter := mockgen.NewMockAdapter(ctrl)
	h := NewHandlersFromConfig(&config.Prest{Adapter: adapter})
	require.NotNil(t, h.CRUD)
}

func TestNewHandlers_QueryRegistryRequiresAdapter(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	adapter := mockgen.NewMockAdapter(ctrl)
	cfg := &config.Prest{
		QueriesConf: config.QueriesConf{
			RegisterEnabled: true,
			Storage:         config.QueriesStorageDatabase,
		},
	}

	h := NewHandlers(Deps{
		Catalog:  adapter,
		Builder:  adapter,
		Executor: adapter,
		SQL:      adapter,
		Perms:    adapter,
		Scripts:  adapter,
		DB:       adapter,
	}, cfg)
	require.Nil(t, h.QueryRegistry)
}

func TestNewHandlers_QueryRegistryWithAdapter(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	registry := mockgen.NewMockQueryRegistry(ctrl)
	cfg := &config.Prest{
		QueriesConf: config.QueriesConf{
			RegisterEnabled: true,
			Storage:         config.QueriesStorageDatabase,
		},
	}

	h := NewHandlers(Deps{
		QueryRegistry: registry,
		DB:            mockgen.NewMockAdapter(ctrl),
	}, cfg)
	require.NotNil(t, h.QueryRegistry)
}

// Dialect is optional: an adapter without it leaves deps.Dialect nil so auth
// reports ErrAuthDialectMissing instead of panicking.
func TestNewDepsFromConfig_DialectOptional(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deps := NewDepsFromConfig(&config.Prest{Adapter: mockgen.NewMockAdapter(ctrl)})
	require.Nil(t, deps.Dialect)

	withDialect := mock.New(t)
	deps = NewDepsFromConfig(&config.Prest{Adapter: withDialect})
	require.Equal(t, withDialect, deps.Dialect)
}

func TestNewHandlers_WiresExposeIntoCatalogRoutes(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	h := NewHandlers(Deps{
		Catalog:  mockgen.NewMockCatalogQuerier(ctrl),
		Builder:  mockgen.NewMockRequestQueryBuilder(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
		DB:       mockgen.NewMockDatabaseRegistry(ctrl),
		Expose:   config.ExposeConf{Enabled: true, TableListing: false},
	}, nil)

	rec := httptest.NewRecorder()
	h.Catalog.ListTablesByDatabaseAndSchema(rec, crudRequest(http.MethodGet, "/prest-test/public",
		map[string]string{"database": "prest-test", "schema": "public"}))
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Equal(t, "unauthorized listing", decodeErrBody(t, rec))

	rec = httptest.NewRecorder()
	h.Table.Show(rec, crudRequest(http.MethodGet, "/show/prest-test/public/users",
		map[string]string{"database": "prest-test", "schema": "public", "table": "users"}))
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Equal(t, "unauthorized listing", decodeErrBody(t, rec))
}
