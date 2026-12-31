# Config

Wrong or partial configuration must not block startup for **non-sensitive** settings: log `slog.Warn`, fall back and continue. Security settings **fail closed**.

Keep new keys consistent with the existing `prest.toml` names and `PREST_*` environment variables. Do not rename or remove keys, flags or commands unless asked. CLI changes follow the Cobra patterns in `cmd/`.

## Non-sensitive settings: warn and continue

| Kind | On invalid or missing | Pattern |
|---|---|---|
| Scalar | viper default | `viper.SetDefault` + `Get*` |
| Optional directory | configured, then default, then disable the feature | `ensureCacheStorage`, `ensureQueriesPath` |
| Enum-like value | warn and use the default | `getJSONAgg` |
| Non-security slice or struct | warn and use the zero value | `unmarshalKeyOrZero` (`pluginmiddlewarelist`, `cache.endpoints`) |

## Security settings: fail closed

This covers auth, ACL, JWT, secrets and database credentials.

- Return an error or disable the feature. `ensureJWTConfig` returns an error when auth is enabled with an unusable `jwt.key` (GHSA-6rr5-r952-c2c2); it never switches auth off. The empty-key guards in `middlewares/` refuse tokens at request time.
- Never default or zero a value into a weaker security posture.
- Do not use `unmarshalKeyOrZero` for access or ACL keys. `access.tables`, `access.users` and `queries.users` already use it; do not copy that.

The middleware empty-key guards (refuse tokens when verification material is missing, GHSA-fj7v-859r-2fm4) and SQL/auth validation stay in place as a second layer at request time.

## Current `Load` behavior

