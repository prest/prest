DOCKER_COMPOSE?=docker-compose -f docker-compose.yml
UNIT_PKGS = $(shell go list ./... | grep -v '/integration')

.PHONY: build build_test_image test test-unit test-integration test-integration-postgres test-integration-timescaledb test-integration-mysql test-integration-sqlite test-integration-log test-integration-postgres-log test-integration-timescaledb-log integration-go-cache ci signoz-up signoz-down
.DEFAULT_GOAL := build_test_image

VERSION ?= $(shell git describe --tags --always --dirty)
COMMIT  ?= $(shell git rev-parse --short HEAD)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -X github.com/prest/prest/v2/helpers.Version=$(VERSION) -X github.com/prest/prest/v2/helpers.Commit=$(COMMIT) -X github.com/prest/prest/v2/helpers.Date=$(DATE)

build:
	go build -ldflags "$(LDFLAGS)" -o bin/prestd ./cmd/prestd

build_test_image:
	$(DOCKER_COMPOSE) up -d postgres

SIGNOZ_COMPOSE=docker compose -f dev/signoz/docker-compose.yaml

# Local SigNoz stack to view pREST OpenTelemetry signals (traces/metrics/logs).
# After `make signoz-up`, run prestd with:
#   PREST_OTEL_ENABLED=true PREST_OTEL_ENDPOINT=localhost:4317 PREST_OTEL_INSECURE=true
# and open the SigNoz UI at http://localhost:8080
signoz-up:
	$(SIGNOZ_COMPOSE) up -d

signoz-down:
	$(SIGNOZ_COMPOSE) down -v --remove-orphans

ci: test-integration-postgres test-integration-timescaledb

test: test-unit

test-unit:
	go test -timeout 0 -tags prest_test_hooks -race -count=1 -covermode=atomic -coverprofile=coverage.out $(UNIT_PKGS)

POSTGRES_COMPOSE=docker compose -f integration/postgres/docker-compose.yml
TIMESCALEDB_COMPOSE=docker compose -f integration/timescaledb/docker-compose.yml
MYSQL_COMPOSE=docker compose -f integration/mysql/docker-compose.yml
SQLITE_COMPOSE=docker compose -f integration/sqlite/docker-compose.yml

# Go module and build caches shared by every integration stack's Go containers
# (prestd-build, db-init, tests). External volumes, so `down -v` keeps them and
# the next run compiles only what changed. CI mounts host directories instead
# (PREST_IT_GOMODCACHE / PREST_IT_GOCACHE) and caches them with actions/cache.
integration-go-cache:
	@docker volume create prest-it-gomodcache >/dev/null
	@docker volume create prest-it-gocache >/dev/null

# Alias for the historical Postgres integration target.
test-integration: test-integration-postgres

test-integration-postgres: integration-go-cache
	$(POSTGRES_COMPOSE) up -d --wait postgres postgres-b prestd-build db-init prestd prestd-multicluster prestd-auth prestd-queries prestd-query-guard prestd-cache prestd-cache-bounded prestd-cache-rewrite prestd-samehost prestd-timezone prestd-cache-settings prestd-expose prestd-registry-restrict redis prestd-guard prestd-guard-redis-a prestd-guard-redis-b prestd-guard-passive prestd-guard-store-down prestd-guard-passive-store-down prestd-guard-policy prestd-budget && \
	$(POSTGRES_COMPOSE) run --rm --no-deps tests; \
	status=$$?; \
	$(POSTGRES_COMPOSE) down -v --remove-orphans --timeout 2; \
	exit $$status

# Same as test-integration but tees the full combined output to a file so the
# whole result can be explored after the run (terminals truncate long output).
# Everything is captured into a single file. The aggregate truncates it once and
# both suites append (TEE='tee -a'), so a failure in the first never overwrites
# or hides the second. A standalone *-log target starts the file fresh.
# Override the destination with: make test-integration-log INTEGRATION_LOG=path.log
INTEGRATION_LOG ?= integration-test.log
TEE ?= tee

# Runs both suites regardless of the first's result, appending to one file, and
# exits non-zero if either failed, so the full output is always available.
test-integration-log:
	@: > $(INTEGRATION_LOG)
	@rc=0; \
	$(MAKE) test-integration-postgres-log TEE='tee -a' || rc=1; \
	$(MAKE) test-integration-timescaledb-log TEE='tee -a' || rc=1; \
	echo "Full output saved to $(INTEGRATION_LOG) (exit $$rc)"; \
	exit $$rc

