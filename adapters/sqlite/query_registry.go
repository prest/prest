package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlerr"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/querystore"
	"github.com/prest/prest/v2/rowbudget"
)

const selectStoredQueries = `SELECT "id", "database_alias", "location", "name", "read_sql", "write_sql", "update_sql", "delete_sql", ` +
	`"description", "created_by", CAST("created_at" AS TEXT) AS "created_at", CAST("updated_at" AS TEXT) AS "updated_at" FROM `

func (a *Adapter) ListQueries(ctx context.Context, databaseAlias, location string) ([]querystore.StoredQuery, error) {
	table, err := a.queriesTable()
	if err != nil {
		return nil, err
	}
	query := selectStoredQueries + table + " WHERE 1=1"
	var args []any
	if databaseAlias != "" {
		query += ` AND "database_alias" = ?`
		args = append(args, databaseAlias)
	}
	if location != "" {
		query += ` AND "location" = ?`
		args = append(args, location)
	}
	var out []querystore.StoredQuery
	err = a.readTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = a.listQueries(ctx, tx, query, args)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list queries: %w", sqlerr.Wrap(ctx, err))
	}
	return out, nil
}

func (a *Adapter) listQueries(ctx context.Context, tx *sql.Tx, query string, args []any) ([]querystore.StoredQuery, error) {
	budget, ok := rowbudget.FromContext(ctx)
	if !ok {
		return readStoredQueries(ctx, tx, fmt.Sprintf("%s LIMIT %d", query, a.cfg.MaxRows()), args)
	}
	granted, err := budget.Reserve(a.cfg.MaxRows())
	if err != nil {
		return nil, err
	}
	if granted == 0 {
		found, err := readInt(ctx, tx, "SELECT EXISTS ("+query+")", args...)
		if err != nil || found == 0 {
			return nil, err
		}
		return nil, budget.Settle(0, 1)
	}
	counted := "SELECT q.*, COUNT(*) OVER () AS prest_total FROM (" + query + " LIMIT ?) AS q LIMIT ?"
	var total int
	out, err := readStoredQueries(ctx, tx, counted, append(args, granted+1, granted), &total)
	if err != nil {
		_ = budget.Settle(granted, 0)
		return nil, err
	}
	if err := budget.Settle(granted, total); err != nil {
		return nil, err
	}
	return out, nil
}

