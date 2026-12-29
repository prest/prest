# Architecture

pREST uses **ports and adapters**. HTTP code sits at the edge, databases sit behind interfaces, and dependencies point **inward**.

| Role | Packages | Responsibility |
|---|---|---|
| Driving adapters | `controllers/`, `middlewares/`, `router/`, `cmd/` | HTTP transport, auth, routing, CLI |
| Core | Handler structs and `controllers.Deps` | Orchestrate requests using ports only |
| Ports | `adapters/*.go` | What the core needs from the outside: interfaces only, one file per concern. The value types they name live in `querystore/`, `scriptsource/`, `requestcolumns/` |
| Driven adapters | `adapters/<engine>/`, `cache/`, `plugins/` | SQL engines, cache, plugins |
| Composition root | `app/`, called from `cmd/` | Configuration → adapters → registry |

## One server, several databases

At startup `app/` fills `adapters.Registry` in one of two modes:

- **With a database registry** (`[[databases]]`): each entry gets its own adapter and connection settings, registered under its alias.
- **Without one:** a single adapter, with one set of connection settings, is registered under `pg.database` and every name in `pg.allowed_databases`.

Either way, a request names its database in the path, `middlewares/adapter_selector.go` looks up the matching adapter and puts it in the request context, and the handler uses it without knowing the engine.

- The engine comes from config. For a Postgres connection, pREST tries TimescaleDB first and falls back to plain Postgres.
- `adapters/timescaledb` wraps the Postgres adapter and overrides only what differs. `adapters/mysql` and `adapters/sqlite` are separate dialects.
- Respect `DatabaseRegistry`, context switching (`pctx.DBNameKey`) and multi-cluster config when you touch database selection.

## Dependency rules

| Do | Don't |
|---|---|
| Take the **smallest** port that suffices, through a constructor or `controllers.Deps` | Depend on the composite `adapters.Adapter` when a narrower port works |
| Create and connect adapters in `app/` | Import `adapters/<engine>` from `controllers/`, `middlewares/` or `router/`, or build an adapter in a handler |
| Keep SQL, pooling, drivers and engine types inside `adapters/<engine>/` | Put raw SQL, `database/sql` or a driver in a controller |
| Keep JWT, ACL, cache and exposure in `middlewares/` | Put cross-cutting concerns in controllers |
| Keep `router/` to wiring, and `config/` to validation and degradation | Add business logic to either |
| Pass `context.Context` to port methods that do I/O (`*Ctx` variants) | Import `controllers/` or `middlewares/` from an adapter, or add new `http.Request` or `mux.Vars` use inside one |
| Keep a port used by one handler in its consumer package (`controllers.ResponseCacher`) | Open database connections outside `app/`, `cmd/` and `integration/` |

Wiring: `controllers.NewDepsFromConfig` maps config and the adapter into `Deps`, `controllers.NewHandlers` builds handlers from it (use this in tests), and `router.RegisterRoutes` attaches them. `config.Prest.Adapter` is set once at startup; handlers do not read it.

## Adapter compatibility is a hard constraint

`adapters.Adapter` and the ports it embeds are the **public extension point**: adapters outside this repository implement them. Changing an existing port breaks every one of them at compile time, with no deprecation path.

| Do | Don't |
|---|---|
| Use data the method already receives (`*http.Request`, or a port that already takes the value) | Add or remove a parameter on an existing port method |
| Add a **new, narrow, optional** interface and type-assert to it at the call site | Change a return type or add a return value |
| Put opt-in behavior behind a new interface | Add a method to an existing port; that breaks implementers too |
| Land breaking signatures only in a major release, documented | Treat a green build as proof of compatibility |

**A green build and `make mockgen` are not evidence.** `adapters/mockgen/` is generated from whatever the interface says, and `adapters/mock` is edited by hand to match, so both always compile. The contract is `adapters/compat_test.go`, a frozen stub written the way an outside adapter writes one. If it stops compiling, the interface change is the bug: rework the change, not the stub.

Before editing a port, check whether the value is already reachable. Most handlers pass the whole `*http.Request`, and `PermissionsChecker` already receives `database, schema, table`, so a check that needs the queried table belongs there.

## Engine-specific features

Keep a feature that only one engine has inside that engine's adapter. Handlers stay unaware of the engine, so plain Postgres and its wire-compatible variants keep working unchanged.

For a **new** feature, define an optional interface and assert to the interface, never to a concrete adapter. `Dialect`, `SchemaScoper` and `RequestColumnsLister` work this way:

