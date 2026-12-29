package sqlite

import (
	"context"
	"fmt"

	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlerr"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlgen"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/internal/ident"
)

func (a *Adapter) EnsureAuthTable(ctx context.Context) error {
	name, err := systemTable("auth", a.cfg.AuthSchema, a.cfg.AuthTable)
	if err != nil {
		return err
	}
	return a.execInTx(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "name" TEXT,
  "username" TEXT UNIQUE,
  "password" TEXT,
  "metadata" JSON
)`, name))
}

func (a *Adapter) EnsureQueriesTable(ctx context.Context) error {
	name, err := a.queriesTable()
	if err != nil {
		return err
	}
	return a.execInTx(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "database_alias" TEXT NOT NULL DEFAULT '',
  "location" TEXT NOT NULL,
  "name" TEXT NOT NULL,
  "read_sql" TEXT,
  "write_sql" TEXT,
  "update_sql" TEXT,
  "delete_sql" TEXT,
  "description" TEXT,
  "created_by" TEXT,
  "created_at" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  "updated_at" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  UNIQUE ("database_alias", "location", "name")
)`, name), fmt.Sprintf(`CREATE INDEX IF NOT EXISTS "%s"."%s_location_idx" ON "%[2]s" ("location")`, mainSchema, a.cfg.QueriesConf.Table))
}

func (a *Adapter) queriesTable() (string, error) {
	return systemTable("queries", a.cfg.QueriesConf.Schema, a.cfg.QueriesConf.Table)
}

func systemTable(section, schema, table string) (string, error) {
	if schema != "" && schema != mainSchema {
		return "", fmt.Errorf("%w: %s.schema must be %q, not %q", config.ErrSQLiteConfig, section, mainSchema, schema)
	}
	if !ident.IsSafeSegment(table) {
		return "", fmt.Errorf("%w: %s.table %q is not a valid table name", config.ErrSQLiteConfig, section, table)
	}
	return sqlgen.QuoteIdent(mainSchema + "." + table)
}

func (a *Adapter) execInTx(ctx context.Context, statements ...string) error {
	_, err := a.write(ctx, nil, func(w *writer) ([]byte, error) {
		for _, statement := range statements {
			if _, err := w.exec(ctx, statement, nil); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	return sqlerr.Wrap(ctx, err)
}