| Input | Result |
|---|---|
| TOML missing, unreadable or malformed | Warn; use viper defaults and `PREST_*` overrides |
| `PREST_CONFIG_JSON` / `PREST_CONFIG_JSON_B64` that is not a JSON object, is over 1 MiB, or puts a value where a table belongs (or the reverse) | `Load` fails |
| Infra keys in that JSON (`http`, `https`, `engine`, `pg`, `mysql`, `sqlite`, `databases`, `queries.location`) | Warn and ignore |
| sqlite `pg.host`, `pg.port`, `pg.user`, `pg.pass` or `pg.ssl.*` set explicitly at the root | Warn once with the key names, never the values: they do not apply to the SQLite file, and Postgres entries in `[[databases]]` inherit them |
| sqlite `sqlite://` URL with a host, port, user info, fragment, opaque form, other or repeated option, empty path or NUL byte | `Load` fails (`ErrSQLiteConfig`) |
| sqlite root with no `sqlite.path` or `sqlite://` URL, and no `[[databases]]` | `Load` fails (`ErrSQLiteConfig`) |
| sqlite `[[databases]]` entry with no path, or with a URL of another scheme (including `DATABASE_URL`) | `Load` fails (`ErrSQLiteConfig`) |
| `sqlite://` URL on an entry whose `engine` is not sqlite | `Load` fails (`ErrSQLiteConfig`) |
| sqlite `[[databases]]` entry with `host`, `port`, `user`, `pass` or `ssl.*` | `Load` fails (`ErrSQLiteConfig`) |
| `pg.allowed_databases` with a sqlite root | `Load` fails (`ErrSQLiteConfig`) |
| Invalid `access.tables`, `access.users`, `pluginmiddlewarelist`, `cache.endpoints` | Warn and use empty slices |
| Cache path, or queries path with `queries.storage = "filesystem"`, unavailable | Warn, try the default path, disable the feature if both fail |
| Queries path unavailable with `queries.storage = "database"` and import on startup | `Load` warns and keeps the path, with no fallback. The import in `app.New` then fails startup if the path is unreadable or not a directory; a missing path imports nothing |
| Auth enabled with `jwt.key` empty, unset or shorter than the `jwt.algo` HMAC minimum | `Load` returns `ErrAuthEnabledNoJWTKey` / `ErrJWTKeyTooShort`; prestd exits |
| `jwt.default` enabled without verification material | Warn and disable (`jwt.default` is `false` by default) |
| `auth.token_ttl` unparsable or under 1s | `Load` returns `ErrInvalidAuthTokenTTL`; falling back to 6h could issue tokens that outlive what was configured |
| `http.max_body_bytes` unparsable, not a positive integer or out of range (env `PREST_HTTP_MAX_BODY_BYTES`, default 10 MiB) | `Load` returns `ErrInvalidHTTPLimit`; a silent default could lift the cap the operator set |
| `http.max_inflight_body_bytes` invalid, or below `http.max_body_bytes` (env `PREST_HTTP_MAX_INFLIGHT_BODY_BYTES`, default 512 MiB) | `Load` returns `ErrInvalidHTTPLimit`. The budget counts buffered request bodies and the memory the server builds from them, charged before it is allocated: the body buffer as read, the decoded values, re-encoded values and write answers, plus one per-request high-water charge shared by the JSON decoder buffers and the database driver's send buffers (they are never live at the same time), plus a stack charge for JSON nesting: a body nested deeper than 16 levels charges 3 × 1208 bytes per level + 64 KiB before each deeper level is read (about 34.6 MiB at the 10000-level limit), held until the request finishes, and its HTTP/1 connection is closed after the answer. A budget below that charge answers 413 to such a body. One maximum-size request charges up to about 252 MiB (a 10 MiB MySQL batch with its read-back answer), so the default admits at least two at once. Live request-body memory stays within about 2 × this budget and the process heap within about 4 × (Go GC headroom). Size it for peak concurrent uploads: a full budget answers 503 after 1 s. With the guard on, each guarded request with a body also holds the guard's engine charge (19 MiB for an 8 KiB prefix, about 21 MiB at most at the default `guard.max_body_bytes`) of this budget until the request finishes, so about 26 guarded requests with a body fit the default budget at once (24 when the bodies are longer than `guard.max_body_bytes`); see `guard.max_body_bytes`. A request with a body that asks for a non-JSON `_renderer` also reserves 8 MiB of this budget from the moment its body has arrived until its response is rendered (a budget below 8 MiB refuses such requests with 413). A response larger than 1 KiB to a request with a body is sent as JSON, with `Prest-Renderer-Fallback: json` when another renderer was asked for. Clients must read the response to a request with a body at no less than `http.max_body_bytes` ÷ `http.read_timeout` per second (about 175 KB/s at the defaults) once the first `read_timeout` of write time is used up, or the connection is closed |
| `guard.max_body_bytes` not a positive integer (default 8 KiB) | The guard refuses its config and fails closed (`guard config invalid`). Each guarded request with a body holds an engine charge of `http.max_inflight_body_bytes` until the request finishes, not only during inspection: 6 MiB + 6 KiB × min(n, 2 KiB) + 128 × n bytes, where n is the number of bytes the WAF parses. That covers, with at least 25% headroom, the rule engine's peak live heap measured on every body processor (JSON, urlencoded, multipart, XML and the escaped raw prefix) for prefixes up to 256 KiB, with and without the race detector; the cost stops growing past about 2 KiB because Coraza stops at 1000 arguments. A body within the cap is parsed as is; a longer body is parsed as its escaped prefix, up to 3 × `guard.max_body_bytes` + 5 bytes. At the default the charge is 19 MiB for an 8 KiB body and 22,020,736 bytes (about 21 MiB) for a longer one. A budget below a request's charge plus its body answers 413 to that request before the WAF runs, in passive mode too, and the handler never runs: below the charge of 3 × `guard.max_body_bytes` + 5 bytes every guarded body longer than the cap is refused, and below 6 MiB every guarded body. Any other failure to read the body for inspection (over `http.max_body_bytes`, a read timeout, a broken connection) also refuses the request in both modes |
| `http.read_timeout` invalid or out of range (env `PREST_HTTP_READ_TIMEOUT`, seconds, default 60) | `Load` returns `ErrInvalidHTTPLimit`. It also bounds each in-progress response write of a body-carrying request |
| `http.max_batch_records` invalid or above 2147483647 (env `PREST_HTTP_MAX_BATCH_RECORDS`, default 10000) | `Load` returns `ErrInvalidHTTPLimit` |
| `http.allowed_hosts` entry with a port | Warn and match the host without it; dropping it could empty the list, which turns the Host check off |
| `http.request_id_header` not a valid header name | Warn and leave request IDs off |
| `pg.request_settings` not a boolean | Warn and leave request settings off |
| `cache.maxentries` / `cache.maxbytes` `<= 0` or invalid | Warn and use the default (10000 / 67108864); never unlimited |
| `cache.time` or `cache.endpoints[].time` `<= 0` | Warn and keep it; nothing is stored for that scope (not raised to the default, which would start caching) |
| `http.max_rows` missing or empty | 10000. There is no unlimited value. A larger `_page_size` is lowered to it, and a read it cuts answers with `Prest-Rows-Truncated: true`. Table reads and catalog listings with another page also answer with `Link: <?…>; rel="next"`: a `_cursor` on a table with a primary key, a `_page` otherwise. A write script with a larger `limitOffset` size, a `_returning` write over it and a budget that earlier statements partly spent still answer 400: those cuts could not be continued with a next page |
| `http.max_rows` 0, negative or unparsable | Warn and use 10000; a bad value must not switch the row cap off |
| `http.max_rows` above 2147483647 | Warn and use 10000, so `granted+1` can never overflow |
| `query_guard.max_cost`, `max_rows` or `max_joins` negative | Warn and disable that limit; a negative ceiling would refuse every read |
| `query_guard.max_cost`, `max_rows` or `max_joins` not a finite number | Warn and keep the inherited limit (none for the default policy); a typo in an override must not lift the cap |
| `query_guard.enabled` with no rule set | Warn and start; nothing is plan-checked |
| `query_guard.enabled` with a rule for a served database whose adapter cannot produce execution plans | `app.New` fails startup (`queryguard.ErrPlannerUnsupported`); an alias whose override turns every rule off is exempt |
| `query_guard.enabled` with a rule and two served aliases that differ only by case | `app.New` fails startup; policies match aliases case-insensitively, so the two would share one override |

Update this table when the behavior changes.
