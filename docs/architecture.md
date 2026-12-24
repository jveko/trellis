# Architecture

Trellis is one Go service that aggregates web search, URL extraction, site
mapping, and research across providers. It exposes one engine through a JSON
HTTP API, an MCP server, and an embedded web console, and keeps local state in
SQLite. The binary is self-contained: the console is compiled in, the SQLite
driver is pure Go, and no Node.js or database server is needed at run time.
`cmd/trellisctl` and `cmd/trellis-eval` are optional offline tools.

## Overview

`internal/app` is the composition root. `app.New` opens the store, reconciles
the environment admin token, restores provider health and breaker state,
imports environment keys, builds key pools and adapters, and wires the
aggregators, token guard, admin manager, telemetry writer, MCP server, and HTTP
handler. A background loop then saves provider state and prunes request logs.

```mermaid
flowchart LR
  Client[HTTP client or agent] -->|"REST /v1/*, MCP /mcp"| API[httpapi.Server]
  Stdio[stdio client] -->|"mcp-stdio"| MCP[mcp.Server]
  Browser[Browser console] -->|"public shell"| UI[internal/webui]
  Browser -->|"/v1/*, /mcp"| API
  API --> UI
  API --> AUTH[tokenauth.Guard]
  API --> ADMIN[admin.Manager]
  API --> TEL[telemetry.Logger]
  API -->|"/mcp"| MCP
  API --> CORE[search, extract, map, and research aggregators]
  MCP --> CORE
  CORE --> P[provider adapters with key pools and breakers]
  CORE --> CUR[cursor signer and page cache]
  CORE --> C[sharded TTL cache and singleflight]
  AUTH --> DB[(SQLite)]
  ADMIN --> DB
  TEL -->|batched| DB
  P -.-> DB
```

See [api.md](api.md) for HTTP routes, [mcp.md](mcp.md) for tools,
[configuration.md](configuration.md) for environment variables,
[errors.md](errors.md) for the error contract, and [deployment.md](deployment.md)
for container deployment, backups, and upgrades.

## Request flows

### Console shell and HTTP routing

`httpapi.Server.ServeHTTP` checks the embedded console paths first (`/`,
`/assets/*`, `/favicon.svg`, `/site.webmanifest`, `/robots.txt`). They bypass
auth, request-ID assignment, and telemetry so the shell can load and prompt for
a token. `internal/webui` serves the committed Vite build from
`internal/webui/dist` with explicit content types, a self-only content security
policy, and one-year immutable caching for hashed assets.

Every other request gets an `X-Request-ID`: a valid inbound value
(`[A-Za-z0-9._-]{1,128}`) is echoed, otherwise generated. It appears in API
and MCP error envelopes; static console responses do not carry it. Unknown
non-UI paths are rejected right after request-ID assignment with the standard
JSON `404 not_found` envelope before auth and telemetry, so they emit no auth
challenge, structured log line, or request-log row. Known protected routes
still require auth. Admin paths
(`/v1/keys*`, `/v1/tokens*`, `/v1/stats`, `/v1/errors`) always call
`Guard.AuthorizeAdmin`, even with `TRELLIS_REQUIRE_AUTH=false`: invalid tokens
return `401 unauthorized` with `WWW-Authenticate: Bearer`, and a standard token
returns `403 admin_required`. POST, PATCH, and DELETE use cross-origin
protection, responses are `Cache-Control: no-store`, and unwired admin
dependencies return `404 not_found`.

`/healthz` and `/live` are public. `/v1/me` identifies an optional token
without quotas (`authenticated: false` when anonymous; `401` for an invalid
supplied token). Other API and MCP routes call `Guard.Authorize`. Bodies are
read into pooled buffers under `TRELLIS_MAX_BODY_BYTES` and decoded with
`encoding/json/v2`; hot-path responses are hand-encoded into pooled buffers.
Panics are recovered, logged, and returned as `500 internal_error`. Telemetry
wraps every non-static request; successful `/mcp` responses are suppressed
because MCP middleware records `tools/call`, while MCP errors and auth
rejections are logged.

