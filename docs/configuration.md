# Configuration

Trellis is configured entirely through environment variables, read once at startup. Values are
validated before the server opens a listener, and an invalid value stops startup with an error that
names the variable. The server does not load `.env` files itself: export variables in the shell or
pass `--env-file` to Docker. See [deployment.md](deployment.md) for container usage.

[.env.example](../.env.example) is a copyable template listing every variable. A typical local
setup:

```bash
cp .env.example .env
set -a && . ./.env && set +a
./bin/trellis
```

Durations use Go syntax (`10s`, `5m`, `24h`), booleans accept `true` or `false`, and lists are
comma-separated. Surrounding whitespace and empty list entries are ignored.

## Generating a provider priority

Use the evaluation harness to rank search providers from real cases, write the result, and feed it
back as configuration. See [evaluation.md](evaluation.md) for the full harness reference.

```bash
./bin/trellis-eval -cases cases.jsonl -priority-out priority.txt
export TRELLIS_PROVIDER_PRIORITY="$(cat priority.txt)"
```

The output file contains a single comma-separated order such as `epochal,exa,tavily`.

## Settings

### Server, logging, and process

| Variable | Default | Purpose |
| --- | --- | --- |
| `TRELLIS_ADDR` | `:8080` | HTTP listen address |
| `TRELLIS_DB_PATH` | `trellis.db` | SQLite database path |
| `TRELLIS_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error` |
| `TRELLIS_LOG_FORMAT` | `text` | `text` or `json` log output |
| `TRELLIS_SHUTDOWN_TIMEOUT` | `5s` | Graceful shutdown deadline |
| `TRELLIS_HEALTHCHECK_URL` | `http://127.0.0.1:8080/healthz` | Default URL for `trellis healthcheck` |

`TRELLIS_HEALTHCHECK_URL` is only read by the `trellis healthcheck` subcommand; `-url` overrides
it. The server itself does not use it.

### Authentication and quotas

| Variable | Default | Purpose |
| --- | --- | --- |
| `TRELLIS_ADMIN_TOKEN` | unset | Admin token value; mutually exclusive with the file form |
| `TRELLIS_ADMIN_TOKEN_FILE` | unset | Path to a file containing the admin token |
| `TRELLIS_REQUIRE_AUTH` | `false` | Require a valid token on `/v1/*` and `/mcp` |
| `TRELLIS_TOKEN_RPM` | `60` | Default per-token requests per minute; `0` disables the default RPM limit |
| `TRELLIS_TOKEN_DAILY_LIMIT` | `0` | Default per-token daily limit; `0` means unlimited |

