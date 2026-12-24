# HTTP API reference

Trellis exposes one JSON HTTP API for search, extraction, site mapping,
research, health, and administration, plus an MCP endpoint at `POST /mcp`.
For MCP tool details, see [mcp.md](mcp.md); for environment variables, see
[configuration.md](configuration.md); for error codes and typed error fields,
see [errors.md](errors.md).

## Overview

The API listens on `TRELLIS_ADDR` (default `:8080`). Unless noted, responses
are JSON objects and every API or MCP response carries an `X-Request-ID`
header. A valid inbound ID matching `[A-Za-z0-9._-]{1,128}` is echoed;
otherwise the server generates one. The same value appears in error
`request_id` fields, logs, telemetry rows, and MCP tool errors.

Errors use the envelope `{"error":"<code>","message":"<text>"}` plus typed
metadata (`code`, `status`, `retryable`, `retry_after_seconds`, `hint`,
`provider_errors`, `attempts`, `docs_url`, and related fields). Deterministic
codes such as `invalid_request`, `not_found`, `no_providers`, and
`synthesis_unavailable` always set `retryable:false`, even at `503` or
`504`-like statuses; only transient failures are retryable. Full semantics and
codes are in [errors.md](errors.md).

Unknown non-UI paths return the standard JSON `404 not_found` envelope with
`X-Request-ID` before authentication and telemetry; they do not emit auth
challenges, log lines, or request-log rows. Known protected routes still
require authentication.

### Authentication

- `TRELLIS_REQUIRE_AUTH=false` (default): regular routes allow anonymous
  requests and token limits are not applied. Admin routes still require an
  active admin token.
- `TRELLIS_REQUIRE_AUTH=true`: every `/v1/*` and `/mcp` request requires an
  active stored API token supplied with `Authorization: Bearer <token>`,
  `X-API-Key: <token>`, or `X-MCP-Token: <token>`. The exceptions are
  `GET /healthz`, `GET /live`, and `GET /v1/me`. Stdio MCP needs no token.
- Admin routes (`/v1/keys*`, `/v1/tokens*`, `/v1/stats`, `/v1/errors`)
  always require an active admin token. Missing or invalid tokens return
  `401 unauthorized` with `WWW-Authenticate: Bearer`; a valid `standard`
  token returns `403 admin_required`. Admin calls count against the token's
  RPM and daily limits.
- Static console paths (`/`, `/assets/*`, `/favicon.svg`,
  `/site.webmanifest`, `/robots.txt`) are always public, bypass auth and
  telemetry, and do not carry `X-Request-ID`.
- Rate-limited tokens return `429 rate_limited` and exhausted daily quotas
  return `429 quota_exceeded`, both with `Retry-After` in seconds (minimum 1).

### Request format

JSON request bodies are expected for `POST` and `PATCH`; send
`Content-Type: application/json`. Admin `POST` and `PATCH` requests enforce it
and return `415 unsupported_media_type` otherwise. Request bodies are limited
to `TRELLIS_MAX_BODY_BYTES` (default 1048576 bytes) for REST and MCP HTTP;
larger bodies return `413 payload_too_large`. Admin mutations are protected by
cross-origin checks, and admin responses set `Cache-Control: no-store`.

`GET` variants accept the same field names as query parameters. `q` and
`query` are accepted for search, route, and research. List fields accept
repeated parameters or comma-separated values; booleans accept standard Go
boolean strings.

## Endpoints

`token*` means a token is required only when `TRELLIS_REQUIRE_AUTH=true`.
`admin` means an active admin token is always required.

| Method & path | Auth | Purpose |
| --- | --- | --- |
| `GET /healthz`, `GET /live` | public | Liveness check; returns `{"status":"ok"}` (`GET`/`HEAD`) |
| `GET /v1/health` | token* | Health summary and all provider statuses |
| `GET /v1/providers` | token* | Provider statuses without the `healthy` wrapper |
| `GET /v1/route`, `POST /v1/route` | token* | Explain routing without calling providers |
| `GET /v1/search`, `POST /v1/search` | token* | Multi-provider web search |
| `GET /v1/extract`, `POST /v1/extract` | token* | Extract readable content from up to 20 URLs |
| `GET /v1/map`, `POST /v1/map` | token* | Discover URLs for a site |
| `GET /v1/research`, `POST /v1/research` | token* | Web search plus top-page scraping |
| `GET /v1/me` | public | Identify an optional presented token |
| `GET /v1/keys`, `POST /v1/keys` | admin | List provider keys or add one |
| `PATCH /v1/keys/{id}`, `DELETE /v1/keys/{id}` | admin | Enable/disable or delete a key |
| `GET /v1/tokens`, `POST /v1/tokens` | admin | List client tokens or create one |
| `PATCH /v1/tokens/{id}`, `DELETE /v1/tokens/{id}` | admin | Enable/disable or delete a token |
| `GET /v1/stats` | admin | Aggregate request telemetry |
| `GET /v1/errors` | admin | Failed and degraded request log entries |
| `POST /mcp` | token* | Stateless Streamable HTTP MCP endpoint |

