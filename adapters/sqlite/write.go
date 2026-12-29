package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/sqlite/internal/rowjson"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlgen"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/dberr"
)

const (
	deferForeignKeysSQL = `PRAGMA defer_foreign_keys=on`
	resetQueryOnlySQL   = `PRAGMA query_only=off`
	totalChangesSQL     = `SELECT total_changes()`
)

func (a *Adapter) Insert(query string, params ...any) adapters.Scanner {
	return a.InsertCtx(context.Background(), query, params...)
}

func (a *Adapter) InsertCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	return a.insert(ctx, nil, query, params)
}

func (a *Adapter) InsertWithTransaction(tx *sql.Tx, query string, params ...any) adapters.Scanner {
	return a.insert(context.Background(), tx, query, params)
}

func (a *Adapter) Update(query string, params ...any) adapters.Scanner {
	return a.UpdateCtx(context.Background(), query, params...)
}

func (a *Adapter) UpdateCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	return a.change(ctx, nil, query, params)
}

func (a *Adapter) UpdateWithTransaction(tx *sql.Tx, query string, params ...any) adapters.Scanner {
	return a.change(context.Background(), tx, query, params)
}

func (a *Adapter) Delete(query string, params ...any) adapters.Scanner {
	return a.DeleteCtx(context.Background(), query, params...)
}

func (a *Adapter) DeleteCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	return a.change(ctx, nil, query, params)
}

func (a *Adapter) DeleteWithTransaction(tx *sql.Tx, query string, params ...any) adapters.Scanner {
	return a.change(context.Background(), tx, query, params)
}

func (a *Adapter) BatchInsertValues(query string, params ...any) adapters.Scanner {
	return a.BatchInsertValuesCtx(context.Background(), query, params...)
}

func (a *Adapter) BatchInsertValuesCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	target, err := sqlgen.ParseInsert(query)
	if err != nil {
		return scanErr(err)
	}
	placeholders := query[strings.LastIndex(query, " VALUES("):]
	return a.batchInsert(ctx, target, strings.Count(placeholders, "("), params)
}

func (a *Adapter) BatchInsertCopy(dbname, schema, table string, keys []string, params ...any) adapters.Scanner {
	return a.BatchInsertCopyCtx(context.Background(), dbname, schema, table, keys, params...)
}

func (a *Adapter) BatchInsertCopyCtx(ctx context.Context, dbname, schema, table string, keys []string, params ...any) adapters.Scanner {
	target, err := sqlgen.ParseInsert(a.InsertSQL(dbname, schema, table, strings.Join(keys, ","), "()"))
	if err != nil {
		return scanErr(err)
	}
	if len(target.Columns) == 0 {
		return scanErr(errNoBatchColumns)
	}
	return a.batchInsert(ctx, target, len(params)/len(target.Columns), params)
}

func (a *Adapter) insert(ctx context.Context, tx *sql.Tx, query string, params []any) adapters.Scanner {
	buf, err := a.write(ctx, tx, func(w *writer) ([]byte, error) {
		return w.returning(ctx, query+" RETURNING *", params, func(rows *sql.Rows) ([]byte, error) {
			return rowjson.Object(rows, rowjson.ReadBack(ctx))
		})
	})
	return jsonResult(ctx, buf, err, false)
}

func (a *Adapter) change(ctx context.Context, tx *sql.Tx, query string, params []any) adapters.Scanner {
	returning := strings.Contains(query, " RETURNING ")
	buf, err := a.write(ctx, tx, func(w *writer) ([]byte, error) {
		if !returning {
			n, err := w.exec(ctx, query, params)
			if err != nil {
				return nil, err
			}
			return countJSON("rows_affected", n)
		}
		return w.returning(ctx, query, params, func(rows *sql.Rows) ([]byte, error) {
			buf, _, more, err := rowjson.Array(rows, a.cfg.MaxRows(), rowjson.ReadBack(ctx))
			if more {
				return nil, dberr.ErrTooManyRows
			}
			return buf, err
		})
	})
	return jsonResult(ctx, buf, err, returning)
}