test-integration-postgres-log: integration-go-cache
	@echo "Writing full Postgres integration output to $(INTEGRATION_LOG)"
	@{ \
	  $(POSTGRES_COMPOSE) up -d --wait postgres postgres-b prestd-build db-init prestd prestd-multicluster prestd-auth prestd-queries prestd-query-guard prestd-cache prestd-cache-bounded prestd-cache-rewrite prestd-samehost prestd-timezone prestd-cache-settings prestd-expose prestd-registry-restrict redis prestd-guard prestd-guard-redis-a prestd-guard-redis-b prestd-guard-passive prestd-guard-store-down prestd-guard-passive-store-down prestd-guard-policy prestd-budget && \
	  $(POSTGRES_COMPOSE) run --rm --no-deps tests; \
	  echo $$? > .integration-status.$$$$; \
	  $(POSTGRES_COMPOSE) down -v --remove-orphans --timeout 2; \
	} 2>&1 | $(TEE) $(INTEGRATION_LOG); \
	status=$$(cat .integration-status.$$$$); rm -f .integration-status.$$$$; \
	echo "Full output saved to $(INTEGRATION_LOG) (exit $$status)"; \
	exit $$status

test-integration-timescaledb-log: integration-go-cache
	@echo "Writing full TimescaleDB integration output to $(INTEGRATION_LOG)"
	@{ \
	  $(TIMESCALEDB_COMPOSE) up -d --wait timescaledb prestd-build db-init prestd prestd-queries && \
	  $(TIMESCALEDB_COMPOSE) run --rm --no-deps tests; \
	  echo $$? > .integration-status.$$$$; \
	  $(TIMESCALEDB_COMPOSE) down -v --remove-orphans --timeout 2; \
	} 2>&1 | $(TEE) $(INTEGRATION_LOG); \
	status=$$(cat .integration-status.$$$$); rm -f .integration-status.$$$$; \
	echo "Full output saved to $(INTEGRATION_LOG) (exit $$status)"; \
	exit $$status

test-integration-timescaledb: integration-go-cache
	$(TIMESCALEDB_COMPOSE) up -d --wait timescaledb prestd-build db-init prestd prestd-queries && \
	$(TIMESCALEDB_COMPOSE) run --rm --no-deps tests; \
	status=$$?; \
	$(TIMESCALEDB_COMPOSE) down -v --remove-orphans --timeout 2; \
	exit $$status

# MySQL only (./integration/mysql/...). Does not run integration/suites or other DBs.
# One invocation, one image. Default is mysql:8.4. CI passes MYSQL_IMAGE for 8.0, 8.4, and latest.
# Example: MYSQL_IMAGE=mysql:8.0 make test-integration-mysql
MYSQL_IMAGE ?= mysql:8.4
export MYSQL_IMAGE

test-integration-mysql: integration-go-cache
	$(MYSQL_COMPOSE) up -d --wait mysql prestd-build db-init prestd prestd-auth prestd-queries prestd-registry prestd-listing-acl && \
	$(MYSQL_COMPOSE) run --rm --no-deps tests; \
	status=$$?; \
	$(MYSQL_COMPOSE) down -v --remove-orphans --timeout 2; \
	exit $$status

test-integration-sqlite: integration-go-cache
	$(SQLITE_COMPOSE) up -d --wait prestd-build db-init prestd prestd-wal prestd-auth prestd-queries prestd-registry prestd-acl prestd-readonly && \
	$(SQLITE_COMPOSE) run --rm --no-deps tests; \
	status=$$?; \
	$(SQLITE_COMPOSE) down -v --remove-orphans --timeout 2; \
	exit $$status

.PHONY: dc-up
dc-up:
	$(DOCKER_COMPOSE) up \
		--force-recreate \
		--remove-orphans \
		--build

.PHONY: dc-down
dc-down:
	$(DOCKER_COMPOSE) down --volumes --remove-orphans --rmi local

