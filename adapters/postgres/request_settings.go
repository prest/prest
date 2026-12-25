package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/jmoiron/sqlx"

	"github.com/prest/prest/v2/adapters"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/internal/logsafe"
	"github.com/prest/prest/v2/scanner"
)

// inRequestTx runs exec for a statement of the request ctx belongs to. Without
// request settings in ctx (pctx.WithRequestSettings) exec runs on db, as
// before. With them it runs in a transaction that first applies every setting
// with set_config(name, value, true): local settings end with the transaction,
// so the pooled connection never carries one request's values into the next.
// exec gets either db or tx, never both, and must read the whole result before
// it returns. The transaction commits when exec reports no error and rolls
// back otherwise.
func (adapter *postgres) inRequestTx(ctx context.Context, db *sqlx.DB, exec func(db *sqlx.DB, tx *sql.Tx) adapters.Scanner) adapters.Scanner {
	settings, ok := pctx.RequestSettingsFromContext(ctx)
	if !ok {
		return exec(db, nil)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		slog.Error("could not begin transaction", "err", logsafe.Error(err))
		return &scanner.PrestScanner{Error: err}
	}
	if err = applyRequestSettings(ctx, tx, settings); err != nil {
		slog.Error("could not apply request settings", "err", logsafe.Error(err))
		rollback(tx)
		return &scanner.PrestScanner{Error: err}
	}
	return finishTx(tx, exec(nil, tx))
}

func finishTx(tx *sql.Tx, sc adapters.Scanner) adapters.Scanner {
	if sc.Err() != nil {
		rollback(tx)
		return sc
	}
	if err := tx.Commit(); err != nil {
		slog.Error("could not commit transaction", "err", logsafe.Error(err))
		return &scanner.PrestScanner{Error: err}
	}
	return sc
}

// applyRequestSettings sets every request setting local to tx in a single
// statement. Names and values are both bound, so neither is parsed as SQL.
func applyRequestSettings(ctx context.Context, tx *sql.Tx, settings pctx.RequestSettings) error {
	names := slices.Sorted(maps.Keys(settings))
	calls := make([]string, len(names))
	args := make([]any, 0, 2*len(names))
	for i, name := range names {
		calls[i] = fmt.Sprintf("set_config($%d, $%d, true)", 2*i+1, 2*i+2)
		args = append(args, name, settings[name])
	}
	_, err := tx.ExecContext(ctx, "SELECT "+strings.Join(calls, ", "), args...)
	return err
}

// rollback ends tx after a failure. The failure is what the caller reports, so
// a rollback error is only logged.
func rollback(tx *sql.Tx) {
	if err := tx.Rollback(); err != nil {
		slog.Error("could not roll back transaction", "err", logsafe.Error(err))
	}
}
