package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlerr"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlgen"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/internal/logsafe"
	"github.com/prest/prest/v2/scriptsource"
	"github.com/prest/prest/v2/template"
)

var scriptVerbSuffixes = map[string]string{
	"GET":    ".read.sql",
	"POST":   ".write.sql",
	"PATCH":  ".update.sql",
	"PUT":    ".update.sql",
	"DELETE": ".delete.sql",
}

var scriptSuffixColumns = map[string]string{
	".read.sql":   "read_sql",
	".write.sql":  "write_sql",
	".update.sql": "update_sql",
	".delete.sql": "delete_sql",
}

var refusedKeywords = []string{
	"PRAGMA", "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE", "ATTACH", "DETACH", "VACUUM",
}

var errEmptyScript = errors.New("script has no statement")

type scriptError struct {
	public string
	cause  error
}

func (e scriptError) Error() string { return e.public }
func (e scriptError) Unwrap() error { return e.cause }

func loadScriptError(location, name string, cause error) error {
	slog.Error("could not load script", "location", location, "script", name, "err", logsafe.Error(cause))
	return scriptError{public: fmt.Sprintf("could not load script %s/%s", location, name), cause: cause}
}

func (a *Adapter) ResolveScript(ctx context.Context, verb, location, name, database string) (scriptsource.ScriptSource, error) {
	if a.cfg.QueriesConf.Storage == config.QueriesStorageDatabase {
		return a.resolveScriptDatabase(ctx, verb, location, name, database)
	}
	path, err := a.scriptPath(verb, location, name)
	if err != nil {
		return scriptsource.ScriptSource{}, err
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return scriptsource.ScriptSource{}, loadScriptError(location, name, err)
	}
	return scriptsource.ScriptSource{Name: filepath.Base(path), Content: string(content)}, nil
}

func (a *Adapter) resolveScriptDatabase(ctx context.Context, verb, location, name, database string) (scriptsource.ScriptSource, error) {
	suffix, ok := scriptVerbSuffixes[verb]
	if !ok {
		return scriptsource.ScriptSource{}, fmt.Errorf("invalid http method %s", verb)
	}
	table, err := a.queriesTable()
	if err != nil {
		return scriptsource.ScriptSource{}, err
	}
	query := fmt.Sprintf(`SELECT "%s" FROM %s WHERE "database_alias" = ? AND "location" = ? AND "name" = ?`,
		scriptSuffixColumns[suffix], table)
	for _, alias := range queryLookupAliases(database) {
		content, found, err := a.storedScript(ctx, query, alias, location, name)
		if err != nil {
			return scriptsource.ScriptSource{}, loadScriptError(location, name, sqlerr.Wrap(ctx, err))
		}
		if !found {
			continue
		}
		if content == "" {
			return scriptsource.ScriptSource{}, fmt.Errorf("could not load script: no %s template", verb)
		}
		return scriptsource.ScriptSource{Name: location + "/" + name, Content: content}, nil
	}
	return scriptsource.ScriptSource{}, errors.New("could not load script: query not found")
}

func (a *Adapter) storedScript(ctx context.Context, query string, args ...any) (content string, found bool, err error) {
	err = a.readTx(ctx, func(tx *sql.Tx) error {
		rows, err := queryRows(ctx, tx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		if found = rows.Next(); found {
			var value sql.NullString
			if err := rows.Scan(&value); err != nil {
				return err
			}
			content = value.String
		}
		return rows.Err()
	})
	return content, found, err
}

func (a *Adapter) ParseScriptTemplate(name, content string, templateData map[string]any) (string, []any, error) {
	funcs := template.NewSQLiteFuncRegistry(templateData)
	funcs.MaxRows = a.cfg.MaxRows()
	script, err := funcs.Parse(name, content)
	if err != nil {
		return "", nil, fmt.Errorf("could not parse template: %w", err)
	}
	query, err := script.SQL()
	if err != nil {
		return "", nil, fmt.Errorf("could not execute template: %w", err)
	}
	return query, funcs.Args, nil
}

func (a *Adapter) GetScript(verb, folder, scriptName string) (string, error) {
	return a.scriptPath(verb, folder, scriptName)
}

func (a *Adapter) ParseScript(scriptPath string, templateData map[string]any) (string, []any, error) {
	content, err := os.ReadFile(scriptPath)
	if err != nil {
		slog.Error("could not read script", "script", scriptPath, "err", logsafe.Error(err))
		return "", nil, scriptError{
			public: "could not read script " + filepath.Base(scriptPath),
			cause:  err,
		}
	}
	return a.ParseScriptTemplate(filepath.Base(scriptPath), string(content), templateData)
}

func (a *Adapter) ExecuteScripts(method, query string, values []any) adapters.Scanner {
	return a.ExecuteScriptsCtx(context.Background(), method, query, values)
}

func (a *Adapter) ExecuteScriptsCtx(ctx context.Context, method, query string, values []any) adapters.Scanner {
	if _, ok := scriptVerbSuffixes[method]; !ok {
		return scanErr(fmt.Errorf("invalid method %s", method))
	}
	if err := allowScript(query); err != nil {
		return scanErr(err)
	}
	if method == "GET" {
		return a.QueryCtx(ctx, query, values...)
	}
	return a.execScript(ctx, query, values)
}

func allowScript(query string) error {
	keyword := sqlgen.LeadingKeyword(query)
	if keyword == "" {
		return errEmptyScript
	}
	if slices.Contains(refusedKeywords, keyword) {
		return fmt.Errorf("%s statements are not allowed in scripts", keyword)
	}
	return nil
}

func (a *Adapter) scriptPath(verb, folder, scriptName string) (string, error) {
	suffix, ok := scriptVerbSuffixes[verb]
	if !ok {
		return "", fmt.Errorf("invalid http method %s", verb)
	}
	base := filepath.Clean(queriesBasePath(a.cfg))
	script := filepath.Join(base, folder, scriptName+suffix)
	if !withinBase(base, script) {
		return "", fmt.Errorf("invalid script path: %s/%s", folder, scriptName)
	}
	if _, err := os.Stat(script); os.IsNotExist(err) {
		return "", loadScriptError(folder, scriptName, err)
	}
	if !resolvedWithinBase(base, script) {
		return "", fmt.Errorf("invalid script path: %s/%s", folder, scriptName)
	}
	return script, nil
}

func queriesBasePath(cfg *config.Prest) string {
	if env := os.Getenv("PREST_QUERIES_LOCATION"); env != "" {
		return env
	}
	return cfg.QueriesPath
}

func withinBase(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolvedWithinBase(base, path string) bool {
	realBase, err := resolvedPath(base)
	if err != nil {
		return false
	}
	realPath, err := resolvedPath(path)
	if err != nil {
		return false
	}
	return withinBase(realBase, realPath)
}

func resolvedPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}
