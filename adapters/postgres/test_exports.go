package postgres

import (
	"context"
	"net/http"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/postgres/internal/connection"
)

// SetDBConnectForTest replaces sqlx.Connect for unit tests outside this package
// (e.g. app composition-root tests) and returns a restore function.
// Callers must not use t.Parallel().
func SetDBConnectForTest(fn func(driverName, dataSourceName string) (*sqlx.DB, error)) func() {
	return connection.SetDBConnectForTest(fn)
}

// ChkInvalidIdentifierExported exposes chkInvalidIdentifier for integration tests.
func ChkInvalidIdentifierExported(identifier ...string) bool {
	return chkInvalidIdentifier(identifier...)
}

// ColumnsByRequestExported exposes columnsByRequest for integration tests.
func ColumnsByRequestExported(r *http.Request) ([]string, error) {
	return columnsByRequest(r)
}

// FieldsByPermissionExported exposes fieldsByPermission for integration tests.
func FieldsByPermissionExported(a adapters.Adapter, database, schema, table, operation, userName string) []string {
	p, ok := a.(*postgres)
	if !ok {
		return nil
	}
	return p.fieldsByPermission(database, schema, table, operation, userName)
}

// ClearStmtExported clears the prepared statement cache for integration tests.
func ClearStmtExported(a adapters.Adapter) {
	p, ok := a.(*postgres)
	if !ok {
		return
	}
	p.ClearStmt()
}

// GetStmtExported returns the statement cache for integration tests.
func GetStmtExported(a adapters.Adapter) *Stmt {
	p, ok := a.(*postgres)
	if !ok {
		return nil
	}
	return p.GetStmt()
}

// WriteSQLExported runs a write SQL statement for integration tests.
func WriteSQLExported(a adapters.Adapter, sql string, values []interface{}) adapters.Scanner {
	p, ok := a.(*postgres)
	if !ok {
		return nil
	}
	return p.WriteSQL(sql, values)
}

// WriteSQLCtxExported runs a write SQL statement with context for integration tests.
func WriteSQLCtxExported(ctx context.Context, a adapters.Adapter, sql string, values []interface{}) adapters.Scanner {
	p, ok := a.(*postgres)
	if !ok {
		return nil
	}
	return p.WriteSQLCtx(ctx, sql, values)
}

// PrepareExported prepares a statement for integration tests.
func PrepareExported(a adapters.Adapter, db *sqlx.DB, sql string) error {
	p, ok := a.(*postgres)
	if !ok {
		return ErrNotPostgresAdapter
	}
	_, release, err := p.acquireCachedStmt(context.Background(), db, nil, sql)
	if err != nil {
		return err
	}
	release()
	return nil
}

func SetStmtCacheCapacityExported(n int) (restore func()) {
	prev := processStmts.setCapacity(n)
	return func() { processStmts.setCapacity(prev) }
}

func StmtCacheLenExported() int {
	return processStmts.len()
}

func SetStmtCacheByteBudgetExported(n int) (restore func()) {
	prev := processStmts.setByteBudget(n)
	return func() { processStmts.setByteBudget(prev) }
}

func StmtCacheBytesExported() int {
	return processStmts.byteLen()
}

func StmtCacheLiveExported() int {
	return processStmts.liveLen()
}

func SetStmtCacheIdleTTLExported(ttl, interval time.Duration) (restore func()) {
	prevTTL, prevInterval := processStmts.setIdleTTL(ttl, interval)
	return func() { processStmts.setIdleTTL(prevTTL, prevInterval) }
}

func InjectDBExported(a adapters.Adapter, db *sqlx.DB) error {
	p, ok := a.(*postgres)
	if !ok {
		return ErrNotPostgresAdapter
	}
	name := p.conn.GetDatabase()
	if name == "" {
		name = p.cfg.PGDatabase
		p.conn.SetDatabase(name)
	}
	p.conn.InjectDBForTest(p.conn.GetURI(name), db)
	return nil
}

func SessionExecExported(ctx context.Context, a adapters.Adapter, sql string) error {
	p, ok := a.(*postgres)
	if !ok {
		return ErrNotPostgresAdapter
	}
	db, err := p.dbFromCtx(ctx)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, sql)
	return err
}

func SessionValueExported(ctx context.Context, a adapters.Adapter, sql string) (string, error) {
	p, ok := a.(*postgres)
	if !ok {
		return "", ErrNotPostgresAdapter
	}
	db, err := p.dbFromCtx(ctx)
	if err != nil {
		return "", err
	}
	var v string
	err = db.QueryRowContext(ctx, sql).Scan(&v)
	return v, err
}