```go
// GOOD: any adapter may opt in
if scoper, ok := adapter.(adapters.SchemaScoper); ok && !scoper.AllowsSchema(schema) { ... }

// BAD: the handler knows the engine
if ts, ok := adapter.(*timescaledb.Adapter); ok { ... }

// BAD: the base adapter knows about a variant
func (adapter *postgres) SomeClause(r *http.Request) (string, error) {
	if isTimescaleDB { ... }
}
```

`TimeBucketClause` is the older form: it is part of `RequestQueryBuilder`, the Postgres and MySQL adapters return an empty result, and TimescaleDB overrides it. Do not add new features this way, because that means adding a method to an existing port.

Test both sides: the adapter with the feature and the one without it.

## Adding a feature

1. **Failing unit test**: see [testing.md](testing.md).
2. **Port**: reuse one if the data is reachable; otherwise add a new narrow interface in `adapters/`.
3. **Adapter**: implement it in `adapters/<engine>/`, or in `cache/` or `plugins/` when it is not SQL.
4. **Handler**: a method on a focused struct that takes the port from its constructor or `Deps`.
5. **Route**: register it in `router/`; add middleware if needed.
6. **Mocks**: add the port to the `mockgen` target, run `make mockgen`, and unit-test with `adapters/mockgen/`.
7. **Integration test**: end to end, under `integration/`.

## SOLID in this codebase

| Principle | In pREST |
|---|---|
| Single responsibility | One concern per handler or package: `AuthHandler` authenticates, `CRUDHandler` does table CRUD, `internal/connection` pools. No `APIHandler` that does everything |
| Open/closed | Extend with a new port, adapter and `Deps` field, not a `switch` or feature flag inside a stable handler |
| Liskov substitution | Mocks and real adapters are interchangeable for the ports a handler uses. No stub that panics on a method production code calls |
| Interface segregation | `NewAuthHandler` takes a `QueryExecutor`, not an `Adapter`, so its mock stays small. Connection lifecycle (`DatabaseConnector`, `DatabaseAccessor`) stays outside `Adapter` |
| Dependency inversion | Handlers receive ports; nothing builds an adapter from config inside a handler |

```go
// GOOD: narrow ports, injected
type TableHandler struct {
	executor adapters.QueryExecutor
	db       adapters.DatabaseRegistry
}

// BAD: every mock must implement the whole adapter
type TableHandler struct {
	adapter adapters.Adapter
}
```

## Go and design conventions

- Prefer small, focused changes and existing packages. Avoid new top-level folders and cyclic imports.
- Write idiomatic, `gofmt`-formatted Go that works with the version in `go.mod`. Favor readable code over clever abstractions, and keep functions short and cohesive.
- Use the standard library first, then dependencies already in `go.mod`. Justify a new one.
- Do not add interface assertions such as `var _ adapters.Adapter = (*Adapter)(nil)`, in production or test code. The compiler already checks the type where it is returned, passed or assigned as the interface (`func New(cfg *config.Prest) adapters.Adapter`). An optional port reached through `x.(Port)` has no such place, so give each of its methods a unit test that calls it. The only exception is `adapters/compat_test.go`, where the assertion is the test.
- Wrap errors with `%w` and context. Log with `slog`.
- Keep the runtime **stateless**: no mutable package-level state in `cmd/`, handlers or adapters. Pass config and dependencies through constructors, the Cobra command context or the request.
- Never add or edit code comments in non-test code. Explain a change in the commit message or PR, not in the source. Comments in `*_test.go` files and test fixtures are allowed (integration tests require them, see [prest-integration-tests](../skills/prest-integration-tests/SKILL.md)). Directive comments the toolchain reads (`//go:build`, `//go:generate`, `//nolint`) are not prose and stay allowed.
- Close resources (`rows.Close`, response bodies), avoid needless allocations and repeated queries on hot paths, and preserve the thread-safety of cache, middleware and shared code.
- When refactoring legacy code, move engine coupling behind an existing port; do not add a second access path.
- Plugins load at runtime. Keep their surface compatible with existing middleware and route conventions.

## API and SQL safety

- Never concatenate untrusted input into SQL. Use parameters for values and the existing quoting and validation for identifiers.
- Keep to the query conventions already used in the adapter you are editing.
- Do not weaken authentication, authorization, validation or sanitization, including for "compatibility".
- Check sibling code paths when you fix a validator; see the precedent in [testing.md](testing.md#every-behavior-change-ships-with-an-integration-test).
- Keep router and controller contracts aligned when you change an endpoint.
