package connection

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"

	"github.com/jmoiron/sqlx"
	"github.com/ncruces/go-sqlite3/driver"
	"golang.org/x/sync/singleflight"

	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlerr"
	"github.com/prest/prest/v2/config"
)

const (
	sqlxDriverName = "sqlite3"
	defaultMaxOpen = 10
	readSchemaSQL  = `SELECT COUNT(*) FROM sqlite_schema`
)

var openDB = openHardened

type Manager struct {
	cfg     *config.Prest
	mu      sync.RWMutex
	db      *sqlx.DB
	alias   string
	opening singleflight.Group
}

func NewManager(cfg *config.Prest) *Manager {
	if cfg == nil {
		cfg = &config.Prest{}
	}
	return &Manager{cfg: cfg}
}

func (m *Manager) Get() (*sqlx.DB, error) {
	if db := m.pooled(); db != nil {
		return db, nil
	}
	result, err, _ := m.opening.Do("", func() (any, error) {
		if db := m.pooled(); db != nil {
			return db, nil
		}
		db, err := m.open()
		if err != nil {
			return nil, err
		}
		m.store(db)
		return db, nil
	})
	if err != nil {
		return nil, err
	}
	return result.(*sqlx.DB), nil
}

func (m *Manager) GetOwned(name string) (*sqlx.DB, error) {
	if !m.Owns(name) {
		return nil, fmt.Errorf("unknown database alias %q", name)
	}
	return m.Get()
}

func (m *Manager) Owns(name string) bool {
	return name == "" || name == m.GetDatabase() || name == m.cfg.PGDatabase
}

func (m *Manager) Check() error {
	path := m.cfg.SQLitePath
	if path == "" {
		return fmt.Errorf("%w: sqlite path is empty", config.ErrSQLiteConfig)
	}
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%w: sqlite file %q does not exist", config.ErrSQLiteConfig, path)
	case err != nil:
		return fmt.Errorf("%w: sqlite file: %w", config.ErrSQLiteConfig, err)
	case info.IsDir():
		return fmt.Errorf("%w: sqlite path %q is a directory", config.ErrSQLiteConfig, path)
	case !info.Mode().IsRegular():
		return fmt.Errorf("%w: sqlite path %q is not a regular file", config.ErrSQLiteConfig, path)
	}
	return nil
}

func (m *Manager) SetDatabase(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.alias = name
}

func (m *Manager) GetDatabase() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.alias
}

func (m *Manager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db != nil {
		_ = m.db.Close()
		m.db = nil
	}
}

func (m *Manager) pooled() *sqlx.DB {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.db
}

func (m *Manager) store(db *sqlx.DB) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.db = db
}

func (m *Manager) open() (*sqlx.DB, error) {
	dsn, err := BuildDSN(m.cfg.SQLitePath, m.cfg.SQLiteReadOnly)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	db, err := openDB(dsn)
	if err != nil {
		return nil, sqlerr.Wrap(ctx, err)
	}
	maxOpen, maxIdle := poolLimits(m.cfg)
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	var objects int64
	if err := db.QueryRowContext(ctx, readSchemaSQL).Scan(&objects); err != nil {
		_ = db.Close()
		return nil, sqlerr.Wrap(ctx, err)
	}
	return db, nil
}

func poolLimits(cfg *config.Prest) (open, idle int) {
	open, idle = cfg.PGMaxOpenConn, cfg.PGMaxIdleConn
	if open <= 0 {
		open = defaultMaxOpen
	}
	if idle == 0 {
		idle = open
	}
	return open, idle
}

func openHardened(dsn string) (*sqlx.DB, error) {
	opener, err := (&driver.SQLite{}).OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	return sqlx.NewDb(sql.OpenDB(&connector{Connector: opener, prepare: hardenOpened}), sqlxDriverName), nil
}

func hardenOpened(ctx context.Context, opened sqldriver.Conn) error {
	conn, err := as[driver.Conn](opened)
	if err != nil {
		return err
	}
	raw := conn.Raw()
	defer raw.SetInterrupt(raw.SetInterrupt(ctx))
	return harden(raw)
}
