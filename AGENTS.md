# pREST agent guide

Instructions for every AI coding agent working in this repository. This file holds what applies to all tasks; details live in [.agents/](.agents/) and are read on demand.

pREST (module `github.com/prest/prest/v2`) serves SQL databases over a REST API. It is written in Go (version in `go.mod`), supports PostgreSQL, TimescaleDB, MySQL and SQLite through adapters, and ships an embedded web UI, Studio. The entry point is `cmd/prestd/main.go`.

## Use ai-loops

We recommend that every developer runs their agent through [ai-loops](https://github.com/arxdsilva/ai-loops), an open-source workflow plugin that takes a ticket through research, plan, implementation, review and pull request. It supports Claude Code, GitHub Copilot, Codex, Cursor, Gemini CLI and others.

```sh
npx ai-loops                    # Claude Code
npx ai-loops --target cursor    # or copilot, codex, gemini, opencode, amp, windsurf, cline, antigravity
```

For agents:

- **loops is installed:** use it for every ticket and every change to the repository (`/loops:work <ticket or description>` in Claude Code). Questions and lookups do not need it.
- **loops is not installed:** recommend it to the developer once per session, with the link and the command above. Do not install it without their consent. If they decline, follow [rules/workflow.md](.agents/rules/workflow.md) and do not ask again.
- The rules in this file and `.agents/` win over loops' own defaults, including the review before every commit.

## Read before you work

Open the files that match the task **before** editing. They are rules, not background reading.

| When you are… | Read |
|---|---|
| Starting any coding task | [rules/workflow.md](.agents/rules/workflow.md): the develop and validate loop, planning, delegation, definition of done |
| Answering, editing or calling tools | [rules/communication.md](.agents/rules/communication.md): response shape, scope guard, tool-call economy |
| Touching Go code in `adapters/`, `app/`, `cmd/`, `controllers/`, `middlewares/`, `router/`, `cache/` or `plugins/` | [rules/architecture.md](.agents/rules/architecture.md): ports and adapters, adapter compatibility, SOLID, Go style, SQL safety |
| Adding or changing behavior, or any `*_test.go` | [rules/testing.md](.agents/rules/testing.md): TDD, coverage, adapter unit tests without a database |
| Touching `config/` or adding a config key | [rules/config.md](.agents/rules/config.md): what may fall back and what must fail closed |
| Touching `studio/` | [rules/studio.md](.agents/rules/studio.md): rebuilding the embedded assets |
| Preparing a commit, push or pull request | [rules/git.md](.agents/rules/git.md): review first, message style |
| Writing or editing anything under `integration/`, its compose files or workflows | [skills/prest-integration-tests](.agents/skills/prest-integration-tests/SKILL.md) |
| Adding or planning support for a SQL engine | [skills/sql-database-support](.agents/skills/sql-database-support/SKILL.md) |

## Rules that always apply

1. **Plan first.** Write a plan sized to the task before editing, and keep the diff to what the task needs.
2. **Dependencies point inward.** Handlers, middlewares and the router use the interfaces in `adapters/*.go`. Outside `adapters/`, only `app/` imports a concrete adapter in production code.
3. **Never change an existing port.** Adapters outside this repository implement them. Add a new, narrow, optional interface instead, and never edit the stubs in `adapters/compat_test.go` to make a build pass.
4. **Tests come first.** Every behavior change starts with a failing unit test, keeps touched packages at 80% coverage or more, and ships with an integration test.
5. **Unit tests never open a database.** Use the sqlmock helpers and `adapters/mockgen/`.
6. **Security fails closed.** Never weaken auth, ACL, JWT, secret or credential handling. Never build SQL from unchecked input.
7. **Keep the public surface stable.** No breaking change to flags, config keys, routes or plugin behavior unless the task asks for it.
8. **Stop before committing.** Show the paths, the summary and the message, then wait for a human to approve.

## Commands

```sh
go vet ./... && make build                     # after any Go change
gofmt -l <files you touched>                   # must print nothing
make test-unit                                 # unit tests: race detector, coverage.out
make test-integration-postgres                 # shared suites + Postgres (alias: make test-integration)
make test-integration-timescaledb              # TimescaleDB only
make test-integration-mysql                    # MySQL only
make test-integration-sqlite                   # SQLite only
make mockgen                                   # regenerate mocks after adding a port
make studio-build                              # rebuild embedded Studio assets
golangci-lint run --timeout=5m                 # CI pins the version in .github/workflows/lint.yml
```

Integration targets need Docker.

## Package map

| Package | Role |
|---|---|
| `cmd/` | Cobra CLI and startup |
| `app/` | Composition root: creates, connects and registers the adapters |
| `controllers/` | HTTP handlers; depend on ports through `controllers.Deps` |
| `middlewares/` | Auth, ACL, cache, exposure, adapter selection and other cross-cutting HTTP concerns |
| `router/` | Route registration and middleware stacks |
| `config/` | TOML and environment loading |
| `adapters/*.go` | Port interfaces only, one port family per file |
| `adapters/postgres/`, `adapters/timescaledb/`, `adapters/mysql/`, `adapters/sqlite/` | Engine implementations |
| `adapters/mock/`, `adapters/mockgen/` | Hand-written adapter mock and generated port mocks |
| `registry/` | Adapter registry implementation |
| `querystore/`, `scriptsource/`, `requestcolumns/` | Value types the ports name |
| `dberr/`, `batchvalues/`, `requestquery/` | Shared adapter helpers: database errors, batch default values and limits, `_join` and `_groupby` request parsing |
| `keyset/` | Cursor pagination rules shared by handlers and engines: order terms, cursor encoding, query fingerprint, key cache |
| `requestbudget/` | Request-scoped charger for the in-flight request-body memory budget, installed by the body-limit middleware and used by decoders |
| `scanner/`, `access/` | Result scanning and table access rules used by the engines |
| `cache/`, `plugins/` | Response cache and runtime plugins |
| `integration/` | Docker and network end-to-end tests |
| `studio/` | Web UI source; built into `internal/studio/dist` |

## Maintaining these files

- Each topic has one home. Link to it instead of repeating it.
- Edit files under `.agents/`. `.claude/CLAUDE.md` only imports this file, and `.claude/skills/` only links to `.agents/skills/`, because Claude Code does not read `.agents/`.
- The links in `.claude/skills/` are symlinks, so Claude Code needs a checkout with `core.symlinks=true` (on Windows this may be off). Without it, open the `SKILL.md` files from the table above directly.
- List every new rule or skill in the table above, and link every new skill from `.claude/skills/`.
- Keep this file short. Codex stops reading project instructions at 32 KiB by default.
