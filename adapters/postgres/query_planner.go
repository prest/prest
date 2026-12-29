package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/queryplan"
	"github.com/prest/prest/v2/scanner"

	"github.com/jmoiron/sqlx"
)

func (adapter *postgres) ExplainRow(ctx context.Context, SQL string, params ...interface{}) ([]byte, error) {
	db, err := adapter.dbFromCtx(ctx)
	if err != nil {
		return nil, fmt.Errorf("select database for query plan: %w", err)
	}
	sc := adapter.inRequestTx(ctx, db, func(db *sqlx.DB, tx *sql.Tx) adapters.Scanner {
		return adapter.explainRow(ctx, db, tx, SQL, params...)
	})
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return sc.Bytes(), nil
}

func (adapter *postgres) explainRow(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string, params ...interface{}) adapters.Scanner {
	stmt, release, err := adapter.acquireUncachedStmt(ctx, db, tx, SQL)
	if err != nil {
		return &scanner.PrestScanner{Error: fmt.Errorf("prepare query plan statement: %w", err)}
	}
	defer release()
	var raw []byte
	if err := stmt.QueryRowContext(ctx, params...).Scan(&raw); err != nil {
		return &scanner.PrestScanner{Error: fmt.Errorf("read query plan result: %w", err)}
	}
	return &scanner.PrestScanner{Buff: bytes.NewBuffer(raw), IsQuery: true}
}

func (adapter *postgres) Explain(SQL string, params ...interface{}) (*queryplan.Node, error) {
	return adapter.queryPlanner().Explain(SQL, params...)
}

func (adapter *postgres) ExplainCtx(ctx context.Context, SQL string, params ...interface{}) (*queryplan.Node, error) {
	return adapter.queryPlanner().ExplainCtx(ctx, SQL, params...)
}

func (adapter *postgres) queryPlanner() queryplan.Planner {
	if adapter.planner != nil {
		return adapter.planner
	}
	return queryplan.NewPostgres(adapter)
}