Unknown non-UI paths return the standard JSON `404 not_found` envelope with
`X-Request-ID` before auth and telemetry (no auth challenge, log line, or
request-log row); supported paths with the wrong method return `405
method_not_allowed` with an `Allow` header.

## Search

`GET /v1/search` and `POST /v1/search` accept the same fields. `POST` uses
JSON snake_case names; `GET` uses matching query parameters with `q` or
`query`.

| Field | Default | Notes |
| --- | --- | --- |
| `query` | — | Required, non-empty after trimming |
| `mode` | `auto` | `auto`, `web`, `news`, `docs`, `research`, `github`, `pdf` |
| `intent` | `auto` | `auto`, `factual`, `status`, `comparison`, `tutorial`, `exploratory`, `news`, `resource` |
| `strategy` | `auto` | `auto`, `fast`, `balanced`, `verify`, `deep`, `max` (`maximum` is an alias for `max`) |
| `provider` | `auto` | `auto` or a configured search provider |
| `providers` | — | Explicit multi-provider fan-out, or the subset for `max` |
| `max_results` | `5` | Values `<= 0` default to 5; clamped to 1–20 |
| `include_domains`, `exclude_domains` | — | String or string array |
| `from_date`, `to_date` | — | `YYYY-MM-DD` hints passed to capable providers |
| `time_range` | — | `day`, `week`, `month`, `year` |
| `country` | — | Country or location hint |
| `exact_match` | `false` | Prefer exact phrase matches where supported |
| `search_depth` | `basic` | Tavily: `basic`, `advanced`, `fast`, `ultra-fast`. Exa: `auto`, `lite`, `deep`, `deep-lite`, `deep-reasoning`, `fast`, `instant` |
| `force_fresh` | `false` | Bypass provider caches and the service cache |
| `include_content` | `false` | Request inline page content from capable providers |
| `include_answer` | `true` | Omit to enable unless `response_format=concise`; `false` suppresses; `concise` and `verify` always suppress |
| `response_format` | `auto` | `auto`, `concise`, `full`; `concise` suppresses answers |

Search provider names come from the provider registry: `epochal`, `exa`,
`firecrawl`, `parallel`, `tavily`, `you`, and `arxiv`. arXiv is opt-in:
`TRELLIS_ARXIV_ENABLED=true` enables the keyless adapter. Unknown provider
names return `400 invalid_request`; having no configured search provider
returns `503 no_providers`.

### Response

```json
{
  "query": "compare sqlite vs postgres",
  "provider_used": "verify(exa+firecrawl+parallel)",
  "results": [
    {
      "title": "SQLite vs PostgreSQL",
      "url": "https://example.com/compare",
      "snippet": "...",
      "content": "...",
      "published": "2025-11-02",
      "author": "...",
      "score": 0.0323,
      "source": "web",
      "provider": "exa",
      "corroboration": 2,
      "corroborated_by": ["exa", "firecrawl"]
    }
  ],
  "answer": "...",
  "citations": [
    {"title": "SQLite vs PostgreSQL", "url": "https://example.com/compare", "snippet": "..."}
  ],
  "route_debug": {
    "intent": "comparison",
    "strategy": "verify",
    "reason": "Verify exa+firecrawl+parallel — corroboration counts attached"
  },
  "provider_errors": [
    {"provider": "exa", "message": "...", "code": "...", "retryable": true}
  ]
}
```

`results` are fused and deduplicated, then truncated to `max_results`.
`provider` is the first contributing provider, `corroboration` is the count of
contributing providers, and `corroborated_by` lists them. `answer` and
`citations` appear when a provider produced them. `route_debug.fallback` is
present when a single-provider route fell back from its primary. Partial
provider failures appear in `provider_errors` without failing the request.

### Routing

Search resolves a route in this order:

1. `strategy=max`: all configured search providers, or the explicit
   `providers` subset; `provider` is validated and only adds arXiv when set to
   `arxiv`. arXiv is otherwise excluded unless it is the sole configured
   search provider.
2. Explicit `provider`.
3. Explicit `providers` fan-out when `provider` is `auto`.
4. Content requests (`strategy=deep` or `include_content=true`): prefers a
   healthy Firecrawl, otherwise the first healthy content-capable provider in
   priority order.
5. The first healthy configured search provider in priority order.
6. Health-aware fallback: the best health score among configured candidates.

arXiv is excluded from automatic candidates whenever another search provider
is configured. Intent is taken from explicit `intent`, then mode overrides
(`news` → `news`; `docs`/`github`/`pdf` → `resource`; `research` →
`exploratory`), then keyword detection. An explicit strategy wins; otherwise
mode `research` resolves to `deep`, `comparison`/`exploratory` intent to
`verify`, `docs`/`github`/`pdf` modes or `resource`/`tutorial` intent to
`balanced`, and everything else to `fast`.

### Strategies

