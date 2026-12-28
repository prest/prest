package postgres

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/prest/prest/v2/requestbudget"
)

const (
	defaultStmtCacheSize = 512
	maxCachedSQLLen      = 4 << 10
	maxCachedBytes       = 512 << 10
	stmtIdleTTL          = 60 * time.Second
	stmtSweepEvery       = 30 * time.Second
)

type stmtKey struct {
	db  *sql.DB
	sql string
}

type stmtEntry struct {
	key      stmtKey
	owner    *Stmt
	dbKey    string
	stmt     *sql.Stmt
	refs     int
	evicted  bool
	lastUsed time.Time
}

type stmtCache struct {
	mu         sync.Mutex
	capacity   int
	maxBytes   int
	live       int
	liveBytes  int
	lru        *list.List
	index      map[stmtKey]*list.Element
	now        func() time.Time
	newTicker  func(time.Duration) (<-chan time.Time, func())
	onSweep    func()
	idleTTL    time.Duration
	sweepEvery time.Duration
	sweeping   bool
	stopCh     chan struct{}
	doneCh     chan struct{}
}

var processStmts = newStmtCache(defaultStmtCacheSize)

var errNoSlot = errors.New("statement cache has no free slot")

func newStmtCache(capacity int) *stmtCache {
	return &stmtCache{
		capacity:   capacity,
		maxBytes:   maxCachedBytes,
		lru:        list.New(),
		index:      make(map[stmtKey]*list.Element),
		now:        time.Now,
		newTicker:  newStdTicker,
		onSweep:    func() {},
		idleTTL:    stmtIdleTTL,
		sweepEvery: stmtSweepEvery,
	}
}

func newStdTicker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