See [Authentication and tokens](#authentication-and-tokens) for exact behavior.

### Provider selection and limits

| Variable | Default | Purpose |
| --- | --- | --- |
| `TRELLIS_PROVIDER_PRIORITY` | `epochal,exa,firecrawl,parallel,tavily,you,arxiv` | Search order and fallback list |
| `TRELLIS_EXTRACT_PRIORITY` | `firecrawl,parallel,you,exa,epochal,tavily,jina` | Extraction allowlist and order |
| `TRELLIS_SEARCH_TIMEOUT` | `10s` | Per-provider search attempt timeout; greater than zero |
| `TRELLIS_EXTRACT_TIMEOUT` | `25s` | Per-provider extraction attempt timeout; greater than zero |
| `TRELLIS_RATE_LIMIT_RETRY_BUDGET` | `0s` | Extra wait budget added to provider attempt deadlines |
| `TRELLIS_EXTRACT_MAX_TOTAL_CHARS` | `100000` | Total extracted characters per request; minimum 1000 |
| `TRELLIS_KEY_REENABLE_AFTER` | `24h` | Disable window after three auth strikes |
| `TRELLIS_JINA_KEYLESS` | `false` | Enable keyless Jina Reader extraction |
| `TRELLIS_ARXIV_ENABLED` | `false` | Enable keyless arXiv search |
| `TRELLIS_ALLOW_PRIVATE_IPS` | `false` | Allow private/localhost targets in extract/map preflight and native fetches |
| `TRELLIS_NATIVE_ALLOWED_DOMAINS` | unset | Native extractor domain allowlist (suffix match) |

`TRELLIS_RATE_LIMIT_RETRY_BUDGET` extends each provider attempt deadline with a dedicated wait
budget. It lets an in-flight rate-limit wait that respects `Retry-After` complete when the wait is
longer than the base attempt timeout. Leave it at `0s` to keep attempt deadlines strictly bounded
by the timeout settings.

`TRELLIS_NATIVE_ALLOWED_DOMAINS` is a comma-separated allowlist for the built-in extractor. Plain
entries match the host and its subdomains; a leading `*.` matches subdomains only. When unset, all
public hosts are allowed; private addresses stay blocked unless `TRELLIS_ALLOW_PRIVATE_IPS=true`.

By default, REST and MCP extract and map reject literal private, loopback, link-local,
unspecified, and multicast IPs and `localhost`/`*.localhost` targets before any provider call.
Setting `TRELLIS_ALLOW_PRIVATE_IPS=true` allows those targets in extract/map and in the native
extractor. Native extraction still resolves DNS, dials the validated IP directly so rebinding
cannot redirect it, and enforces `TRELLIS_NATIVE_ALLOWED_DOMAINS` on the initial URL and every
redirect. Enable this only for trusted development or internal deployments.

### Caching and request limits

| Variable | Default | Purpose |
| --- | --- | --- |
| `TRELLIS_SEARCH_CACHE_TTL` | `60s` | Search response cache TTL; `0s` disables caching |
| `TRELLIS_EXTRACT_CACHE_TTL` | `5m` | Extraction response cache TTL; `0s` disables caching |
| `TRELLIS_CACHE_CAPACITY` | `4096` | Entries per in-memory cache; minimum 1 |
| `TRELLIS_MAX_BODY_BYTES` | `1048576` | Maximum HTTP request body size; greater than zero |

Caches are process-local. Restarting the server clears them.

### Research, state, and retention

| Variable | Default | Purpose |
| --- | --- | --- |
| `TRELLIS_RESEARCH_PAGE_SIZE` | `5` | Default research page size, 1-10 |
| `TRELLIS_CURSOR_SECRET` | random per process | Secret used to authenticate short research cursor tokens |
| `TRELLIS_STATE_FLUSH_INTERVAL` | `10s` | Interval for persisting provider health and breaker state |
| `TRELLIS_REQUEST_LOG_RETENTION` | `720h` | Age limit for request log rows |
| `TRELLIS_REQUEST_LOG_MAX_ROWS` | `100000` | Maximum request log rows; minimum 1 |

`TRELLIS_CURSOR_SECRET` authenticates short opaque cursor tokens. Cursor state and research
page snapshots remain process-local with a 120-second lifetime, so a cursor cannot be continued
on another process or after restart/expiry even with a stable secret. When unset, a random secret
is generated at startup.

### Provider credentials and routing knobs

| Variable | Default | Purpose |
| --- | --- | --- |
| `TRELLIS_<NAME>_API_KEY` | unset | Primary API key for a keyed provider |
| `TRELLIS_<NAME>_API_KEYS` | unset | Extra comma-separated keys merged into the pool |
| `TRELLIS_<NAME>_BASE_URL` | provider default | API base URL override |
| `TRELLIS_<NAME>_WEIGHT` | `1` | Routing weight; finite and greater than zero |
| `TRELLIS_<NAME>_COST` | `0` | Informational cost per request; never affects routing |

`<NAME>` is the provider's env prefix from the [provider table](#providers). Weights and costs
apply to every provider with an env prefix; API keys apply to keyed providers. `_API_KEYS` entries
are appended after the singular key and duplicates are removed.

### Evaluation judge

| Variable | Default | Purpose |
| --- | --- | --- |
| `TRELLIS_NEWAPI_API_KEY` | unset | Preferred judge API key |
| `NEWAPI_API_KEY` | unset | Fallback judge API key |
| `TRELLIS_NEWAPI_BASE_URL` | `https://ai.porsed.com/v1` | Judge API base URL |

These variables are read only by `trellis-eval` when a judge model is requested. They are not
provider configuration and have no effect on the server. See [Evaluation judge](#evaluation-judge).

## Providers

The provider registry is the single source for provider names, capabilities, env prefixes, and
default ordering. `/v1/providers` reports runtime status for every registered provider; see
[api.md](api.md).

| Provider | Capabilities | Access | Env prefix | Default base URL |
| --- | --- | --- | --- | --- |
| `epochal` | search, extract | API key | `EPOCHAL` | `https://api.epochal.com` |
| `exa` | search, extract | API key | `EXA` | `https://api.exa.ai` |
| `firecrawl` | search, extract, map | API key | `FIRECRAWL` | `https://api.firecrawl.dev` |
| `parallel` | search, extract | API key | `PARALLEL` | `https://api.parallel.ai` |
| `tavily` | search, extract, map | API key | `TAVILY` | `https://api.tavily.com` |
| `you` | search, extract | API key | `YOU` | `https://ydc-index.io` |
| `arxiv` | search | keyless, opt-in | `ARXIV` | `https://export.arxiv.org` |
| `jina` | extract | API key or opt-in keyless | `JINA` | `https://r.jina.ai` |
| `native` | extract | built-in keyless | none | - |

arXiv search is disabled unless `TRELLIS_ARXIV_ENABLED=true`. Jina extraction is enabled with
`TRELLIS_JINA_API_KEY` (or keys added to its pool) or, without keys, with
`TRELLIS_JINA_KEYLESS=true`. Native extraction is always available and needs no configuration.

### Environment pattern

Each keyed provider reads:

- `TRELLIS_<NAME>_API_KEY` for one key.
- `TRELLIS_<NAME>_API_KEYS` for additional comma-separated keys, merged after the singular key and
  deduplicated.

Every provider with an env prefix reads `TRELLIS_<NAME>_BASE_URL`, `TRELLIS_<NAME>_WEIGHT`
(default `1`, must be greater than zero), and `TRELLIS_<NAME>_COST` (default `0`, non-negative,
informational only). Route explanations and telemetry include configured costs, and evaluation
reports use them for cost metrics; costs never influence routing.

Keys added through the console or admin API are stored in SQLite and reconciled into the live pool
immediately. Environment keys are also imported into SQLite at startup; while they remain in the
environment they are reported with source `env`.

### Default ordering and allowlists

- **Search:** `epochal,exa,firecrawl,parallel,tavily,you,arxiv`. Requests try configured providers
  in this order, skipping unconfigured or unhealthy ones, unless the request names providers or a
  strategy selects a subset.
- **Extraction:** `firecrawl,parallel,you,exa,epochal,tavily,jina`, with `native` always appended
  last as a last-resort fallback.
- **arXiv** is excluded from automatic search selection (fallback, blends, and `max`) unless it is
  named explicitly in the request or is the only configured search provider.
- **Map** discovery uses every configured map-capable provider (`firecrawl`, `tavily`) and is not
  restricted by `TRELLIS_EXTRACT_PRIORITY`.

`TRELLIS_PROVIDER_PRIORITY` must contain at least one supported search provider. Unknown names and
providers that do not support search fail startup. Legacy provider names are skipped with a startup
warning. `TRELLIS_EXTRACT_PRIORITY` must contain at least one supported extractor; a configured
extractor omitted from the allowlist logs a startup warning and is not used. Environment variables
for unsupported provider names are ignored. To regenerate search order from benchmarks, use
`trellis-eval -priority-out` as shown above.

## Key pools and resilience

Each bundled provider treats each API key as a separate account. A provider's pool rotates keys
round-robin and reuses the next ready key when the current one is unavailable. Live changes from
the console or admin API reconcile pool membership without discarding the state of keys that stay.

### Cooldowns and key rotation

- **Rate limits and credit exhaustion** cool only the selected key and rotate to the next ready
  key. A cooldown is derived from `Retry-After`, a provider reset header, a response retry hint, an
  adapter default, or finally a generic 60-second fallback, capped at 10 minutes.
- **Credit statuses** are key-scoped: `402` for Firecrawl, Exa, Epochal, Parallel, and You.com, and
  `432`/`433` for Tavily. You.com's `429` spend-cap response is also a key-scoped terminal cooldown.
- **Credential and auth failures** are the only outcomes that strike a key: `401`, a non-terminal
  `403`, and provider-specific auth failures such as Exa's `403 TEAM_BLOCKED`. The first strike
  cools the key for 2 seconds, the second for 4 seconds, and the third disables it for
  `TRELLIS_KEY_REENABLE_AFTER` while resetting its strike count. A successful request clears both
  strikes and cooldown. Epochal's terminal `403` does not strike keys and records a 5-minute
  provider-wide cooldown.
- **Transient failures** do not strike or cool keys: `5xx` responses (including `503`), `504`,
  `408`, and transport or response-read errors rotate to another key with exponential backoff.
- Search tries up to 3 keys per provider call. Extraction tries up to 2 keys and enables
  `StopOnTimeout`, so a `408` or `504` stops key retries and lets the extractor fail over to the
  next provider.

### Circuit breaker and health scoring

Each provider has a process-local circuit breaker. It opens after 5 consecutive provider faults,
defined as transport failures and `5xx` responses other than `503`. While open, requests are
rejected with `circuit_open`. After 10 seconds the breaker half-opens and admits one probe: success
closes it, failure reopens it. `429`, `402`, `403`, and other client errors are neutral; `503`
still rotates keys and retries without opening the breaker.

Health scoring combines 0.5 success rate, 0.3 latency score, and 0.2 availability over a rolling
window of 100 outcomes. Providers with fewer than 5 samples score 1.0. The latency score is 1.0 at
500 ms or less and 0.0 at 5000 ms or more, linearly interpolated between. Routing avoids providers
scoring below 0.3, and blend weights clamp health multipliers to `[0.3, 1.0]`.

### Pacing, concurrency, and persistence

Each provider has a token-bucket pacing policy and a concurrency limit. Both scale with the
provider's active key count, up to 8 times the base policy, with total in-flight provider calls
capped at 64 per provider. Keyless Jina extraction shares a 20 RPM window.

Provider health and breaker snapshots are written to SQLite every `TRELLIS_STATE_FLUSH_INTERVAL`
and on graceful shutdown, then restored at startup. Health snapshots include rolling counters,
latency totals, and last-error, rate-limit, and quota fields. A breaker persisted in half-open state
restores as open so a fresh probe is required. Key strike counts and cooldowns are stored on each key
row when they change.

## Storage

Trellis keeps durable state in a single SQLite database at `TRELLIS_DB_PATH`, created with mode
`0600` where the filesystem supports it. The store uses one connection, WAL mode,
`busy_timeout=5000`, `synchronous=NORMAL`, and forward-only migrations. The current schema is
version 6. A database with a newer schema version is rejected at startup.

| Table | Contents |
| --- | --- |
| `api_keys` | Provider, key, label, active flag, failure count, cooldown, timestamps |
| `api_tokens` | Token, name, active flag, role, limits, timestamps, `last_used_at`, `source` |
| `provider_state` | Per-provider health JSON, breaker JSON, and update time |
| `request_log` | Request metadata, provider, status, latency, bytes, cost, errors |

`api_tokens.source` is either `env` or `managed`. The admin API and console display it; offline
`trellisctl tokens list` output does not include it.

Environment provider keys are imported into `api_keys` at startup with insert-only semantics:
existing rows keep their active state, failure count, and cooldown. Request logs are pruned at
startup and then hourly, deleting rows older than `TRELLIS_REQUEST_LOG_RETENTION` and trimming the
oldest rows beyond `TRELLIS_REQUEST_LOG_MAX_ROWS`.

Process-local state, cleared on restart unless noted:

- Search and extraction response caches.
- Research cursor state and page snapshots (120-second TTL).
- Key round-robin rotation position.
- Token lookup cache and per-token rate and daily windows.
- Provider health windows and circuit breakers (persisted snapshots restored at startup).

### Offline administration with trellisctl

The server image contains only the `trellis` binary. The separate `trellisctl` CLI is an offline
admin tool that opens the SQLite database directly and writes to it. Stop the server before running
mutating `trellisctl` commands; SQLite is single-writer and concurrent writes from the server can
fail or conflict.

Make live changes through the console or admin API. Changes made outside the server process are
observed as follows:

- A token added offline works on first presentation, with no restart.
- Enabling, disabling, or removing an existing token takes effect after a server restart or within
  the token cache lifetime (up to 60 seconds).

## Authentication and tokens

`TRELLIS_REQUIRE_AUTH` defaults to `false`. When `true`, `/v1/*` and `/mcp` require a valid token
sent as `Authorization: Bearer <token>`, `X-API-Key: <token>`, or `X-MCP-Token: <token>`. The
exceptions are `/healthz`, `/live`, and `/v1/me`. Static console paths (`/`, `/assets/*`,
`/favicon.svg`, `/site.webmanifest`, `/robots.txt`) always bypass auth. Responses from API and MCP
routes include `X-Request-ID`.

Admin routes (`/v1/keys*`, `/v1/tokens*`, `/v1/stats`, `/v1/errors`) always require an active
admin token, even when `TRELLIS_REQUIRE_AUTH=false`. A missing or invalid token returns `401
unauthorized`; a valid non-admin token returns `403 admin_required`. See [api.md](api.md) for
endpoints and [errors.md](errors.md) for error codes and the `#rate_limited` anchor.

### Admin token

The admin token must be exactly `tok-` followed by the unpadded base64url encoding of 32 random
bytes (47 characters total). Generate one with:

```bash
python3 -c 'import base64,os; print("tok-"+base64.urlsafe_b64encode(os.urandom(32)).decode().rstrip("="))'
```

Set exactly one of `TRELLIS_ADMIN_TOKEN` or `TRELLIS_ADMIN_TOKEN_FILE`. Setting both fails
startup. The file variant trims surrounding whitespace after reading.

The environment token is declarative and reconciled on every boot:

- The configured token is ensured as an active admin token with source `env`.
- Changing the token disables the previous env-sourced admin token.
- Unsetting the token disables env-sourced admin tokens only when another active non-env admin
  remains; the last active admin is never removed.

Use the env-managed admin token only for console and admin API actions. Mint `standard` managed
tokens (in the console or with `POST /v1/tokens`) for agents and API consumers instead of sharing
the admin token. Per-token limits are optional: `0` falls back to `TRELLIS_TOKEN_RPM` or
`TRELLIS_TOKEN_DAILY_LIMIT`, and a server default of `0` means unlimited. Managed tokens can be
revoked and rotated independently without restarting the server.

### Roles, quotas, and protections

Tokens have role `standard` or `admin`. Limits are per token: `rpm_limit` and `daily_limit`. A
limit of `0` falls back to `TRELLIS_TOKEN_RPM` or `TRELLIS_TOKEN_DAILY_LIMIT`; a server default of
`0` disables that limit (unlimited). RPM windows reset each UTC minute and daily windows reset at
UTC midnight. Exceeding them returns `429` with `rate_limited` or `quota_exceeded`.

- **Source:** the admin API and console report tokens and keys as `env` or `managed`. Env-sourced
  admin tokens cannot be disabled or deleted through the admin API (`409 env_managed_token`);
  change or remove the environment variable and restart. Env-sourced provider keys cannot be
  deleted (`409 env_managed_key`); they can be disabled and remain disabled across restarts until
  re-enabled.
- **Last admin:** disabling or deleting the last active admin token returns `409 last_admin_token`.
- **Current token:** disabling or deleting the token used for the current request returns `409
  cannot_modify_current_token`.
- **Secrets:** token and key listings are masked. A newly created token's plaintext value is
  returned only once, at creation time.

The server caches token lookups for 60 seconds on a hit and 5 seconds on a miss. Admin API and
console mutations invalidate the cache immediately, so changes apply live. `last_used_at` is
updated at most once per minute on a best-effort basis.

## Evaluation judge

The evaluation harness can optionally use an OpenAI-compatible judge to score answer quality. It is
disabled unless a judge model is supplied with `trellis-eval -judge-model`. The judge reads
`TRELLIS_NEWAPI_API_KEY`, falling back to `NEWAPI_API_KEY`, and resolves its base URL from
`-judge-base-url`, then `TRELLIS_NEWAPI_BASE_URL`, then `https://ai.porsed.com/v1`.

These variables are judge-only settings for the offline harness. They are not provider
configuration, are not read by the `trellis` server, and do not enable a provider. See
[evaluation.md](evaluation.md) for judge options and scoring.