func (a *Adapter) batchInsert(ctx context.Context, target sqlgen.Insert, records int, params []any) adapters.Scanner {
	width := len(target.Columns)
	if records*width != len(params) {
		return scanErr(errBatchShape)
	}
	buf, err := a.write(ctx, nil, func(w *writer) ([]byte, error) {
		if _, err := w.tx.ExecContext(ctx, deferForeignKeysSQL); err != nil {
			return nil, err
		}
		inserted := rowjson.NewCollector(rowjson.ReadBack(ctx))
		collect := func(rows *sql.Rows) ([]byte, error) {
			_, err := inserted.Add(rows)
			return nil, err
		}
		present := make([]bool, width)
		for n := range records {
			record := params[n*width : (n+1)*width]
			for i, value := range record {
				_, omitted := value.(batchvalues.DefaultValue)
				present[i] = !omitted
			}
			if _, err := w.returning(ctx, target.Row(present), batchvalues.BoundValues(record), collect); err != nil {
				return nil, err
			}
		}
		return inserted.Bytes()
	})
	return jsonResult(ctx, buf, err, true)
}

func (a *Adapter) execScript(ctx context.Context, query string, values []any) adapters.Scanner {
	db, err := a.dbFromCtx(ctx)
	if err != nil {
		return scanErr(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return jsonResult(ctx, nil, err, false)
	}
	defer func() { _ = conn.Close() }()
	buf, err := scriptWrite(ctx, conn, query, values)
	if _, resetErr := conn.ExecContext(context.WithoutCancel(ctx), resetQueryOnlySQL); resetErr != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	return jsonResult(ctx, buf, err, false)
}

func scriptWrite(ctx context.Context, conn *sql.Conn, query string, values []any) ([]byte, error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return commit(tx, func(w *writer) ([]byte, error) {
		before, err := readInt(ctx, tx, totalChangesSQL)
		if err != nil {
			return nil, err
		}
		n, err := w.exec(ctx, query, values)
		if err != nil {
			return nil, err
		}
		after, err := readInt(ctx, tx, totalChangesSQL)
		if err != nil {
			return nil, err
		}
		if after == before {
			n = 0
		}
		return countJSON("rows_affected", n)
	})
}

func (a *Adapter) write(ctx context.Context, tx *sql.Tx, run func(w *writer) ([]byte, error)) ([]byte, error) {
	if tx != nil {
		return runWriter(tx, run)
	}
	tx, err := a.GetTransactionCtx(ctx)
	if err != nil {
		return nil, err
	}
	return commit(tx, run)
}

func commit(tx *sql.Tx, run func(w *writer) ([]byte, error)) ([]byte, error) {
	defer func() { _ = tx.Rollback() }()
	buf, err := runWriter(tx, run)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return buf, nil
}

func runWriter(tx *sql.Tx, run func(w *writer) ([]byte, error)) ([]byte, error) {
	w := &writer{tx: tx}
	defer w.close()
	return run(w)
}

type writer struct {
	tx    *sql.Tx
	stmt  *sql.Stmt
	query string
}

func (w *writer) exec(ctx context.Context, query string, params []any) (int64, error) {
	stmt, err := w.prepare(ctx, query, params)
	if err != nil {
		return 0, err
	}
	res, err := stmt.ExecContext(ctx, params...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (w *writer) returning(ctx context.Context, query string, params []any, read func(rows *sql.Rows) ([]byte, error)) ([]byte, error) {
	stmt, err := w.prepare(ctx, query, params)
	if err != nil {
		return nil, err
	}
	rows, err := stmt.QueryContext(ctx, params...)
	if err != nil {
		return nil, err
	}
	buf, err := read(rows)
	if err != nil {
		_ = rows.Close()
		return nil, err
	}
	return buf, rows.Close()
}

func (w *writer) prepare(ctx context.Context, query string, params []any) (*sql.Stmt, error) {
	if err := rowjson.ChargeSend(ctx, query, params); err != nil {
		return nil, err
	}
	if w.stmt != nil && w.query == query {
		return w.stmt, nil
	}
	w.close()
	stmt, err := w.tx.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	w.stmt, w.query = stmt, query
	return stmt, nil
}

func (w *writer) close() {
	if w.stmt != nil {
		_ = w.stmt.Close()
		w.stmt = nil
	}
}
