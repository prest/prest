package acl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/prest/prest/v2/access"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlgen"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/internal/reqcols"
	"github.com/prest/prest/v2/requestcolumns"
)

var errRepeatedTable = errors.New("table is joined more than once")

type Checker struct {
	cfg *config.Prest
}

func New(cfg *config.Prest) *Checker { return &Checker{cfg: cfg} }

func (c *Checker) TablePermissions(database, schema, table, op, userName string) bool {
	return !sqlgen.InternalTable(table) && access.TableAllowed(c.cfg, database, schema, table, op, userName)
}

func (c *Checker) ScriptPermissions(_ context.Context, databaseAlias, location, name, op, userName string) bool {
	return access.ScriptAllowed(c.cfg, databaseAlias, location, name, op, userName)
}

func (c *Checker) FieldsPermissions(r *http.Request, database, schema, table, op, userName string) ([]string, error) {
	selected, err := selectedFields(r)
	if err != nil {
		return nil, fmt.Errorf("error on parse columns from request: %w", err)
	}
	targets := reqcols.JoinTargets(r.URL.Query())
	if err := c.checkTables(table, targets); err != nil {
		return nil, err
	}
	if c.cfg == nil || !c.cfg.AccessConf.Restrict {
		return orAll(selected), nil
	}
	queried := scopedTable{schema: schema, name: table, fields: access.FieldsFor(c.cfg, database, schema, table, op, userName)}
	if len(targets) == 0 {
		return queried.permitted(selected), nil
	}
	tables := []scopedTable{queried}
	for _, target := range targets {
		if target.Schema == "" {
			target.Schema = schema
		}
		joined := scopedTable{schema: target.Schema, name: target.Table}
		if c.TablePermissions(database, target.Schema, target.Table, op, userName) {
			joined.fields = access.FieldsFor(c.cfg, database, target.Schema, target.Table, op, userName)
		}
		tables = append(tables, joined)
	}
	return joinedFields(tables, selected), nil
}

func (c *Checker) RequestColumns(r *http.Request) (requestcolumns.RequestColumns, error) {
	query := r.URL.Query()
	targets := reqcols.JoinTargets(query)
	var tables []string
	for _, target := range targets {
		tables = append(tables, target.Table)
	}
	return requestcolumns.RequestColumns{Columns: reqcols.Extract(query), JoinTables: tables, JoinTargets: targets}, nil
}

func (c *Checker) checkTables(queried string, targets []requestcolumns.JoinTarget) error {
	names := []string{queried}
	for _, target := range targets {
		names = append(names, target.Table[strings.LastIndexByte(target.Table, '.')+1:])
	}
	for _, name := range names {
		if sqlgen.InternalTable(name) || access.ReservedTable(c.cfg, name) {
			return access.ErrReservedTable
		}
	}
	joined := make(map[string]struct{}, len(targets))
	for _, name := range names[1:] {
		key := strings.ToLower(name)
		if _, repeated := joined[key]; repeated || strings.EqualFold(queried, name) {
			return fmt.Errorf("%q: %w", name, errRepeatedTable)
		}
		joined[key] = struct{}{}
	}
	return nil
}

func selectedFields(r *http.Request) ([]string, error) {
	var fields []string
	for _, list := range r.URL.Query()["_select"] {
		for _, field := range strings.Split(list, ",") {
			field = strings.TrimSpace(field)
			if field == "" {
				continue
			}
			if strings.Contains(field, ":") {
				if _, err := sqlgen.New(nil).SelectFields([]string{field}); err != nil {
					return nil, err
				}
			}
			fields = append(fields, field)
		}
	}
	return fields, nil
}

func orAll(fields []string) []string {
	if len(fields) == 0 {
		return []string{"*"}
	}
	return fields
}