func readStoredQueries(ctx context.Context, tx *sql.Tx, query string, args []any, extra ...any) ([]querystore.StoredQuery, error) {
	rows, err := queryRows(ctx, tx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []querystore.StoredQuery
	for rows.Next() {
		var q querystore.StoredQuery
		var read, write, update, remove, description, createdBy sql.NullString
		dest := []any{
			&q.ID, &q.DatabaseAlias, &q.Location, &q.Name,
			&read, &write, &update, &remove,
			&description, &createdBy, &q.CreatedAt, &q.UpdatedAt,
		}
		if err := rows.Scan(append(dest, extra...)...); err != nil {
			return nil, err
		}
		q.ReadSQL, q.WriteSQL, q.UpdateSQL, q.DeleteSQL = read.String, write.String, update.String, remove.String
		q.Description, q.CreatedBy = description.String, createdBy.String
		out = append(out, q)
	}
	return out, rows.Err()
}

func (a *Adapter) GetQuery(ctx context.Context, databaseAlias, location, name string) (querystore.StoredQuery, error) {
	table, err := a.queriesTable()
	if err != nil {
		return querystore.StoredQuery{}, err
	}
	query := selectStoredQueries + table + ` WHERE "database_alias" = ? AND "location" = ? AND "name" = ?`
	var found []querystore.StoredQuery
	for _, alias := range queryLookupAliases(databaseAlias) {
		err = a.readTx(ctx, func(tx *sql.Tx) error {
			var err error
			found, err = readStoredQueries(ctx, tx, query, []any{alias, location, name})
			return err
		})
		if err != nil {
			return querystore.StoredQuery{}, fmt.Errorf("get query: %w", sqlerr.Wrap(ctx, err))
		}
		if len(found) > 0 {
			return found[0], nil
		}
	}
	return querystore.StoredQuery{}, fmt.Errorf("query not found: %w", sql.ErrNoRows)
}

func queryLookupAliases(database string) []string {
	if database == "" {
		return []string{""}
	}
	return []string{database, ""}
}

func (a *Adapter) UpsertQuery(ctx context.Context, query querystore.StoredQuery) error {
	if err := validateQueryIdentity(query.DatabaseAlias, query.Location, query.Name); err != nil {
		return err
	}
	if query.ReadSQL == "" && query.WriteSQL == "" && query.UpdateSQL == "" && query.DeleteSQL == "" {
		return errors.New("at least one verb SQL column is required")
	}
	table, err := a.queriesTable()
	if err != nil {
		return err
	}
	statement := "INSERT INTO " + table + ` ("database_alias", "location", "name", "read_sql", "write_sql", "update_sql", "delete_sql", "description", "created_by") ` +
		`VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ` +
		`ON CONFLICT("database_alias", "location", "name") DO UPDATE SET ` +
		`"read_sql" = excluded."read_sql", "write_sql" = excluded."write_sql", ` +
		`"update_sql" = excluded."update_sql", "delete_sql" = excluded."delete_sql", ` +
		`"description" = excluded."description", "updated_at" = CURRENT_TIMESTAMP`
	_, err = a.execRegistry(ctx, statement, []any{
		query.DatabaseAlias, query.Location, query.Name,
		nullString(query.ReadSQL), nullString(query.WriteSQL),
		nullString(query.UpdateSQL), nullString(query.DeleteSQL),
		nullString(query.Description), nullString(query.CreatedBy),
	})
	if err != nil {
		return fmt.Errorf("upsert query: %w", err)
	}
	return nil
}

func (a *Adapter) DeleteQuery(ctx context.Context, databaseAlias, location, name string) error {
	if err := validateQueryIdentity(databaseAlias, location, name); err != nil {
		return err
	}
	table, err := a.queriesTable()
	if err != nil {
		return err
	}
	deleted, err := a.execRegistry(ctx,
		"DELETE FROM "+table+` WHERE "database_alias" = ? AND "location" = ? AND "name" = ?`,
		[]any{databaseAlias, location, name})
	if err != nil {
		return fmt.Errorf("delete query: %w", err)
	}
	if deleted == 0 {
		return errors.New("query not found")
	}
	return nil
}

func (a *Adapter) execRegistry(ctx context.Context, statement string, args []any) (int64, error) {
	var affected int64
	_, err := a.write(ctx, nil, func(w *writer) ([]byte, error) {
		var err error
		affected, err = w.exec(ctx, statement, args)
		return nil, err
	})
	return affected, sqlerr.Wrap(ctx, err)
}

func (a *Adapter) ImportFromFilesystem(ctx context.Context, queriesPath, policy string) (querystore.ImportReport, error) {
	var report querystore.ImportReport
	scanned, err := scanFilesystemQueries(queriesPath)
	if err != nil {
		return report, err
	}
	for _, incoming := range scanned {
		existing, err := a.GetQuery(ctx, incoming.DatabaseAlias, incoming.Location, incoming.Name)
		if errors.Is(err, sql.ErrNoRows) {
			if err := a.UpsertQuery(ctx, incoming); err != nil {
				return report, err
			}
			report.Inserted++
			continue
		}
		if err != nil {
			return report, fmt.Errorf("import query %s/%s: %w", incoming.Location, incoming.Name, err)
		}
		merged, changed, conflict := mergeQuery(existing, incoming)
		if conflict && policy == config.QueriesImportPolicyError {
			return report, fmt.Errorf("import conflict for %s/%s", incoming.Location, incoming.Name)
		}
		if !changed || conflict && policy == config.QueriesImportPolicySkip {
			report.Skipped++
			continue
		}
		if err := a.UpsertQuery(ctx, merged); err != nil {
			return report, err
		}
		report.Updated++
	}
	return report, nil
}

func mergeQuery(existing, incoming querystore.StoredQuery) (merged querystore.StoredQuery, changed, conflict bool) {
	merged = existing
	for _, p := range []struct {
		dst *string
		src string
	}{
		{&merged.ReadSQL, incoming.ReadSQL},
		{&merged.WriteSQL, incoming.WriteSQL},
		{&merged.UpdateSQL, incoming.UpdateSQL},
		{&merged.DeleteSQL, incoming.DeleteSQL},
	} {
		if p.src == "" || p.src == *p.dst {
			continue
		}
		changed = true
		conflict = conflict || *p.dst != ""
		*p.dst = p.src
	}
	return merged, changed, conflict
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func validateQueryIdentity(databaseAlias, location, name string) error {
	if !ident.IsSafeSegment(location) {
		return fmt.Errorf("invalid location %q", location)
	}
	if !ident.IsSafeSegment(name) {
		return fmt.Errorf("invalid name %q", name)
	}
	if databaseAlias != "" && !ident.IsSafeSegment(databaseAlias) {
		return fmt.Errorf("invalid database %q", databaseAlias)
	}
	return nil
}

func scanFilesystemQueries(queriesPath string) ([]querystore.StoredQuery, error) {
	info, err := os.Stat(queriesPath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat queries path: %w", err)
	}
	if !info.IsDir() {
		return nil, errors.New("queries path is not a directory")
	}
	grouped := map[[2]string]*querystore.StoredQuery{}
	err = filepath.WalkDir(queriesPath, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		rel, err := filepath.Rel(queriesPath, path)
		if err != nil {
			return err
		}
		parts := strings.Split(rel, string(os.PathSeparator))
		if len(parts) != 2 || !ident.IsSafeSegment(parts[0]) {
			return nil
		}
		name, column := splitScriptName(parts[1])
		if !ident.IsSafeSegment(name) {
			return nil
		}
		if !resolvedWithinBase(queriesPath, path) {
			return fmt.Errorf("invalid script path: %s/%s", parts[0], parts[1])
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		key := [2]string{parts[0], name}
		q, ok := grouped[key]
		if !ok {
			q = &querystore.StoredQuery{Location: parts[0], Name: name, CreatedBy: "filesystem-import"}
			grouped[key] = q
		}
		switch column {
		case "read_sql":
			q.ReadSQL = string(body)
		case "write_sql":
			q.WriteSQL = string(body)
		case "update_sql":
			q.UpdateSQL = string(body)
		case "delete_sql":
			q.DeleteSQL = string(body)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]querystore.StoredQuery, 0, len(grouped))
	for _, q := range grouped {
		out = append(out, *q)
	}
	slices.SortFunc(out, func(x, y querystore.StoredQuery) int {
		return cmp.Or(cmp.Compare(x.Location, y.Location), cmp.Compare(x.Name, y.Name))
	})
	return out, nil
}

func splitScriptName(file string) (name, column string) {
	for suffix, column := range scriptSuffixColumns {
		if name, ok := strings.CutSuffix(file, suffix); ok {
			return name, column
		}
	}
	return "", ""
}
