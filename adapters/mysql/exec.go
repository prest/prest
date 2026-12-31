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
	"github.com/prest/prest/v2/rowbudget"
	"github.com/prest/prest/v2/scanner"
)

var errBoundedRead = errors.New("statement cannot run as a bounded read")

var unboundableErrors = map[uint16]bool{1060: true, 1064: true, 1235: true, 1248: true}

var valueErrors = map[uint16]bool{1267: true, 1292: true, 1525: true, 3854: true, 3988: true}

var timeoutErrors = map[uint16]bool{1205: true, 1317: true, 3024: true, 3572: true}

var scriptUnwrappableErrors = withErrorNumbers(unboundableErrors, 1234, 3954)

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
	if errors.Is(err, dberr.ErrUnavailable) || errors.Is(err, dberr.ErrValue) || errors.Is(err, dberr.ErrTimeout) {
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
		if valueErrors[me.Number] {
			return &dberr.ValueError{Err: err}
		}
		if timeoutErrors[me.Number] {
			return &dberr.TimeoutError{Err: err}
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
	if b, ok := rowbudget.FromContext(ctx); ok {
		return a.budgetedQuery(ctx, db, b, query, params...)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rows, err := a.execQuery(ctx, db, query, params...)
	if err != nil {
		return scanErr(err)
	}
	defer rows.Close()
	buf, more, err := scanJSONArrayCharged(rows, a.cfg.MaxRows(), noCharge)
	if more {
		cancel()
	}
	return scanBuf(buf, err, true)
}

func (a *Adapter) budgetedQuery(ctx context.Context, db queryer, b *rowbudget.Budget, query string, params ...any) adapters.Scanner {
	truncation := rowbudget.TruncationFrom(ctx)
	granted, err := b.Reserve(truncation.Want(a.cfg.MaxRows()))
	if err != nil {
		return scanErr(err)
	}
	var keys *hiddenKeys
	if st, ok := truncation.Expected(query); ok {
		keys = newHiddenKeys(st)
	}
	buf, count, err := a.boundedRead(ctx, db, truncation.Probe(query), granted, params, keys)
	if err != nil {
		_ = b.Settle(granted, 0)
		return scanErr(err)
	}
	if buf != nil && count > granted && truncation.Cut(granted) {
		count = granted
	}
	if err := b.Settle(granted, count); err != nil {
		return scanErr(err)
	}
	if keys != nil {
		truncation.Keep(keys.position())
	}
	return scanBuf(buf, nil, true)
}

func (a *Adapter) boundedRead(ctx context.Context, db queryer, query string, granted int, params []any, keys *hiddenKeys) ([]byte, int, error) {
	if err := guardBare(ctx, db, query); err != nil {
		if unpreparable(err) {
			return nil, 0, errBoundedRead
		}
		return nil, 0, err
	}
	if granted == 0 {
		return a.existsRead(ctx, db, query, params)
	}
	buf, count, err := a.sortedRead(ctx, db, query, granted, params, keys)
	if err != nil || !keys.sortWasCut() {
		return buf, count, err
	}
	*keys = *keys.sortedWhole()
	return a.sortedRead(ctx, db, query, granted, params, keys)
}

func (a *Adapter) sortedRead(ctx context.Context, db queryer, query string, granted int, params []any, keys *hiddenKeys) ([]byte, int, error) {
	buf, count, err := a.countedRead(ctx, db, keys.pinSortLength(boundedSQL(query, "")), nil, granted, params, keys)
	if mysqlErrorNumber(err) == 1060 {
		names, nerr := a.metadataColumns(ctx, db, query, params)
		if nerr != nil {
			return nil, 0, nerr
		}
		buf, count, err = a.countedRead(ctx, db, keys.pinSortLength(boundedSQL(query, columnList(len(names)))), names, granted, params, keys)
	}
	if unboundableErrors[mysqlErrorNumber(err)] {
		return nil, 0, errBoundedRead
	}
	return buf, count, err
}

func (a *Adapter) existsRead(ctx context.Context, db queryer, query string, params []any) ([]byte, int, error) {
	var found int
	row, err := a.execQueryRow(ctx, db, "SELECT EXISTS (\n"+query+"\n)", params...)
	if err != nil {
		return nil, 0, err
	}
	err = row.Scan(&found)
	if unboundableErrors[mysqlErrorNumber(err)] {
		return nil, 0, errBoundedRead
	}
	if err != nil {
		return nil, 0, err
	}
	return []byte("[]"), found, nil
}

func boundedSQL(query, columns string) string {
	return "SELECT prest_q.*, COUNT(*) OVER () FROM (SELECT * FROM (\n" + query +
		"\n) AS prest_i" + columns + " LIMIT ?) AS prest_q LIMIT ?"
}

func columnList(n int) string {
	cols := make([]string, n)
	for i := range cols {
		cols[i] = fmt.Sprintf("`prest_c%d`", i+1)
	}
	return " (" + strings.Join(cols, ", ") + ")"
}

func (a *Adapter) countedRead(ctx context.Context, db queryer, stmt string, names []string, granted int, params []any, keys *hiddenKeys) ([]byte, int, error) {
	args := append(append(make([]any, 0, len(params)+2), params...), granted+1, granted)
	rows, err := a.execQuery(ctx, db, stmt, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	return scanCountedRows(rows, names, granted, keys)
}

func (a *Adapter) metadataColumns(ctx context.Context, db queryer, query string, params []any) ([]string, error) {
	rows, err := a.execQuery(ctx, db, "(\n"+query+"\n) LIMIT 0", params...)
	if err != nil {
		var me *mysql.MySQLError
		if errors.As(err, &me) {
			return nil, errBoundedRead
		}
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil || len(cols) == 0 {
		return nil, errBoundedRead
	}
	return cols, nil
}

func mysqlErrorNumber(err error) uint16 {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number
	}
	return 0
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
	row, err := a.execQueryRow(ctx, db, query, params...)
	if err != nil {
		return scanErr(err)
	}
	if err := row.Scan(&n); err != nil {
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
		return a.scriptWrite(ctx, query, values)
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
		res, err = a.execStmt(ctx, tx, query, params...)
	} else {
		db, derr := a.dbFromCtx(ctx)
		if derr != nil {
			return scanErr(derr)
		}
		res, err = a.execStmt(ctx, db, query, params...)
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
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (a *Adapter) execQuery(ctx context.Context, q queryer, query string, args ...any) (*sql.Rows, error) {
	if err := a.chargeSend(ctx, query, args); err != nil {
		return nil, err
	}
	// Adapter-built SQL: identifiers are quoted, values are bound arguments.
	// codeql[go/sql-injection]
	return q.QueryContext(ctx, query, args...)
}

func (a *Adapter) execQueryRow(ctx context.Context, q queryer, query string, args ...any) (*sql.Row, error) {
	if err := a.chargeSend(ctx, query, args); err != nil {
		return nil, err
	}
	// Adapter-built SQL: identifiers are quoted, values are bound arguments.
	// codeql[go/sql-injection]
	return q.QueryRowContext(ctx, query, args...), nil
}

// execStmt drops batchvalues.DefaultValue markers: the SQL text already has
// DEFAULT in those slots, so only real values are bound.
func (a *Adapter) execStmt(ctx context.Context, q queryer, query string, args ...any) (sql.Result, error) {
	bound := batchvalues.BoundValues(args)
	if err := a.chargeSend(ctx, query, bound); err != nil {
		return nil, err
	}
	// Adapter-built SQL: identifiers are quoted, values are bound arguments.
	// codeql[go/sql-injection]
	return q.ExecContext(ctx, query, bound...)
}
