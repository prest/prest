package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/internal/logsafe"
	"github.com/prest/prest/v2/scanner"
)

const (
	writeCountSavepoint = "SAVEPOINT prest_write_count"
	writeCountRollback  = "ROLLBACK TO SAVEPOINT prest_write_count"
	writeCountRelease   = "RELEASE SAVEPOINT prest_write_count"
	sqlWhitespace       = " \t\n\r\f\v"
)

const (
	describeNamePrefix  = "prest_describe_"
	describeResultTypes = "SELECT result_types FROM pg_catalog.pg_prepared_statements WHERE name = $1"
	undefinedColumn     = "42703"
	duplicatePrepared   = "42P05"
)

var errUncountedWriteRows = errors.New("write script returns rows that cannot be counted")

type describeSession interface {
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func describeName() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return describeNamePrefix + hex.EncodeToString(b)
}

func describeFailed(err error) error {
	slog.Error("could not prepare sql", "err", logsafe.Error(err))
	return fmt.Errorf("could not prepare sql: %w", err)
}

func unpreparable(err error) bool {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code == duplicatePrepared {
		return false
	}
	class := pqErr.Code.Class()
	return class == "42" || class == "0A"
}

func undefinedResultTypes(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == undefinedColumn
}

func prepareDescribe(ctx context.Context, s describeSession, name, SQL string) error {
	if copyRefused(SQL) {
		return errUncountedWriteRows
	}
	stmt, release, err := prepareOnSession(ctx, s, "PREPARE "+name+" AS "+SQL)
	if err != nil {
		return err
	}
	defer release()
	_, err = stmt.ExecContext(ctx)
	return err
}

func deallocateDescribe(ctx context.Context, s describeSession, name string) error {
	_, err := s.ExecContext(context.WithoutCancel(ctx), "DEALLOCATE "+name)
	return err
}

func describeFallback(ctx context.Context, s describeSession, tx *sql.Tx, SQL string) error {
	if err := savepointStep(ctx, tx, writeCountSavepoint); err != nil {
		return describeFailed(err)
	}
	name := describeName()
	if err := prepareDescribe(ctx, s, name, SQL); err != nil {
		if !unpreparable(err) {
			return describeFailed(err)
		}
		if err := savepointStep(ctx, tx, writeCountRollback); err != nil {
			return describeFailed(err)
		}
		return undescribedVerdict(SQL)
	}
	var types sql.NullString
	if err := s.QueryRowContext(ctx, describeResultTypes, name).Scan(&types); err != nil {
		rerr := savepointStep(ctx, tx, writeCountRollback)
		derr := deallocateDescribe(ctx, s, name)
		if !undefinedResultTypes(err) {
			return describeFailed(err)
		}
		if err := errors.Join(rerr, derr); err != nil {
			return describeFailed(err)
		}
		return undescribedVerdict(SQL)
	}
	if err := deallocateDescribe(ctx, s, name); err != nil {
		return describeFailed(err)
	}
	if err := savepointStep(ctx, tx, writeCountRelease); err != nil {
		return describeFailed(err)
	}
	if types.Valid {
		slog.Warn("write script refused: it returns rows that cannot be counted")
		return errUncountedWriteRows
	}
	return nil
}

func undescribedVerdict(SQL string) error {
	if !rowlessStatement(SQL) {
		slog.Warn("write script refused: it cannot be described and may return rows")
		return errUncountedWriteRows
	}
	return nil
}

func execFallback(ctx context.Context, s describeSession, tx *sql.Tx, SQL string, values []any) adapters.Scanner {
	stmt, release, err := prepareOnSession(ctx, s, SQL)
	if err != nil {
		return &scanner.PrestScanner{Error: describeFailed(err)}
	}
	defer release()
	if err := describeFallback(ctx, s, tx, SQL); err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	if err := chargeSend(ctx, values); err != nil {
		return &scanner.PrestScanner{Error: err}
	}
	result, err := stmt.ExecContext(ctx, values...)
	if err != nil {
		slog.Error("could not execute sql", "err", logsafe.Error(err))
		return &scanner.PrestScanner{Error: fmt.Errorf("could not peform sql: %w", err)}
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return &scanner.PrestScanner{Error: fmt.Errorf("could not rows affected: %v", err)}
	}
	return rowsAffectedScanner(rowsAffected)
}

func writeCountSQL(script string) string {
	return "WITH w AS MATERIALIZED (" + script + "\n) SELECT count(*) FROM w"
}

func trimTerminator(script string) (plain, cut string) {
	plain = strings.TrimRight(script, sqlWhitespace+";")
	cut = plain
	for {
		next := strings.TrimRight(cutCommentTail(cut), sqlWhitespace+";")
		if next == cut {
			return plain, cut
		}
		cut = next
	}
}

func cutCommentTail(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == ';' && isCommentTail(s[i+1:]) {
			return s[:i]
		}
	}
	return s
}

func isCommentTail(t string) bool {
	for i := 0; i < len(t); {
		switch {
		case t[i] == ';' || strings.IndexByte(sqlWhitespace, t[i]) >= 0:
			i++
		case strings.HasPrefix(t[i:], "--"):
			end := strings.IndexAny(t[i:], "\n\r")
			if end < 0 {
				return true
			}
			i += end
		case strings.HasPrefix(t[i:], "/*"):
			n := blockCommentLen(t[i:])
			if n < 0 {
				return false
			}
			i += n
		default:
			return false
		}
	}
	return true
}

func blockCommentLen(t string) int {
	depth := 0
	for i := 0; i+1 < len(t); i++ {
		switch t[i : i+2] {
		case "/*":
			depth++
			i++
		case "*/":
			depth--
			i++
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

func savepointStep(ctx context.Context, tx *sql.Tx, step string) error {
	if tx == nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx, step); err != nil {
		slog.Error("could not run write count savepoint step", "err", logsafe.Error(err))
		return err
	}
	return nil
}

func prepareWriteCount(ctx context.Context, s describeSession, tx *sql.Tx, SQL string) (*sql.Stmt, func(), error) {
	if err := savepointStep(ctx, tx, writeCountSavepoint); err != nil {
		return nil, nil, err
	}
	plain, cut := trimTerminator(SQL)
	texts := []string{cut}
	if plain != cut {
		texts = append(texts, plain)
	}
	for _, text := range texts {
		stmt, release, err := prepareOnSession(ctx, s, writeCountSQL(text))
		if err == nil {
			if err := confirmSingleStatement(ctx, s, tx, SQL); err != nil {
				release()
				return nil, nil, err
			}
			return stmt, release, nil
		}
		if err := savepointStep(ctx, tx, writeCountRollback); err != nil {
			return nil, nil, err
		}
	}
	return nil, nil, nil
}

func confirmSingleStatement(ctx context.Context, s describeSession, tx *sql.Tx, SQL string) error {
	if err := savepointStep(ctx, tx, writeCountRelease); err != nil {
		return err
	}
	if copyRefused(SQL) {
		return errUncountedWriteRows
	}
	_, release, err := prepareOnSession(ctx, s, SQL)
	if err != nil {
		return describeFailed(err)
	}
	release()
	return nil
}

func (adapter *postgres) guardBare(ctx context.Context, db *sqlx.DB, tx *sql.Tx, SQL string) error {
	if copyRefused(SQL) {
		return errCopyStatement
	}
	_, release, err := adapter.acquireUncachedStmt(ctx, db, tx, SQL)
	if err != nil {
		return err
	}
	release()
	return nil
}