func (c *stmtCache) startSweeperLocked() {
	if c.sweeping {
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	c.sweeping, c.stopCh, c.doneCh = true, stop, done
	tick, stopTick := c.newTicker(c.sweepEvery)
	go c.sweep(tick, stopTick, c.onSweep, stop, done)
}

func (c *stmtCache) sweep(tick <-chan time.Time, stopTick, swept func(), stop, done chan struct{}) {
	defer close(done)
	defer stopTick()
	for {
		select {
		case <-stop:
			return
		case <-tick:
			exit := c.sweepTick(stop)
			swept()
			if exit {
				return
			}
		}
	}
}

func (c *stmtCache) sweepTick(stop chan struct{}) bool {
	c.mu.Lock()
	expired := c.sweepExpiredLocked(c.now())
	exit := c.lru.Len() == 0 && c.live == 0
	if exit && c.stopCh == stop {
		c.sweeping, c.stopCh, c.doneCh = false, nil, nil
	}
	c.mu.Unlock()
	closeStmts(expired)
	return exit
}

func (c *stmtCache) sweepExpiredLocked(now time.Time) []*sql.Stmt {
	var expired []*sql.Stmt
	for el := c.lru.Front(); el != nil; {
		next := el.Next()
		if e := el.Value.(*stmtEntry); e.refs == 0 && now.Sub(e.lastUsed) >= c.idleTTL {
			expired = append(expired, c.removeLocked(el))
		}
		el = next
	}
	return expired
}

func (c *stmtCache) stopSweeper() {
	c.mu.Lock()
	stop, done := c.stopCh, c.doneCh
	c.sweeping, c.stopCh, c.doneCh = false, nil, nil
	c.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
}

func (c *stmtCache) setIdleTTL(ttl, every time.Duration) (time.Duration, time.Duration) {
	c.mu.Lock()
	prevTTL, prevEvery := c.idleTTL, c.sweepEvery
	c.idleTTL, c.sweepEvery = ttl, every
	restart := c.sweeping
	c.mu.Unlock()
	if restart {
		c.stopSweeper()
		c.mu.Lock()
		if c.lru.Len() > 0 {
			c.startSweeperLocked()
		}
		c.mu.Unlock()
	}
	return prevTTL, prevEvery
}

func (c *stmtCache) acquire(ctx context.Context, owner *Stmt, dbKey string, db *sql.DB, SQL string, prepare func(context.Context) (*sql.Stmt, error)) (*sql.Stmt, func(), error) {
	stmt, e, err := c.lease(ctx, owner, dbKey, db, SQL, prepare)
	if err != nil {
		return nil, nil, err
	}
	var once sync.Once
	return stmt, func() { once.Do(func() { c.release(e) }) }, nil
}

func (c *stmtCache) lease(ctx context.Context, owner *Stmt, dbKey string, db *sql.DB, SQL string, prepare func(context.Context) (*sql.Stmt, error)) (*sql.Stmt, *stmtEntry, error) {
	key := stmtKey{db: db, sql: SQL}
	n := len(SQL)
	c.mu.Lock()
	if e := c.hitLocked(key); e != nil {
		c.mu.Unlock()
		return e.stmt, e, nil
	}
	idle, ok := c.makeRoomLocked(n)
	if ok {
		c.live++
		c.liveBytes += n
	}
	c.mu.Unlock()
	closeStmts(idle)
	if !ok {
		return nil, nil, errNoSlot
	}

	stmt, err := prepare(ctx)

	c.mu.Lock()
	if err != nil {
		c.unreserveLocked(n)
		c.mu.Unlock()
		return nil, nil, err
	}
	if e := c.hitLocked(key); e != nil {
		c.unreserveLocked(n)
		c.mu.Unlock()
		_ = stmt.Close()
		return e.stmt, e, nil
	}
	e := &stmtEntry{key: key, owner: owner, dbKey: dbKey, stmt: stmt, refs: 1, lastUsed: c.now()}
	c.index[key] = c.lru.PushFront(e)
	c.startSweeperLocked()
	c.mu.Unlock()
	return stmt, e, nil
}

func (c *stmtCache) hitLocked(key stmtKey) *stmtEntry {
	el, ok := c.index[key]
	if !ok {
		return nil
	}
	e := el.Value.(*stmtEntry)
	e.refs++
	c.lru.MoveToFront(el)
	return e
}

func (c *stmtCache) fitsLocked(live, liveBytes, n int) bool {
	return live+1 <= c.capacity && liveBytes+n <= c.maxBytes
}

func (c *stmtCache) makeRoomLocked(n int) ([]*sql.Stmt, bool) {
	if c.fitsLocked(c.live, c.liveBytes, n) {
		return nil, true
	}
	idleCount, idleBytes := 0, 0
	for el := c.lru.Front(); el != nil; el = el.Next() {
		if e := el.Value.(*stmtEntry); e.refs == 0 {
			idleCount++
			idleBytes += len(e.key.sql)
		}
	}
	if !c.fitsLocked(c.live-idleCount, c.liveBytes-idleBytes, n) {
		return nil, false
	}
	var idle []*sql.Stmt
	for el := c.lru.Back(); el != nil && !c.fitsLocked(c.live, c.liveBytes, n); {
		prev := el.Prev()
		if el.Value.(*stmtEntry).refs == 0 {
			idle = append(idle, c.removeLocked(el))
		}
		el = prev
	}
	return idle, true
}

func (c *stmtCache) unreserveLocked(n int) {
	c.live--
	c.liveBytes -= n
}

func (c *stmtCache) release(e *stmtEntry) {
	c.mu.Lock()
	e.refs--
	idle := e.refs == 0 && e.evicted
	if idle {
		c.unreserveLocked(len(e.key.sql))
	} else if e.refs == 0 {
		e.lastUsed = c.now()
	}
	c.mu.Unlock()
	if idle {
		_ = e.stmt.Close()
	}
}

func (c *stmtCache) evictLocked() []*sql.Stmt {
	var idle []*sql.Stmt
	for c.lru.Len() > 0 && (c.live > max(c.capacity, 0) || c.liveBytes > c.maxBytes) {
		if stmt := c.removeLocked(c.lru.Back()); stmt != nil {
			idle = append(idle, stmt)
		}
	}
	return idle
}

func (c *stmtCache) removeLocked(el *list.Element) *sql.Stmt {
	e := c.lru.Remove(el).(*stmtEntry)
	delete(c.index, e.key)
	if e.refs == 0 {
		c.unreserveLocked(len(e.key.sql))
		return e.stmt
	}
	e.evicted = true
	return nil
}

func (c *stmtCache) dropOwner(owner *Stmt) {
	if owner == nil {
		return
	}
	var idle []*sql.Stmt
	c.mu.Lock()
	for el := c.lru.Front(); el != nil; {
		next := el.Next()
		if el.Value.(*stmtEntry).owner == owner {
			if stmt := c.removeLocked(el); stmt != nil {
				idle = append(idle, stmt)
			}
		}
		el = next
	}
	c.mu.Unlock()
	closeStmts(idle)
}

func (c *stmtCache) setCapacity(n int) int {
	c.mu.Lock()
	prev := c.capacity
	c.capacity = n
	idle := c.evictLocked()
	c.mu.Unlock()
	closeStmts(idle)
	return prev
}

func (c *stmtCache) setByteBudget(n int) int {
	c.mu.Lock()
	prev := c.maxBytes
	c.maxBytes = n
	idle := c.evictLocked()
	c.mu.Unlock()
	closeStmts(idle)
	return prev
}

func (c *stmtCache) byteLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.liveBytes
}

