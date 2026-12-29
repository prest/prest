package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"
	"github.com/ncruces/go-sqlite3"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/sqlite/internal/acl"
	"github.com/prest/prest/v2/adapters/sqlite/internal/catalog"
	"github.com/prest/prest/v2/adapters/sqlite/internal/connection"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlerr"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlgen"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
)

const probeSQL = `SELECT COUNT(*) FROM sqlite_schema`

type Adapter struct {
	*sqlgen.Builder
	*catalog.Catalog
	*acl.Checker

	cfg  *config.Prest
	conn *connection.Manager
}

var (
	_ adapters.Adapter                  = (*Adapter)(nil)
	_ adapters.DatabaseConnector        = (*Adapter)(nil)
	_ adapters.DatabaseAccessor         = (*Adapter)(nil)
	_ adapters.DatabasePinger           = (*Adapter)(nil)
	_ adapters.QueryRegistry            = (*Adapter)(nil)
	_ adapters.ScriptPermissionsChecker = (*Adapter)(nil)
	_ adapters.SystemTableEnsurer       = (*Adapter)(nil)
	_ adapters.DatabaseSchemaScoper     = (*Adapter)(nil)
	_ adapters.RequestColumnsLister     = (*Adapter)(nil)
	_ adapters.SchemaJoinBuilder        = (*Adapter)(nil)
	_ adapters.GroupByBinder            = (*Adapter)(nil)
	_ adapters.Dialect                  = (*Adapter)(nil)
)

func New(cfg *config.Prest) adapters.Adapter {
	if cfg == nil {
		cfg = &config.Prest{}
	}
	return &Adapter{
		Builder: sqlgen.New(cfg),
		Catalog: catalog.New(cfg),
		Checker: acl.New(cfg),
		cfg:     cfg,
		conn:    connection.NewManager(cfg),
	}
}

func Connect(ad adapters.Adapter) error {
	c, ok := ad.(adapters.DatabaseConnector)
	if !ok {
		return errNotConnector
	}
	return c.Connect()
}

func SetDBOpenForTest(fn func(dsn string) (*sqlx.DB, error)) func() {
	return connection.SetDBOpenForTest(fn)
}

func (a *Adapter) Connect() error {
	if a.GetDatabase() == "" {
		a.SetDatabase(a.cfg.PGDatabase)
	}
	if err := a.conn.Check(); err != nil {
		return err
	}
	_, err := a.conn.Get()
	switch {
	case err == nil,
		errors.Is(err, config.ErrSQLiteConfig),
		errors.Is(err, sqlite3.BUSY),
		errors.Is(err, sqlite3.LOCKED):
		return err
	default:
		return fmt.Errorf("%w: sqlite file %q cannot be read as a database: %v", config.ErrSQLiteConfig, a.cfg.SQLitePath, err)
	}
}

func (a *Adapter) DB() (*sqlx.DB, error) { return a.conn.Get() }

func (a *Adapter) Ping(ctx context.Context) error {
	db, err := a.conn.Get()
	if err != nil {
		return err
	}
	var objects int64
	return sqlerr.Wrap(ctx, db.QueryRowContext(ctx, probeSQL).Scan(&objects))
}

func (a *Adapter) PingAll(ctx context.Context) error { return a.Ping(ctx) }

func (a *Adapter) SetDatabase(name string) { a.conn.SetDatabase(name) }

func (a *Adapter) GetDatabase() string { return a.conn.GetDatabase() }

func (a *Adapter) Aliases() []string {
	name := a.cfg.PGDatabase
	if a.cfg.HasDatabaseRegistry() && a.GetDatabase() != "" {
		name = a.GetDatabase()
	}
	if name == "" {
		return nil
	}
	return []string{name}
}

func (a *Adapter) IsRegistered(alias string) bool {
	if a.cfg.HasDatabaseRegistry() {
		return a.conn.Owns(alias)
	}
	return alias != "" && alias == a.cfg.PGDatabase
}

func (a *Adapter) PhysicalName(alias string) string {
	if a.cfg.PGDatabase != "" {
		return a.cfg.PGDatabase
	}
	return alias
}

func (a *Adapter) GetTransaction() (*sql.Tx, error) {
	return a.GetTransactionCtx(context.Background())
}

func (a *Adapter) GetTransactionCtx(ctx context.Context) (*sql.Tx, error) {
	db, err := a.dbFromCtx(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	return tx, sqlerr.Wrap(ctx, err)
}

func (a *Adapter) dbFromCtx(ctx context.Context) (*sqlx.DB, error) {
	name, _ := ctx.Value(pctx.DBNameKey).(string)
	return a.conn.GetOwned(name)
}
