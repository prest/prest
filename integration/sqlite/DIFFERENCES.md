# SQLite vs stock Postgres (pREST)

SQLite is a **new SQL dialect**, not a wire-compatible Postgres variant. pREST selects it with an explicit `engine = "sqlite"` setting (root config or a `[[databases]]` entry). An empty root `engine` stays Postgres. A `[[databases]]` entry with no `engine` follows its `url` when that starts with `sqlite://` or `mysql://`, and otherwise takes the root engine.

This file records the gap analysis that the adapter is built against. The SQLite integration suite covers the behaviour it can reach; some rows, such as the startup warning and a WAL file in a read-only directory, have no test.

The SQLite CI job runs only `./integration/sqlite/...`. It does not share the Postgres or MySQL stacks.

## Supported versions and driver

- SQLite 3.55.0 through the pure-Go driver `github.com/ncruces/go-sqlite3` (pinned at v0.39.1). No cgo is needed, so `CGO_ENABLED=0` builds keep working.
- The driver is pre-1.0 and ships its own Go file layer. Its locking and WAL behaviour is tested upstream on fewer platforms than it compiles on. The release targets build, but locking on `mips64`, `mips64le`, `ppc64`, `ppc64le` and `s390x` is not proven here. BSD builds run with reduced concurrency, and WAL is weak on `s390x`. Treat those targets as untested for concurrent writers.
- Upgrading the driver or SQLite version can add a built-in table-valued module. The integration suite fails when `sqlite_version()` is not the reviewed 3.55.0, until the module list in the Catalog and ACL section is reviewed. A driver upgrade that keeps the SQLite version is not detected this way.

## Worksheet

### 1. Runtime image and init

- Image: none. SQLite runs inside `prestd`, so there is no database server, no TLS and no users. Those rows are N/A.
- The database is a file on the host. Containers must mount the **directory** that holds the file, not only the file, because SQLite creates `-wal`, `-shm` and journal files next to it.
- Extensions: none. `load_extension` is not compiled in. `DQS` is disabled, so a double-quoted word is always an identifier.
- Test data: `integration/sqlite/seed` is a small Go program that loads SQL files into a new file. No third-party SQLite image is used.

### 2. Connection, DSN and driver

Different from Postgres and MySQL. The driver is `github.com/ncruces/go-sqlite3`, and the DSN is built with `net/url`, never by string concatenation.

- The DSN uses `file:` URIs only, with `mode=rw` (never creates a file) or `mode=ro` (read-only), `_txlock=immediate`, and `_timefmt=rfc3339`. `busy_timeout`, `foreign_keys` and `trusted_schema` are not in the DSN: connection hardening sets them.
- Connection hardening runs in this order when a connection opens: `LIMIT_ATTACHED` 0, `DBCONFIG_DEFENSIVE` on, `trusted_schema` off, `foreign_keys` on, `busy_timeout` 5000, the module list (see Catalog and ACL), then the authorizer.
- The authorizer denies `ATTACH` and `DETACH`, reads of any module in the list, and every `PRAGMA` except `query_only`, `defer_foreign_keys`, `table_list` and `table_xinfo`. The driver itself needs `query_only`.
- `journal_mode` is never set by pREST. The database keeps the mode the file already has.

### 3. Identifier quoting and reserved words

- Identifiers are quoted with double quotes, with embedded double quotes doubled.
- Values are always bound as parameters. Identifiers come only from the catalog or from a validated request path.
- Names that start with `sqlite_` or `pragma_` are internal (see Catalog and ACL) and are refused on data routes and joins.
- Because `DQS` is off, a misspelled identifier inside a quoted name is an error, not a string literal.

### 4. Catalog listing

Compared with stock Postgres, SQLite has one schema, no `pg_*` catalogs and extra relation kinds.