func (c *stmtCache) liveLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live
}

func (c *stmtCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Len()
}

func (c *stmtCache) snapshot(owner *Stmt) map[string]map[string]*sql.Stmt {
	out := make(map[string]map[string]*sql.Stmt)
	c.mu.Lock()
	defer c.mu.Unlock()
	for el := c.lru.Front(); el != nil; el = el.Next() {
		e := el.Value.(*stmtEntry)
		if e.owner != owner {
			continue
		}
		if out[e.dbKey] == nil {
			out[e.dbKey] = make(map[string]*sql.Stmt)
		}
		out[e.dbKey][e.key.sql] = e.stmt
	}
	return out
}

func closeStmts(stmts []*sql.Stmt) {
	for _, stmt := range stmts {
		_ = stmt.Close()
	}
}

func closeStmtFunc(stmt *sql.Stmt) func() {
	return func() { _ = stmt.Close() }
}

func (s *Stmt) cacheable(tx *sql.Tx, SQL string) bool {
	return tx == nil && s.pgCache && s.cache != nil && len(SQL) <= maxCachedSQLLen
}

func (s *Stmt) cacheableFor(ctx context.Context, tx *sql.Tx, SQL string) bool {
	_, hasBody := requestbudget.Lookup(ctx)
	return !hasBody && s.cacheable(tx, SQL)
}

func prepareHeld(ctx context.Context, db *sqlx.DB, SQL string) (*sql.Stmt, func(), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	stmt, err := conn.PrepareContext(ctx, SQL)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	var once sync.Once
	return stmt, func() {
		once.Do(func() {
			_ = stmt.Close()
			_ = conn.Close()
		})
	}, nil
}

func prepareOnTx(ctx context.Context, tx *sql.Tx, SQL string) (*sql.Stmt, func(), error) {
	stmt, err := tx.PrepareContext(ctx, SQL)
	if err != nil {
		return nil, nil, err
	}
	return stmt, closeStmtFunc(stmt), nil
}

func (p *postgres) acquireUncachedStmt(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string) (*sql.Stmt, func(), error) {
	if tx != nil {
		return prepareOnTx(ctx, tx, SQL)
	}
	return prepareHeld(ctx, db, SQL)
}

func (p *postgres) acquireCachedStmt(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string) (*sql.Stmt, func(), error) {
	s := p.getStmts()
	if !s.cacheableFor(ctx, tx, SQL) {
		return p.acquireUncachedStmt(ctx, db, tx, SQL)
	}
	stmt, release, err := s.cache.acquire(ctx, s, p.conn.CacheKeyForDB(db), db.DB, SQL, func(ctx context.Context) (*sql.Stmt, error) {
		return db.PrepareContext(ctx, SQL)
	})
	if errors.Is(err, errNoSlot) {
		return prepareHeld(ctx, db, SQL)
	}
	return stmt, release, err
}