### Search engine

`search.Aggregator.Search` validates before any provider call: trimmed query
(empty returns `ErrEmptyQuery`); `mode`, `intent`, `strategy`, and `provider`
default to `auto`; `maximum` normalizes to `max`; `max_results` defaults to 5
and clamps to 1-20; `include_answer` defaults to true unless
`response_format=concise`, which forces it off. Unknown providers return
`*UnknownProviderError`, no configured provider returns `ErrNoProviders`, and
`mode=social` is rejected.

Providers use `TRELLIS_PROVIDER_PRIORITY` or registry priority (`epochal`,
`exa`, `firecrawl`, `parallel`, `tavily`, `you`, `arxiv`); unknown entries fail
validation and stale names are skipped with a warning.

#### Routing and strategies

Intent comes from mode overrides and query patterns; explicit strategies win.
Otherwise `research` mode resolves to `deep`, comparison or exploratory intent
to `verify`, docs/github/pdf modes or resource and tutorial intent to
`balanced`, and everything else to `fast`.

The planner resolves non-`max` routes: explicit singular `provider` wins;
content requests prefer healthy Firecrawl then the first healthy
content-capable provider; otherwise the first healthy provider in priority
order; if none is healthy, the highest health score. arXiv is excluded from
automatic routing when another search provider is configured, unless it is the
sole configured provider or explicitly requested. Per-leg queries derive
Tavily topic (`news`, `finance`, `general`), Firecrawl categories (`developer`,
`pdf`), and Firecrawl sources (`news` or `web`).

| Strategy | Execution |
| --- | --- |
| `fast` | Routed provider, then remaining providers sequentially as a fallback chain, under a 60s budget and `TRELLIS_SEARCH_TIMEOUT` per attempt. |
| `balanced` | Up to two healthy providers in parallel with a 3.5s soft per-leg deadline, fused and deduplicated. |
| `verify` | Up to three healthy providers with answers suppressed; attaches corroboration counts and provider lists. |
| `deep` | A `balanced` blend, then best-effort extraction of the top three result URLs. |
| `max` | All configured search providers (except auto-excluded arXiv) concurrently with full per-provider timeouts, then extraction of the top five result URLs. |
| Explicit `providers` | Listed providers fan out with the 3.5s soft deadline and weighted fusion. |

Blend weights are 1.0 for the first provider and 0.7 for the rest, times the
configured weight and health clamp. Answers come only from answer-capable
providers and the first non-empty wins. On automatic single-provider routes
with answers enabled, if the routed provider returns none, the aggregator asks
the first healthy answer-capable provider in priority order (8s timeout) and
merges citations; explicit selections are not enriched. Zero results is a typed
`no_results` failure; partial failures stay in `provider_errors`, and all legs
failing returns `*AllFailedError` (`502 provider_error`). Provider costs
(`TRELLIS_<NAME>_COST`) never affect routing.

#### Fusion, deduplication, and caching

Fusion uses reciprocal rank fusion with `k=60`: each result contributes
`weight * quality / (60 + rank)` for 0-based rank. Quality is 0.25 when both
trimmed snippet is under 20 characters and content is under 40; otherwise 1.0.
Weight is base weight times configured weight times health clamped to
`[0.3, 1.0]`. Collisions on normalized URL sum scores, keep the richer item,
and accumulate provider attribution. Fusion runs before deduplication and
truncation. MinHash removes near-duplicates with 64 deterministic hashes of
3-word shingles (Jaccard threshold 0.7), alongside exact and normalized URL
stages; results sort by score descending then URL ascending and truncate to
`max_results`. Citations deduplicate by normalized URL.

Responses are cached unless `provider_errors` is non-empty, under the
normalized request and resolved provider selection. Concurrent identical
requests share work through `singleflight.DoChan`; a canceled caller returns
promptly while work continues for other waiters. Callers get deep clones so
cached values are never mutated. `force_fresh` skips cache reads and writes but
still coalesces.