- `{schema}` is exactly `main`. `auth.schema` and `queries.schema` default to `main`. Any other explicit value fails the startup migration with a message that names the setting.
- `/databases` lists the one database of the file. `/schemas` lists `main` only. `temp`, `public` and other names return 404.
- `/tables` lists tables and views from `pragma_table_list`. Relation kinds are `table` and `view`. A virtual table is listed as `table`. Shadow tables of a module the driver has are not listed.
- Internal names are never listed, and no listing shows the file path: `pragma_database_list` returns the absolute path, so it is refused and never called by the catalog.
- Column metadata comes from `pragma_table_xinfo`. A hidden value of 2 or 3 means a generated column, so `is_generated` is `ALWAYS` for those and `NEVER` otherwise.
- FTS5 and RTREE are not compiled into the driver. A file that uses them lists their shadow tables as plain `table` entries, and the virtual table itself fails when read.

#### Catalog and ACL: internal names

- Refused on every data route and join, whether `access.restrict` is on or off: any name whose last dotted segment, ignoring case, starts with `sqlite_` or `pragma_`, and the built-in table-valued functions `json_each`, `json_tree`, `jsonb_each`, `jsonb_tree`, `generate_series`, `dbstat`, `bytecode` and `tables_used`.
- The catalog queries exclude these names, so they never appear in a listing.
- Field permissions check the column inside an aggregate. `_select=max:id` is allowed when `id` is, with or without `_groupby`; MySQL allows it only with `_groupby`.
- Run-time guard: the init hook reads `PRAGMA module_list` before the authorizer is installed, and the authorizer denies reading any table whose name, ignoring case, is in that list. A module added by a driver upgrade is refused without a code change.
- Limits of that guard: SQLite registers `json_*` and `pragma_*` lazily, so a fresh connection may not list them. `pragma_*` is refused by the PRAGMA rule, except the four allowed ones (`pragma_query_only`, `pragma_defer_foreign_keys`, `pragma_table_list` and `pragma_table_xinfo`), which the ACL refuses on data routes and joins. `json_*` functions stay usable inside scripts.
- A true allowlist of table names was not used. An authorizer cannot query the connection, and a cached list would refuse tables created later. The remaining gap, a new built-in that registers lazily, is covered by the suite check on the reviewed SQLite version.
- Cost: `generate_series` is not available to scripts. A recursive CTE gives the same result. A user view over `generate_series` is listed but refused when read.

### 5. DDL and engine-native features

- No engine-specific DDL is emitted by pREST. Constraints, indexes and triggers are read as SQLite defines them.
- `RETURNING` (3.35.0 and later) is used for writes. Its rows come back in arbitrary order, and changes made by `AFTER` triggers and by cascades do not appear in them.
- `_returning=t.*` is refused on update and delete.
- `trusted_schema=off` can break a view or trigger that calls an unsafe function. Such an object fails when used.
- `STDDEV` and `VARIANCE` are not available.
- Integers beyond int64 are not exact. Use text for them.

### 6. System schemas, auth and ACL

- The ACL uses the same TOML allowlist as the other engines: `access.restrict` and per-table rules. System objects are excluded from listings, but they are not a substitute for `access.restrict`.
- `/auth` reads its user table through the adapter's dialect, with double-quoted identifiers and `?` placeholders.
- With `access.restrict` on, an unlisted table is refused, and an allowed field list filters reads, joins and write answers.

### 7. Compose ownership

- Owned by the SQLite stack: `integration/sqlite/` (its own compose file, its own seed, its own tests) and a `test-integration-sqlite` make target and workflow.
- Not shared: the SQLite job does not run `integration/suites/` and does not share the Postgres or MySQL compose files.

## Row-by-row shape

Each row names the Postgres behaviour and what SQLite changes.

