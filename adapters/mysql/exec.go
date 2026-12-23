package mysql

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mysql/statements"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/scanner"
)

func scanErr(err error) adapters.Scanner {
	return &scanner.PrestScanner{Error: wrapDriver(err)}
}

func scanBuf(buf []byte, err error, query bool) adapters.Scanner {
	if buf == nil && err == nil {
		buf = []byte("[]")
	}
	return &scanner.PrestScanner{Buff: bytes.NewBuffer(buf), Error: wrapDriver(err), IsQuery: query}
}

func wrapDriver(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, dberr.ErrUnavailable) {
		return err
	}
	if errors.Is(err, mysql.ErrInvalidConn) || dberr.IsUnavailable(err) {
		// Type name only: dial errors carry host and port.
		return fmt.Errorf("%w (%T)", dberr.ErrUnavailable, err)
	}
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1146:
			return fmt.Errorf("%w: %s", dberr.ErrRelationNotFound, me.Message)
		case 1142, 1044, 1049:
			// Access denied / unknown database: the message names user@host.
			return fmt.Errorf("%w", dberr.ErrRelationNotFound)
		}
		if kind := mysqlIntegrityKind(me); kind != dberr.IntegrityNone {
			return &dberr.IntegrityError{Kind: kind}
		}
	}
	return err
}

var mysqlIntegrityKinds = map[uint16]dberr.IntegrityKind{
	1216: dberr.IntegrityForeignKey,
	1217: dberr.IntegrityForeignKey,
	1451: dberr.IntegrityForeignKey,
	1452: dberr.IntegrityForeignKey,
	1062: dberr.IntegrityUnique,
	1022: dberr.IntegrityUnique,
	1557: dberr.IntegrityUnique,
	1586: dberr.IntegrityUnique,
	1761: dberr.IntegrityUnique,
	1762: dberr.IntegrityUnique,
	1169: dberr.IntegrityUnique,
	1048: dberr.IntegrityNotNull,
	1364: dberr.IntegrityNotNull,
	3819: dberr.IntegrityCheck,
	1369: dberr.IntegrityViewCheck,
	1143: dberr.IntegrityPrivilege,
	1356: dberr.IntegrityViewInvalid,
	1288: dberr.IntegrityViewNotWritable,
	1393: dberr.IntegrityViewNotWritable,
	1394: dberr.IntegrityViewNotWritable,
	1395: dberr.IntegrityViewNotWritable,
	1471: dberr.IntegrityViewNotWritable,
}

func mysqlIntegrityKind(me *mysql.MySQLError) dberr.IntegrityKind {
	if kind, ok := mysqlIntegrityKinds[me.Number]; ok {
		return kind
	}
	if me.SQLState[0] == '2' && me.SQLState[1] == '3' {
		return dberr.IntegrityOther
	}
	return dberr.IntegrityNone
}

func (a *Adapter) Query(sql string, params ...any) adapters.Scanner {
	return a.QueryCtx(context.Background(), sql, params...)
}

func (a *Adapter) QueryCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	db, err := a.dbFromCtx(ctx)
	if err != nil {
		return scanErr(err)
	}
	rows, err := execQuery(ctx, db, query, params...)
	if err != nil {
		return scanErr(err)
	}
	defer rows.Close()
	buf, err := scanJSONArray(rows)
	return scanBuf(buf, err, true)
}

func (a *Adapter) QueryCount(sql string, params ...any) adapters.Scanner {
	return a.QueryCountCtx(context.Background(), sql, params...)
}

func (a *Adapter) QueryCountCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	db, err := a.dbFromCtx(ctx)
	if err != nil {
		return scanErr(err)
	}
	var n int64
	if err := execQueryRow(ctx, db, query, params...).Scan(&n); err != nil {
		return scanErr(err)
	}
	buf, err := json.Marshal(map[string]int64{"count": n})
	return scanBuf(buf, err, false)
}

func (a *Adapter) Insert(query string, params ...any) adapters.Scanner {
	return a.InsertCtx(context.Background(), query, params...)
}

func (a *Adapter) InsertCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	return a.insert(ctx, nil, query, params...)
}

func (a *Adapter) InsertWithTransaction(tx *sql.Tx, query string, params ...any) adapters.Scanner {
	return a.insert(context.Background(), tx, query, params...)
}

func (a *Adapter) Update(query string, params ...any) adapters.Scanner {
	return a.UpdateCtx(context.Background(), query, params...)
}

func (a *Adapter) UpdateCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	return a.update(ctx, nil, query, params...)
}

func (a *Adapter) UpdateWithTransaction(tx *sql.Tx, query string, params ...any) adapters.Scanner {
	return a.update(context.Background(), tx, query, params...)
}

func (a *Adapter) Delete(query string, params ...any) adapters.Scanner {
	return a.DeleteCtx(context.Background(), query, params...)
}

