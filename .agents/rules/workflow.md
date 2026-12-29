# Development workflow

Follow this loop on every development task, and repeat it until the definition of done is met:

```text
Understand → Locate → Plan → Implement → Validate → Self-review → (iterate)
```

## 1. Understand

- State the goal and constraints: behavior change or refactor, and the risk of breaking something.
- Check `go.mod` for the Go version before choosing APIs.
- Identify the layers involved, using the package map in [AGENTS.md](../../AGENTS.md#package-map).

## 2. Locate

- Find existing code before writing new code. Extend ports and handlers rather than adding top-level packages.
- Start from `cmd/prestd/main.go`, `app/app.go`, `router/router.go`, `controllers/deps.go`, `config/config.go` and `adapters/`.

## 3. Plan

No edits before a written plan. Its size follows the task:

| Task | Plan |
|---|---|
| One-line or trivial fix | 1–2 lines: target, change, staffing ("1 agent, small tier") |
| Bug fix or small feature | Short numbered steps and a staffing table |
| Feature, refactor or new engine | Everything below |

1. **Goal and context**: what and why, behavior change or refactor, breaking-change risk.
2. **Files and symbols**: exact paths, functions, ports and mocks; code to reuse.
3. **Ordered steps**: each small enough to hand to one agent without more context.
4. **Dependencies**: which steps block which.
5. **Validation**: the exact commands per step.
6. **Risks**: auth and SQL safety, fail-closed config, shared globals, flaky tests.
7. **Staffing**: always the last section; the plan is not final without it.

Propose the smallest diff that solves the task. Flag early when a port is added (`make mockgen`) and when controller behavior changes (unit **and** integration tests).

### Parallel work

- Split the plan into units with no shared files and no ordering between them, and run those at the same time. Go serial only for a real dependency, and name it.
- One agent owns each file. Parallel agents that write code work in isolated worktrees or branches, and one integrator merges and validates.
- Good splits: unit tests per package, `adapters/<engine>/`, `integration/<db>/`, independent research questions.
- Serial by nature: port → `make mockgen` → adapter and handler → route → integration test.
- Use one agent when the task is trivial, the edits share a file or symbol, or coordination costs more than it saves. Still write the staffing line.

### Staffing

| Agent | Steps | Model | Why this model | Runs |
|---|---|---|---|---|
| A1 | 1, 2 | Small | Locate call sites, mechanical edits | parallel with A2 |
| A2 | 3 | Mid | Adapter code following an existing pattern | parallel with A1 |
| Main | 4 | Mid | Integrate and validate | after A1, A2 |

Also state the number of agents, the parallel and sequential groups, and who integrates. Pick the **cheapest tier that does the step well**, and escalate only with a stated reason, such as a failed attempt.

| Tier | Claude model | Use for |
|---|---|---|
| Small | Haiku | Searching, summarizing, renames, boilerplate, pattern edits, doc tweaks, running tests |
| Mid | Sonnet | Standard features, TDD tests, adapters that follow a pattern, bugs with a known cause, contained reviews |
| Large | Opus | Port and architecture design, gap analysis for a new dialect, cross-cutting refactors, bugs with an unknown cause, auth/ACL/SQL security changes |

Other tools map these tiers to their own models.

## 4. Implement

Write the failing test first ([testing.md](testing.md)), then follow the feature order in [architecture.md](architecture.md#adding-a-feature) and, for config keys, [config.md](config.md).

Change docs only when behavior or setup changes, never add code comments outside tests ([architecture.md](architecture.md#go-and-design-conventions)), keep examples in line with the README and Makefile, and leave out formatting-only churn.

## 5. Validate

Run the commands; do not only suggest them. `go build ./...` always fails here, because `lib/src/` holds plugin sources without a `main` function.

| Change | Run |
|---|---|
| Any Go change | `go vet ./...`, `make build`, and `gofmt -l` on the files you touched (must print nothing) |
| Most Go changes | `make test-unit`, or [a targeted run](testing.md#running-unit-tests) |
| Controller or HTTP behavior | `make test-integration-postgres` |
| Engine-specific behavior | `make test-integration-timescaledb`, `make test-integration-mysql` or `make test-integration-sqlite` |
| New port | `make mockgen`, then `make test-unit` |
| Studio | [studio.md](studio.md) |
| Lint, when available | `golangci-lint run --timeout=5m` |

## 6. Self-review

- [ ] The diff is minimal, with no unrelated formatting or refactoring
- [ ] No concrete adapter import in `controllers/`, `middlewares/` or `router/`
- [ ] No existing port method changed; mocks regenerated for new ports
- [ ] Non-sensitive config warns and continues; security config fails closed
- [ ] Behavior changes went red then green; touched packages are at 80% coverage or more
- [ ] Behavior changes have integration coverage
- [ ] Adapter unit tests use sqlmock, and the `t.Parallel()` rules are respected
- [ ] No accidental break in flags, config keys, routes or plugins
- [ ] Resources are closed (`rows.Close`, response bodies)
- [ ] New types have one purpose and take narrow ports

If anything fails, fix it, re-run the targeted checks and review again. Never hand off a red build or failing tests.

## Definition of done

1. `go vet ./...` and `make build` pass.
2. The relevant unit tests pass with the race detector, and touched packages meet the coverage bar.
3. Every behavior change has an integration test, and the matching `make test-integration-*` target passes, or you say why it was not run.
4. The self-review checklist holds.
5. Only files the task needs were changed.