# Generator and gomock library both track the latest go.uber.org/mock release,
# so the regenerated mocks always match the library the tests import.
.PHONY: mockgen
mockgen:
	go install go.uber.org/mock/mockgen@latest
	go get go.uber.org/mock@latest
	mockgen -destination=adapters/mockgen/scanner.go -package=mockgen github.com/prest/prest/v2/adapters Scanner
	mockgen -destination=adapters/mockgen/adapter.go -package=mockgen github.com/prest/prest/v2/adapters Adapter
	mockgen -destination=adapters/mockgen/request_query_builder.go -package=mockgen github.com/prest/prest/v2/adapters RequestQueryBuilder
	mockgen -destination=adapters/mockgen/query_executor.go -package=mockgen github.com/prest/prest/v2/adapters QueryExecutor
	mockgen -destination=adapters/mockgen/catalog_querier.go -package=mockgen github.com/prest/prest/v2/adapters CatalogQuerier
	mockgen -destination=adapters/mockgen/sql_builder.go -package=mockgen github.com/prest/prest/v2/adapters SQLBuilder
	mockgen -destination=adapters/mockgen/dialect.go -package=mockgen github.com/prest/prest/v2/adapters Dialect
	mockgen -destination=adapters/mockgen/permissions_checker.go -package=mockgen github.com/prest/prest/v2/adapters PermissionsChecker
	mockgen -destination=adapters/mockgen/script_runner.go -package=mockgen github.com/prest/prest/v2/adapters ScriptRunner
	mockgen -destination=adapters/mockgen/query_registry.go -package=mockgen github.com/prest/prest/v2/adapters QueryRegistry
	mockgen -destination=adapters/mockgen/script_permissions_checker.go -package=mockgen github.com/prest/prest/v2/adapters ScriptPermissionsChecker
	mockgen -destination=adapters/mockgen/database_registry.go -package=mockgen github.com/prest/prest/v2/adapters DatabaseRegistry
	mockgen -destination=adapters/mockgen/database_pinger.go -package=mockgen github.com/prest/prest/v2/adapters DatabasePinger
	mockgen -destination=adapters/mockgen/readiness_checker.go -package=mockgen github.com/prest/prest/v2/adapters ReadinessChecker
	mockgen -destination=adapters/mockgen/keyset_reader.go -package=mockgen github.com/prest/prest/v2/adapters KeysetReader

.PHONY: studio-install studio-dev studio-format studio-lint studio-typecheck studio-test studio-test-coverage studio-build studio-check studio-e2e studio-e2e-up studio-e2e-run studio-e2e-down studio-e2e-smoke test-studio check-all
studio-install:
	cd studio && corepack enable && pnpm install

studio-dev:
	cd studio && pnpm dev

studio-format:
	cd studio && pnpm format

studio-lint:
	cd studio && pnpm lint

studio-typecheck:
	cd studio && pnpm typecheck

studio-test:
	cd studio && pnpm test

studio-test-coverage:
	cd studio && pnpm test:coverage

studio-build:
	cd studio && pnpm build

studio-check:
	cd studio && pnpm check

STUDIO_E2E_BIN ?= studio/e2e/.bin/prestd
STUDIO_E2E_COMPOSE = docker compose -p prest-studio-e2e -f studio/e2e/docker-compose.yml

# Full-stack Studio e2e: Postgres + two prestd instances + Playwright, always torn down.
studio-e2e-up:
	$(STUDIO_E2E_COMPOSE) up -d --wait
	go build -o $(STUDIO_E2E_BIN) ./cmd/prestd

studio-e2e-run:
	cd studio && STUDIO_E2E_STACK=1 STUDIO_E2E_BIN=$(abspath $(STUDIO_E2E_BIN)) pnpm test:e2e

studio-e2e-down:
	$(STUDIO_E2E_COMPOSE) down -v --remove-orphans

studio-e2e:
	$(MAKE) studio-e2e-up && $(MAKE) studio-e2e-run; \
	status=$$?; \
	$(MAKE) studio-e2e-down; \
	down=$$?; \
	if [ $$status -eq 0 ]; then status=$$down; fi; \
	exit $$status

# Old path: smoke spec only, via vite preview of a throwaway build.
studio-e2e-smoke:
	cd studio && pnpm test:e2e

test-studio: studio-check

check-all: test-unit studio-check

# Upgrade Go modules, studio deps and pinned GitHub Actions, then rebuild the
# studio bundle (internal/studio/dist, embedded by prestd) and the prestd binary.
# Only direct Go modules are raised: `go get -u` also raises transitive ones,
# past the versions their dependents compile against.
# Studio deps stay within package.json ranges; pass
# STUDIO_UPDATE_FLAGS=--latest to also take major versions.
# vendor/ is gitignored, but when present Go builds with -mod=vendor,
# so it is re-synced after the upgrade.
# Actions move to their latest release, majors included. Set GITHUB_TOKEN if
# the GitHub API rate-limits the lookup.
STUDIO_UPDATE_FLAGS ?=
PINACT_VERSION ?= v4.1.1
.PHONY: deps-upgrade deps-upgrade-go deps-upgrade-studio deps-upgrade-actions
deps-upgrade: deps-upgrade-go deps-upgrade-studio deps-upgrade-actions
	$(MAKE) studio-build
	$(MAKE) build

deps-upgrade-actions:
	go run github.com/suzuki-shunsuke/pinact/v4/cmd/pinact@$(PINACT_VERSION) run --update

deps-upgrade-go:
	mods=$$(go list -mod=mod -m -f '{{if not (or .Main .Indirect)}}{{.Path}}@upgrade{{end}}' all) && go get $$mods
	go mod tidy
	if [ -d vendor ]; then go mod vendor; fi

deps-upgrade-studio:
	cd studio && corepack enable && pnpm update $(STUDIO_UPDATE_FLAGS)
