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
| Infra keys in that JSON (`http`, `https`, `engine`, `pg`, `mysql`, `databases`, `queries.location`) | Warn and ignore |
| Invalid `access.tables`, `access.users`, `pluginmiddlewarelist`, `cache.endpoints` | Warn and use empty slices |
| Cache path, or queries path with `queries.storage = "filesystem"`, unavailable | Warn, try the default path, disable the feature if both fail |
| Queries path unavailable with `queries.storage = "database"` and import on startup | `Load` warns and keeps the path, with no fallback. The import in `app.New` then fails startup if the path is unreadable or not a directory; a missing path imports nothing |
| Auth enabled with `jwt.key` empty, unset or shorter than the `jwt.algo` HMAC minimum | `Load` returns `ErrAuthEnabledNoJWTKey` / `ErrJWTKeyTooShort`; prestd exits |
| `jwt.default` enabled without verification material | Warn and disable (`jwt.default` is `false` by default) |
| `auth.token_ttl` unparsable or under 1s | `Load` returns `ErrInvalidAuthTokenTTL`; falling back to 6h could issue tokens that outlive what was configured |
| `http.allowed_hosts` entry with a port | Warn and match the host without it; dropping it could empty the list, which turns the Host check off |
| `http.request_id_header` not a valid header name | Warn and leave request IDs off |
| `pg.request_settings` not a boolean | Warn and leave request settings off |
| `cache.maxentries` / `cache.maxbytes` `<= 0` or invalid | Warn and use the default (10000 / 67108864); never unlimited |
| `cache.time` or `cache.endpoints[].time` `<= 0` | Warn and keep it; nothing is stored for that scope (not raised to the default, which would start caching) |
| `http.max_rows` missing or empty | 10000. There is no unlimited value |
| `http.max_rows` 0, negative or unparsable | Warn and use 10000; a bad value must not switch the row cap off |
| `http.max_rows` above 2147483647 | Warn and use 10000, so `granted+1` can never overflow |

Update this table when the behavior changes.