- `fast`: one routed provider with a sequential fallback chain in priority
  order, within a 60s outer budget. Each attempt uses `TRELLIS_SEARCH_TIMEOUT`
  (default 10s) plus `TRELLIS_RATE_LIMIT_RETRY_BUDGET`. When an automatic
  single route has `include_answer` enabled and the primary returns no answer,
  Trellis calls the first healthy answer-capable provider in priority order
  (8s cap) for an answer and citations. Explicit provider selections are not
  enriched.
- `balanced`: up to the top two healthy priority providers run in parallel
  with a 3.5s soft deadline per leg. Each leg has base weight `1.0` (first)
  or `0.7` (second), multiplied by `TRELLIS_<NAME>_WEIGHT` and health clamped
  to `[0.3, 1.0]`. Fusion is weighted reciprocal-rank fusion (`1/(60+rank)`,
  with a 0.25 quality factor for very short snippets/content), followed by
  MinHash fuzzy dedupe and truncation. The first non-empty answer from an
  answer-capable leg wins.
- `verify`: up to the top three healthy priority providers, with answer
  suppression and corroboration counts attached. A resolved content provider
  stays in the blend when it falls outside the top slots.
- `deep`: the balanced blend, then a best-effort scrape of the top three
  result URLs (50,000-character cap, quality gate) merged into `content`,
  within a 60s budget.
- `max`: every configured search provider (or the explicit `providers`
  subset) runs concurrently with the full per-provider timeout. Legs request
  content and answers where capable; results use corroboration fusion, fuzzy
  dedupe, and truncation; the top five result URLs are scraped best-effort.
  `provider_used` is `max(a+b+...)` and partial failures appear in
  `provider_errors`.
- Explicit `providers` fan-out: direct parallel legs with the same 3.5s soft
  deadline and blend weights, labeled `blended(a+b)`; `verify` suppresses
  answers and `deep` adds the top-three scrape.

