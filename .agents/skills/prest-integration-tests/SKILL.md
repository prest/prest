---
name: prest-integration-tests
description: >-
  Guides writing and reviewing pREST Docker/network integration tests under
  integration/ so each request is human-readable via step comments or
  table-driven descriptions. Use when adding or editing
  integration/**/*_test.go, HTTP controller E2E coverage, make
  test-integration, test-integration-postgres, test-integration-timescaledb,
  test-integration-mysql, the per-database compose files or workflows, or when
  the user asks for integration tests.
---

# pREST Integration Tests

This is the one home for how integration tests are laid out, documented and run.
Why every behavior change needs one: [testing.md](../../rules/testing.md).

Integration tests must be **human-readable**. A reader should understand the
scenario, expected outcome, and why each request matters without decoding URLs
or status codes alone.

Gold standard: `integration/postgres/controllers/queries_database_test.go`.
Side-by-side patterns: [examples.md](examples.md).

## Layout

```text
integration/
  helpers/          # shared URL/auth/setup
  testutils/        # shared HTTP helpers
  suites/           # wire-compatible HTTP E2E (Postgres integration workflow)
  postgres/         # Postgres-only tests + docker-compose.yml
  timescaledb/      # Timescale-specific E2E + docker-compose.yml
  mysql/            # MySQL-specific E2E + docker-compose.yml
  sqlite/           # SQLite-specific E2E (its own stack)
```

One compose file and one dedicated workflow **per database**. Never fold a new
engine into `integration/postgres/docker-compose.yml` or the Postgres workflow.

| Target | Workflow | Compose | Packages |
|--------|----------|---------|----------|
| `make test-integration-postgres` (alias: `test-integration`) | `.github/workflows/test-integration.yml` | `integration/postgres/docker-compose.yml` | `./integration/suites/...` `./integration/postgres/...` |
| `make test-integration-timescaledb` | `.github/workflows/test-integration-timescaledb.yml` | `integration/timescaledb/docker-compose.yml` | `./integration/timescaledb/...` only |
| `make test-integration-mysql` | `.github/workflows/test-integration-mysql.yml` | `integration/mysql/docker-compose.yml` | `./integration/mysql/...` only |
| `make test-integration-sqlite` | `.github/workflows/test-integration-sqlite.yml` | `integration/sqlite/` stack | `./integration/sqlite/...` only |
| `make test-integration-<db>` (new engine) | `.github/workflows/test-integration-<db>.yml` | `integration/<db>/docker-compose.yml` | `./integration/<db>/...` only, unless a separate compat job is intentional |

Workflows run in parallel. The Postgres job owns the shared, wire-compatible
`suites/`; every other job runs only its own package and never re-runs `suites/`
or another database's tests.

Each target starts and seeds its database, starts **real prestd servers**, then
runs the tests against them over the network. Local `go test` without Compose
skips network tests, because `PREST_*_TEST_URL` is unset.

For adding a **new SQL engine**, see skill
[sql-database-support](../sql-database-support/SKILL.md) (analysis + where-to-change).

### Servers and helpers

`integration/helpers/server.go` has one helper per deployed server. Each reads a
`PREST_*_TEST_URL` variable set in the compose file and skips the test when it is
unset. The most used:

| Helper | Server |
|--------|--------|
| `helpers.ServerURL(t)` | Default prestd |
| `helpers.MultiClusterServerURL(t)` | Multi-cluster prestd |
| `helpers.AuthServerURL(t)` | Auth enabled |
| `helpers.QueriesServerURL(t)` | Database-backed custom queries |

Not every stack starts every server; check the compose file of the target.

Use `helpers.IntegrationHandler` with `httptest.NewServer` only when a test needs
a custom negroni stack or changes config per test. Adapter tests under
`integration/postgres/adapters/` may call the adapter directly.

## When writing or editing

1. Choose the right folder: `suites/` for wire-compatible HTTP (Postgres job);
   `postgres/` / `timescaledb/` / `mysql/` / `sqlite/` for engine- or stack-specific tests.
2. Document every request (see below).
3. Prefer deployed-server helpers over in-process HTTP servers.
4. Validate with the matching `make test-integration-*` target (and the matching
   GitHub workflow for that DB).