func (a *Adapter) DeleteCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	return a.delete(ctx, nil, query, params...)
}

func (a *Adapter) DeleteWithTransaction(tx *sql.Tx, query string, params ...any) adapters.Scanner {
	return a.delete(context.Background(), tx, query, params...)
}

func (a *Adapter) BatchInsertValues(query string, params ...any) adapters.Scanner {
	return a.BatchInsertValuesCtx(context.Background(), query, params...)
}

func (a *Adapter) BatchInsertValuesCtx(ctx context.Context, query string, params ...any) adapters.Scanner {
	return a.batchInsert(ctx, query, params...)
}

func (a *Adapter) BatchInsertCopy(dbname, schema, table string, keys []string, params ...any) adapters.Scanner {
	return a.BatchInsertCopyCtx(context.Background(), dbname, schema, table, keys, params...)
}

func (a *Adapter) BatchInsertCopyCtx(ctx context.Context, dbname, schema, table string, keys []string, params ...any) adapters.Scanner {
	if len(keys) == 0 {
		return scanErr(errBodyEmpty)
	}
	quoted := make([]string, len(keys))
	for i, key := range keys {
		key = strings.Trim(key, "`")
		q, err := quoteIdent(key)
		if err != nil {
			return scanErr(err)
		}
		quoted[i] = q
	}
	if len(params)%len(keys) != 0 {
		return scanErr(fmt.Errorf("batch values do not match columns"))
	}
	rows := len(params) / len(keys)
	groups := make([]string, rows)
	slots := make([]string, len(keys))
	for i := 0; i < rows; i++ {
		for j := range keys {
			slots[j] = "?"
			if _, ok := params[i*len(keys)+j].(batchvalues.DefaultValue); ok {
				slots[j] = "DEFAULT"
			}
		}
		groups[i] = "(" + strings.Join(slots, ",") + ")"
	}
	query := fmt.Sprintf("INSERT INTO %s(%s) VALUES%s", tableReference(schema, table), strings.Join(quoted, ","), strings.Join(groups, ","))
	return a.batchInsert(ctx, query, params...)
}

func (a *Adapter) ShowTable(schema, table string) adapters.Scanner {
	return a.ShowTableCtx(context.Background(), schema, table)
}

func (a *Adapter) ShowTableCtx(ctx context.Context, schema, table string) adapters.Scanner {
	query := statements.ShowColumns + statements.ShowTableWhere
	return a.QueryCtx(ctx, query, table, schema)
}

func (a *Adapter) ShowColumnsCtx(ctx context.Context) adapters.Scanner {
	return a.QueryCtx(ctx, statements.ShowColumns+statements.ShowColumnsWhere)
}

func (a *Adapter) ExecuteScripts(method, query string, values []any) adapters.Scanner {
	return a.ExecuteScriptsCtx(context.Background(), method, query, values)
}

func (a *Adapter) ExecuteScriptsCtx(ctx context.Context, method, query string, values []any) adapters.Scanner {
	switch method {
	case "GET":
		return a.QueryCtx(ctx, query, values...)
	case "POST", "PUT", "PATCH", "DELETE":
		return a.execRowsAffected(ctx, nil, query, values...)
	default:
		return scanErr(fmt.Errorf("invalid method %s", method))
	}
}

func (a *Adapter) execRowsAffected(ctx context.Context, tx *sql.Tx, query string, params ...any) adapters.Scanner {
	var (
		res sql.Result
		err error
	)
	if tx != nil {
		res, err = execStmt(ctx, tx, query, params...)
	} else {
		db, derr := a.dbFromCtx(ctx)
		if derr != nil {
			return scanErr(derr)
		}
		res, err = execStmt(ctx, db, query, params...)
	}
	if err != nil {
		return scanErr(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return scanErr(err)
	}
	buf, err := json.Marshal(map[string]int64{"rows_affected": n})
	return scanBuf(buf, err, false)
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func execQuery(ctx context.Context, q queryer, query string, args ...any) (*sql.Rows, error) {
	// Adapter-built SQL: identifiers are quoted, values are bound arguments.
	// codeql[go/sql-injection]
	return q.QueryContext(ctx, query, args...)
}

func execQueryRow(ctx context.Context, q queryer, query string, args ...any) *sql.Row {
	// Adapter-built SQL: identifiers are quoted, values are bound arguments.
	// codeql[go/sql-injection]
	return q.QueryRowContext(ctx, query, args...)
}

// execStmt drops batchvalues.DefaultValue markers: the SQL text already has
// DEFAULT in those slots, so only real values are bound.
func execStmt(ctx context.Context, q queryer, query string, args ...any) (sql.Result, error) {
	// Adapter-built SQL: identifiers are quoted, values are bound arguments.
	// codeql[go/sql-injection]
	return q.ExecContext(ctx, query, batchvalues.BoundValues(args)...)
}