`Aggregator.Explain` validates the same fields and resolves the route without
calling a provider or touching the cache. It returns intent, strategy, provider
label, reason, content flag, blend or fallback lists, and one entry per
configured provider in priority order with capabilities, health, circuit state,
cost, weight, and eligibility. It backs `GET`/`POST /v1/route`.

### Extraction and map

`extract.Aggregator.Extract` validates URLs first: trimmed, blanks skipped,
http(s) without credentials, at most 20 unique normalized URLs. Literal
private, loopback, link-local, unspecified, and multicast IPs and
`localhost`/`*.localhost` hosts are rejected before any provider call unless
`TRELLIS_ALLOW_PRIVATE_IPS=true`; URL validation errors carry `param: urls`
(or `url` for single extraction and map). `schema` must decode to a JSON Schema
object or boolean schema; invalid JSON and scalar/array/null values fail with
`400 invalid_request` (`param: schema`) before any provider call.

Provider selection is an allowlist chain: explicit provider, or `providers`
filter, else `TRELLIS_EXTRACT_PRIORITY` (default `firecrawl`, `parallel`,
`you`, `exa`, `epochal`, `tavily`, `jina`) with keyless `native` appended
last. Omitted configured extractors are unused and log a startup warning; the
chain runs until one provider returns acceptable content.

Registry capabilities gate `schema`, `prompt`, and JSON output to supporting
providers (Firecrawl); if none is configured the request fails with `503
no_providers` (an explicitly selected provider lacking the capability returns
`400 invalid_request`). Softer mismatches (formats, full-page content,
`force_fresh`, `extraction_depth`) downgrade with warnings.

Defaults are `max_chars` 8000 (max 200000), `formats` `["markdown"]` (or
`["json"]` when `schema`/`prompt` is set and formats are omitted),
`only_main_content` true, `force_fresh` false, and aggregate `max_total_chars`
from the request or `TRELLIS_EXTRACT_MAX_TOTAL_CHARS` (100000, max 1000000).
`concise` lowers the per-result default to 1200 when no limit is explicit;
explicit `max_chars` wins. Native returns plain text, ignoring formats and
main-content flags.

Accepted content passes a quality gate: empty scores 0; strong anti-bot,
Cloudflare, DataDome, PerimeterX, Imperva, or Akamai shells and multiple
markers score 0.05; lone weak markers do not reject long substantive content;
GitHub blob shells score 0.1; under 50 runes scores 0.2. Rejected content
(anti-bot, empty, score below 0.3) falls through without penalizing the key. If
the caller set `max_chars` below 50, content shortened by that cap is accepted
after the anti-bot and empty checks. Short pages whose title or leading content
is an obvious 404/not-found/error-page shell are rejected as per-URL `not_found`
errors by a conservative detector that keeps long substantive documentation
about HTTP 404 accepted. Chains containing a provider that does not report
target HTTP status itself (You.com) also run a bounded native HEAD status probe
(confirmed with GET for 404/410) before hosted extraction, rejecting missing
targets as `not_found`; status-aware providers skip extra probing.

Accepted results get a title fallback from the first content line, rune-boundary
truncation, and a prompt-injection scan over title, description, content, and
JSON. Labels (`instruction_override`, `system_prompt_probe`, `role_hijack`,
`exfiltration`, `tool_abuse`) merge into `warnings` in deterministic order
without echoing matches; warnings are cached with the result.

Per-URL extraction uses a sharded TTL cache and singleflight; `force_fresh`
skips cache reads and writes while coalescing, and failures are not cached.
Batches run up to 8 URLs concurrently in order. Per-URL failures go in
`errors`; the response is `502 provider_error` only when no URL succeeds. After
the batch, `max_total_chars` applies in result order across content and JSON;
JSON is never partially truncated and is dropped with a warning and `truncated`
marker when it does not fit.

Map discovery is independent of the extract allowlist. Map providers
(`firecrawl`, `tavily`) run in registry order with capability gates for
`include_subdomains` and `force_fresh`; URLs are normalized, deduplicated,
filtered to target host scope, and capped by `max_results` (default 25). Empty
or fully filtered results are soft failures so the next provider is tried. All
map providers failing returns `502 provider_error` with `attempts`.