| Area | Stock Postgres | SQLite impact on pREST |
|------|----------------|------------------------|
| Adapter selection | `adapters/postgres`, Timescale auto-detect | `adapters/sqlite` when `engine = "sqlite"`, or for a `[[databases]]` entry with a `sqlite://` URL and no `engine`. An unknown engine fails startup. |
| Path and URL settings | `pg.url`, `DATABASE_URL` | Path: `sqlite.path` (`PREST_DB_SQLITE_PATH`, `PREST_SQLITE_PATH`) or a `[[databases]]` entry's `path`. URL: `sqlite:///absolute/file.db`, with an optional `?mode=ro` or `?mode=rw`. A URL wins over a path setting, as it does for the other engines. |
| URL errors | n/a | Host, user info, port, fragment, opaque form, any other or repeated option, and an empty path are startup errors. Relative paths go in the path settings and resolve from the working directory. A URL must be absolute. |
| `[[databases]]` scope | Each alias is its own Postgres database | Each SQLite alias serves exactly one file. `{schema}` must be `main`. |
| `{database}` in the URL | `pg.database` | `pg.database` when it is set, otherwise the file name without its extension (`app.db` is `app`). A file name that is not a valid path segment needs `pg.database`. With `[[databases]]` it is the alias; the file name also answers, as the database name does on MySQL, and access rules match the name used in the URL. |
| Postgres settings that do not apply | n/a | `pg.host`, `pg.port`, `pg.user`, `pg.pass` and `pg.ssl.*` set explicitly at a SQLite root do not apply to the SQLite file. pREST logs one warning that names the keys and never the values. Postgres entries in `[[databases]]` inherit these keys, TLS mode included, as they do under a Postgres root. The same fields inside a SQLite `[[databases]]` entry fail startup. `pg.allowed_databases` with a SQLite root fails startup. Viper's Postgres defaults trigger neither. |
| Catalog | `pg_database`, `pg_namespace`, `pg_class` | `pragma_table_list` and `sqlite_schema`, as described above. |
| Show columns | `information_schema.columns` | `pragma_table_xinfo`, with the same JSON keys. |
| JSON results | `json_agg`, `row_to_json` | Rows are read lazily and written as one JSON array. `NULL` is `null`. Integers are JSON numbers when they fit int64. `DATE` and `DATETIME` text comes back as stored, because the DSN uses `_timefmt=rfc3339`. The driver still turns RFC 3339 text in non-`TEXT` columns, such as `VARCHAR`, into a time value, and that is formatted back with RFC 3339 nanosecond precision. A BLOB is `\x` followed by hex, whatever the declared type. |
| Operators | `$ilike`, `$any`, `$contains`, arrays, ltree, tsquery, pgvector | `$eq`, `$ne`, `$gt`, `$gte`, `$lt`, `$lte`, `$in`, `$nin`, `$like`, `$nlike`, `$null`, `$notnull`, `$true`, `$nottrue`, `$false`, `$notfalse` are supported. `$any` and `$some` take a comma list, like `$in`. `$ilike` ignores ASCII case only. Array, ltree, tsquery and pgvector operators are not supported. |
| Filter binding | Typed by column | Column filters with `=`, `!=`, `<`, `<=`, `>`, `>=`, `IN` and `NOT IN` bind a canonical number as `int64` or `float64`. Anything else binds as text. Declared columns match exactly as they would with text, and untyped columns and view expressions match numbers. |
| `LIKE` and `NOT LIKE` | `LIKE` is case-sensitive | Bind as text, with `ESCAPE '\'` so `\_` and `\%` are literal as on the other engines. `LIKE` ignores ASCII case, and there is no `ILIKE`. |
| JSON attribute filter | `->>` text | Compared as text, as in Postgres, with JSON `true` and `false` read as those words. The value-less `$true`, `$false`, `$nottrue` and `$notfalse` test that same text, so `$false` matches JSON `false` and the string `"false"`, not `0`, `""`, arrays or objects. `$nottrue` and `$notfalse` also match a null or missing attribute. |
| `HAVING` | Typed | A finite number binds as a number, anything else as text. A text bind always compares greater than a sum. `MIN` and `MAX` of a text column compare the same way. |
| Canonical number | n/a | An integer matching `-?(0\|[1-9][0-9]*)` that fits int64 and is not `-0`, or a decimal with no trailing zero, of at most 13 significant digits, with absolute value from 1e-3 up to below 1e15. Numbers stored as text in an untyped column are not matched by a numeric filter. |
| Body values | Typed by column | A JSON number binds as `int64` when it fits, as `float64` at 15 significant digits or fewer, and otherwise as its text. Booleans bind as bool. Arrays and objects bind as JSON text. A record whose keys differ only in case is refused, because SQLite column names ignore case. |
| Joins | `INNER`, `LEFT`, `RIGHT`, `FULL`, `CROSS` | All of them work (`RIGHT` and `FULL` need SQLite 3.39.0 or later), including joins where both sides have a column with the same name. A join target is `table` or `main.table` in the routed database. Any other qualifier, the database name included, is 403 `table ... is not readable`. |
| Writes | `RETURNING`, `COPY` | `INSERT` runs with `RETURNING *` and answers the inserted object. `UPDATE` and `DELETE` answer `{"rows_affected": n}`, or the affected rows when the request has `_returning`. Every write that returns rows, and every batch, runs in one `BEGIN IMMEDIATE` transaction and rolls back on any error, including a refused memory charge or the row cap. Each write statement is prepared, then executed with `stmt.QueryContext` when it returns rows and `stmt.ExecContext` when it does not, never as a multi-statement string. |
| `RowsAffected` | Exact | Stale after a statement that is not `INSERT`, `UPDATE` or `DELETE`. Script writes compare `total_changes()` before and after inside the script's transaction and report 0 when it did not move. |
| Batch insert | Multi-row `INSERT` or `COPY` | One prepared `INSERT ... RETURNING *` per run of records with the same key set, executed once per record in one transaction, with `PRAGMA defer_foreign_keys=on`. SQLite has no `DEFAULT` keyword in `VALUES`, so records are grouped by key set. Results keep request order. A key missing from one record takes its column default, and a record with no keys uses `DEFAULT VALUES`, except in a `COPY` batch where no record has a key, which answers 400. The 32766 bind limit applies per statement, not to the batch as a whole. |
| Missing table | `relation does not exist` → 404 | "no such table" is reported by message text only, and is mapped to 404. |
| Unavailable database | Connection error text | See the failure section below. |
| DDL and engine features | Arrays, `COPY`, ltree, `time_bucket`, hypertables | None emitted. |
| Scripts | `$n` placeholders, `"ident"` | Double-quoted identifiers and bound parameters. Filesystem script layout is unchanged. |
| Script verbs | Any statement | See the scripts section below. |
| MCP (`/_mcp`) | Supported | `list_tables` and `select_table` work, quoting with double quotes and binding filters as parameters. `list_tables` leaves out a view whose table was dropped, which `/tables` still lists. In registry mode MCP serves only the default alias, as on MySQL. |
| `_count` | `count` | The count column is named `count`, so the response key matches Postgres. |