Every strategy applies `TRELLIS_<NAME>_WEIGHT` and ignores cost when choosing
providers. A provider returning zero results counts as a `no_results`
failure, so single-provider fallback continues. If every consulted provider
fails, the response is `502 provider_error` with `provider_errors`. Search
caches only complete successful responses (no `provider_errors`); partial
failures and errors are never cached. `force_fresh=true` skips cache reads
and writes, and identical in-flight requests share one execution through
singleflight. A 60s outer deadline returns `504 timeout`; client cancellation
returns `504 canceled`. Rate-limit failures use the `rate_limited` code (see
[errors.md](errors.md#rate_limited)).

### Provider priority

`TRELLIS_PROVIDER_PRIORITY` sets a strongest-first, comma-separated order of
search providers. The default is
`epochal,exa,firecrawl,parallel,tavily,you,arxiv`. Unknown providers,
extract-only names, and non-search names are rejected. The order controls
automatic routing, blend/verify/deep/max leg ordering, single-provider
fallback, explicit plural ordering, and route explanations. Explicit
`provider`/`providers` requests remain explicit, and capability gates still
win for content and answers. Generate a benchmark-derived order with
`trellis-eval -priority-out`; see [evaluation.md](evaluation.md).

### Route explanation

`GET /v1/route` and `POST /v1/route` accept the same fields and query
parameters as search and return the resolved route without calling providers
or touching caches:

```json
{
  "query": "compare sqlite vs postgres",
  "intent": "comparison",
  "strategy": "max",
  "provider": "max",
  "reason": "Maximum: all providers + corroboration + content scrape",
  "include_content": true,
  "blend_providers": ["epochal", "exa", "firecrawl"],
  "providers": [
    {
      "name": "epochal",
      "search": true,
      "extract": true,
      "healthy": true,
      "health_score": 1,
      "circuit_state": "closed",
      "cost_per_call": 0.005,
      "weight": 1,
      "eligible": true
    }
  ]
}
```

`providers` lists every configured search provider in priority order with its
capabilities, health, circuit state, informational cost per call, configured
weight, and route eligibility. `fallback_chain` appears for single-provider
routes. `blend_providers` appears for blend, verify, deep, max, and explicit
plural routes. Validation errors mirror search (`400 invalid_request`, `503
no_providers`, `504 timeout`).

### Health and providers

`GET /v1/health` returns `{"healthy":bool,"providers":[HealthStatus...]}`.
`GET /v1/providers` returns the same array wrapped as
`{"providers":[...]}`. Every registry provider appears: `epochal`, `exa`,
`firecrawl`, `parallel`, `tavily`, `you`, `arxiv`, `jina`, and `native`.

```json
{
  "name": "tavily",
  "configured": true,
  "available_keys": 2,
  "status": "ok",
  "health_score": 1,
  "circuit_state": "closed",
  "search": true,
  "extract": true,
  "map": true
}
```

`status` is `ok` (configured with ready keys, or a keyless provider),
`no_healthy_keys` (configured but no key is currently available), or
`not_configured`. Capability booleans are `search`, `extract`, and `map`
(`map` is emitted when the provider supports map discovery, i.e. Firecrawl and
Tavily). `native` is a built-in keyless extractor, so it is always configured
and `ok` even with no provider keys. Optional details include `last_error`,
`last_error_code`, `last_error_at`, `rate_limited_at`, `quota_exhausted_at`,
`last_status_code`, `total_requests`, `error_count`, and `rate_limit_count`.
`circuit_state` is reported when the provider exposes breaker state.
`last_error` is sanitized and bounded before health output: provider-detail
suffixes that may embed raw upstream HTML are removed, remaining markup is
stripped, and long messages are truncated.

`healthy` is true only when every provider status is `ok` or
`not_configured`, no circuit is open, and no provider has a recorded quota
exhaustion. Because `native` is configured and healthy, a zero-key deployment
still reports `healthy: true`; search and map requests return `503
no_providers` until keys are configured. Health and breaker snapshots persist
to SQLite and restore at startup, so scores and open circuits survive restarts
until they recover or are reset.

MCP `trellis_health` returns these same provider statuses (including `map`)
plus `configured_providers` and `capabilities`; see
[mcp.md](mcp.md#health).

## Extract

`POST /v1/extract` accepts JSON. `GET /v1/extract` accepts the same fields as
query parameters, with URLs supplied as repeated `url` parameters (not
`urls`).

| Field | Default | Notes |
| --- | --- | --- |
| `urls` | — | Required, 1–20 valid `http(s)` URLs; trimmed, deduplicated; literal private/loopback/link-local/unspecified/multicast IPs and `localhost`/`*.localhost` targets are rejected before provider calls unless `TRELLIS_ALLOW_PRIVATE_IPS=true` |
| `provider` | `auto` | Singular extractor override |
| `providers` | — | Optional chain filter; must name configured extractors |
| `formats` | `["markdown"]` | Output formats such as `markdown`, `text`, `html`, `json`; when omitted with `schema`/`prompt`, defaults to `["json"]` only; explicit formats get `json` appended/forced |
| `max_chars` | `8000` | Per-page cap, clamped to 200000; `concise` lowers the default to 1200 |
| `max_total_chars` | `TRELLIS_EXTRACT_MAX_TOTAL_CHARS` (100000) | Aggregate cap across results, clamped to 1,000,000 |
| `concise` | `false` | Sets the default `max_chars` to 1200 when `max_total_chars` is unset |
| `only_main_content` | `true` | Set `false` to request full-page content where supported |
| `force_fresh` | `false` | Bypass extractor and service caches |
| `schema` | — | JSON Schema object or boolean schema for structured extraction; scalar/array/null and invalid JSON are rejected with `400 invalid_request` (`param: schema`); forces `json` |
| `prompt` | — | Extraction instructions; forces `json` |
| `extraction_depth` | — | Depth hint such as `basic`, `advanced`, or `deep`; supported by Tavily |

Extractor names are `firecrawl`, `parallel`, `you`, `exa`, `epochal`,
`tavily`, `jina`, and `native`. `native` is built-in, keyless HTML extraction.

### Fallback and capabilities

The default extractor allowlist is
`firecrawl,parallel,you,exa,epochal,tavily,jina`, followed by keyless `native`
as a last-resort fallback. `TRELLIS_EXTRACT_PRIORITY` changes the allowlist
order; configured extractors omitted from the list are not used, and `native`
always remains last. A singular `provider` restricts extraction to that
extractor; `providers` filters the configured chain.

Each URL tries extractors sequentially until one returns acceptable content.
A per-URL fallback chain has a `2 × (TRELLIS_EXTRACT_TIMEOUT +
TRELLIS_RATE_LIMIT_RETRY_BUDGET)` budget, and a batch runs up to 8 URLs
concurrently. Successful per-URL results are cached for
`TRELLIS_EXTRACT_CACHE_TTL` (default 5m) unless `force_fresh=true`; identical
in-flight requests share one execution.

When a selected chain includes a target-status-blind extractor (You.com),
Trellis runs a native HEAD status probe (bounded to 4s, same SSRF/domain/
redirect policy as native extraction) before hosted extraction. A `404`/`410`
is confirmed with GET and returned as a per-URL `not_found` error before any
hosted provider is called. Probe errors, timeouts, and other statuses are
ignored and the normal chain proceeds. Status-aware extractors (`firecrawl`,
`parallel`, `exa`, `epochal`, `tavily`, `jina`, `native`) skip the probe.

`TRELLIS_JINA_KEYLESS=true` enables keyless Jina Reader extraction. Native
extraction strips invisible Unicode format/control characters from content and
titles, and `TRELLIS_NATIVE_ALLOWED_DOMAINS` restricts native fetches and
redirects to an allowlist.

Extract and map validate targets before any provider call. URLs must be
http(s) without credentials; literal private, loopback, link-local,
unspecified, and multicast IPs and `localhost`/`*.localhost` hosts fail with
`400 invalid_request` (`param: urls` for batch extraction, `url` for single
extraction or map) unless `TRELLIS_ALLOW_PRIVATE_IPS=true`. Native extraction
still performs DNS and dial-time private-address checks and domain-allowlist
enforcement on every hop; its `blocked private address` and disallowed-domain
failures surface as non-retryable `invalid_request` with hints naming
`TRELLIS_ALLOW_PRIVATE_IPS` and `TRELLIS_NATIVE_ALLOWED_DOMAINS`, instead of
`unknown`.

`schema`, `prompt`, and explicit `json` format are hard-gated to capable
extractors (Firecrawl today). If no configured extractor supports them, the
request fails with `503 no_providers` naming the missing capability; an
explicitly selected provider that lacks a capability returns `400
invalid_request`.
Soft capability mismatches do not fail the request: unsupported formats are
translated or omitted, full-page requests fall back to main content, and
unsupported `force_fresh` or `extraction_depth` values are downgraded. Each
case adds a warning to the result's `warnings`.

### Quality gate

Extracted text is accepted only after an anti-bot and quality check.
Trellis rejects Cloudflare, DataDome, PerimeterX, Imperva, Akamai and captcha
challenges, generic anti-bot blocks, GitHub blob page shells, empty content,
and content under 50 characters. If an explicit `max_chars` is below 50, short
content produced by that cap is accepted after the anti-bot and empty checks.
Low-quality content is a provider failure for that URL only, not a key failure,
so the next extractor is tried with the key state intact. Structured `json`
outputs are validated as JSON instead of passing through the text quality
gate; schema requests that return no valid JSON are treated as failures and
fall through to the next extractor.

Accepted content is truncated on rune boundaries and gets a title fallback
from the first content line (up to 100 characters). The aggregate
`max_total_chars` cap is applied in result order; when the budget is exhausted,
remaining results have their content cleared (with `truncated: true` when
content was present), and JSON output that exceeds the budget is dropped with a
warning and `truncated: true`.

### Prompt-injection warnings

Every accepted result is scanned for common injection phrasing. Matches add
category labels to `warnings` without echoing the matched text:
`instruction_override`, `system_prompt_probe`, `role_hijack`, `exfiltration`,
and `tool_abuse`. Warnings merge with provider and capability warnings and
are preserved in cached results.

### Response

```json
{
  "results": [
    {
      "url": "https://go.dev/doc/",
      "title": "The Go Programming Language",
      "description": "...",
      "language": "en",
      "content": "...",
      "truncated": true,
      "provider": "firecrawl",
      "warnings": ["instruction_override"]
    }
  ],
  "errors": [
    {
      "url": "https://example.com/missing",
      "message": "low quality content rejected: empty content",
      "error": "low quality content rejected: empty content",
      "provider": "firecrawl",
      "code": "no_usable_content",
      "retryable": false,
      "attempts": [
        {"provider": "firecrawl", "code": "no_usable_content", "retryable": false}
      ]
    }
  ]
}
```

`results` entries include `json` as a raw JSON value when structured output
was requested and returned. `errors` entries carry `url`, `message`, `error`,
`code`, optional `provider`, `hint`, `retryable`, `retry_after_seconds`,
`status_code`, `upstream_code`, `request_id`, `param`, `docs_url`, and the
`attempts` list for extractors tried. Partial success returns `200` with both
`results` and `errors`. If every URL fails, the response is `502` with
`results: []`, the per-URL `errors`, and top-level error envelope fields
(`error`, `code`, `message`, `status`, `hint`, `retryable`,
`retry_after_seconds`, `request_id`, `docs_url`) plus `Retry-After` when a
retry delay is known; top-level `retryable` is true only when at least one
per-URL error or attempt is retryable. See [errors.md](errors.md) for the full
contract.

## Map

`GET /v1/map` and `POST /v1/map` discover URLs for a site through map-capable
providers. GET accepts `url`, `q` or `query`, and the other fields as query
parameters; POST uses JSON.

| Field | Default | Notes |
| --- | --- | --- |
| `url` | — | Required valid `http(s)` site URL; literal private/loopback/link-local/unspecified/multicast IPs and `localhost`/`*.localhost` targets are rejected before provider calls unless `TRELLIS_ALLOW_PRIVATE_IPS=true` |
| `query` | — | Optional URL filter hint where supported |
| `provider` | `auto` | `auto`, `firecrawl`, or `tavily` |
| `providers` | — | Optional map provider chain filter |
| `max_results` | `25` | Values `<= 0` default to 25; clamped to 100 |
| `include_subdomains` | `false` | Include URLs under the target's subdomains |
| `force_fresh` | `false` | Bypass provider map caches |

Map providers are `firecrawl` and `tavily`, tried in registry order
(`firecrawl`, then `tavily`) among configured providers. Firecrawl supports
`query`, `include_subdomains`, and `force_fresh`; Tavily supports `query`.
Requesting a capability (`include_subdomains` or `force_fresh`) with no
configured provider that supports it returns `503 no_providers`; an explicitly
selected provider that lacks the capability returns `400 invalid_request`. No
configured map provider also returns `503 no_providers`; an unconfigured map
service returns `503 unavailable`. These deterministic `503` responses set
`retryable:false`. Invalid target URLs use `param: url`.

Returned URLs are validated, normalized, deduplicated, filtered to the target
host (the `www.` prefix is normalized), and capped to `max_results`. Other
hosts are kept only when they are subdomains of the target and
`include_subdomains` is true. An empty or fully filtered result counts as a
soft provider failure, so the next map provider is tried.

```json
{
  "url": "https://example.com/",
  "provider": "firecrawl",
  "results": [
    {
      "url": "https://example.com/docs",
      "title": "Documentation",
      "description": "..."
    }
  ]
}
```

When every map provider fails, the response is `502 provider_error` with
top-level `attempts[]`, `hint`, `retryable`, `retry_after_seconds` (and
`Retry-After`), and provider metadata; top-level `retryable` is true only when
at least one attempt is retryable. `provider_errors[]` is not emitted for map
failures. See [errors.md](errors.md#map-endpoint-errors).

## Research

`GET /v1/research` and `POST /v1/research` run web search followed by
top-page scraping. GET accepts `q` or `query` and the other fields as query
parameters.

| Field | Default | Notes |
| --- | --- | --- |
| `query` | — | Required for fresh research; optional with `cursor`, but must match the cursor's query |
| `cursor` | — | Continuation cursor from a previous response |
| `page_size` | `TRELLIS_RESEARCH_PAGE_SIZE` (5) | Fresh responses: clamped 1–10; continuations use the cursor's page size |
| `synthesize` | `false` | Synthesis is not configured; `true` returns non-retryable `503 synthesis_unavailable` on fresh requests and `400 invalid_request` with a cursor |
| `web_max_results` | `5` | Clamped 1–20 |
| `scrape_top_n` | `1` | Clamped 1–10 |
| `max_page_chars` | `50000` | Per-scraped-page content cap; non-integer values and values outside 1–50000 return `400 invalid_request` with `param: max_page_chars`. Omitted defaults to 50000. Truncated pages set `truncated: true`. |
| `mode` | `auto` | `auto`, `web`, `news`, `docs`, `research`, `github`, `pdf`; `auto` becomes `web` for the web search leg |
| `intent` | `auto` | Same values as search |
| `strategy` | `auto` | `auto`, `fast`, `balanced`, `verify`, `deep`; `auto`, `fast`, and `deep` clamp to `balanced`; `max` and unknown values are rejected |
| `include_domains`, `exclude_domains` | — | String or string array |
| `from_date`, `to_date` | — | `YYYY-MM-DD` hints |

Unknown modes, including `social`, return `400 invalid_request` before any
provider call. Invalid strategies also return `400 invalid_request`. A blank
query on a fresh request returns `400 invalid_request`.

### Execution

Research runs within a 60s outer budget:

1. Web search runs with the requested mode (mapped as above), the normalized
   strategy, `web_max_results`, and `include_answer=true`. A provider answer
   is returned in `answer`, and its citations are merged, deduplicated with
   citations derived from web results, and enriched with matching result
   snippets/titles. Canonical dedupe ignores `www.`, fragments, and tracking
   query parameters such as `utm_*`/`ref`. Web results are deduplicated by
   normalized URL.
2. Up to `scrape_top_n` targets are extracted concurrently, up to 4 at a time,
   with a per-page content cap of `max_page_chars` (default 50,000), main-content
   extraction, and the strict quality gate. Targets prefer URLs cited by the
   answer that pass the request's domain filters, then fill remaining slots from
   the deduplicated web results. Scraping reserves 2s of the budget and is
   skipped when less than 5s remain; skipped pages carry typed timeout errors
   and `evidence.partial` is set.
3. Each scraped page records `provider`, `truncated`, and `warnings`, or
   typed failure fields (`error`, `error_code`, `error_hint`, `retryable`,
   `retry_after_seconds`). Page content is capped at `max_page_chars` and sets
   `truncated: true` when cut. Web search failures appear in `provider_errors`.
   Skipped scrapes or a scrape-phase timeout set `evidence.partial=true` with
   a summary; individual page failures stay in `scraped_pages`.
4. If the web search leg itself exceeds 60s, the request returns `504
   timeout`. If the scrape phase exceeds the budget after search succeeded,
   the response keeps the web results and completed scrape pages, sets
   `evidence.partial=true`, and returns `200`.

`answer` comes from the web search provider on fresh responses; continuation
pages omit it while preserving citations, evidence, and provider errors.
Synthesis remains unavailable; `synthesize=true` fails before any provider
I/O.

### Pagination

When scraped pages exceed `page_size`, a fresh response returns page 1 and a
`pagination` block:

```json
{
  "query": "go profile-guided optimization",
  "web_results": [],
  "scraped_pages": [
    {
      "url": "https://go.dev/doc/pgo",
      "title": "Profile-guided optimization",
      "excerpt": "...",
      "provider": "firecrawl",
      "truncated": false
    }
  ],
  "citations": [{"title": "...", "url": "https://go.dev/doc/pgo"}],
  "evidence": {
    "providers_consulted": ["epochal", "firecrawl"],
    "partial": false
  },
  "pagination": {
    "page": 1,
    "page_size": 5,
    "has_more": true,
    "total": 8,
    "cursor": "aB3dE5fG7hJ9kL1mN3pQ5rS7tU9vW1xY"
  }
}
```

Continuation responses repeat `query`, return `web_results: []`, the next
`scraped_pages` slice, the original `citations`, `evidence`, and
`provider_errors`, and `pagination` with `page`, `page_size`, `has_more`,
`total`, and the next `cursor` when more pages remain.

Continuation requests accept only `cursor` and an optional `query` that matches
the cursor's query. Supplying any other request field (`web_max_results`,
`scrape_top_n`, `mode`, `intent`, `strategy`, `include_domains`,
`exclude_domains`, `from_date`, `to_date`, `page_size`, `max_page_chars`, or
`synthesize`) returns `400 invalid_request` with `param` naming that field and
a continuation hint. A non-matching `query` returns `400 invalid_request` with
`param: "query"`.

The cursor is a short opaque 32-character token (a random ID with a truncated
HMAC) referencing process-local pagination state bound to the original request
basis (query, mode, intent, strategy, domain filters, date bounds,
`web_max_results`, `scrape_top_n`, and `max_page_chars`); it is valid for 120s.
The full response and cursor state are held in process-local memory for 120s,
so re-running the same query does not overwrite an earlier cursor's snapshot.
Cursors and snapshots are lost on restart and are not shared between processes.
A malformed, tampered, or wrong-secret cursor returns `400 invalid_cursor`; an
expired cursor, evicted state, or missing snapshot returns `410
cursor_expired`. `TRELLIS_CURSOR_SECRET` authenticates cursor tokens; when
unset, a random per-process secret is generated.

## Administration

Admin routes always require an active admin token, even when
`TRELLIS_REQUIRE_AUTH=false`. They return `Cache-Control: no-store`, share the
token's rate and daily limits, and protect `POST`, `PATCH`, and `DELETE`
mutations with cross-origin checks. The complete admin error code table is in
[errors.md](errors.md#admin-api-errors).

### Provider keys

| Method & path | Body | Response |
| --- | --- | --- |
| `GET /v1/keys` | — | `200 {"keys":[KeyView...],"providers":[{name,env_vars}...]}` |
| `POST /v1/keys` | `{"provider","key","label"}` | `201 {"key":KeyView}` |
| `PATCH /v1/keys/{id}` | `{"active":bool}` | `200 {"key":KeyView}` |
| `DELETE /v1/keys/{id}` | — | `204` no content |

`KeyView` fields: `id`, `provider`, `label`, `masked`, `active`, `available`,
`source` (`env` or `managed`), `failure_count`, `cooldown_until`,
`created_at`, and `updated_at`. Listings never include raw keys; keys are
masked to the last four characters when at least 12 characters long and fully
masked otherwise. `provider` must accept stored API keys; keys are non-empty,
at most 1024 bytes, and contain no whitespace or control characters. Labels
are trimmed, at most 64 runes, and contain no control characters.

Keys matching environment-provided values report `source: "env"` and cannot be
deleted through the admin API (`409 env_managed_key`); disable them or remove
the environment variable instead. Duplicate keys return `409 duplicate_key`.
Adding, enabling, disabling, or deleting a key reconciles that provider's live
key pool immediately.

### Client tokens

| Method & path | Body | Response |
| --- | --- | --- |
| `GET /v1/tokens` | — | `200 {"tokens":[TokenView...],"defaults":{rpm_limit,daily_limit}}` |
| `POST /v1/tokens` | `{"name","role","rpm_limit","daily_limit"}` | `201 {"token":"...","token_meta":TokenView}` |
| `PATCH /v1/tokens/{id}` | `{"active":bool}` | `200 {"token":TokenView}` |
| `DELETE /v1/tokens/{id}` | — | `204` no content |

`TokenView` fields: `id`, `name`, `role`, `active`, `source`, `rpm_limit`,
`daily_limit`, `effective_rpm_limit`, `effective_daily_limit`, `created_at`,
`updated_at`, `last_used_at`, and `is_current`. Listings never include
plaintext tokens. Creation returns the plaintext `token` once, in the `token`
field of the `201` response; store it immediately.

`name` is required, at most 64 runes, and contains no control characters.
`role` defaults to `standard`; `admin` grants access to admin routes.
`rpm_limit` and `daily_limit` accept 0–1,000,000, where 0 falls back to the
server defaults `TRELLIS_TOKEN_RPM` and `TRELLIS_TOKEN_DAILY_LIMIT` (a server
default of `0` disables that limit). Tokens
created through the API use `source: "managed"`; the declarative bootstrap
admin token has `source: "env"` and cannot be disabled or deleted
(`409 env_managed_token`). The last active admin token cannot be disabled or
deleted (`409 last_admin_token`), and the token authenticating a request
cannot modify itself (`409 cannot_modify_current_token`). `last_used_at` is
sampled at most once per token per minute.

Token changes apply live: enabling, disabling, or deleting a token invalidates
the token lookup cache so the next request sees the new state. Newly created
tokens work immediately.

### Identity

`GET /v1/me` returns
`{"authenticated":bool,"role":"...","can_manage":bool,"auth_required":bool}`
without enforcing rate or daily limits. An anonymous request returns `200`
with `authenticated:false` even when auth is required. A supplied invalid or
inactive token returns `401 unauthorized`. `can_manage` is true only for an
active `admin` token. The endpoint sets `Cache-Control: no-store`.

### Stats and errors

`GET /v1/stats` summarizes request telemetry. `since` is a positive duration
such as `24h` and defaults to `24h`.

```json
{
  "since": "24h0m0s",
  "stats": [
    {
      "dimension": "provider",
      "name": "max(epochal+exa+firecrawl)",
      "requests": 12,
      "errors": 1,
      "avg_latency_ms": 842.5,
      "p95_latency_ms": 1904.0,
      "total_cost_usd": 0.032,
      "total_bytes": 48213
    }
  ],
  "breakdown": {
    "error_codes": {"rate_limited": 3, "provider_error": 1},
    "rate_limited_requests": 3,
    "provider_errors": 4
  }
}
```

`stats` contains one entry per dimension: `all` (name `*`), `path`, `tool`,
and `provider` (name `none` when no provider was used). `breakdown` adds error
code counts, rows flagged as rate limited, and the total provider-error count.

`GET /v1/errors` returns failed or degraded request log entries, newest first.
Query parameters:

| Parameter | Default | Notes |
| --- | --- | --- |
| `since` | `24h` | Positive duration |
| `limit` | `20` | Integer 1–1000 |
| `status` | — | Exact status 100–599 or a class such as `4xx` or `5xx` |
| `code` | — | Exact `error_code` filter |
| `path` | — | Exact request path filter |
| `tool` | — | Exact MCP tool name filter |
| `provider` | — | Substring match on `provider_used` |

```json
{
  "since": "24h0m0s",
  "limit": 20,
  "entries": [
    {
      "id": 148,
      "timestamp": "2026-12-24T10:15:30.123Z",
      "request_id": "req-7f3c2a",
      "token_id": 2,
      "method": "POST",
      "path": "/v1/search",
      "tool": "",
      "provider_used": "max(epochal+exa)",
      "status": 502,
      "latency_ms": 1904.2,
      "bytes_out": 512,
      "cost_usd": 0.004,
      "error": "all search providers failed: ...",
      "error_code": "provider_error",
      "rate_limited": false,
      "retry_after_seconds": 27,
      "provider_errors": 2,
      "provider_error_details": "exa=rate_limited(status=429,retry_after=27s); epochal=timeout"
    }
  ]
}
```

Failed rows include the sanitized message, stable `error_code`,
`rate_limited`, `retry_after_seconds`, provider-error count, and compact
provider failure details. Partial-success rows are retained as degraded
entries with `provider_errors > 0` and no failure `error_code`.

### Offline administration

`trellis` itself has no admin subcommands. The separate `trellisctl` binary is
an offline CLI that opens SQLite directly and is not included in the container
image. Stop the server before running it, since SQLite has a single writer.
It provides `keys list|add|enable|disable|remove`, `tokens
list|add|enable|disable|remove`, `stats`, `errors`, `providers`, `version`,
and `help`.

Offline changes apply on the next server start, except that a newly added
token works on the first presentation; existing token enable/disable/remove
takes effect after restart or after the token lookup cache expires (up to
60s). `trellisctl tokens list` shows ID, state, name, role, limits,
last-used time, and a masked token, but not `source`; the admin API does show
`source`. See [configuration.md](configuration.md) for environment variables
and [deployment.md](deployment.md) for backup and operation guidance.

## Telemetry and cost

Every REST request except static console asset requests is recorded
asynchronously in SQLite `request_log`, and every MCP `tools/call` records one
row with `tool` and the resolved status. Events enter a buffered channel and
are inserted in batches of up to 128 with a 250ms flush interval; events are
dropped under sustained overload with rate-limited warnings. Successful tool
calls over HTTP are not double-counted by the HTTP wrapper.

Each row stores request and token IDs, method, path, tool, provider
attribution (`max(a+b)`, `blended(...)`, `verify(...)`, or the providers
consulted), HTTP-equivalent status, latency, bytes out, estimated cost,
sanitized error message, `error_code`, rate-limit flag, retry-after seconds,
provider-error count, and compact `provider_error_details`. Partial-success
responses record provider issue counts and details without marking the request
failed. Failed and degraded requests also emit one structured `slog` record;
successful requests do not emit per-request log lines.

Cost is informational. `TRELLIS_<NAME>_COST` is a per-call USD estimate used
to populate route explanation `cost_per_call`, telemetry `cost_usd`, provider
stats, and MCP telemetry. Cost never affects routing, strategy selection,
fusion weights, or fallback order. The estimate parses composite
`provider_used` labels and sums known unique provider costs, ignoring
operators and `native`.

Inspect telemetry through `GET /v1/stats` and `GET /v1/errors`, the console's
admin-only Stats and Request errors views, or offline with `trellisctl stats`
and `trellisctl errors`. Retention and pruning are controlled by
`TRELLIS_REQUEST_LOG_RETENTION` (default `720h`) and
`TRELLIS_REQUEST_LOG_MAX_ROWS` (default `100000`).