The native extractor resolves DNS, rejects loopback, private, link-local,
multicast, unspecified, CGNAT, and reserved ranges, then dials the validated IP
directly so rebinding cannot redirect it. Proxies are off, redirects cap at 5
and are http(s)-only, URL credentials are rejected, bodies cap at 4 MiB, and
empty or unsupported content types are rejected.
`TRELLIS_ALLOW_PRIVATE_IPS=true` opts into private targets for development
across the extract/map preflight and native extraction; native still resolves
DNS and dials the validated IP directly. `TRELLIS_NATIVE_ALLOWED_DOMAINS`
restricts hosts (`example.com` allows the domain and subdomains;
`*.example.com` allows subdomains only) on the initial URL and every redirect.
Native `blocked private address` and disallowed-domain failures classify as
non-retryable `invalid_request` with configuration hints instead of `unknown`.
Extracted content and titles strip Unicode format and
control characters (except newline, tab, carriage return); Unicode and emoji
remain.

### Research

`research.Aggregator.Research` validates before I/O: cursor with
`synthesize=true` returns `ErrSynthesizeWithCursor`; a blank fresh query returns
`ErrEmptyQuery`; unsupported modes return `*ModeError`; unsupported strategies
return `*StrategyError`; and fresh `synthesize=true` without a synthesizer
returns `ErrSynthesisUnavailable`. Continuation requests accept only `cursor`
and an optional matching `query`: a mismatched query or any other non-zero
request field returns `research.InvalidContinuationError` with the offending
parameter (mapped to `400 invalid_request` with `param`/hint by HTTP and
`invalid_request` with `param` by MCP). Fresh defaults are 5 web results
(1-20), 1 scraped page (1-10), page size from the request or
`TRELLIS_RESEARCH_PAGE_SIZE` (default 5, clamped 1-10), and per-page cap
`max_page_chars` (omitted defaults to 50000). REST rejects `max_page_chars`
below 1 or above 50000 with `400 invalid_request` and `param: max_page_chars`;
the MCP schema bounds it to 1-50000 and defaults it to 8000, and direct
aggregator calls clamp out-of-range values to the 50000 cap.

Fresh research runs under a 60s budget and reports progress steps 0-3. Phase
one searches with `auto`, `fast`, and `deep` clamped to `balanced`, `verify`
passed through, `mode=auto` mapped to `web`, and `include_answer=true`. The
provider answer and citations become the research answer and citations; typed
search errors are preserved and partial failures copy to `provider_errors`.

Phase two deduplicates web URLs, prefers answer-cited URLs that pass the
request's domain filters and fills remaining slots up to `scrape_top_n` from
web results, then checks the remaining budget after a 2s reserve. Under 5s left, it skips scraping, sets
`evidence.partial=true`, and records `Scrape skipped: research time budget
nearly exhausted` per target. Otherwise it extracts pages concurrently (at most
4) through `ExtractOne` with `max_chars` set to `max_page_chars` (default
50000) and `only_main_content=true` under the remaining budget. Pages carry
provider, truncation, warnings, excerpt, and typed errors; timeouts or partial
scrapes set `evidence.partial=true`. Web and provider-answer citations
deduplicate by normalized URL.

When scraped pages exceed one page, the full response goes in a process-local
page cache (120s TTL) under a canonical request key plus a random nonce. Page
one carries a short opaque HMAC-authenticated cursor token (32 base64url
characters referencing process-local state for query, next page, page size,
cache key, and issue time; 120s maximum age). Continuations decode it without
search, extraction, or synthesis; tampered or wrong-secret cursors return
`ErrInvalidCursor` (`400 invalid_cursor`), expired cursors, evicted cursor
state, or evicted snapshots return `ErrCursorExpired` (`410 cursor_expired`),
and continuations omit the answer. The secret is `TRELLIS_CURSOR_SECRET` or
per-process random; cursor state and page snapshots are process-local.

