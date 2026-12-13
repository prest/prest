# SQL database support — examples

## TimescaleDB (wire-compatible variant)

TimescaleDB is a **Postgres-wire variant**. `adapters/timescaledb` embeds the
Postgres adapter and overrides only what differs, such as schema filtering and
`time_bucket`; `app/app.go` detects the extension at startup.

### Layout used

```text
integration/timescaledb/
  docker-compose.yml    # timescale/timescaledb:latest-pg18 + prestd + tests
  db-init.sh            # testdata/db-init.sh + CREATE EXTENSION + hypertable seed
  DIFFERENCES.md
  controllers/          # Timescale-specific HTTP tests
```

### CI

- Workflow: `.github/workflows/test-integration-timescaledb.yml`
- Make: `make test-integration-timescaledb`
- Packages (Timescale-only E2E):

```bash
go test ./integration/timescaledb/...
```

Shared `suites/` stay on the Postgres integration workflow.
Auth / multicluster / queries stacks remain on Postgres compose.

### Thinking checklist applied

1. Classify → wire variant → reuse `adapters/postgres`
2. Document differences (extension, hypertables, extra schemas)
3. Lean compose (no multicluster for v1)
4. Timescale-specific hypertable E2E under `integration/timescaledb/`
5. Dedicated workflow + Makefile target (parallel with Postgres)

## MySQL (new dialect)

MySQL has its own driver, quoting, catalog and SQL, so it is a full adapter:

```text
adapters/mysql/             # Adapter, connector/pinger, SQL, catalog; sqlmock unit tests
app/app.go                  # engine selection
config/                     # engine and MySQL keys
integration/mysql/
  DIFFERENCES.md
  docker-compose.yml
  db-init.sh
  controllers/              # MySQL-specific HTTP tests
Makefile                    # test-integration-mysql
.github/workflows/test-integration-mysql.yml
```

A further dialect follows the same layout. Do not open a PR that only adds
compose without the adapter and `app` wiring.
