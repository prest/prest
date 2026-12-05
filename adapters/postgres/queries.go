package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/jmoiron/sqlx"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/scanner"
	"github.com/prest/prest/v2/internal/logsafe"

	"log/slog"
)

// logFailedSQL emits the statement that failed at debug level only.
//
// Call it solely from paths a script template cannot reach — the CRUD
// insert/update/delete builders. WriteSQL and WriteSQLCtx are excluded: scripts
// render request headers and query parameters straight into the statements those
// two execute, so the SQL text there is caller-controlled data, not a fixed
// pREST-built statement.
func logFailedSQL(sql string) {
	slog.Debug("failed sql", "sql", sql)
}

// WriteSQL perform INSERT's, UPDATE's, DELETE's operations
func (adapter *postgres) WriteSQL(sql string, values []interface{}) (sc adapters.Scanner) {
	db, err := adapter.conn.Get()
	if err != nil {
		slog.Error("connection get error", "err", logsafe.Error(err))
		sc = &scanner.PrestScanner{Error: fmt.Errorf("connection get error: %w", err)}
		return
	}
	stmt, err := adapter.Prepare(db, sql)
	if err != nil {
		slog.Error("could not prepare sql", "err", logsafe.Error(err))
		sc = &scanner.PrestScanner{Error: fmt.Errorf("could not prepare sql: %w", err)}
		return
	}

	valuesAux := make([]interface{}, 0, len(values))
	for i := 0; i < len(values); i++ {
		valuesAux = append(valuesAux, values[i])
	}

	result, err := stmt.Exec(valuesAux...)
	if err != nil {
		slog.Error("could not execute sql", "err", logsafe.Error(err))
		err = fmt.Errorf("could not peform sql: %w", err)
		sc = &scanner.PrestScanner{Error: err}
		return
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		err = fmt.Errorf("could not rows affected: %v", err)
		sc = &scanner.PrestScanner{Error: err}
		return
	}

	data := make(map[string]interface{})
	data["rows_affected"] = rowsAffected
	var resultByte []byte
	resultByte, err = json.Marshal(data)
	sc = &scanner.PrestScanner{
		Error: err,
		Buff:  bytes.NewBuffer(resultByte),
	}
	return
}

// WriteSQLCtx perform INSERT's, UPDATE's, DELETE's operations
func (adapter *postgres) WriteSQLCtx(ctx context.Context, SQL string, values []interface{}) (sc adapters.Scanner) {
	db, err := adapter.dbFromCtx(ctx)
	if err != nil {
		slog.Error("connection get error", "err", logsafe.Error(err))
		sc = &scanner.PrestScanner{Error: fmt.Errorf("connection get error: %w", err)}
		return
	}
	return adapter.inRequestTx(ctx, db, func(db *sqlx.DB, tx *sql.Tx) adapters.Scanner {
		return adapter.writeSQL(ctx, db, tx, SQL, values)
	})
}

// writeSQL runs the write statement of WriteSQLCtx on tx, or on db when tx is
// nil.
func (adapter *postgres) writeSQL(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string, values []interface{}) (sc adapters.Scanner) {
	var stmt *sql.Stmt
	var err error
	if tx != nil {
		stmt, err = adapter.PrepareTxContext(ctx, tx, SQL)
	} else {
		stmt, err = adapter.PrepareContext(ctx, db, SQL)
	}
	if err != nil {
		slog.Error("could not prepare sql", "err", logsafe.Error(err))
		sc = &scanner.PrestScanner{Error: fmt.Errorf("could not prepare sql: %w", err)}
		return
	}

	valuesAux := make([]interface{}, 0, len(values))
	for i := 0; i < len(values); i++ {
		valuesAux = append(valuesAux, values[i])
	}

	result, err := stmt.ExecContext(ctx, valuesAux...)
	if err != nil {
		slog.Error("could not execute sql", "err", logsafe.Error(err))
		err = fmt.Errorf("could not peform sql: %w", err)
		sc = &scanner.PrestScanner{Error: err}
		return
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		err = fmt.Errorf("could not rows affected: %v", err)
		sc = &scanner.PrestScanner{Error: err}
		return
	}

	data := make(map[string]interface{})
	data["rows_affected"] = rowsAffected
	var resultByte []byte
	resultByte, err = json.Marshal(data)
	sc = &scanner.PrestScanner{
		Error: err,
		Buff:  bytes.NewBuffer(resultByte),
	}
	return
}

// ExecuteScripts run sql templates created by users
func (adapter *postgres) ExecuteScripts(method, sql string, values []interface{}) (sc adapters.Scanner) {
	switch method {
	case "GET":
		return adapter.Query(sql, values...)
	case "POST", "PUT", "PATCH", "DELETE":
		return adapter.WriteSQL(sql, values)
	}
	return &scanner.PrestScanner{Error: fmt.Errorf("invalid method %s", method)}
}

// ExecuteScriptsCtx run sql templates created by users
func (adapter *postgres) ExecuteScriptsCtx(ctx context.Context, method, sql string, values []interface{}) (sc adapters.Scanner) {
	switch method {
	case "GET":
		return adapter.QueryCtx(ctx, sql, values...)
	case "POST", "PUT", "PATCH", "DELETE":
		return adapter.WriteSQLCtx(ctx, sql, values)
	}
	return &scanner.PrestScanner{Error: fmt.Errorf("invalid method %s", method)}
}