Synthesis is not configured: fresh `synthesize=true` returns `503
synthesis_unavailable`; continuation with `synthesize=true` returns `400
invalid_request`.

### Health and resilience

Each keyed provider has a key pool, and bundled adapters treat each key as a
separate account. A 429 or 434, or key-scoped credit exhaustion (402/432/433),
cools only the selected key and rotates to the next ready key. Cooldown comes
from `Retry-After`, an alternate reset header (such as You.com's
`X-RateLimit-Reset`), a response-body retry hint, a short adapter default, or a
generic 60s fallback; header and hint delays cap at 10 minutes. Terminal quota
errors are not retried. Only auth failures (401, non-terminal 403, provider
auth failures such as Exa `403 TEAM_BLOCKED`) record a strike: the key cools
for `2^fails` seconds, and a third strike disables it for
`TRELLIS_KEY_REENABLE_AFTER` (default 24h). Success clears strikes and cooldown.
Provider-wide cooldown is opt-in and off for ordinary 429 handling; a few
terminal responses request one through the terminal-cooldown hook, such as
Epochal 403.

Provider outages rotate and back off without striking keys: 5xx (including
503), 504, 408, and transport or read failures rotate to another key with
exponential backoff and jitter. Extraction adapters stop on 408/504 and fail
over immediately. Calls try up to the adapter attempt cap (default 3 for
search, 2 for extraction, bounded by pool size). If every key is cooling on a
rate limit, the caller waits for
the earliest cooldown only when its deadline leaves time, retrying up to three
rate-limit rounds. Per-provider token buckets and concurrency semaphores pace
calls, scaling with pool size up to 8x pacing and 64 concurrent calls.

Each provider has a circuit breaker. It opens after 5 consecutive provider
faults (transport errors and 5xx except 503); 429, 402, 403, and client errors
are neutral. An open breaker denies calls for 10s, then admits one half-open
probe; success closes it, failure reopens it. Denied calls return a retryable
`503 circuit open; retry after Ns` error so other providers can serve.

`health.Tracker` keeps a rolling window of 100 outcomes and scores providers as
`0.5 * successRate + 0.3 * latencyScore + 0.2 * availability`. Latency scores
1.0 at or below 500ms and 0.0 at or above 5000ms; fewer than 5 samples scores
1.0. Routing skips providers below 0.3 and blend weights clamp to `[0.3, 1.0]`.
Snapshots also hold last-error text, code, and time, rate-limit and quota
timestamps, last status, total requests, and error and rate-limit counts;
health endpoints and `trellis_health` expose them. Health entries and breaker
snapshots persist as JSON in `provider_state`. `app.New` restores them before
building providers, which share the restored breakers; the flusher saves
snapshots every `TRELLIS_STATE_FLUSH_INTERVAL` (default 10s), `App.Close`
flushes again, and the loop prunes `request_log`. A breaker restored half-open
reopens so a fresh probe is needed.

### Storage

`internal/store` uses pure-Go `modernc.org/sqlite` at `TRELLIS_DB_PATH`
(default `trellis.db`; memory paths work ephemerally). `Open` creates parent
directories, opens one connection, sets `busy_timeout=5000`, `foreign_keys=ON`,
`synchronous=NORMAL`, and WAL mode, applies forward-only migrations, and
restricts database, WAL, and SHM files to `0600`. Newer schemas are rejected.

Schema version 6 has four tables:

| Table | Contents |
| --- | --- |
| `api_keys` | Provider keys: label, active flag, failure count, cooldown state. |
| `api_tokens` | Tokens: name, active, role (`standard`/`admin`), source (`env`/`managed`), limits, timestamps. |
| `provider_state` | Per-provider JSON health and breaker snapshots. |
| `request_log` | Append-only telemetry: status, latency, bytes, cost, provider use, error and code, rate-limit and retry fields, provider-error details. |

