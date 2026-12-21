# pRESTd

[![Unit tests](https://github.com/prest/prest/actions/workflows/test-unit.yml/badge.svg)](https://github.com/prest/prest/actions/workflows/test-unit.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/prest/prest/v2.svg)](https://pkg.go.dev/github.com/prest/prest/v2)
[![Go Report Card](https://goreportcard.com/badge/github.com/prest/prest)](https://goreportcard.com/report/github.com/prest/prest)
[![codecov](https://codecov.io/gh/prest/prest/branch/main/graph/badge.svg?token=eVD9urwIEv)](https://codecov.io/gh/prest/prest)
[![Homebrew](https://img.shields.io/badge/dynamic/json.svg?url=https://formulae.brew.sh/api/formula/prestd.json&query=$.versions.stable&label=homebrew)](https://formulae.brew.sh/formula/prestd)
[![Discord](https://img.shields.io/badge/discord-prestd-blue?logo=discord)](https://discord.gg/JnRjvu39w8)

_p_**REST** (**P**_ostgreSQL_ **REST**) turns an existing or new SQL database into a REST API and a read-only Model Context Protocol (MCP) endpoint, with no backend code to write. It gives you CRUD on every table, custom SQL routes, auth, ACL, and Studio, a web UI that ships in the binary.

It supports PostgreSQL 9.5+ (the default) and TimescaleDB. It also supports MySQL 8.0.19+ when you set `engine = "mysql"`. See [Databases](https://docs.prestd.com/databases).

## Quick start

Run pREST against your Postgres database:

```sh
docker run -p 127.0.0.1:3000:3000 \
  --add-host=host.docker.internal:host-gateway \
  -e PREST_PG_URL='postgres://user:pass@host.docker.internal:5432/mydb?sslmode=disable' \
  prest/prest
```

On Linux, `--add-host` makes `host.docker.internal` reach the host. Docker Desktop doesn't need it but accepts it. Postgres must accept connections from the container: check `listen_addresses` and `pg_hba.conf`.

Auth is off by default, so this example listens only on `127.0.0.1`. Before you expose pREST on a network, turn on [auth and ACLs](https://docs.prestd.com/get-started/configuring-prest).

Then query any table:

```sh
curl http://localhost:3000/mydb/public/users
```

Studio, the web UI, is at <http://localhost:3000/_studio>.

You can also install with Homebrew (`brew install prestd`) or Go (`go install github.com/prest/prest/v2/cmd/prestd@latest`). See [Get pREST](https://docs.prestd.com/get-prest) for those installs and [Configuring pREST](https://docs.prestd.com/get-started/configuring-prest) for auth, ACL, custom queries, MCP, and serving several databases.

## Documentation

The full documentation is at **[docs.prestd.com](https://docs.prestd.com/)**, including the [API reference](https://docs.prestd.com/api-reference) and the guide to [AI clients and MCP](https://docs.prestd.com/ai).

### Testing with the mock adapter

The [runnable query example](adapters/mock/query_example_test.go) shows how to use `mock.New(t)` without a database. Queue one `mock.Item` per query in call order. For a successful query, supply a JSON array in `Body`. For a failure, set `Error` and check the scanner's `Err()` before calling `Scan`.

`QueryCtx` takes the next response without matching SQL or parameters. An extra query fails the test, but unused responses need an explicit check. Run the example from the repository root:

```sh
go test ./adapters/mock -run '^TestQueryExample$' -v
```

## Contributing

Contributions are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) and the [Development Guide](https://docs.prestd.com/get-prest/development-guide), and sign the [CLA](https://cla-assistant.io/prest/prest). Run the unit tests with `make test-unit`. The integration suites run in Docker, one target per engine: `make test-integration` (PostgreSQL only), `make test-integration-timescaledb` and `make test-integration-mysql`.

Ask questions in [GitHub Discussions](https://github.com/prest/prest/discussions) or on [Discord](https://discord.gg/JnRjvu39w8).