## Missing table, locked and unavailable databases

- **Startup**: a missing file, a directory, or a file that is not a database makes startup fail, also in registry mode. This is a configuration error, not an outage. No file is created, because `mode=rw` never creates one.
- **Locked at startup**: the database is reported unavailable. A registry entry is then served lazily, like an unreachable server.
- **At run time**: BUSY (after 5 s), LOCKED, CANTOPEN, IOERR, NOTADB, CORRUPT, FULL, PROTOCOL, PERM and NOMEM become 503 `database unavailable`, with no driver text. Script routes (`/_QUERIES`) answer 400 `could not execute sql, check your prest logs` instead, as on every engine. The next request opens or retries on its own.
- **Listings and readiness while unavailable**: `/{database}/{schema}` and `/tables` answer 200 `[]`, and `/_ready` answers 503 when any alias in the registry is unavailable, as for every engine.
- **File removed or renamed while serving**: a write on a rollback-journal file is answered 503 `database unavailable`. See Limits.
- **Read-only file or read-only mode**: a write is answered 400 `the database denied the operation`. Reads keep working.
- A heavy writer on a rollback-journal file can hold the lock past 5 s. Readers and writers then get the honest 503 above. WAL reduces this, so WAL is recommended for concurrent writers.

## Scripts

- A GET script runs in a read-only transaction (deferred, with `query_only`). A write reached through GET is refused and answered 400 `could not execute sql, check your prest logs`.
- Rows are stepped lazily, and reading stops at the row limit plus one.
- Scripts whose first keyword is `PRAGMA`, `BEGIN`, `COMMIT`, `END`, `ROLLBACK`, `SAVEPOINT`, `RELEASE`, `ATTACH`, `DETACH` or `VACUUM` are refused. The first keyword is found after any mix of whitespace, comments, `;` and U+FEFF, and after a leading `EXPLAIN` or `EXPLAIN QUERY PLAN`.
- Every script runs inside a transaction that the adapter starts: read-only for GET, `BEGIN IMMEDIATE` for other verbs. A script that leaves a transaction open or ends one itself cannot hold a pooled connection's lock.
- `PRAGMA query_only=on` is the one allowed PRAGMA that outlives a write transaction. A script write therefore runs `PRAGMA query_only=off` on the same connection after the transaction has committed or rolled back, and discards the connection if that fails.
- Scripts cannot use `generate_series`. Use a recursive CTE.

