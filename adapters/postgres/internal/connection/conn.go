package connection

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/internal/logsafe"

	"github.com/jmoiron/sqlx"
	// Used pg drive on sqlx
	_ "github.com/lib/pq"
	"golang.org/x/sync/singleflight"
)

// Pool struct
type Pool struct {
	Mtx *sync.RWMutex
	DB  map[string]*sqlx.DB
}

// Manager holds connection pool state for a single config instance.
type Manager struct {
	cfg          *config.Prest
	mu           sync.RWMutex
	pool         *Pool
	currDatabase string
	addDB        singleflight.Group
	driverName   string
	afterConnect func(*sql.DB)
}

// dbConnect opens a database connection. Overridden in unit tests.
// do not use this function directly, use Get() instead
// nolint:revive
var dbConnect = sqlx.Connect

var connMaxIdleTime = time.Minute

// defaultDriverName is the lib/pq driver used to open pooled connections when
// no instrumented driver is injected.
const defaultDriverName = "postgres"

// ManagerOption configures a Manager at construction time.
type ManagerOption func(*Manager)

// WithDriverName sets the database/sql driver used to open pooled connections
// (e.g. an otelsql-wrapped driver). An empty name is ignored, preserving the
// default lib/pq "postgres" driver.
func WithDriverName(name string) ManagerOption {
	return func(m *Manager) {
		if name != "" {
			m.driverName = name
		}
	}
}

// WithAfterConnect registers a hook invoked with the underlying *sql.DB
// immediately after a pooled connection is created (e.g. to register OTel DB
// pool metrics), without importing the OTel SDK into this package.
func WithAfterConnect(fn func(*sql.DB)) ManagerOption {
	return func(m *Manager) { m.afterConnect = fn }
}

