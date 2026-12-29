package catalog

import (
	"fmt"
	"net/http"

	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlgen"
	"github.com/prest/prest/v2/config"
)

const servedSchema = "main"

type Catalog struct {
	cfg *config.Prest
}

func New(cfg *config.Prest) *Catalog { return &Catalog{cfg: cfg} }

func (c *Catalog) DatabaseClause(r *http.Request) (string, bool) {
	field, counted := listedField(r, "datname")
	return fmt.Sprintf(databasesFrom, field, c.databaseLiteral()), counted
}

func (c *Catalog) DatabaseWhere(requestWhere string) string {
	return " " + allRows(requestWhere)
}

func (c *Catalog) DatabaseOrderBy(order string, hasCount bool) string {
	return orderOfListing(order, "datname", hasCount)
}

func (c *Catalog) SchemaClause(r *http.Request) (string, bool) {
	field, counted := listedField(r, "schema_name")
	return fmt.Sprintf(schemasFrom, field), counted
}

func (c *Catalog) SchemaOrderBy(order string, hasCount bool) string {
	return orderOfListing(order, "schema_name", hasCount)
}

func (c *Catalog) TableClause() string {
	if c.cfg != nil && c.cfg.HasDatabaseRegistry() {
		return tablesFrom
	}
	return fmt.Sprintf(tablesFromServed, c.databaseLiteral())
}

func (c *Catalog) TableWhere(requestWhere string) string { return allRows(requestWhere) }

func (c *Catalog) TableOrderBy(order string) string {
	if order != "" {
		return order
	}
	return ` ORDER BY "schema", "name"`
}

func (c *Catalog) SchemaTablesClause() string { return schemaTablesFrom }

func (c *Catalog) SchemaTablesWhere(requestWhere string) string {
	return and(schemaTablesWhere, requestWhere)
}

func (c *Catalog) SchemaTablesOrderBy(order string) string {
	if order != "" {
		return order
	}
	return ` ORDER BY "name" ASC`
}

func (c *Catalog) AllowsDatabaseSchema(_, schema string) bool { return schema == servedSchema }

func (c *Catalog) databaseLiteral() string {
	if c.cfg == nil {
		return sqlgen.QuoteLiteral("")
	}
	return sqlgen.QuoteLiteral(c.cfg.PGDatabase)
}

func listedField(r *http.Request, column string) (field string, counted bool) {
	if r != nil && r.URL.Query().Get("_count") != "" {
		return "COUNT(" + column + `) AS "count"`, true
	}
	return column, false
}

func orderOfListing(order, column string, hasCount bool) string {
	switch {
	case order != "":
		return order
	case hasCount:
		return ""
	default:
		return " ORDER BY " + column + " ASC"
	}
}

func allRows(requestWhere string) string { return and("WHERE 1=1", requestWhere) }

func and(where, requestWhere string) string {
	if requestWhere == "" {
		return where
	}
	return where + " AND " + requestWhere
}
