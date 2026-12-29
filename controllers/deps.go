package controllers

import (
	"time"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/config"
)

// ResponseCacher stores HTTP response payloads for cacheable requests.
type ResponseCacher interface {
	BuntSet(key, value string)
}

type QueryGuard interface {
	Wrap(adapters.QueryExecutor) adapters.QueryExecutor
}

func guardedExecutor(guard QueryGuard, executor adapters.QueryExecutor) adapters.QueryExecutor {
	if guard == nil {
		return executor
	}
	return guard.Wrap(executor)
}

// AuthConfig holds authentication settings for AuthHandler.
type AuthConfig struct {
	Enabled  bool
	AuthType string
	JWTKey   string
	Schema   string
	Table    string
	Username string
	Password string
	Encrypt  string
	// TokenTTL is how long tokens issued by Login stay valid; zero means
	// config.DefaultAuthTokenTTL.
	TokenTTL time.Duration
}

// Deps bundles dependencies for HTTP handlers.
type Deps struct {
	Catalog         adapters.CatalogQuerier
	Builder         adapters.RequestQueryBuilder
	Executor        adapters.QueryExecutor
	SQL             adapters.SQLBuilder
	Dialect         adapters.Dialect
	Perms           adapters.PermissionsChecker
	Scripts         adapters.ScriptRunner
	QueryRegistry   adapters.QueryRegistry
	ScriptPerms     adapters.ScriptPermissionsChecker
	DB              adapters.DatabaseRegistry
	Pinger          adapters.DatabasePinger
	Readiness       adapters.ReadinessChecker
	Cache           ResponseCacher
	AdapterRegistry adapters.Registry // Multi-database adapter registry
	AdapterName     string            // Default engine name reported by /_health
	RegistryMode    bool              // [[databases]] configured: aliases come from AdapterRegistry
	PGDatabase      string
	Auth            AuthConfig
	Expose          config.ExposeConf
	// AllowUnscopedWrites lets DELETE/PUT/PATCH run without a WHERE condition.
	AllowUnscopedWrites bool
	AccessRestrict      bool
	MaxRows             int
	MaxBatchRecords     int
	QueryGuard          QueryGuard
}

// NewDepsFromConfig builds handler dependencies from application config.
func NewDepsFromConfig(p *config.Prest) Deps {
	var cacher ResponseCacher
	if p.Cache.Enabled {
		cacher = &p.Cache
	}
	var queryRegistry adapters.QueryRegistry
	var scriptPerms adapters.ScriptPermissionsChecker
	if reg, ok := p.Adapter.(adapters.QueryRegistry); ok {
		queryRegistry = reg
	}
	if perms, ok := p.Adapter.(adapters.ScriptPermissionsChecker); ok {
		scriptPerms = perms
	}
	// Dialect is optional; nil makes auth return ErrAuthDialectMissing.
	var dialect adapters.Dialect
	if d, ok := p.Adapter.(adapters.Dialect); ok {
		dialect = d
	}
	return Deps{
		Catalog:             p.Adapter,
		Builder:             p.Adapter,
		Executor:            p.Adapter,
		SQL:                 p.Adapter,
		Dialect:             dialect,
		Perms:               p.Adapter,
		Scripts:             p.Adapter,
		QueryRegistry:       queryRegistry,
		ScriptPerms:         scriptPerms,
		DB:                  p.Adapter,
		Pinger:              p.Adapter,
		Readiness:           p.Adapter,
		Cache:               cacher,
		RegistryMode:        p.HasDatabaseRegistry(),
		PGDatabase:          p.PGDatabase,
		Expose:              p.ExposeConf,
		AllowUnscopedWrites: p.AccessConf.AllowUnscopedWrites,
		AccessRestrict:      p.AccessConf.Restrict,
		MaxRows:             p.MaxRows(),
		MaxBatchRecords:     p.MaxBatchRecords(),
		Auth: AuthConfig{
			Enabled:  p.AuthEnabled,
			AuthType: p.AuthType,
			JWTKey:   p.JWTKey,
			Schema:   p.AuthSchema,
			Table:    p.AuthTable,
			Username: p.AuthUsername,
			Password: p.AuthPassword,
			Encrypt:  p.AuthEncrypt,
			TokenTTL: p.AuthTokenTTL,
		},
	}
}

// Handlers groups all HTTP handlers for route registration.
type Handlers struct {
	Auth          *AuthHandler
	Catalog       *CatalogHandler
	MCP           *MCPHandler
	Table         *TableHandler
	CRUD          *CRUDHandler
	Script        *ScriptHandler
	QueryRegistry *QueryRegistryHandler
	Health        *HealthHandler
	Ready         *HealthHandler
}

// NewHandlers constructs handlers from dependencies.
func NewHandlers(deps Deps, cfg *config.Prest) *Handlers {
	checks := DefaultCheckList(deps.Pinger)
	health := NewHealthHandler(checks)
	health.adapterName = deps.AdapterName
	readyChecks := DefaultReadyCheckList(deps.Readiness)
	if deps.RegistryMode && deps.AdapterRegistry != nil {
		readyChecks = RegistryReadyCheckList(deps.AdapterRegistry)
	}
	table := NewTableHandler(deps.Executor, deps.Perms, deps.DB)
	table.expose = deps.Expose
	h := &Handlers{
		Auth:    NewAuthHandler(deps.Executor, deps.Dialect, deps.Auth),
		Catalog: NewCatalogHandler(deps),
		MCP:     NewMCPHandler(deps),
		Table:   table,
		CRUD:    NewCRUDHandler(deps),
		Script:  NewScriptHandler(deps),
		Health:  health,
		Ready:   NewHealthHandler(readyChecks),
	}
	if cfg != nil && deps.QueryRegistry != nil && cfg.QueriesConf.RegisterEnabled && cfg.QueriesConf.Storage == config.QueriesStorageDatabase {
		h.QueryRegistry = NewQueryRegistryHandler(deps, cfg.QueriesConf)
	}
	return h
}

// NewHandlersFromConfig builds handlers from application config.
func NewHandlersFromConfig(p *config.Prest) *Handlers {
	return NewHandlers(NewDepsFromConfig(p), p)
}
