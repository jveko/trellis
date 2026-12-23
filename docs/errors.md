# Error contract for agents

Trellis errors are designed to be explicit, typed, and actionable for both REST
clients and MCP agents. The contract is additive: existing `error` strings and
HTTP status codes are preserved, while typed metadata is added alongside them.

## Top-level HTTP error envelope

```json
{
  "error": "provider_error",
  "code": "provider_error",
  "message": "all search providers failed: tavily: HTTP 429 rate limit exceeded — ...",
  "status": 502,
  "retryable": true,
  "retry_after_seconds": 27,
  "request_id": "req-7f3c2a",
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
| `status` | HTTP status (matches the response). |
| `retryable` | Always emitted. Whether retrying the same request can succeed. |
| `retry_after_seconds` | Optional earliest plausible retry delay (minimum across provider failures with a positive retry delay). Whenever it is present and positive, the response also sets the HTTP `Retry-After` header to the same integer seconds (without overwriting an existing header). |
| `request_id` | Same value as the `X-Request-ID` response header (inbound ID when valid, else generated). |
| `param` | Optional request parameter associated with the failure when the provider names one. |
| `upstream_code` | Optional provider-specific error code (such as `RATE_LIMIT`). |
| `docs_url` | Optional documentation link for the error code. |
| `hint` | Optional imperative next step for an agent. |
| `provider_errors` | Optional typed per-provider failures for search/research all-failed responses. |
| `attempts` | Optional typed attempt list for `map` all-failed responses (`provider.ErrorInfo` items). |

`application/json` is retained for backward compatibility. Partial-success
responses (`200`) keep `provider_errors[]`, `errors[]`, and typed fields.
`Retry-After` is set on search/extract/research/map error envelopes, auth
rate-limit/quota responses, and all-provider failure paths whenever a positive
`retry_after_seconds` is known.

## Provider error items

`search` `provider_errors[]` and `research` `provider_errors[]`:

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

`extract` per-URL `errors[]` add `url` and `attempts[]` (the typed
`provider.ErrorInfo` list for every extractor tried; each attempt may include
`upstream_code`, `request_id`, `param`, and `docs_url`). If no URL succeeds, the
body also carries the top-level error envelope fields (`error`, `code`,
`message`, `status`, `hint`, `retryable`, `retry_after_seconds`,
`request_id`).

`extract` results include `json` as a raw JSON value (not a quoted string) when
a schema/prompt extraction returns structured output.

Research `scraped_pages[]` failures include `error`, `error_code`,
`error_hint`, `retryable`, and `retry_after_seconds`.

## Map endpoint errors

`POST /v1/map` and `GET /v1/map` return `{url, provider, results:[{url,title,description}]}`.
A missing/invalid URL or unknown provider returns `400 invalid_request`; no
configured map provider returns `503 no_providers`; nil mapper returns `503
unavailable`. When every map provider fails the response is `502 provider_error`
with top-level `attempts[]` carrying the typed attempt list (`provider`, `code`,
`hint`, `detail`, `retryable`, `retry_after_seconds`, `status_code`,
`upstream_code`, `request_id`, `param`, `docs_url`), plus top-level `retryable`,
`retry_after_seconds` (and `Retry-After` header), `hint`, and `request_id`.
`provider_errors[]` is not emitted for map failures.

## Structured extraction

`POST /v1/extract` accepts `schema` (JSON schema object/raw), `prompt`, and
`extraction_depth`; `GET /v1/extract` accepts `prompt`, `extraction_depth`, and
`schema` as a URL-encoded raw JSON string. Invalid `schema` JSON returns `400
invalid_request` before calling extractors. MCP `extract_url` accepts the same
`schema`, `prompt`, and `extraction_depth` fields.

## Provider error codes

<a id="invalid_request"></a><a id="authentication_failed"></a><a id="permission_denied"></a><a id="quota_exceeded"></a><a id="rate_limited"></a><a id="not_found"></a><a id="timeout"></a><a id="canceled"></a><a id="upstream_unavailable"></a><a id="circuit_open"></a><a id="no_usable_content"></a><a id="no_results"></a><a id="extract_failed"></a><a id="not_configured"></a><a id="unknown"></a>

| Code | Meaning | Retryable |
|---|---|---|
| `invalid_request` | Provider rejected request fields/limits (HTTP 400/422) | no |
| `authentication_failed` | Missing/invalid/revoked API key (401) | no |
| `permission_denied` | Key scope, plan, or account restriction (403) | no |
| `quota_exceeded` | Credits/plan/usage quota exhausted (402/432/433/terminal 429) | no |
| `rate_limited` | Rate/concurrency/capacity limit (429/434) | yes |
| `not_found` | Provider endpoint/resource missing (404) | no |
| `timeout` | Request timed out (408/504/context deadline) | yes |
| `canceled` | Caller canceled request | no |
| `upstream_unavailable` | Provider 5xx/transient failure | yes |
| `circuit_open` | Circuit breaker open after failures | yes |
| `no_usable_content` | Empty, anti-bot, or too-short extraction content / no usable map URLs | no |
| `no_results` | Provider returned zero results (counted as a failure so search fallback continues) | conditional |
| `extract_failed` | All extractors failed for one URL (see `attempts`) | conditional |
| `not_configured` | Provider has no API key / disabled | no |
| `unknown` | Unclassified failure; inspect `detail`/logs | no |

## Automatic rate-limit handling

On HTTP 429 (and Tavily 434), Trellis rotates to ready keys first. If all keys
are cooling and the caller's timeout has remaining budget, it waits for the
earliest cooldown and retries up to 3 rounds seamlessly. Cooldowns use
`Retry-After` or You.com's Unix-epoch `X-RateLimit-Reset`; otherwise providers
get a 60s fallback cooldown (clamped to 10m). Terminal quota errors (You.com
`spend_cap_exceeded`, Firecrawl index daily limit, and provider quota statuses)
and `402` credit exhaustion are not retried. Team-rate-limited providers
(Firecrawl, Exa, Epochal, Tavily, You.com) cool the whole provider key pool on
the first 429/exhaustion so concurrent callers stop retrying until the cooldown
expires.

Only credential/auth failures (`401`, non-terminal `403`, provider
`AuthFailure`) count as key strikes and apply the exponential key cooldown.
Provider outages (`5xx` except `503`, `504`, `408`, transport/read errors)
rotate to another ready key and retry with backoff without penalizing the key.
The circuit breaker likewise opens only on transport errors and `5xx` except
`503`; `429`/`402`/`403` responses are neutral and release any half-open probe.

## Admin API errors

`/v1/keys`, `/v1/keys/{id}`, `/v1/tokens`, `/v1/tokens/{id}`, `/v1/stats`, and
`/v1/errors` always require
an active `admin` token, even when `TRELLIS_REQUIRE_AUTH=false`: missing or
invalid tokens return `401 unauthorized` (+ `WWW-Authenticate: Bearer`), and a
valid `standard` token returns `403 admin_required`. Admin calls share the
token's RPM/daily limits (`429 rate_limited` / `quota_exceeded` with
`Retry-After`). POST/PATCH require `Content-Type: application/json`; admin
mutations are wrapped in cross-origin protection, and every admin response is
`Cache-Control: no-store`. Admin errors use the standard envelope (`error` =
`code`, `status`, `request_id`) without `docs_url`/`hint` unless noted.
`GET /v1/stats` and `GET /v1/errors` back the console's admin-only Stats and
Request errors views (and the optional offline `trellisctl stats|errors` reads
the same SQLite data); `since` defaults to `24h`, and `/v1/errors` accepts
`limit` 1–1000 and `status` as an exact 100–599 code or `4xx`/`5xx`.

`GET /v1/me` never enforces rate/daily limits: an anonymous request (even when
auth is required) returns `200` with `{authenticated:false, role:"",
can_manage:false, auth_required:...}`; a supplied invalid/inactive token returns
`401 unauthorized`; a valid token returns its `role` and `can_manage`.

| Code | HTTP status | Meaning |
| --- | ---: | --- |
| `admin_required` | 403 | Token is valid but not an active admin token |
| `invalid_provider` | 400 | Provider does not accept stored API keys |
| `invalid_key` | 400 | API key is empty, over 1024 bytes, or contains whitespace/control characters |
| `invalid_label` | 400 | Key label is over 64 runes or contains control characters |
| `invalid_name` | 400 | Token name is empty, over 64 runes, or contains control characters |
| `invalid_role` | 400 | Token role is not `standard` or `admin` |
| `invalid_limit` | 400 | `rpm_limit`/`daily_limit` is negative or above 1,000,000 |
| `invalid_request` | 400 | Missing required field (e.g. `active`), or unreadable request body |
| `invalid_json` | 400 | Request body is not valid JSON |
| `unsupported_media_type` | 415 | POST/PATCH `Content-Type` is not `application/json` |
| `duplicate_key` | 409 | The same key already exists for that provider |
| `env_managed_key` | 409 | Key matches an environment-provided key; remove the env var or disable the key instead of deleting it |
| `env_managed_token` | 409 | Token is env-managed (`source:"env"`); change or remove `TRELLIS_ADMIN_TOKEN`/`TRELLIS_ADMIN_TOKEN_FILE` and restart instead of disabling/deleting it |
| `key_not_found` | 404 | No stored key with that ID |
| `token_not_found` | 404 | No token with that ID |
| `last_admin_token` | 409 | Disabling/deleting would leave no active admin token |
| `cannot_modify_current_token` | 409 | Request is authenticated with the token it tried to disable or delete |
| `payload_too_large` | 413 | Request body exceeds `TRELLIS_MAX_BODY_BYTES` |
| `not_found` | 404 | Malformed admin resource ID, or admin API unavailable (manager/guard not wired) |
| `method_not_allowed` | 405 | Unsupported method for the admin route (`Allow` header set) |
| `internal_error` | 500 | Unhandled server error (logged with `request_id`; response sanitized) |

## MCP behavior

- Partial results return `isError: false` with typed `provider_errors[]` /
  `errors[]` / `scraped_pages[]`.
- Expected failures return `isError: true` with:
  - one concise text line: `Error [code]: message [providers: ...] Retry after Ns. Upstream code: ... Param: ... Request ID: ... Docs: ... Hint: ...` (metadata segments appear only when present)
  - `structuredContent.error`: `{code,message,hint,retryable,retry_after_seconds,provider_errors,attempts,upstream_code,request_id,param,docs_url}`
- `extract_url` all-URL failure keeps its `extract.Response` in
  `structuredContent` (including typed `errors[]` and `attempts[]`).
- `trellis_map` returns `extract.MapResponse` in `structuredContent`; failures
  return the typed error object above with `attempts[]` and provider metadata.
- Tool descriptions state the error contract so agents can inspect `code`,
  `hint`, `retryable`, `retry_after_seconds`, `upstream_code`, `request_id`,
  `param`, and `docs_url` instead of parsing prose.
