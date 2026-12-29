package catalog

const (
	internalFunctions = `('json_each', 'json_tree', 'jsonb_each', 'jsonb_tree', 'generate_series', 'dbstat', 'bytecode', 'tables_used')`

	served = ` WHERE schema = 'main' AND type IN ('table', 'view', 'virtual')
  AND lower(name) NOT GLOB 'sqlite_*' AND lower(name) NOT GLOB 'pragma_*'
  AND lower(name) NOT IN ` + internalFunctions

	databasesFrom = `
SELECT %s FROM (
  SELECT %s AS datname
) d`

	schemasFrom = `
SELECT %s FROM (
  SELECT 'main' AS schema_name
) s`

	tableColumns = `schema AS "schema", name AS "name", CASE type WHEN 'view' THEN 'view' ELSE 'table' END AS "type", NULL AS "owner"`

	tablesFrom = `
SELECT "schema", "name", "type", "owner" FROM (
  SELECT ` + tableColumns + `
  FROM pragma_table_list` + served + `
) t`

	tablesFromServed = `
SELECT "schema", "name", "type", "owner", "database" FROM (
  SELECT ` + tableColumns + `, %s AS "database"
  FROM pragma_table_list` + served + `
) t`

	schemaTablesFrom = `
SELECT name AS "name", schema AS "schema", ? AS "database"
FROM pragma_table_list`

	schemaTablesWhere = served + ` AND schema = ?`

	TableNames = `
SELECT name FROM pragma_table_list` + served + `
ORDER BY name`

	ShowTable = `
SELECT
  t.schema AS table_schema,
  t.name AS table_name,
  c.cid + 1 AS position,
  c.name AS column_name,
  c.type AS data_type,
  NULL AS max_length,
  CASE
    WHEN c."notnull" OR (c.pk > 0 AND upper(c.type) = 'INTEGER' AND SUM(c.pk > 0) OVER () = 1) THEN 'NO'
    ELSE 'YES'
  END AS is_nullable,
  CASE WHEN c.hidden IN (2, 3) THEN 'ALWAYS' ELSE 'NEVER' END AS is_generated,
  CASE WHEN t.type = 'view' OR c.hidden IN (2, 3) THEN 'NO' ELSE 'YES' END AS is_updatable,
  c.dflt_value AS default_value
FROM pragma_table_list(?) AS t JOIN pragma_table_xinfo(t.name, 'main') AS c
WHERE t.schema = 'main' AND t.type IN ('table', 'view', 'virtual')
  AND lower(t.name) NOT GLOB 'sqlite_*' AND lower(t.name) NOT GLOB 'pragma_*'
  AND lower(t.name) NOT IN ` + internalFunctions + `
  AND t.schema = ? AND c.hidden <> 1
ORDER BY c.cid`
)