Environment keys import insert-only, preserving rows and rotation state. Key
state writes through only on change, so healthy calls do not write to SQLite.
`telemetry.Logger` buffers events and writes batches of up to 128 every 250ms or
on close; overflow drops with rate-limited warnings. Cost estimation parses
single and composite provider labels and sums per-call costs.

Response caches, research cursor state and page cache, key rotation position,
token lookup cache, and token rate-limit windows are process-local. Health and
breaker snapshots survive restarts.

### Authentication and admin

Tokens use a `tok-` prefix followed by 43 characters of unpadded base64url
(47 characters total). Roles are `standard` (API and MCP) and `admin` (plus
admin endpoints). Tokens are read from `Authorization: Bearer`, `X-API-Key`, or
`X-MCP-Token`. Lookups cache for 60s with a 5s negative cache. Fixed-minute RPM
and UTC-day daily counters are checked and incremented atomically; rejected
requests do not increment them. Defaults are `TRELLIS_TOKEN_RPM` (60; 0 disables
the default RPM limit) and `TRELLIS_TOKEN_DAILY_LIMIT` (0, unlimited), overridable per token.
Allowed
authentications update `last_used_at` at most once per token per minute per
process, best effort. Other authenticated requests perform no database writes.

The bootstrap admin token comes from `TRELLIS_ADMIN_TOKEN` or
`TRELLIS_ADMIN_TOKEN_FILE` (mutually exclusive; the file is trimmed). It is
declarative each boot: the value is ensured as an active admin with `source:
"env"`. Changing it disables the previous environment-managed admin, and
unsetting it disables environment-managed admins only when another active admin
remains. Environment-managed tokens cannot be disabled or deleted through the
API or console (`409 env_managed_token`); change the environment and restart.
Created tokens have `source: "managed"`; the admin API and console show
`source` as `env` or `managed`. The server refuses to disable or delete the last
active admin (`409 last_admin_token`) or modify the request's own token
(`409 cannot_modify_current_token`).

Admin mutations apply live: key changes reconcile running pools and token
changes invalidate the auth cache. Keys matching an environment key show
`source: "env"` and cannot be deleted (`409 env_managed_key`); disable them or
remove the variable. Admin calls remain subject to the calling token's limits.

The offline `trellisctl` writes SQLite directly and is not in the server image;
stop the server first because SQLite has one writer. Newly added tokens work on
first presentation without a restart because a cache miss reads the store;
enabling, disabling, or removing an existing token applies after a restart or
once the server's 60s cache entry expires. `trellisctl tokens list` shows ID,
state, name, role, limits, `last_used_at`, and a masked token; it does not show
`source`. It also refuses to disable or remove the last active admin or an
environment-managed token.

### MCP and HTTP surfaces

`internal/mcp` registers five typed tools: `search`, `extract_url`,
`trellis_map`, `research`, and `trellis_health`. Input schemas are generated
from the input structs and tightened with explicit enums (`mode`, `intent`,
`strategy`, `time_range`, provider lists) and bounds, preserving typed
unmarshalling and SDK validation. MCP narrows the schema to effective choices:
search omits `search_depth`, `response_format`, `mode=research`, and
`strategy=deep`/`max`; research strategy is `auto`/`balanced`/`verify` and adds
`max_page_chars` (MCP bounds 1-50000, default 8000); REST keeps its full
request surface, including fast/deep research clamping, `max_page_chars`
bounds rejection (`400 invalid_request`, `param: max_page_chars`), and
omitted `max_page_chars` defaulting to the 50000 scrape cap.

Provider enums, examples, capability notes, and unknown-provider hints come
from effective configured provider sets supplied by `internal/app`: search and
map in priority order, and extract filtered by `TRELLIS_EXTRACT_PRIORITY` with
`native` always last (`auto` remains where routing applies). `internal/app`
caches the MCP server by a fingerprint of those sets, and the HTTP handler
factory obtains the server through the cache, so admin key add/enable/disable/
remove refreshes tools/list metadata on the next request without a restart;
stdio obtains its server at start. Tool descriptions and server instructions
reflect deployment capabilities; when no effective extractor supports
structured extraction or no configured map provider supports a capability, the
relevant description notes it as unavailable. Tools return Markdown text and
typed structured content.

