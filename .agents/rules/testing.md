# Testing

## TDD

For any behavior change: **failing unit test first**, then implement, then refactor. Do not land production code without a red-to-green cycle.

## Coverage

Unit tests must cover **at least 80%** of each touched package, counting its existing code and not only the new lines. The task fails below that.

## Every behavior change ships with an integration test

A mocked unit test proves that a code path returns the right value in isolation. Only an integration test proves that it is reached through real HTTP routing. A change to a controller, adapter, middleware, query parameter or SQL builder is not done without a test in `integration/suites/` or `integration/<db>/`. Write it with the [prest-integration-tests](../skills/prest-integration-tests/SKILL.md) skill.

**Precedent:** the fix for SQL injection in `_select` (GHSA-qvx3-q8vx-9q3c) had unit tests for its validator, `sanitizeSelectField`. The sibling `_groupby` path used a weaker validator, `isSafeSQLExpression`, that no integration test exercised, and the gap stayed until an audit found it. Unit tests could not have caught a sibling path that was missed entirely. The `_groupby subquery/UNION injection` cases in `integration/suites/controllers/crud_test.go` guard it now.

## Running unit tests

```sh
make test-unit     # all packages except integration/: race detector, coverage.out
go test -timeout 0 -tags prest_test_hooks -race -cover ./path/to/package/...
```

The `prest_test_hooks` tag enables test-only hooks in `middlewares/`; `make test-unit` sets it. Unit tests have no per-package time limit: `-timeout 0` also turns off Go's default of 10 minutes.

## Placement and isolation

- Put tests next to the code, in a file named after the source: `catalog.go` → `catalog_test.go`.
- Never open a database connection in a unit test. Live databases belong under `integration/`, where tests mirror the production package layout.
- Outside an adapter's own package, mock the ports with `adapters/mockgen/`, not a concrete adapter type.
- Reuse the existing tools: `testify`, gomock, and `integration/testutils/` for HTTP in integration tests.

## Parallelism

Use `t.Parallel()` when it is safe (no shared mutable state, no ordering), including inside `t.Run` for table tests. **Never** use it in a test that:

- calls `t.Setenv`, or `config.Load()` against a changed environment
- replaces a package-level hook (`SetDBConnectForTest`, `withFailingDBConnect`)
- changes shared globals or package-level config
- checks concurrency on purpose, such as plugin serialization

## Adapter unit tests

Tests under `adapters/<engine>/` must pass with **no database process running**. Nothing may reach `sqlx.Connect` through `conn.Get()`, `Connect()`, `DB()` or `Ping()` without a test double. Only three kinds are allowed:

1. **SQL behavior**, with a sqlmock-backed pool
2. **Connection failure**, with a stubbed connect function and no TCP
3. **Pure logic**: request parsing, SQL builders, permissions

Tests against a real database go in `integration/<db>/`, for example `integration/postgres/adapters/`.

### Postgres helpers

Defined in `adapters/postgres/postgres_test.go`. The mock helpers register `t.Cleanup` for the pool and the statement cache.

| Helper | Use for |
|---|---|
| `defaultTestConf()` | A minimal `*config.Prest`; it does not imply a live database |
| `withSQLMock(t)` | SQL against one database |
| `withSQLMocks(t)` | Switching databases through the context (`pctx.DBNameKey`) |
| `withSQLMockPing(t)` | `Connect` and `Ping` success |
| `withFailingDBConnect(t, msg)` | Connection errors |

They build on the hooks in `adapters/postgres/internal/connection/test_exports.go`: `InjectDBForTest(uri, db)` registers a mock pool, `ResetPoolForTest()` clears it, and `SetDBConnectForTest(fn)` stubs `sqlx.Connect` and returns a restore function. Tests inside `package connection` may assign `dbConnect` directly.

`adapters/mysql/` has the equivalent `withMock(t)` in `adapter_test.go` and its own `SetDBConnectForTest`. `adapters/sqlite/` uses `SetDBOpenForTest` (`adapters/sqlite/adapter.go:53`).

```go
// BAD: reaches the real sqlx.Connect and hangs on TCP
adapter := New(defaultTestConf()).(*postgres)
adapter.BatchInsertCopy(...)

// BAD: relies on the network failing fast
cfg.PGConnTimeout = 1
adapter.Connect()

// GOOD: connection error without a network
adapter := withFailingDBConnect(t, "connect failed")

// GOOD: SQL path with sqlmock
adapter, mock := withSQLMock(t)
```

Do not use a bare `New(cfg)` for a path that touches the database, and do not add package-level test globals.