func (p *postgres) acquireGuardedStmt(ctx context.Context, db *sqlx.DB, tx *sql.Tx, bare, SQL string) (*sql.Stmt, func(), error) {
	s := p.getStmts()
	if s.cacheableFor(ctx, tx, SQL) {
		stmt, release, err := s.cache.acquire(ctx, s, p.conn.CacheKeyForDB(db), db.DB, SQL, func(ctx context.Context) (*sql.Stmt, error) {
			if err := p.guardBare(ctx, db, nil, bare); err != nil {
				return nil, err
			}
			return db.PrepareContext(ctx, SQL)
		})
		if !errors.Is(err, errNoSlot) {
			return stmt, release, err
		}
	}
	if err := p.guardBare(ctx, db, tx, bare); err != nil {
		return nil, nil, err
	}
	return p.acquireUncachedStmt(ctx, db, tx, SQL)
}

func openSession(ctx context.Context, db *sqlx.DB, tx *sql.Tx) (describeSession, func(), error) {
	if tx != nil {
		return tx, func() {}, nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	return conn, func() { _ = conn.Close() }, nil
}

func prepareOnSession(ctx context.Context, s describeSession, SQL string) (*sql.Stmt, func(), error) {
	stmt, err := s.PrepareContext(ctx, SQL)
	if err != nil {
		return nil, nil, err
	}
	return stmt, closeStmtFunc(stmt), nil
}

func prepareCallerOwned(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string) (*sql.Stmt, error) {
	if tx != nil {
		return tx.PrepareContext(ctx, SQL)
	}
	return db.PrepareContext(ctx, SQL)
}

// Prepare statement.
// SQL passed here is assembled by the adapter from HTTP requests: identifiers and
// operators are validated (ident.IsValid, GetQueryOperator) and filter values use
// $n placeholders. pREST is a PostgREST-style query surface by design.
func (s *Stmt) Prepare(dbKey string, db *sqlx.DB, tx *sql.Tx, SQL string) (statement *sql.Stmt, err error) {
	return s.PrepareContext(context.Background(), dbKey, db, tx, SQL)
}

// PrepareContext statement with context for cancellation/deadline support.
func (s *Stmt) PrepareContext(ctx context.Context, dbKey string, db *sqlx.DB, tx *sql.Tx, SQL string) (statement *sql.Stmt, err error) {
	if tx != nil || !s.pgCache {
		return prepareCallerOwned(ctx, db, tx, SQL)
	}
	if !s.cacheable(nil, SQL) {
		return nil, ErrStmtNotCacheable
	}
	statement, e, err := s.cache.lease(ctx, s, dbKey, db.DB, SQL, func(ctx context.Context) (*sql.Stmt, error) {
		return db.PrepareContext(ctx, SQL)
	})
	if errors.Is(err, errNoSlot) {
		return nil, ErrStmtNotCacheable
	}
	if err != nil {
		return nil, err
	}
	s.cache.release(e)
	return statement, nil
}

// Prepare statement func
func (p *postgres) Prepare(db *sqlx.DB, SQL string) (stmt *sql.Stmt, err error) {
	return p.getStmts().Prepare(p.conn.CacheKeyForDB(db), db, nil, SQL)
}

// PrepareContext statement func
func (p *postgres) PrepareContext(ctx context.Context, db *sqlx.DB, SQL string) (stmt *sql.Stmt, err error) {
	return p.getStmts().PrepareContext(ctx, p.conn.CacheKeyForDB(db), db, nil, SQL)
}

// PrepareTx statement func
func (p *postgres) PrepareTx(tx *sql.Tx, SQL string) (stmt *sql.Stmt, err error) {
	return p.getStmts().Prepare("", nil, tx, SQL)
}

// PrepareTxContext statement func with context for cancellation/deadline support.
func (p *postgres) PrepareTxContext(ctx context.Context, tx *sql.Tx, SQL string) (stmt *sql.Stmt, err error) {
	return p.getStmts().PrepareContext(ctx, "", nil, tx, SQL)
}