HTTP `/mcp` serves Streamable HTTP in stateless JSON-response mode with
cancellation propagation and the body-size cap; `trellis mcp-stdio` runs the
same server over stdio. See [mcp.md](mcp.md) and [api.md](api.md).

External material (search results, extracted content, map results, research
sources and pages, and search/research provider answers) is wrapped in
`<untrusted_web_content>` delimiters under a never-follow-instructions preamble,
with delimiter tags escaped inside metadata, content, answers, and errors.
Research progress notifications use the SDK session when a progress token is
supplied (stdio); stateless HTTP has no stream.
Errors return `isError: true` with one concise text line and a structured object
carrying code, hint, retryability, retry delay, and provider metadata; schema
argument validation failures use concise single-line messages preserving `param`
and `hint`; the text retry marker always matches `retryable` (`Retry after Ns.`,
`Retryable.`, or `Not retryable.`), and `internal_error` is non-retryable.
`extract_url` all-URL failures return the uniform typed error payload with
`url_errors[]`. Telemetry logs one event per `tools/call` with REST-matching
statuses and partial details.

## Package responsibilities

| Package | Responsibility |
| --- | --- |
| `cmd/trellis` | Server: serve, `mcp-stdio`, `healthcheck`, `version`, `help`, HTTP timeouts, graceful shutdown. |
| `cmd/trellisctl`, `cmd/trellis-eval` | Offline SQLite admin CLI and offline evaluation harness. |
| `internal/app` | Composition root: store, bootstrap, pools, breakers, state loop, guard, admin, telemetry, aggregators, MCP and HTTP wiring. |
| `internal/admin` | Key and token management, secret-free views, live pool reconciliation, auth cache invalidation, audit logging. |
| `internal/config` | Environment parsing, defaults, and validation for providers, priority, auth, limits, extraction, storage, telemetry, cursor, research. |
| `internal/httpapi`, `internal/webui` | Router, request IDs, auth gates, admin API, console shell and static handler, telemetry capture, parsing, error mapping, JSON encoding. |
| `internal/mcp` | MCP server, enum schemas, Markdown formatting with untrusted framing, progress, typed errors, telemetry middleware. |
| `internal/search` | Request model, planner, strategies, fusion, fuzzy dedupe, cache, route explanation. |
| `internal/extract` | URL validation, provider chain, quality gate, injection analysis, aggregate caps, cache, batch workers, map. |
| `internal/research` | Search and scrape orchestration, budgets, citations, evidence, pagination cache and cursors, progress. |
| `internal/health` | Rolling health tracker, circuit breaker, snapshot and restore. |
| `internal/provider` | Provider contracts, registry, key-pool HTTP machinery, error classification, retry and pacing, helpers. |
| `internal/provider/*` | Provider adapters, including keyless arXiv and Jina, and the built-in native extractor. |
| `internal/keypool` | Key rotation, per-key cooldowns, strikes, availability, state-change callbacks. |
| `internal/store` | SQLite schema, migrations, keys, tokens, provider state, request-log queries and pruning. |
| `internal/tokenauth` | Token extraction and lookup cache, role-aware admin authorization, quota guard, sampled last-used writes. |
| `internal/telemetry` | Asynchronous batched request-log writer and informational cost estimation. |
| `internal/cursor`, `reqid`, `cache`, `eval` | Short opaque HMAC-authenticated cursor codec with process-local state, request-ID generation and context propagation, sharded generic TTL cache, evaluation model and metrics. |

## Failure and security model

The table summarizes main behaviors; the full contract is in
[errors.md](errors.md).