## Parallel tests

Tests run in parallel (`-p` packages, `-parallel` tests per package). Follow
rules R1-R6 of the run plan (plan.v2.md, "Parallel-safety rules"); `testing.md`
stays the home for TDD rules.

- **R1** `t.Parallel()` first statement only when the test does not use
  `t.Setenv`, `helpers.LoadMultiClusterConfig`, `os.Setenv` or package vars,
  does not mutate config slices/maps without cloning, and reads or writes only
  data nobody else mutates or rows it created with `helpers.UniqueName`. Its
  assertions must hold whether or not serial tests ran first, and must not
  depend on prestd cache state another test can fill for the same URL.
- **R2** Table subtests call `t.Parallel()` only when the parent is parallel
  and cases are independent. Teardown in `t.Cleanup`, not `defer`.
- **R3** Every other top-level test carries `// serial: <concrete reason>` as the
  last line of its doc comment, directly above `func TestX`. A marker serializes
  only within its package; it never covers cross-package seed writes.
- **R4** Never weaken or delete a test, case or assertion to make a parallel run
  pass. Keep the 1-3 line request comments.
- **R5** Clean up created fixtures with `t.Cleanup`; never drop or alter shared
  seed tables.
- **R6** A test that UPDATEs or DELETEs rows in a table another package reads
  inserts its own `UniqueName` rows and touches only those. Seed rows from
  `testdata/schema.sql` are never updated or deleted.

`helpers.UniqueName(t, prefix)` returns `<prefix>_<32 hex>` (lowercase
`[a-z0-9_]`, at most 63 bytes, unique across goroutines and packages). Use it
for row values, names, registry names and roles.
`helpers.LoadTestConfig` is parallel-safe; clone slices/maps before mutating
the returned copy.

`testdata/runtest.sh` env knobs: `GO_TEST_P` (default 4, packages at once),
`GO_TEST_PARALLEL` (default 8, tests per package), `GO_TEST_TIMEOUT` (default
10m). Only one stack (compose project) runs at a time.

## Human-readable step docs (required)

### Sequential / imperative tests

Before **every** HTTP request, add 1–3 comments covering:

1. **What** — endpoint or scenario under test
2. **Expected outcome** — succeed or fail, and what that means
3. **Why** (when non-obvious) — path params, auth, DB selection, etc.

Template:

```go
// Test the <endpoint or scenario>
// Expected to succeed|fail and <outcome summary>.
// <optional: why / which path param or auth rule matters>
helpers.DoAuthRequest(...)
```

Also:

- Wrap long `DoRequest` / `DoAuthRequest` calls across lines for scanability.
- Use a stable scenario name string (last arg) that matches the comment intent
  (e.g. `"QueriesDBExecuteWithDB"`).

### Table-driven tests

Skip per-request block comments when each case has a clear `description`
field. Descriptions must state scenario + expected outcome in plain language.

- Good: `"Get tables with custom where invalid clause"`
- Bad: `"case 1"`, `"ok"`, `"err"`

Log or surface the description in the loop (`t.Log(tc.description)` or
`t.Run(tc.description, …)`).

## Structural placement

| Do | Don't |
|----|-------|
| `helpers.ServerURL`, `QueriesServerURL`, `AuthServerURL`, `MultiClusterServerURL` | `httptest.NewServer` for standard controller routes |
| `testutils.DoRequest` / `helpers.DoAuthRequest` | Open a live DB connection in tests outside `integration/` |
| Dedicated workflow + compose per DB (`test-integration-<db>.yml`) | Fold a new DB into the Postgres compose or workflow |

Controller behavior changes need unit tests **and** integration coverage
(`suites/` and/or the relevant DB folder).

## Checklist

Before finishing a new or edited integration test:

- [ ] File lives under `integration/suites/` or `integration/<db>/`
- [ ] Every request documented (step comments) **or** table `description` is self-explanatory
- [ ] Expected status and failure cases called out in the docs
- [ ] Uses existing helpers; no live DB in tests outside `integration/`
- [ ] Controller behavior changes include both unit + this integration coverage
- [ ] Parallel: `t.Parallel()` per R1 with `helpers.UniqueName` data, or a `// serial: <reason>` marker (see Parallel tests)