// NewManager creates a connection manager for the given config. Options may
// inject an instrumented driver name and a post-connect hook.
func NewManager(cfg *config.Prest, opts ...ManagerOption) *Manager {
	m := &Manager{cfg: cfg, driverName: defaultDriverName}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

func (m *Manager) getPool() *Pool {
	m.mu.RLock()
	if m.pool != nil {
		pool := m.pool
		m.mu.RUnlock()
		return pool
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pool == nil {
		m.pool = &Pool{
			Mtx: &sync.RWMutex{},
			DB:  make(map[string]*sqlx.DB),
		}
	}
	return m.pool
}

func (m *Manager) hasRegistry() bool {
	return m.cfg.HasDatabaseRegistry()
}

// GetURI postgres connection URI for alias or legacy database name. Values are
// quoted as BuildURI quotes them.
func (m *Manager) GetURI(name string) string {
	if conf, ok := m.cfg.ProfileByAlias(name); ok {
		return BuildURI(conf, m.cfg)
	}

	dbName := name
	if dbName == "" {
		dbName = m.cfg.PGDatabase
	}
	dbURI := fmt.Sprintf("user=%s dbname=%s host=%s port=%v sslmode=%v connect_timeout=%d",
		quoteURIValue(m.cfg.PGUser),
		quoteURIValue(dbName),
		quoteURIValue(m.cfg.PGHost),
		m.cfg.PGPort,
		quoteURIValue(m.cfg.PGSSLMode),
		m.cfg.PGConnTimeout)
	if m.cfg.PGPass != "" {
		dbURI += " password=" + quoteURIValue(m.cfg.PGPass)
	}
	if m.cfg.PGSSLCert != "" {
		dbURI += " sslcert=" + quoteURIValue(m.cfg.PGSSLCert)
	}
	if m.cfg.PGSSLKey != "" {
		dbURI += " sslkey=" + quoteURIValue(m.cfg.PGSSLKey)
	}
	if m.cfg.PGSSLRootCert != "" {
		dbURI += " sslrootcert=" + quoteURIValue(m.cfg.PGSSLRootCert)
	}
	if m.cfg.PGTimezone != "" {
		dbURI += " timezone=" + m.cfg.PGTimezone
	}
	return dbURI
}

// BuildURI builds a postgres connection URI from a database profile. Values are
// quoted when needed, so a space in one cannot end it early; the timezone is
// validated at load and stays bare because withoutTimezone strips it by shape.
func BuildURI(conf config.DatabaseConf, defaults *config.Prest) string {
	tz := conf.Timezone
	if tz == "" {
		tz = defaults.PGTimezone
	}
	if conf.URL != "" {
		return urlWithTimezone(conf.URL, tz)
	}

	dbName := conf.Database
	if dbName == "" {
		dbName = defaults.PGDatabase
	}
	port := conf.Port
	if port == 0 {
		port = defaults.PGPort
	}
	sslMode := conf.SSL.Mode
	if sslMode == "" {
		sslMode = defaults.PGSSLMode
	}
	user := conf.User
	if user == "" {
		user = defaults.PGUser
	}
	host := conf.Host
	if host == "" {
		host = defaults.PGHost
	}

	dbURI := fmt.Sprintf("user=%s dbname=%s host=%s port=%v sslmode=%v connect_timeout=%d",
		quoteURIValue(user),
		quoteURIValue(dbName),
		quoteURIValue(host),
		port,
		quoteURIValue(sslMode),
		defaults.PGConnTimeout,
	)
	if conf.Pass != "" {
		dbURI += " password=" + quoteURIValue(conf.Pass)
	} else if defaults.PGPass != "" {
		dbURI += " password=" + quoteURIValue(defaults.PGPass)
	}
	if conf.SSL.Cert != "" {
		dbURI += " sslcert=" + quoteURIValue(conf.SSL.Cert)
	}
	if conf.SSL.Key != "" {
		dbURI += " sslkey=" + quoteURIValue(conf.SSL.Key)
	}
	if conf.SSL.RootCert != "" {
		dbURI += " sslrootcert=" + quoteURIValue(conf.SSL.RootCert)
	}
	if tz != "" {
		dbURI += " timezone=" + tz
	}
	return dbURI
}

// timezoneParam is the lib/pq startup parameter that sets the session TimeZone.
const timezoneParam = "timezone"

// urlWithTimezone makes the configured zone the only session timezone of a
// postgres URL DSN: every timezone query pair (any case, raw or %-escaped key)
// is dropped, the other pairs are kept byte-for-byte, and tz, when set, is
// appended. A URL that does not parse, is not postgres/postgresql, or needs no
// change is returned verbatim.
func urlWithTimezone(raw, tz string) string {
	u, err := url.Parse(raw)
	if err != nil || !isPostgresScheme(u.Scheme) {
		return raw
	}
	rawQuery, removed := stripTimezonePairs(u.RawQuery)
	if !removed && tz == "" {
		return raw
	}
	u.RawQuery = appendTimezone(rawQuery, tz)
	return u.String()
}

// isPostgresScheme reports whether a URL scheme selects lib/pq.
func isPostgresScheme(scheme string) bool {
	return strings.EqualFold(scheme, "postgres") || strings.EqualFold(scheme, "postgresql")
}

// stripTimezonePairs drops every "&"-separated pair of a raw query whose key
// is timezone, keeping the other pairs byte-for-byte, malformed ones included
// (lib/pq skips only those and applies the rest). It reports whether a pair
// was dropped.
func stripTimezonePairs(rawQuery string) (string, bool) {
	pairs := strings.Split(rawQuery, "&")
	kept := pairs[:0]
	removed := false
	for _, pair := range pairs {
		key, _, _ := strings.Cut(pair, "=")
		if isTimezoneKey(key) {
			removed = true
			continue
		}
		kept = append(kept, pair)
	}
	return strings.Join(kept, "&"), removed
}

// isTimezoneKey reports whether a raw query key, as written or unescaped,
// names the timezone parameter in any case.
func isTimezoneKey(key string) bool {
	if strings.EqualFold(key, timezoneParam) {
		return true
	}
	unescaped, err := url.QueryUnescape(key)
	return err == nil && strings.EqualFold(unescaped, timezoneParam)
}

// appendTimezone adds timezone=<tz> to a raw query; an empty tz adds nothing.
func appendTimezone(rawQuery, tz string) string {
	if tz == "" {
		return rawQuery
	}
	if rawQuery != "" {
		rawQuery += "&"
	}
	return rawQuery + timezoneParam + "=" + url.QueryEscape(tz)
}

// Get gets a Postgres connection adding it to the pool if needed
func (m *Manager) Get() (*sqlx.DB, error) {
	DB := m.getDatabaseFromPool(m.GetDatabase())
	// Connection is already in the pool
	if DB != nil {
		return DB, nil
	}

	// Connection is not in the pool, add it
	DB, err := m.AddDatabaseToPool(m.GetDatabase())

	return DB, err
}

// GetFromPool tries to get the db name from the db pool
// will return error if not found
func (m *Manager) GetFromPool(dbName string) (*sqlx.DB, error) {
	DB := m.getDatabaseFromPool(dbName)
	if DB == nil {
		return nil, errors.New("db not found in pool")
	}
	return DB, nil
}

// GetPool gets the connection pool
func (m *Manager) GetPool() *Pool {
	return m.getPool()
}

// CloseAllAndResetPool closes all pooled connections and clears the pool atomically.
func (m *Manager) CloseAllAndResetPool() {
	p := m.getPool()
	p.Mtx.Lock()
	for _, db := range p.DB {
		_ = db.Close()
	}
	p.DB = make(map[string]*sqlx.DB)
	p.Mtx.Unlock()
	m.mu.Lock()
	m.currDatabase = ""
	m.mu.Unlock()
}

// poolLimitsFor returns the maximum number of idle and open connections for
// a given database. It uses the global limits if the database is not found in
// the registry.
func (m *Manager) poolLimitsFor(name string) (maxIdle, maxOpen int) {
	maxIdle = m.cfg.PGMaxIdleConn
	maxOpen = m.cfg.PGMaxOpenConn
	if conf, ok := m.cfg.ProfileByAlias(name); ok {
		if conf.MaxIdleConn != 0 {
			maxIdle = conf.MaxIdleConn
		}
		if conf.MaxOpenConn != 0 {
			maxOpen = conf.MaxOpenConn
		}
	}
	return maxIdle, maxOpen
}

func (m *Manager) getDatabaseFromPool(name string) *sqlx.DB {
	uri := m.GetURI(name)
	p := m.getPool()

	p.Mtx.RLock()
	DB := p.DB[uri]
	p.Mtx.RUnlock()

	return DB
}

// maxPools caps the distinct connection pools one Manager opens. Callers are
// expected to validate names first; this guards against one that does not.
const maxPools = 64

// errTooManyPools wraps dberr.ErrUnavailable so handlers answer 503.
var errTooManyPools = fmt.Errorf("%w: connection pool limit (%d) reached", dberr.ErrUnavailable, maxPools)

// poolFull reports whether no new pool may be added.
func (p *Pool) poolFull() bool {
	return len(p.DB) >= maxPools
}

// AddDatabaseToPool create and add connection to the pool
func (m *Manager) AddDatabaseToPool(name string) (*sqlx.DB, error) {
	if DB := m.getDatabaseFromPool(name); DB != nil {
		return DB, nil
	}

	uri := m.GetURI(name)
	result, err, _ := m.addDB.Do(uri, func() (interface{}, error) {
		if DB := m.getDatabaseFromPool(name); DB != nil {
			return DB, nil
		}

		p := m.getPool()
		p.Mtx.RLock()
		full := p.poolFull()
		p.Mtx.RUnlock()
		if full {
			slog.Warn("refusing new database pool: limit reached", "database", name, "limit", maxPools)
			return nil, errTooManyPools
		}

		DB, err := m.connect(name, uri)
		if err != nil {
			return nil, err
		}
		maxIdle, maxOpen := m.poolLimitsFor(name)
		DB.SetMaxIdleConns(maxIdle)
		DB.SetMaxOpenConns(maxOpen)
		DB.SetConnMaxIdleTime(connMaxIdleTime)
		if m.afterConnect != nil {
			m.afterConnect(DB.DB)
		}

		p.Mtx.Lock()
		if p.poolFull() {
			// Another name filled the last slot while this one connected.
			p.Mtx.Unlock()
			_ = DB.Close()
			slog.Warn("refusing new database pool: limit reached", "database", name, "limit", maxPools)
			return nil, errTooManyPools
		}
		p.DB[uri] = DB
		p.Mtx.Unlock()
		return DB, nil
	})
	if err != nil {
		return nil, err
	}
	DB, ok := result.(*sqlx.DB)
	if !ok {
		return nil, errors.New("unexpected connection pool result")
	}
	return DB, nil
}

// connect opens uri. When the server rejects its session timezone (its tzdata
// lacks a zone Go accepted), it warns and reconnects once without the zone, so
// the database keeps the server default instead of failing every request. The
// probe ping of sqlx.Connect makes this decision once per pool. Errors name the
// database and the failed attempt, wrap the driver error, and omit the DSN.
func (m *Manager) connect(name, uri string) (*sqlx.DB, error) {
	DB, err := m.dial(uri)
	if err == nil {
		return DB, nil
	}
	if !isTimezoneRejected(err) {
		return nil, fmt.Errorf("connect database %q: %w", name, err)
	}
	fallback := withoutTimezone(uri)
	if fallback == uri {
		return nil, fmt.Errorf("connect database %q: %w", name, err)
	}
	slog.Warn("postgres rejected session timezone, using server default", "database", name, "error", err)
	DB, err = m.dial(fallback)
	if err != nil {
		return nil, fmt.Errorf("connect database %q without session timezone: %w", name, err)
	}
	return DB, nil
}

// dial opens dsn with pg.application_name added as lib/pq's
// fallback_application_name. The name is added here, after GetURI and after
// withoutTimezone, so it never sits between a DSN and the timezone pair that
// withoutTimezone strips from its end.
func (m *Manager) dial(dsn string) (*sqlx.DB, error) {
	return dbConnect(m.driverName, appendApplicationName(dsn, m.cfg.PGApplicationName))
}

// isTimezoneRejected reports whether err is the server refusing the TimeZone
// startup parameter (SQLSTATE 22023 invalid_parameter_value).
func isTimezoneRejected(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "22023" &&
		strings.Contains(strings.ToLower(pqErr.Message), `"timezone"`)
}

// withoutTimezone drops the session timezone that GetURI/BuildURI added: every
// timezone pair of a URL DSN, or the trailing " timezone=<zone>" of a
// key/value DSN (validated zones contain no spaces).
func withoutTimezone(dsn string) string {
	if stripped := urlWithTimezone(dsn, ""); stripped != dsn {
		return stripped
	}
	i := strings.LastIndex(dsn, " "+timezoneParam+"=")
	if i < 0 || strings.Contains(dsn[i+1:], " ") {
		return dsn
	}
	return dsn[:i]
}

// MustGet get postgres connection
func (m *Manager) MustGet() *sqlx.DB {
	var err error
	var DB *sqlx.DB

	DB, err = m.Get()
	if err != nil {
		safeErr := logsafe.Error(err)
		slog.Error("Unable to connect to database", "error", safeErr)
		panic(safeErr)
	}
	return DB
}

// SetDatabase sets the current database in use
func (m *Manager) SetDatabase(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.currDatabase = name
}

// GetDatabase gets the current database in use
func (m *Manager) GetDatabase() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.currDatabase
}

// CacheKeyForDB returns a stable cache key for the given pool connection.
func (m *Manager) CacheKeyForDB(db *sqlx.DB) string {
	if db == nil {
		return ""
	}
	p := m.getPool()
	p.Mtx.RLock()
	defer p.Mtx.RUnlock()
	for uri, poolDB := range p.DB {
		if poolDB == db {
			return uri
		}
	}
	return fmt.Sprintf("%p", db)
}

// RegisteredAliases returns configured database aliases when a registry is active.
func (m *Manager) RegisteredAliases() []string {
	if !m.hasRegistry() {
		return nil
	}
	aliases := make([]string, len(m.cfg.Databases))
	for i, db := range m.cfg.Databases {
		aliases[i] = db.Alias
	}
	return aliases
}