## Limits and operator guidance

- Connection pool: `pg.maxopenconn` is the open-connection limit, and 10 when it is 0 or less.
- Idle connections equal the open limit when `pg.maxidleconn` is 0. Closing the last connection checkpoints and deletes the WAL on each request, so keeping connections open avoids that cost.
- Rows: `http.max_rows`; a read it cuts answers with `Prest-Rows-Truncated: true`, as on the other engines. Records: `http.max_batch_records`. Bytes: the request-body budget. A batch keeps one prepared statement at a time.
- Next page: a table with a primary key gets a `_cursor` link, and the cursor keeps the storage class of each value, so columns that mix numbers and text are walked in SQLite's own order. A table that uses `COLLATE` gets a `_cursor` only when its key columns are integers, and a `_page` link otherwise. A `REAL` or JSON column in the key or in `_order` also gets a `_page` link.
- Memory: the driver gives each connection 256 MB. A read that needs more, such as an `_order` over values of tens of megabytes, answers with an error, and the pool opens a new connection.
- pREST never changes `journal_mode`. Set WAL on the file yourself when several writers share it.
- Removing or replacing the database file while pREST serves it is not supported. Open connections keep the old file, so reads can still answer from it. In WAL mode, writes on those connections can report success and be lost. Restart pREST after swapping the file.
- Network filesystems are not supported, because WAL and locking do not work reliably on them.
- A WAL file in a read-only directory does not open, with `mode=ro` too, because SQLite must create the `-shm` file. Switch such a file to a rollback journal (`PRAGMA journal_mode=DELETE`) before you ship it on read-only media.
- `prestd migrate` stays Postgres-only.

## Known gaps

- FTS5 and RTREE are absent. Their shadow tables are listed as tables, and the virtual table fails when used.
- `generate_series` is not available to scripts or to data routes.
- `LIKE` and `ILIKE` ignore ASCII case only.
- An `_or` part without a condition, or a query string pair with `;` or a bad `%` escape, is an error. The other engines skip it.
- `is_nullable` is `NO` for `INTEGER PRIMARY KEY DESC`, although SQLite accepts `NULL` there.
- An RFC 3339 value in a `DATETIME` column with more than nine fraction digits is cut to nanoseconds.
- `STDDEV` and `VARIANCE` are not available.
- `_returning=t.*` is refused on update and delete.
- Integers beyond int64 are not exact.
- In a UTF-16 database, SQLite decodes text with an unpaired surrogate to another character, so a cursor walk ordered by such a column can go wrong at that row.
- `RETURNING` does not show changes made by `AFTER` triggers.
- `trusted_schema=off` can break views or triggers that call unsafe functions.
- GET scripts cannot write.
- Numbers stored as text in an untyped column are not matched by numeric filters.
- Locking on `mips64`, `mips64le`, `ppc64`, `ppc64le` and `s390x` is not proven.
