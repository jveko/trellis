# Error contract

Trellis errors are typed and actionable for REST clients and MCP agents. Every
error response carries a stable machine-readable code, a human-readable
message, and optional metadata such as retry guidance, the request ID, and
provider-specific details. The contract is additive: error strings and HTTP
status codes remain stable while typed metadata is added alongside them.

## Top-level HTTP error envelope

```json
{
  "error": "provider_error",
  "code": "provider_error",
  "message": "all search providers failed: tavily: HTTP 429 rate limit exceeded — ...",
  "status": 502,
  "retryable": true,
  "retry_after_seconds": 27,
  "request_id": "9f2c4a7b1d8e3f60a1c2b3d4e5f60718",
  "param": "query",
  "upstream_code": "RATE_LIMIT",
  "docs_url": "https://github.com/jveko/trellis/blob/main/docs/errors.md#rate_limited",
  "hint": "call trellis_health to inspect provider status, retry with strategy=fast, or specify a provider",
  "provider_errors": [
    {
      "provider": "tavily",
      "message": "HTTP 429 rate limit exceeded",
      "error": "HTTP 429 rate limit exceeded (provider detail: slow down) — retry after 27s; ...",
      "code": "rate_limited",
      "hint": "retry after 27s; keys rotate automatically and the client waits/retries when timeout budget allows",
      "detail": "slow down",
      "retryable": true,
      "retry_after_seconds": 27,
      "status_code": 429
    }
  ]
}
```

Fields:

| Field | Meaning |
|---|---|
| `error` / `code` | Stable operation-level code (`provider_error`, `invalid_request`, `timeout`, `no_providers`, `synthesis_unavailable`, ...). `error` is the legacy alias. |
| `message` | Human-readable, single-line explanation of what failed. |
| `status` | HTTP status, matching the response. |
| `retryable` | Always emitted. True only for transient failures (rate limits, provider failures derived from retryable attempts, and timeouts/cancellations where appropriate). Deterministic codes (`invalid_request`, `invalid_json`, `not_found`, `method_not_allowed`, `payload_too_large`, `invalid_cursor`, `cursor_expired`, `no_providers`, `synthesis_unavailable`, `unavailable`, `internal_error`, and auth/admin validation codes) are always `false`, even when the HTTP status is `503` or `504`-like. |
| `retry_after_seconds` | Optional earliest plausible retry delay: the minimum across provider failures with a positive delay. When present and positive, the response also sets the `Retry-After` header to the same integer seconds (without overwriting an existing header). |
| `request_id` | Same value as the `X-Request-ID` response header (a valid inbound ID is echoed, otherwise generated). |
| `param` | Optional request parameter associated with the failure when the provider names one. |
| `upstream_code` | Optional provider-specific error code (such as `RATE_LIMIT`). |
| `docs_url` | Optional documentation link for the error code. |
| `hint` | Optional imperative next step for an agent. |
| `provider_errors` | Optional typed per-provider failures for search and research all-failed responses. |
| `attempts` | Optional typed attempt list for `map` all-failed responses (`provider.ErrorInfo` items). |

Top-level `retryable` is derived from the error code as well as the status, so
deterministic codes stay `false` at any HTTP status. All-failed `502
provider_error` responses (`search`, `extract`, `research`, and `map`) are
retryable only when at least one typed `provider_errors[]`/`attempts[]` item
is retryable; `503 no_providers`, `503 unavailable`, and `503
synthesis_unavailable` are never retryable.

Responses use `application/json`. Partial-success responses (`200`) keep
`provider_errors[]`, `errors[]`, and their typed fields. `Retry-After` is set
on search, extract, research, and map error envelopes, auth rate-limit and
quota responses, and all-provider failure paths whenever a positive
`retry_after_seconds` is known.

## Provider error items

`search` and `research` `provider_errors[]` items:

```json
{
  "provider": "firecrawl",
  "message": "HTTP 429 rate limit exceeded",
  "error": "HTTP 429 rate limit exceeded (provider detail: ...) — retry after 27s; ...",
  "code": "rate_limited",
  "hint": "retry after 27s; keys rotate automatically and the client waits/retries when timeout budget allows",
  "detail": "provider error body, sanitized and truncated",
  "retryable": true,
  "retry_after_seconds": 27,
  "status_code": 429
}
```

