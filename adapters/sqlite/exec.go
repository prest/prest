package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/sqlite/internal/catalog"
	"github.com/prest/prest/v2/adapters/sqlite/internal/rowjson"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlerr"
	"github.com/prest/prest/v2/rowbudget"
)

const mainSchema = "main"

type page struct {
	buf  []byte
	last []any
	rows int
	more bool
}

func (a *Adapter) Query(query string, params ...any) adapters.Scanner {
	return a.QueryCtx(context.Background(), query, params...)
}

func (a *Adapter) QueryCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	var truncation *rowbudget.Truncation
	if _, ok := rowbudget.FromContext(ctx); ok {
		truncation = rowbudget.TruncationFrom(ctx)
	}
	statement, expected := truncation.Expected(query)
	query = truncation.Probe(query)
	var last []any
	sc := a.boundedRead(ctx, truncation, func(tx *sql.Tx, limit int) (page, error) {
		got, err := readKeyedPage(ctx, tx, limit, statement.Hidden, query, params...)
		last = got.last
		return got, err
	})
	if expected && sc.Err() == nil {
		truncation.Keep(positionOf(last))
	}
	return sc
}

func (a *Adapter) QueryCount(query string, params ...any) adapters.Scanner {
	return a.QueryCountCtx(context.Background(), query, params...)
}

func (a *Adapter) QueryCountCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	var buf []byte
	err := a.readTx(ctx, func(tx *sql.Tx) error {
		n, err := readInt(ctx, tx, query, params...)
		if err != nil {
			return err
		}
		buf, err = countJSON("count", n)
		return err
	})
	return jsonResult(ctx, buf, err, false)
}

func (a *Adapter) ShowTable(schema, table string) adapters.Scanner {
	return a.ShowTableCtx(context.Background(), schema, table)
}

func (a *Adapter) ShowTableCtx(ctx context.Context, schema, table string) adapters.Scanner {
	return a.boundedRead(ctx, nil, func(tx *sql.Tx, limit int) (page, error) {
		return readPage(ctx, tx, limit, catalog.ShowTable, table, schema)
	})
}

func (a *Adapter) ShowColumnsCtx(ctx context.Context) adapters.Scanner {
	return a.boundedRead(ctx, nil, func(tx *sql.Tx, limit int) (page, error) {
		names, err := readNames(ctx, tx, catalog.TableNames)
		if err != nil {
			return page{}, err
		}
		return readColumns(ctx, tx, limit, names)
	})
}

func (a *Adapter) boundedRead(ctx context.Context, truncation *rowbudget.Truncation, read func(tx *sql.Tx, limit int) (page, error)) adapters.Scanner {
	budget, _ := rowbudget.FromContext(ctx)
	limit, err := budget.Reserve(truncation.Want(a.cfg.MaxRows()))
	if err != nil {
		return scanErr(err)
	}
	var got page
	err = a.readTx(ctx, func(tx *sql.Tx) error {
		var err error
		got, err = read(tx, limit)
		return err
	})
	if err != nil {
		_ = budget.Settle(limit, 0)
		return jsonResult(ctx, nil, err, true)
	}
	used := got.rows
	if got.more && !truncation.Cut(limit) {
		used++
	}
	return jsonResult(ctx, got.buf, budget.Settle(limit, used), true)
}

func (a *Adapter) readTx(ctx context.Context, run func(tx *sql.Tx) error) error {
	db, err := a.dbFromCtx(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return run(tx)
}

func readPage(ctx context.Context, tx *sql.Tx, limit int, query string, params ...any) (page, error) {
	return readKeyedPage(ctx, tx, limit, 0, query, params...)
}

func readKeyedPage(ctx context.Context, tx *sql.Tx, limit, hidden int, query string, params ...any) (page, error) {
	rows, err := queryRows(ctx, tx, query, params...)
	if err != nil {
		return page{}, err
	}
	defer func() { _ = rows.Close() }()
	buf, last, n, more, err := rowjson.Keyed(rows, limit, hidden, rowjson.NoCharge)
	return page{buf: buf, last: last, rows: n, more: more}, err
}

func readColumns(ctx context.Context, tx *sql.Tx, limit int, tables []string) (page, error) {
	var (
		all page
		out bytes.Buffer
	)
	out.WriteByte('[')
	for _, table := range tables {
		got, err := readPage(ctx, tx, limit-all.rows, catalog.ShowTable, table, mainSchema)
		if sqlerr.IsStatement(err) {
			slog.Warn("sqlite table left out of the column list", "table", table, "err", sqlerr.Wrap(ctx, err))
			continue
		}
		if err != nil {
			return page{}, err
		}
		if got.rows > 0 {
			if all.rows > 0 {
				out.WriteByte(',')
			}
			out.Write(got.buf[1 : len(got.buf)-1])
			all.rows += got.rows
		}
		if got.more {
			all.more = true
			break
		}
	}
	out.WriteByte(']')
	all.buf = out.Bytes()
	return all, nil
}

func readNames(ctx context.Context, tx *sql.Tx, query string) ([]string, error) {
	rows, err := queryRows(ctx, tx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func queryRows(ctx context.Context, tx *sql.Tx, query string, params ...any) (*sql.Rows, error) {
	if err := rowjson.ChargeSend(ctx, query, params); err != nil {
		return nil, err
	}
	return tx.QueryContext(ctx, query, params...)
}

func readInt(ctx context.Context, tx *sql.Tx, query string, params ...any) (int64, error) {
	if err := rowjson.ChargeSend(ctx, query, params); err != nil {
		return 0, err
	}
	var n int64
	err := tx.QueryRowContext(ctx, query, params...).Scan(&n)
	return n, err
}

func countJSON(key string, n int64) ([]byte, error) {
	return json.Marshal(map[string]int64{key: n})
}