| Condition | Behavior |
| --- | --- |
| Invalid JSON, params, unknown provider, empty query, invalid schema shape, or private/localhost extract/map target | `400 invalid_request` or `400 invalid_json`; MCP tool error with hint and `param`; deterministic codes are not retryable. |
| Invalid or expired research cursor, continuation field/query mismatch, or unsupported research mode/strategy | `400 invalid_cursor`, `400 invalid_request`, or `410 cursor_expired`; validation happens before provider calls. |
| Missing, invalid, or disabled token when auth is required; token quota exceeded | `401 unauthorized` with `WWW-Authenticate: Bearer`; `429 rate_limited` or `429 quota_exceeded` with `Retry-After`. |
| Admin route without an active admin token | `401 unauthorized` when missing/invalid; `403 admin_required` for a standard token. |
| Admin protection errors | `409 last_admin_token`, `cannot_modify_current_token`, `env_managed_key`, or `env_managed_token`; `404 key_not_found` or `token_not_found`; `415 unsupported_media_type`; `413 payload_too_large`. |
| Body exceeds `TRELLIS_MAX_BODY_BYTES` | `413 payload_too_large`. |
| No search, extraction, or map providers configured | Non-retryable `503 no_providers` with a configuration hint. |
| Fresh research with `synthesize=true` | Non-retryable `503 synthesis_unavailable`; cursor plus `synthesize` is `400 invalid_request`. |
| Some providers or extract URLs fail | `200` with results plus `provider_errors` or `errors`. |
| Every provider or extract URL fails | `502 provider_error`, not cached, `retryable` only when an attempt is retryable; extract returns `results: []` and `errors` (MCP error result), map carries `attempts`, search and research carry `provider_errors`. Zero results is a typed `no_results` failure so fallback continues. |
| Outer timeout or caller cancellation | `504 timeout` or `504 canceled`. |
| Circuit open | Retryable `503 circuit open; retry after Ns`; routing falls back. |
| Panic in an HTTP or MCP handler | Recovered and logged; HTTP `500 internal_error`, MCP internal error result. |
| Native extractor target | Public addresses only by default: literal private/loopback/link-local/unspecified/multicast IPs and `localhost` blocked in extract/map preflight, and loopback, private, link-local, multicast, unspecified, CGNAT, and reserved ranges blocked after DNS in native; validated IP dialed directly; proxies off; 5 redirects; 4 MiB cap; optional allowlist enforced per hop. `TRELLIS_ALLOW_PRIVATE_IPS=true` opts into private targets for development. |
| Prompt injection in external content | Native strips invisible format/control characters; extraction scans and labels in `warnings` without echoing matches; MCP wraps external blocks in escaped `<untrusted_web_content>` delimiters under a warning. |
| Secrets | Provider keys live in key pools, headers, and `api_keys` (plaintext, `0600` file, personal threat model); client tokens appear in full only at creation and are masked elsewhere; logs and error bodies never include keys and redact the active key; prefer `TRELLIS_ADMIN_TOKEN_FILE` over inline environment values visible to container inspect. |

## Adding a provider

1. Add an adapter package under `internal/provider/<name>` exposing `Name()` and
   supported interfaces (`Search`, `Extract`, `Map`). Use `provider.NewHTTPClient()`
   and `provider.DoWithKeysOpts` with `DoOptions` for the breaker, key quota,
   terminal rate limits, and cooldown defaults; keyed providers get a
   `*keypool.Pool`, keyless ones use `provider.AcquireSlot`.
2. Implement `provider.StatusProvider` (`Capabilities`, `AvailableKeys`,
   `CircuitState`) for health, route explanation, and MCP enums.
3. Add a registry entry in `internal/provider/registry.go` with env prefix,
   capabilities, and default ranks; registry metadata drives validation, MCP
   enums, health, and priority.
4. Add config handling in `internal/config` for key, base URL, weight, and cost
   variables, plus a flag if it is opt-in or keyless.
5. Wire it in `internal/app.New`: prepare its key pool, pass the shared client
   and `breakerFor(name)`, add its status entry, and append it to extractors
   when it extracts. Map providers come from `provider.MapProviders()`.
6. Extend routing only for provider-specific search behavior such as query
   derivation or answer/content support; blends and `max` pick up configured
   search providers automatically, and HTTP encoders and MCP tools need no
   changes when the adapter uses the shared provider types.