Items may also include `upstream_code`, `request_id`, `param`, and `docs_url`
when the provider supplied them.

`extract` per-URL `errors[]` add `url` and `attempts[]`, the typed
`provider.ErrorInfo` list for every extractor tried. Each attempt can carry
`upstream_code`, `request_id`, `param`, and `docs_url`. On the REST endpoint, if
no URL succeeds, the body also carries top-level envelope fields (`error`,
`code`, `message`, `status`, `hint`, `retryable`, `retry_after_seconds`,
`request_id`, and `docs_url`); that top-level `retryable` is true only when at
least one per-URL error or attempt is retryable. MCP `extract_url` returns a
uniform typed tool-error payload with `url_errors[]` in that case; see
[MCP behavior](#mcp-behavior).

Obvious soft-404/missing-page extractions are rejected by the extract quality
gate: short pages whose title or leading content is a 404/not-found/error-page
shell become per-URL `not_found` errors rather than content. The detector is
conservative so long substantive documentation about HTTP 404 is not rejected.
When a selected extraction chain includes a provider that does not report target
HTTP status itself (You.com), a bounded native HEAD status probe (confirmed by
GET for 404/410) rejects missing targets as per-URL `not_found` before hosted
extraction; probe errors and other statuses proceed normally.

Target HTTP errors returned by extractors (for example native 404/410, Jina
target 404/410, Firecrawl metadata status codes, and Epochal page errors) are
classified as target errors with messages such as `target returned HTTP 404`,
target-oriented hints, and no echoed upstream body/HTML. Provider-API errors
remain classified separately.

`extract` results include `json` as a raw JSON value, not a quoted string, when
a schema or prompt extraction returns structured output.

Research `scraped_pages[]` failures include `error`, `error_code`,
`error_hint`, `retryable`, and `retry_after_seconds`.

## Map endpoint errors

`POST /v1/map` and `GET /v1/map` return
`{url, provider, results:[{url,title,description}]}`. A missing or invalid URL,
or an unknown provider, returns `400 invalid_request`. No configured provider
that can serve the request (including a known provider that is not configured
or lacks a requested capability such as `include_subdomains`) returns `503
no_providers`; an unwired mapper returns `503 unavailable`. When every map
provider fails, the response is `502 provider_error` with top-level `attempts[]`
carrying the typed attempt list
(`provider`, `code`, `hint`, `detail`, `retryable`, `retry_after_seconds`,
`status_code`, `upstream_code`, `request_id`, `param`, `docs_url`), plus
top-level `retryable`, `retry_after_seconds` (and the `Retry-After` header),
`hint`, and `request_id`. The all-failed `retryable` is true only when at
least one attempt is retryable; `503 no_providers` and `503 unavailable` are
deterministic and not retryable. `provider_errors[]` is not emitted for map
failures.

## Structured extraction

`POST /v1/extract` accepts `schema` (JSON Schema object or boolean schema),
`prompt`, and `extraction_depth`. `GET /v1/extract` accepts `prompt`,
`extraction_depth`, and `schema` as a URL-encoded raw JSON string. Invalid
`schema` JSON, or a scalar, array, or null `schema`, returns `400
invalid_request` with `param: schema` before calling extractors. A valid
schema/prompt request with no configured capable extractor returns `503
no_providers`. MCP `extract_url` accepts the same `schema`, `prompt`, and
`extraction_depth` fields.

Extract and map validate targets before any provider call. URLs must be
http(s) without credentials; literal private, loopback, link-local,
unspecified, and multicast IPs and `localhost`/`*.localhost` hosts are
rejected with `400 invalid_request` unless `TRELLIS_ALLOW_PRIVATE_IPS=true`.
URL validation errors set `param: urls` for batch extraction and `param: url`
for single extraction or map. Native extraction still performs its own DNS and
dial-time private-address and domain checks.

## Provider error codes

<a id="invalid_request"></a><a id="authentication_failed"></a><a id="permission_denied"></a><a id="quota_exceeded"></a><a id="rate_limited"></a><a id="not_found"></a><a id="timeout"></a><a id="canceled"></a><a id="upstream_unavailable"></a><a id="circuit_open"></a><a id="no_usable_content"></a><a id="no_results"></a><a id="extract_failed"></a><a id="not_configured"></a><a id="unknown"></a>

Each provider error's `docs_url` points to this page with its code as the
fragment, for example
`https://github.com/jveko/trellis/blob/main/docs/errors.md#rate_limited`.

| Code | Meaning | Retryable |
|---|---|---|
| `invalid_request` | Provider rejected request fields or limits (HTTP 400/422) | no |
| `authentication_failed` | Missing, invalid, or revoked API key (401) | no |
| `permission_denied` | Key scope, plan, or account restriction (403) | no |
| `quota_exceeded` | Credits, plan, or usage quota exhausted (402/432/433/terminal 429) | no |
| `rate_limited` | Rate, concurrency, or capacity limit (429/434) | yes |
| `not_found` | Provider endpoint or resource missing (404) | no |
| `timeout` | Request timed out (408/504 or context deadline) | yes |
| `canceled` | Caller canceled the request | no |
| `upstream_unavailable` | Provider 5xx or transient failure | yes |
| `circuit_open` | Circuit breaker open after repeated failures | yes |
| `no_usable_content` | Empty, anti-bot, or too-short extraction content, or no usable map URLs | no |
| `no_results` | Provider returned zero results (counted as a failure so search fallback continues) | conditional |
| `extract_failed` | All extractors failed for one URL (see `attempts`) | conditional |
| `not_configured` | Provider has no API key or is disabled | no |
| `unknown` | Unclassified failure; inspect `detail` and server logs | no |

Terminal quota bodies on HTTP 429 (`quota_limited`, `spend_cap_exceeded`,
`index_daily_limit`, `daily research index limit`) map to `quota_exceeded` and
are not retryable. Native extraction's `blocked private address` and
disallowed-domain failures classify as non-retryable `invalid_request` with
hints pointing to `TRELLIS_ALLOW_PRIVATE_IPS` or
`TRELLIS_NATIVE_ALLOWED_DOMAINS`, instead of `unknown`.

## Rate limits, cooldowns, and retries

Bundled adapters treat each API key as a separate account. A 429 or 434
response, or a key-scoped credit-exhaustion status (402/432/433), cools only
the selected key and rotates to the next ready key; it does not cool the whole
provider pool. Provider-wide cooldown is an opt-in adapter setting that
bundled adapters leave off for ordinary 429 handling. A few terminal responses
can still request a provider-wide cooldown through the terminal-cooldown hook,
such as Epochal 403.

Cooldown length for a cooled key is resolved in this order:

1. `Retry-After`, as delta seconds or an HTTP date.
2. An alternate reset header when the adapter configures one, such as You.com's
   Unix-epoch `X-RateLimit-Reset`.
3. A retry hint inside the response envelope or body.
4. The adapter's default cooldown, which is short and provider-specific.
5. A generic 60s fallback.

Header and response-hint cooldowns are capped at 10 minutes. When every key in
a pool is cooling, the client waits for the earliest cooldown only when the
caller's deadline leaves enough time to wait, retrying up to three
rate-limit rounds. Otherwise the call returns the rate-limit failure so
routing can fall back to another provider. Terminal quota errors are not
retried.

Only credential or auth failures count as key strikes and apply the
exponential key cooldown (`2^fails` seconds). These include HTTP 401,
non-terminal 403 responses, and provider-classified auth failures such as Exa
`403 TEAM_BLOCKED`. After three strikes the key is disabled for
`TRELLIS_KEY_REENABLE_AFTER` (default 24h). A successful call clears strikes
and cooldown.

Provider outages rotate to another ready key with exponential backoff and do
not penalize the key. This applies to HTTP 5xx (including 503), 504, 408, and
transport or read failures. Extraction adapters stop on 408/504 so the request
fails over to the next provider immediately.

The circuit breaker opens after 5 consecutive provider faults: transport errors
and 5xx responses other than 503. HTTP 429, 402, 403, and client errors are
neutral and release a half-open probe. A 503 still rotates and retries keys
even though it does not open the breaker. An open breaker denies calls for 10
seconds and then allows one half-open probe.

## Admin API errors

`/v1/keys`, `/v1/keys/{id}`, `/v1/tokens`, `/v1/tokens/{id}`, `/v1/stats`,
and `/v1/errors` always require an active `admin` token, even when
`TRELLIS_REQUIRE_AUTH=false`. Missing or invalid tokens return `401
unauthorized` with `WWW-Authenticate: Bearer`; a valid `standard` token returns
`403 admin_required`. Admin calls share the token's RPM and daily limits (`429
rate_limited` or `quota_exceeded` with `Retry-After`). POST and PATCH require
`Content-Type: application/json`; DELETE carries no body. Admin mutations are
wrapped in cross-origin protection, and every admin response is
`Cache-Control: no-store`.
Admin errors use the standard envelope (`error` = `code`, `status`,
`request_id`, `retryable`) without `docs_url` or `hint` unless noted. Admin
validation and conflict codes are deterministic, so `retryable` is `false`
even at `503 unavailable`, `404`, or `409`.

`GET /v1/stats` and `GET /v1/errors` back the console's Stats and Request
errors views; the offline `trellisctl stats` and `trellisctl errors` commands
read the same SQLite data. `since` defaults to `24h`. `/v1/errors` accepts
`limit` 1-1000 and `status` as an exact 100-599 code or `4xx`/`5xx`.

`GET /v1/me` never enforces rate or daily limits. An anonymous request returns
`200` with `{authenticated:false, role:"", can_manage:false,
auth_required:...}`, even when auth is required. A supplied invalid or inactive
token returns `401 unauthorized`. A valid token returns its `role` and
`can_manage`.

| Code | HTTP status | Meaning |
| --- | ---: | --- |
| `admin_required` | 403 | Token is valid but not an active admin token. |
| `invalid_provider` | 400 | Provider does not accept stored API keys. |
| `invalid_key` | 400 | API key is empty, over 1024 bytes, or contains whitespace/control characters. |
| `invalid_label` | 400 | Key label is over 64 runes or contains control characters. |
| `invalid_name` | 400 | Token name is empty, over 64 runes, or contains control characters. |
| `invalid_role` | 400 | Token role is not `standard` or `admin`. |
| `invalid_limit` | 400 | `rpm_limit` or `daily_limit` is negative or above 1,000,000. |
| `invalid_request` | 400 | Missing required field (such as `active`) or unreadable request body. |
| `invalid_json` | 400 | Request body is not valid JSON. |
| `unsupported_media_type` | 415 | POST/PATCH `Content-Type` is not `application/json`. |
| `duplicate_key` | 409 | The same key already exists for that provider. |
| `env_managed_key` | 409 | Key matches an environment-provided key; remove the environment variable or disable the key instead of deleting it. |
| `env_managed_token` | 409 | Token is environment-managed (`source:"env"`); change or remove `TRELLIS_ADMIN_TOKEN` or `TRELLIS_ADMIN_TOKEN_FILE` and restart instead of disabling or deleting it. |
| `key_not_found` | 404 | No stored key with that ID. |
| `token_not_found` | 404 | No token with that ID. |
| `last_admin_token` | 409 | Disabling or deleting would leave no active admin token. |
| `cannot_modify_current_token` | 409 | Request is authenticated with the token it tried to disable or delete. |
| `payload_too_large` | 413 | Request body exceeds `TRELLIS_MAX_BODY_BYTES`. |
| `not_found` | 404 | Malformed admin resource ID, or admin API unavailable because the manager or guard is not wired. |
| `method_not_allowed` | 405 | Unsupported method for the admin route (`Allow` header set). |
| `internal_error` | 500 | Unhandled server error (logged with `request_id`; response sanitized). |

## MCP behavior

- Partial results return `isError: false` with typed `provider_errors[]`,
  `errors[]`, or `scraped_pages[]`.
- Expected failures return `isError: true` with:
  - one concise text line: `Error [code]: message [providers: ...] <retry
    marker> Upstream code: ... Param: ... Request ID: ... Docs: ...
    Hint: ...` (metadata segments appear only when present). The retry marker
    always matches `retryable`: `Retry after Ns.` when retryable with a
    positive delay, `Retryable.` when retryable without a delay, and `Not
    retryable.` otherwise. Deterministic codes including `invalid_request`,
    `invalid_cursor`, `cursor_expired`, `no_providers`, `not_found`,
    `synthesis_unavailable`, `unavailable`, and `internal_error` are not
    retryable; `internal_error` uses the hint `server error; do not retry
    automatically; check logs and trellis_health`.
  - JSON Schema argument validation failures use concise single-line messages
    (no raw schema dumps) and preserve `param`, `hint`, and the structured
    error object. Hints name the offending field or an allowed value and never
    suggest calling `tools/list`; string-or-array fields report that the value
    must be a string or an array of strings.
  - `structuredContent.error`: `{code,message,hint,retryable,
    retry_after_seconds,provider_errors,attempts,url_errors,upstream_code,
    request_id,param,docs_url}`
- `extract_url` all-URL failure returns the uniform typed error envelope:
  `isError: true` with `structuredContent.error` carrying aggregate `code`
  (`not_found` when every URL error is `not_found`, otherwise
  `provider_error`), `message`, `hint`, `retryable` (true if any URL error is
  retryable), `retry_after_seconds` (smallest positive delay), propagated
  metadata, and `url_errors[]` with each per-URL `extract.URLError` (including
  `attempts[]`). This payload validates against the published tool-error
  output schema; Markdown still shows the per-URL failure summary.
- `trellis_map` returns `extract.MapResponse` in `structuredContent`; failures
  return the typed error object above with `attempts[]` and provider metadata.
- Provider enums, examples, capability notes, and unknown-provider hints in
  tool input schemas come from the effective configured provider sets: search
  and map providers in priority order, and extract providers filtered by the
  `TRELLIS_EXTRACT_PRIORITY` allowlist with `native` always last. `auto` and
  `native` remain where applicable. Disabling or removing keys and the
  extract allowlist therefore change the published values.
- The effective sets are read live: admin key add/enable/disable/remove
  refreshes tools/list metadata on the next HTTP `/mcp` request. Stdio obtains
  the server at start and needs a restart to pick up configuration changes.
- Research continuations accept only `cursor` and an optional matching
  `query`; any other supplied field or a non-matching `query` returns
  `invalid_request` with the offending `param` and a continuation hint.
  Malformed, tampered, or wrong-secret cursors return `invalid_cursor`;
  expired cursors or missing snapshots return `cursor_expired`.
- Semantic validation errors carry `param` for the offending field (for
  example `query`, `cursor`, `mode`, `strategy`, `provider`, `providers`,
  `from_date`, `to_date`, `url`, `urls`, `max_page_chars`, or `synthesize`),
  and date fields reject non-calendar and reversed ranges before provider I/O.
- Tool descriptions state the error contract so agents inspect `code`, `hint`,
  `retryable`, `retry_after_seconds`, `upstream_code`, `request_id`, `param`,
  and `docs_url` instead of parsing prose. Timeout hints name only real
  controls for that tool; `provider` + non-empty `providers` conflicts return
  `invalid_request` with `param: providers`.

MCP telemetry maps tool errors to statuses matching the REST mapping for log
rows: 400 for validation, 429 for rate or quota errors, 502 for
`provider_error`, 503 for `no_providers`, `synthesis_unavailable`, or
`unavailable`, 504 for timeout or canceled, 410 for `cursor_expired`, and 500
for internal or unclassified failures. Schema-validation failures are concise
typed `invalid_request` tool errors recorded with `error_code: invalid_request`;
unknown tools and malformed JSON-RPC requests are client errors (`400
invalid_request`), not server failures.

See [api.md](api.md) for REST routes and payloads, [mcp.md](mcp.md) for tool
schemas, [configuration.md](configuration.md) for retry and key-pool settings,
and [architecture.md](architecture.md) for the request flows behind these
errors.
