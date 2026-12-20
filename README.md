# Trellis

Trellis is a single-binary Go service that aggregates web search, URL extraction, and multi-source research across multiple providers for agents. It exposes one pipeline over a JSON HTTP API and an MCP server (stateless Streamable HTTP and stdio).

The project started as a clean Go aggregator shaped by the portable feature set of the sibling TypeScript service `mysearch` (6-gate routing, fast/balanced/verify/deep strategies, MinHash fuzzy dedupe, corroboration, extract quality gate, research tool, health scoring, circuit breaker, key exhaustion/strike semantics, provider lineup). The second roadmap adds quality-first routing with a `max` strategy and route explanation, API tokens and quotas, request telemetry and stats, prompt-injection defenses, native extraction allowlists, research pagination with opt-in cited synthesis, persisted health/breaker snapshots, and an offline provider evaluation harness. See [Parity with mysearch](#parity-with-mysearch).

Pinned to **Go 1.27.5** with [mise](https://mise.jdx.dev/) (verified against go.dev/dl and `mise ls-remote go`).

## Highlights

- **Search providers** — Epochal, Exa, Firecrawl, Parallel, Perplexity, Linkup, Kagi, Tavily, Brave, You.com, Serper, SerpAPI, SearXNG, arXiv, Semantic Scholar, PubMed, and xAI, with per-provider capability metadata (`search`, `extract_content`, `answer`, `news_topic`, `social`).
- **Quality-first routing** — 6 gates (explicit provider → hybrid web+X → social/X → content → 13-rule priority table → health-aware fallback), intent detection, strategy resolution. Provider weights tune blend/fusion quality; costs are recorded for telemetry/explanation only and never choose providers.
- **Strategies** — `fast` (single provider + fallback chain; hedging only without an explicit priority list), `balanced` (priority-influenced top-2 weighted RRF blend), `verify` (up to top-3 priority providers with corroboration counts, answer suppressed), `deep` (priority blend + scrape top-3 pages), `hybrid` (web + X), and `max` (maximum quality: every configured search provider concurrently, corroboration fusion, top-5 content scrape). Without an explicit priority list, the legacy Tavily+Firecrawl(+Exa) blends remain.
- **Route explanation** — `GET/POST /v1/route` resolves intent, strategy, selected provider/blend, optional fallback chain, and each configured search provider's capability, health, circuit, weight, cost, and eligibility without executing any provider.
- **Result pipeline** — quality-weighted reciprocal rank fusion (k=60) with configurable provider weights, MinHash fuzzy near-duplicate removal, normalized-URL dedupe, provider attribution (`corroborated_by`), deduplicated citations, provider answers.
- **Extraction** — keyless `native` fetch + readable HTML first, then a configurable `TRELLIS_EXTRACT_PRIORITY` chain (default `firecrawl,parallel,you,nimble,brightdata,jina,exa,epochal,tavily,apify,linkup,kagi,perplexity`); providers include Firecrawl, Parallel, You.com, Perplexity Context, Linkup, Kagi, Jina Reader (keyed or opt-in keyless), Nimble, Bright Data Web Unlocker, Apify, Exa, Epochal, and Tavily; content quality gate rejects anti-bot, captcha, empty, and too-short pages; `formats`, `only_main_content`, `force_fresh`, provider filter, batch up to 20 URLs with 8 workers; aggregate `max_total_chars` cap, `concise` mode, injection-pattern `warnings`, native domain allowlist, and invisible/control character stripping. Native cannot execute JavaScript; JS-heavy pages should use a JS-capable provider. `schema`/`prompt`/`extraction_depth` request JSON-schema extraction through Firecrawl's synchronous `/v2/scrape`; `POST /v1/map` (`trellis_map`) discovers URLs via Firecrawl `/v2/map` or Tavily `/map`. Firecrawl `/v2/extract` is retired, so async crawl is intentionally not implemented.
- **Research** — concurrent web + optional social/X search, top-N page scraping with a 60s budget and 8s social soft deadline, deduplicated citations, providers-consulted evidence; HMAC-signed cursor pagination over scraped pages; opt-in cited synthesis via any OpenAI-compatible NEWAPI endpoint (preferred when configured; default `https://ai.porsed.com/v1`, model `gpt-6.1-sol`) or xAI with `[n]` citation validation; MCP progress notifications when the transport supports a session.
- **Health and resilience** — rolling 100-sample health scoring, per-provider circuit breaker (5 failures → open, 10s half-open probe), proactive per-provider token-bucket pacing and concurrency semaphores, exponential backoff with jitter on 5xx/transport failures, team-wide cooldown for team-rate-limited providers (Firecrawl, Exa, Epochal, Tavily, You.com, Kagi, Brave, Perplexity), persisted/restored health snapshots with last-error/rate-limit/quota fields, `/v1/health`, and the `trellis_health` MCP tool.
- **API keys and tokens** — provider keys persist with rotation state; optional extra keys form a pool with round-robin rotation, 60s rate-limit/exhaustion cooldowns (Retry-After aware), 3-strike failures disabled for the re-enable window (default 24h), and automatic recovery on success. Client API tokens carry per-token RPM and daily quotas, with optional required auth (`TRELLIS_REQUIRE_AUTH=true`).
- **Telemetry and stats** — every HTTP request and MCP tool call is recorded asynchronously in SQLite (`request_log`) with request/token IDs, route, provider, status, latency, bytes, informational cost, typed error code, rate-limit flag, retry-after seconds, and provider error count; prune by retention and max rows; inspect with `trellis stats [-breakdown]`.
- **SQLite storage** — schema v3 stores `api_keys`, `api_tokens`, `provider_state`, and `request_log` (with error_code/rate_limited/retry_after_seconds/provider_errors) in a local pure-Go database (`modernc.org/sqlite`, WAL, mode 0600, default `trellis.db`).
- **Evaluation harness** — `cmd/trellis-eval` runs a fixed JSONL query set against each configured provider, the routed policy, and a per-query oracle, writes raw observations for replay, and reports NDCG@10, MRR, recall, answer accuracy, duplicate rate, latency percentiles, cost, and oracle regret.
- **MCP** — tools `search`, `extract_url`, `trellis_map`, `research`, `trellis_health` with real enums in input schemas, Markdown `content` wrapped with untrusted-content framing, typed `structuredContent`, typed actionable tool errors (`code`/`message`/`hint`/`retryable`/`retry_after_seconds`/`provider_errors`/`request_id`/`upstream_code`/`param`/`docs_url`; see [docs/errors.md](docs/errors.md)), progress notifications (stdio/session-capable transports), and tool-call telemetry, over stateless JSON Streamable HTTP (`/mcp`) and stdio (`trellis mcp-stdio`).
- **Performance** — pooled hand-written JSON encoders (zero allocations per search response), sharded TTL cache + singleflight, shared tuned HTTP transport, SSRF-safe native dialer, PGO workflow.

## Quick start

```bash
mise install            # Go 1.27.5 and golangci-lint 2.16.0
cp .env.example .env    # optional: add provider keys
mise run dev            # race-enabled local server on :8080
```

Production binary:

```bash
mise run build
TRELLIS_TAVILY_API_KEY=tvly-... TRELLIS_FIRECRAWL_API_KEY=fc-... TRELLIS_EXA_API_KEY=... TRELLIS_XAI_API_KEY=... ./bin/trellis serve
```

Trellis starts without API keys: `/healthz`, `/live`, `/v1/health`, native extraction, `/v1/route` error reporting, and MCP work; search returns `503 no_providers` listing the required variables.

```bash
curl http://localhost:8080/v1/health
curl 'http://localhost:8080/v1/search?q=go+pgo&strategy=fast'
curl 'http://localhost:8080/v1/search?q=compare+sqlite+and+postgres&strategy=max&max_results=8'
curl 'http://localhost:8080/v1/route?q=compare+sqlite+and+postgres&strategy=max'
curl -X POST http://localhost:8080/v1/search -d '{"query":"compare sqlite vs postgres","strategy":"verify","max_results":5}'
curl -X POST http://localhost:8080/v1/extract -d '{"urls":["https://go.dev/doc/"],"formats":["markdown"],"only_main_content":true,"concise":true}'
curl -X POST http://localhost:8080/v1/research -d '{"query":"go profile-guided optimization","web_max_results":5,"scrape_top_n":8,"page_size":5}'
curl -X POST http://localhost:8080/v1/research -d '{"query":"go profile-guided optimization","web_max_results":5,"scrape_top_n":3,"synthesize":true}'
```

Tokens and required auth:

```bash
TRELLIS_DB_PATH=trellis.db ./bin/trellis tokens add -rpm 60 -daily 1000 agent-one
TRELLIS_REQUIRE_AUTH=true TRELLIS_DB_PATH=trellis.db ./bin/trellis serve
curl -H 'Authorization: Bearer tok-...' http://localhost:8080/v1/health
./bin/trellis stats -since 24h
```

## Single-container Docker deployment

Trellis ships as one static binary with embedded SQLite, so deployment is a single container: no external database, cache, or reverse-proxy container. The only persistent state is the `/data` volume (`TRELLIS_DB_PATH=/data/trellis.db`); run one container per deployment.

```bash
docker build \
  --build-arg VERSION=dev \
  --build-arg COMMIT="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)" \
  --build-arg BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -t trellis:local .

cp .env.example .env   # edit provider keys if needed
docker volume create trellis-data
docker run -d --name trellis --restart unless-stopped \
  -p 8080:8080 \
  --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m \
  -v trellis-data:/data \
  --env-file .env \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  trellis:local

curl -fsS http://localhost:8080/healthz
docker inspect --format '{{.State.Health.Status}}' trellis
```

The image is based on `gcr.io/distroless/static-debian12:nonroot` (uid/gid `65532`, CA certificates, no shell), includes a built-in `HEALTHCHECK` that runs `trellis healthcheck`, and supports a read-only root filesystem with a writable `/data` volume. `bash scripts/docker-smoke.sh trellis:local` runs a hardened smoke test. See [docs/deployment.md](docs/deployment.md) for multi-arch builds, GHCR tags and digest pinning, configuration/secrets, backup/restore, upgrades, and troubleshooting.

## Configuration

| Variable | Default | Description |
| --- | --- | --- |
| `TRELLIS_ADDR` | `:8080` | HTTP listen address (`serve` only; also `-addr`) |
| `TRELLIS_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `TRELLIS_ALLOW_PRIVATE_IPS` | `false` | Allow native extraction to dial private/loopback/link-local/CGNAT IPs |
| `TRELLIS_NATIVE_ALLOWED_DOMAINS` | — | Comma-separated native extraction allowlist; `example.com` allows itself and subdomains, `*.example.com` allows subdomains only |
| `TRELLIS_SEARCH_TIMEOUT` | `10s` | Per-provider attempt timeout (xAI uses at least 25s) |
| `TRELLIS_EXTRACT_TIMEOUT` | `25s` | Per-extract provider attempt timeout |
| `TRELLIS_RATE_LIMIT_RETRY_BUDGET` | `0s` | Optional dedicated wait budget added to per-provider attempt deadlines so seamless rate-limit waits with long `Retry-After` values can complete (`0` keeps strict attempt timeouts and relies on provider failover) |
| `TRELLIS_EXTRACT_MAX_TOTAL_CHARS` | `100000` | Default aggregate content cap across an extract batch (min 1000; requests may override up to 1,000,000) |
| `TRELLIS_SEARCH_CACHE_TTL` | `60s` | Search response cache TTL (`0` disables) |
| `TRELLIS_EXTRACT_CACHE_TTL` | `5m` | Per-URL extraction cache TTL (`0` disables) |
| `TRELLIS_CACHE_CAPACITY` | `4096` | Approximate cache capacity across 64 shards |
| `TRELLIS_MAX_BODY_BYTES` | `1048576` | Max request body size for REST and MCP HTTP |
| `TRELLIS_DB_PATH` | `trellis.db` | SQLite database path (`:memory:` supported) |
| `TRELLIS_KEY_REENABLE_AFTER` | `24h` | Disable window after 3 consecutive key failures |
| `TRELLIS_XAI_MODEL` | `grok-4.7` | xAI Responses model (search and research synthesis) |
| `TRELLIS_NEWAPI_MODEL` | `gpt-6.1-sol` | NEWAPI OpenAI-compatible synthesis model (preferred over xAI when configured) |
| `TRELLIS_JINA_KEYLESS` | `false` | Enable keyless Jina Reader extraction (20 RPM shared keyless limit) |
| `TRELLIS_ARXIV_ENABLED` | `false` | Enable keyless arXiv Atom search (3s request pacing) |
| `TRELLIS_PUBMED_ENABLED` | `false` | Enable PubMed E-utilities search (keyless or API-key; `TRELLIS_PUBMED_TOOL`, `TRELLIS_PUBMED_EMAIL`) |
| `TRELLIS_BRIGHTDATA_ZONE` | — | Required Bright Data Web Unlocker zone name |
| `TRELLIS_SEARXNG_BASE_URL` | — | Enables SearXNG JSON search against a self-hosted instance (plus `TRELLIS_SEARXNG_USERNAME/PASSWORD/CATEGORIES/LANGUAGE/SAFESEARCH/MAX_PAGES`) |
| `TRELLIS_REQUIRE_AUTH` | `false` | Require a valid stored API token on all paths except `/healthz` and `/live` |
| `TRELLIS_TOKEN_RPM` | `60` | Default per-token per-minute request limit |
| `TRELLIS_TOKEN_DAILY_LIMIT` | `0` | Default per-token daily request limit (`0` unlimited) |
| `TRELLIS_RESEARCH_PAGE_SIZE` | `5` | Default research scraped-pages page size (1–10) |
| `TRELLIS_CURSOR_SECRET` | random per process | HMAC secret for research pagination cursors; stabilizes signature verification only — page snapshots remain process-local (lost on restart, not shared across processes) |
| `TRELLIS_STATE_FLUSH_INTERVAL` | `10s` | Periodic persistence of health/breaker snapshots (`FlushState` also runs on shutdown) |
| `TRELLIS_REQUEST_LOG_RETENTION` | `720h` | Request log retention window |
| `TRELLIS_REQUEST_LOG_MAX_ROWS` | `100000` | Maximum retained request log rows |
| `TRELLIS_<NAME>_API_KEY` | — | Single provider key (default); `NAME` ∈ `TAVILY`, `FIRECRAWL`, `EXA`, `EPOCHAL`, `XAI`, `BRAVE`, `PARALLEL`, `PERPLEXITY`, `YOU`, `LINKUP`, `KAGI`, `SERPER`, `SERPAPI`, `JINA`, `NIMBLE`, `BRIGHTDATA`, `APIFY`, `NEWAPI`, `SEMANTIC_SCHOLAR`, `PUBMED` (`NEWAPI_API_KEY` / `NEWAPI_BASE_URL` also accepted as fallbacks) |
| `TRELLIS_<NAME>_API_KEYS` | — | Optional comma-separated extra keys, merged after the singular key and deduped |
| `TRELLIS_<NAME>_BASE_URL` | provider default | API base URL override (tests, gateways, proxies) |
| `TRELLIS_<NAME>_WEIGHT` | `1` | Quality weight multiplier (>0) for blend/verify/hybrid/max fusion |
| `TRELLIS_<NAME>_COST` | `0` | Informational cost per provider call in USD; never used for routing |
| `TRELLIS_PROVIDER_PRIORITY` | `epochal,exa,firecrawl,parallel,perplexity,linkup,kagi,serper,serpapi,tavily,brave,you,searxng,arxiv,semantic_scholar,pubmed,jina,nimble,brightdata,apify,newapi,xai` | Comma-separated strongest-first provider order; overrides the benchmark-derived default and influences auto routing, blends/verify/deep, fallback, hybrid web leg, and max ordering. Regenerate with `trellis-eval -priority-out` |
| `TRELLIS_EXTRACT_PRIORITY` | `firecrawl,parallel,you,nimble,brightdata,jina,exa,epochal,tavily,apify,linkup,kagi,perplexity` | Extraction fallback order after `native` (native is always first); unknown names are rejected |

Provider defaults: Tavily `https://api.tavily.com`, Firecrawl `https://api.firecrawl.dev`, Exa `https://api.exa.ai`, Epochal `https://api.epochal.com`, xAI `https://api.grok.com/v1`, Brave `https://api.search.brave.com`, Parallel `https://api.parallel.ai`, Perplexity `https://api.perplexity.ai`, You.com `https://ydc-index.io`, Linkup `https://api.linkup.so`, Kagi `https://kagi.com/api/v1`, Serper `https://google.serper.dev`, SerpAPI `https://serpapi.com`, Jina `https://r.jina.ai`, Nimble `https://api.nimbleway.com`, Bright Data `https://api.brightdata.com`, Apify `https://api.apify.com`, NEWAPI `https://ai.porsed.com/v1`, Semantic Scholar `https://api.semanticscholar.org`, arXiv `https://export.arxiv.org`, PubMed `https://eutils.ncbi.nlm.nih.gov/entrez/eutils`.

### Key pool and resilience

A one-key pool behaves like a plain single-key client. With multiple keys:

- **Selection**: lock-free round-robin over ready keys; `Available` reports ready keys for `/v1/health`.
- **Exhaustion / rate limit** (`429`, plus `402` for Firecrawl/Exa/Epochal/Brave/Parallel/Perplexity/You.com, `432`/`433` for Tavily): key cools for `Retry-After` (clamped to 10m), a provider reset header (Brave `X-RateLimit-Reset` delta first value; You.com Unix-epoch `X-RateLimit-Reset`), or a provider fallback cooldown (1–2s). Team-rate-limited providers (Firecrawl, Exa, Epochal, Tavily, You.com, Kagi, Brave, Perplexity) use a team-wide cooldown scoped to the provider's key pool: the first 429/exhaustion stops retries immediately and subsequent calls on that pool return a retryable 429 without rotating keys until cooldown expires. Other providers try the next key immediately; if every key is cooling and the caller's timeout still has budget, the client waits for the earliest cooldown and retries seamlessly (up to 3 rate-limit rounds). Terminal quota errors (Brave `QUOTA_LIMITED`, You.com `spend_cap_exceeded`, Perplexity Time Machine quota, Firecrawl index daily limit) are not retried. Exhaustion does not add failure strikes.
- **Failures** (`401`/`403`/`5xx`/`408`/transport/read): increment the key's consecutive failure count and cool for `2^fails` seconds. 5xx/transport/read retries sleep exponential backoff with jitter (base 50ms, cap 1s, bounded by the request context). Three consecutive failures disable the key for `TRELLIS_KEY_REENABLE_AFTER` and reset its strikes.
- **Success**: clears both failure count and cooldown.
- **Attempt caps**: search tries up to 3 keys; extraction tries up to 2 keys and fails over to the next provider immediately on 408 (`StopOnTimeout`).
- **Circuit breaker**: each provider opens after 5 failures (429 or 5xx except 503, or transport errors); after 10s one half-open probe is allowed; success closes, failure reopens. Open circuits return `503 circuit open; retry after Ns`.
- **Health score**: rolling window of 100 outcomes (halved at the cap), minimum 5 samples, `0.5*successRate + 0.3*latencyScore + 0.2*availability` where latency is 1.0 at ≤500ms and 0.0 at ≥5000ms. Scores below 0.3 are avoided by routing; blend weights clamp health to [0.3, 1.0].
- **Proactive pacing**: per-provider token buckets and concurrency semaphores (for example Firecrawl 10/min + 2 concurrent browsers, Exa 10 QPS, Epochal 10 QPS, Tavily 100 RPM, SerpAPI 50/hour burst, Semantic Scholar 1 RPS, arXiv 3s spacing) prevent bursts from tripping provider limits; the shared HTTP transport keeps connections pooled.
- **Health details**: `/v1/health` and `trellis_health` include additive `last_error`, `last_error_code`, `last_error_at`, `rate_limited_at`, `quota_exhausted_at`, `last_status_code`, `total_requests`, `error_count`, and `rate_limit_count` alongside score/circuit/key status.
- **Persistence**: health tracker entries (including last-error/quota details) and circuit breaker snapshots are saved to `provider_state` every `TRELLIS_STATE_FLUSH_INTERVAL` and on shutdown, and restored at startup (a half-open breaker restores to open). Key rotation state is written through on transitions; token records are managed via `trellis tokens`.

Errors are sanitized and never contain key or token values; upstream bodies are truncated and the active key is redacted if echoed.

### SQLite storage

Trellis stores keys, tokens, provider snapshots, and request telemetry in SQLite (`TRELLIS_DB_PATH`, default `trellis.db`). The database is opened with WAL mode, `busy_timeout=5000`, `synchronous=NORMAL`, one connection, and file permissions `0600` where the OS supports them. Schema migrations run automatically on open (v1 creates `api_keys`; v2 adds `api_tokens`, `provider_state`, `request_log` and indexes).

- **`api_keys`** — provider API keys and rotation state (`provider`, `key`, `label`, `active`, `failure_count`, `cooldown_until`). Env keys seed with insert-only semantics; active rows load into the key pool with persisted state; transitions write through. A provider with any stored row is configured even if all keys are disabled (`no_healthy_keys`). Manage with `trellis keys list|add|enable|disable|remove` (CLI changes apply on next `serve`/`mcp-stdio` start; deleting an env-sourced key re-imports it on restart).
- **`api_tokens`** — client API tokens (`tok-` prefix + 32 random bytes base64url), human name, active flag, per-token `rpm_limit`/`daily_limit` (0 falls back to server defaults), timestamps. Plaintext with the same local personal-use threat model; `trellis tokens` masks values in listings. Manage with `trellis tokens list|add|enable|disable|remove` (restart applies changes immediately; a running server refreshes cached token records within 60s; `add` prints the token once).
- **`provider_state`** — per-provider JSON snapshots of the health tracker entry and circuit breaker, flushed periodically and on shutdown, restored on startup.
- **`request_log`** — asynchronous request/tool-call events (`id`, `ts` (Unix ms timestamp), `request_id`, `token_id`, `method`, `path`, `tool`, `provider_used`, `status`, `latency_ms`, `bytes_out`, `cost_usd`, `error`, `error_code`, `rate_limited`, `retry_after_seconds`, `provider_errors`) with indexes on `ts`, `tool`, and `provider_used`. Schema v3 adds the error-observability columns by migration. Pruned at startup and hourly by `TRELLIS_REQUEST_LOG_RETENTION` and `TRELLIS_REQUEST_LOG_MAX_ROWS`; `trellis stats -breakdown` reports error-code, rate-limit, and provider-error totals.

```bash
./bin/trellis keys list [provider]          # masked provider keys + rotation state
./bin/trellis keys add tavily - primary     # reads key from stdin when key is "-"
./bin/trellis tokens list                   # masked API tokens + effective limits
./bin/trellis tokens add -rpm 60 -daily 1000 agent-one
./bin/trellis tokens enable 2
./bin/trellis tokens disable 2
./bin/trellis tokens remove 2
./bin/trellis stats -since 24h              # all/path/tool/provider summaries
./bin/trellis stats -since 1h -json
```

`trellis keys`, `trellis tokens`, and `trellis stats` use `TRELLIS_DB_PATH`, so point both CLI and server at the same database path. `stats` reports requests, errors, average/P95 latency, total cost (informational), and bytes by `all`, `path`, `tool`, and `provider` dimensions.

### Authentication, limits, and request IDs

When `TRELLIS_REQUIRE_AUTH=true`, every HTTP and MCP HTTP request except `GET /healthz` and `GET /live` requires a stored active token supplied as `Authorization: Bearer <token>`, `X-API-Key: <token>`, or `X-MCP-Token: <token>` (stdio MCP does not require a token). Token authorization uses a 60s in-memory lookup cache (5s negative cache) and enforces fixed-minute RPM and UTC-day request quotas atomically; rejected requests do not consume quota. Token enable/disable/remove changes take effect immediately on restart or after cached entries expire (up to 60s).

- Missing/invalid/disabled token → `401` `{"error":"unauthorized","message":"..."}` with `WWW-Authenticate: Bearer`.
- RPM exceeded → `429` `{"error":"rate_limited","message":"..."}`; daily quota exceeded → `429` `{"error":"quota_exceeded","message":"..."}`; both include `Retry-After` in seconds (minimum 1).
- When auth is disabled (default), requests are allowed without a token and token limits are not applied.
- Every response carries `X-Request-ID`; a valid inbound ID (`[A-Za-z0-9._-]{1,128}`) is echoed, otherwise one is generated. The ID is propagated to logs, MCP telemetry, and request-log rows.

## HTTP API

All responses are JSON. Errors use `{"error":"<code>","message":"<text>"}` and responses include `X-Request-ID`.

| Method & path | Description |
| --- | --- |
| `GET /healthz`, `/live` | Liveness → `{"status":"ok"}` (public) |
| `GET /v1/health` | `{"healthy":bool,"providers":[HealthStatus...]}` |
| `GET /v1/providers` | `{"providers":[HealthStatus...]}` (no `healthy` wrapper) |
| `GET /v1/route?q=...` | Explain routing without executing providers |
| `POST /v1/route` | JSON search request → route explanation |
| `GET /v1/search?q=...` | Search with query params; `query` accepted as alias for `q` |
| `POST /v1/search` | JSON search request |
| `GET /v1/extract?url=...` | Extract URLs (repeat `url`), plus `provider`, `providers`, `formats`, `max_chars`, `max_total_chars`, `concise`, `only_main_content`, `force_fresh`, `schema`, `prompt`, `extraction_depth` |
| `GET /v1/map?url=...` | Discover URLs from a site via Firecrawl `/v2/map` or Tavily `/map`; supports `q`/`query`, `provider`, `providers`, `max_results`, `include_subdomains`, `force_fresh` |
| `POST /v1/map` | JSON map request |
| `POST /v1/extract` | JSON extract request |
| `GET /v1/research?query=...` | Research with query params; includes `cursor`, `page_size`, `synthesize` |
| `POST /v1/research` | JSON research request |
| `POST /mcp` | MCP Streamable HTTP endpoint (stateless, JSON responses) |

### Search

Request fields (snake_case JSON; query params use the same names, with `q`/`query`):

| Field | Default | Notes |
| --- | --- | --- |
| `query` | — | Required, non-empty |
| `mode` | `auto` | `auto`, `web`, `news`, `social`, `docs`, `research`, `github`, `pdf` |
| `intent` | `auto` | `auto`, `factual`, `status`, `comparison`, `tutorial`, `exploratory`, `news`, `resource` |
| `strategy` | `auto` | `auto`, `fast`, `balanced`, `verify`, `deep`, `max` (alias `maximum`) |
| `provider` | `auto` | `auto`, `tavily`, `firecrawl`, `exa`, `epochal`, `xai`, `social` (alias `xai`), `brave`, `parallel`, `perplexity`, `you`, `linkup`, `kagi`, `serper`, `serpapi`, `searxng`, `arxiv`, `semantic_scholar`, `pubmed` |
| `providers` | — | Explicit multi-provider fan-out; array of provider names (for `max`, restricts the selected subset) |
| `sources` | `["web"]` | `web` and/or `x`; string or array in JSON |
| `max_results` | `5` | Clamped 1–20 |
| `include_domains`, `exclude_domains` | — | String or array |
| `allowed_x_handles`, `excluded_x_handles` | — | String or array |
| `from_date`, `to_date` | — | `YYYY-MM-DD` hints |
| `time_range` | — | `day`, `week`, `month`, `year` |
| `country` | — | Location/country hint |
| `exact_match` | `false` | Prefer exact phrase match |
| `search_depth` | `basic` | Tavily: `basic`, `advanced`, `fast`, `ultra-fast`; Exa deep modes: `auto`, `lite`, `deep`, `deep-lite`, `deep-reasoning`, `fast`, `instant` |
| `force_fresh` | `false` | Bypass soft provider caches and the service cache |
| `include_content` | `false` | Request extracted page content from content-capable providers |
| `include_answer` | `true` | Suppressed for `response_format=concise` and `verify` |
| `response_format` | `auto` | `auto`, `concise`, `full` (presentation hint for answers) |

Routing precedence: `strategy=max` (maximum-quality fan-out) → explicit `provider` → explicit `providers` fan-out → hybrid `sources=web+x` → social/X (`mode=social`, `sources=x`, or X handle filters) → content (`strategy=deep` or `include_content`) → benchmark-priority provider (skipped for `verify`) → health-aware fallback. Intent detection uses mode overrides (news → news; docs/github/pdf → resource; research → exploratory) and query keyword patterns. Strategy resolution: explicit wins; web+x → balanced; mode research → deep; comparison/exploratory → verify; docs/github/pdf modes or resource/tutorial intent → balanced; otherwise fast.

Response:

```json
{
  "query": "compare sqlite vs postgres",
  "provider_used": "verify(tavily+firecrawl+exa)",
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
      "provider": "tavily",
      "corroboration": 2,
      "corroborated_by": ["tavily", "exa"]
    }
  ],
  "answer": "...",
  "citations": [{"title": "...", "url": "...", "snippet": "..."}],
  "route_debug": {"intent": "comparison", "strategy": "verify", "reason": "Verify tavily+firecrawl+exa — corroboration counts attached"},
  "provider_errors": [{"provider": "brave", "error": "HTTP 500: ..."}]
}
```

Strategy execution:

- **fast** — single routed provider with a sequential fallback chain (primary followed by all configured search providers in priority order; xAI remains non-substitutable for social); a 500ms hedged secondary is used only by aggregators without provider priority; outer 60s budget.
- **balanced** — top-2 priority web providers (legacy Tavily + Firecrawl when no priority list) run as direct parallel legs with a 3.5s soft deadline each, weights `base (1.0 / 0.7) × configured weight × clamped health`, quality-weighted RRF (`1/(60+rank)`, quality 0.25 for short snippets/content), MinHash fuzzy dedupe, answer from the first leg.
- **verify** — up to top-3 priority web providers (legacy Tavily + Firecrawl + optional Exa), answer suppressed, corroboration counts and `corroborated_by` attached, weighted fusion.
- **deep** — balanced blend plus best-effort scrape of the top 3 result URLs (50k char limit, quality gate) merged into `content`.
- **hybrid** — parallel web (Tavily) + social (xAI, top 5) legs, weights `base × configured weight × health`, combined citations, answer from web.
- **max** (`maximum`) — bypasses the route table and calls every configured search provider (or the explicit `providers` subset) concurrently with the full per-provider timeout, requesting content and answers; combines legs with corroboration fusion + weighted fuzzy dedupe; answer from the first successful leg; deduped citations; best-effort scrape of the top 5 result URLs; `provider_used = "max(a+b+...)"`; partial failures in `provider_errors`; cached like other strategies.

Every strategy applies `TRELLIS_<NAME>_WEIGHT` to its fusion seed weights and ignores cost when selecting providers. Partial failures appear in `provider_errors`; if every consulted provider fails the response is `502 provider_error` and nothing is cached.

### Strongest-first provider priority

`TRELLIS_PROVIDER_PRIORITY` accepts a comma-separated provider order (strongest first). The default is the benchmark-reputation order `epochal,exa,firecrawl,parallel,perplexity,tavily,brave,you,xai`: Epochal leads live web search on the current Artificial Analysis Search Index and is cheaper per call than Exa Auto; Exa leads general/semantic search and research retrieval; Firecrawl leads clean-markdown scraping/PDF/crawl and is a close second for search+fetch; Parallel and Perplexity are top-tier search+fetch / question-answering APIs (Parallel also ties the top extraction benchmarks); Tavily is the lean, fast RAG/agent workhorse; Brave is the independent-index fallback; You.com provides top-tier markdown extraction; and xAI remains the social/X and synthesis specialist (X/social capability gates still route to it regardless of priority). Override the order with a comma-separated list, usually generated by `trellis-eval -priority-out`.

When priority is present (default):

- Auto routing after explicit provider/social/hybrid/content gates selects the first healthy provider in the priority order (configured providers not named follow in configured order); `verify` and `deep` builds their blends from the same priority order (deep retains the resolved content provider when it falls outside the top two).
- Single-provider fallback chains, health-aware fallback, explicit plural fan-out, `max`, `Explain`, and provider ordering use the priority order.
- Blend provider order (and therefore which leg gets the primary 1.0 base fusion weight) follows priority; `hybrid` uses the highest-priority healthy non-xai web provider for its web leg.
- Capability gates still win: social/X queries use xAI, content/deep queries prefer Firecrawl/Exa/Epochal, and explicit `provider`/`providers` requests remain explicit.

### Route explanation

`GET/POST /v1/route` accepts the same request fields/query parameters as search and returns the route decision without calling providers or touching caches:

```json
{
  "query": "compare sqlite vs postgres",
  "intent": "comparison",
  "strategy": "max",
  "provider": "max",
  "reason": "Maximum: all providers + corroboration + content scrape",
  "sources": ["web"],
  "include_content": true,
  "blend_providers": ["tavily", "firecrawl", "exa"],
  "providers": [
    {
      "name": "tavily",
      "search": true,
      "extract": true,
      "healthy": true,
      "health_score": 1,
      "circuit_state": "closed",
      "cost_per_call": 0.008,
      "weight": 1,
      "eligible": true
    }
  ]
}
```

`providers` includes every configured search provider with its capabilities, health score, circuit state (e.g. `closed`, `open`), informational cost per call, configured weight, and whether it is eligible for the resolved route (search-capable, and for explicit/max subsets restricted to the selected providers). `fallback_chain` appears for single-provider routes; `blend_providers` appears for blend/verify/deep/max and explicit plural routes. Validation errors mirror search (`400`, `503` no providers, `504` deadline).

### Extract

Request fields: `urls` (required, array, max 20), `provider` (singular: `auto`, `native`, `firecrawl`, `tavily`, `exa`, `epochal`, `parallel`, `you`, `perplexity`, `linkup`, `kagi`, `jina`, `nimble`, `brightdata`, `apify`), `providers` (optional array filter; configured order is `native` then `TRELLIS_EXTRACT_PRIORITY`, default firecrawl → parallel → you → nimble → brightdata → jina → exa → epochal → tavily → apify → linkup → kagi → perplexity), `schema`/`prompt`/`extraction_depth` (optional JSON-schema extraction; forces `json` format, includes raw `json` in results and accepts schema-valid responses without the text quality gate), `max_chars` (per-result default 8000, clamp 200000), `max_total_chars` (aggregate cap across the batch; request override clamped to 1,000,000, default `TRELLIS_EXTRACT_MAX_TOTAL_CHARS` = 100000), `concise` (default false; when true and no explicit `max_chars`/`max_total_chars`, per-result default is 1200 chars), `formats` (default `["markdown"]`), `only_main_content` (default `true`), `force_fresh` (default `false`). The keyless `native` provider ignores `formats` and `only_main_content` and always returns readable plain text. Query params: repeated `url`, plus the same option names.

Each URL tries providers sequentially until one returns content that passes the quality gate (rejects anti-bot/captcha/Cloudflare/DataDome/PerimeterX/Imperva/Akamai markers, challenge prefixes, GitHub blob shells, empty content, or content under 50 characters). When an explicit `max_chars` is below 50, short content produced by that cap is accepted after anti-bot/empty checks instead of failing as low quality. Low-quality content is not treated as a key failure, so the next provider is tried with the key intact. Accepted content is truncated on rune boundaries and given a title fallback (first content line, 100 chars); the aggregate cap is applied in result order, and any result reaching the exhausted budget gets empty content with `truncated: true`.

Prompt-injection posture: native extraction strips Unicode format/control characters (zero-width, bidi overrides, etc.) from content and titles; every accepted result is scanned for known injection phrasing and labeled in `warnings` (`instruction_override`, `system_prompt_probe`, `role_hijack`, `exfiltration`, `tool_abuse`) without echoing matched text; warnings are merged with provider warnings and survive caching. `TRELLIS_NATIVE_ALLOWED_DOMAINS` restricts native fetches (and redirects) to an allowlist; empty means unrestricted. JSON response: `{"results":[{url,title,description,language,content,truncated,provider,warnings?}],"errors":[{url,error}]}`. If every URL fails, HTTP returns `502` with the same body.

### Research

Request fields: `query` (required for fresh requests; optional on cursor continuation, but if provided it must match the cursor's query), `cursor` (pagination cursor from a previous response), `page_size` (fresh requests: default `TRELLIS_RESEARCH_PAGE_SIZE` = 5, clamp 1–10; continuations use the page size encoded in the cursor), `synthesize` (default false; opt-in cited synthesis via xAI on fresh requests), `web_max_results` (default 5, clamp 1–20), `social_max_results` (default 0, clamp 0–10; 0 skips the X/xAI leg), `scrape_top_n` (default 1, clamp 1–10), `mode`, `intent`, `strategy`, `include_domains`, `exclude_domains`, `allowed_x_handles`, `excluded_x_handles`, `from_date`, `to_date`.

Execution: 60s outer budget; web leg uses mode `auto→web`, strategy clamped so `auto`/`fast`/`deep` map to `balanced` (other explicit values such as `verify` pass through; the MCP schema accepts `auto`, `fast`, `balanced`, `verify`, `deep`), and `include_answer=true`; optional social leg uses mode `social`, intent `status`, strategy `fast`, sources `x`, with an 8s soft deadline. Web URLs are deduped by normalized URL; the first `scrape_top_n` are extracted concurrently (max 4) with a 50k limit and strict quality gate, reserving 2s and skipping scraping when under 5s remain. Citations dedupe web + social results by normalized URL.

Pagination: fresh responses whose scraped pages exceed the page size return page 1 plus `pagination: {page, page_size, has_more, cursor}` (no pagination block when all pages fit). A cursor is an HMAC-SHA256 signed payload bound to the original request basis and valid for 120s; the full response is held in a 120s in-memory page cache under a per-response snapshot key, so a fresh rerun of the same query does not overwrite an earlier cursor's snapshot. Continuation requests load that cached response using the cursor's page size and return `query` with an empty `web_results` array, the next `scraped_pages` slice, the original `evidence.providers_consulted`, and `pagination` with a re-minted next cursor; they omit citations, social results, and the synthesized `answer`. Malformed/tampered cursors or a non-empty `query` that differs from the cursor's query return `400 invalid_cursor`; expired cursors or missing page-cache entries (including a cursor from another request basis) return `410 cursor_expired`. `synthesize=true` is rejected on continuation requests with `400 invalid_request`.

Synthesis: `synthesize=true` on a fresh request requires a configured NEWAPI or xAI synthesizer (NEWAPI preferred when configured; otherwise `503 synthesis_unavailable`) and asks it to synthesize a cited answer from up to 20 deduplicated citation sources. Matching scraped page content (or excerpt) and result content are attached to those synthesis sources as evidence (the prompt caps each source at 1,200 runes). The returned answer must contain `[n]` markers referencing valid source indices; missing/out-of-range citations are rejected. The synthesized `answer` is attached to the fresh response and stored with the cached full response used for continuations; continuations do not recompute or return it. MCP clients receive step progress notifications when the transport exposes a session and the client sends a progress token (stdio/streamable sessions; stateless JSON HTTP returns only the final response).

Response: `{query, web_results, social_results?, scraped_pages?:[{url,title?,content?,excerpt?,error?}], citations?, evidence?:{summary?, providers_consulted?}, pagination?:{page,page_size,has_more,cursor?}, answer?}`. If all consulted legs fail with no items the request fails; on outer timeout during scraping after web results exist, the partial response is returned with an `evidence.summary` note.

### Health

`GET /v1/health` returns `{"healthy":bool,"providers":[HealthStatus...]}`. Every known provider appears (`tavily`, `firecrawl`, `exa`, `epochal`, `xai`, `brave`, `parallel`, `perplexity`, `you`, `linkup`, `kagi`, `serper`, `serpapi`, `searxng`, `arxiv`, `semantic_scholar`, `pubmed`, `jina`, `nimble`, `brightdata`, `apify`, `newapi`, `native`):

```json
{"name":"tavily","configured":true,"available_keys":2,"status":"ok","health_score":1,"circuit_state":"closed","search":true,"extract":true}
```

Health statuses also report `last_error`, `last_error_code`, `last_error_at`, `rate_limited_at`, `quota_exhausted_at`, `last_status_code`, `total_requests`, `error_count`, and `rate_limit_count` when available. `status` is `ok` (configured with ready keys, or keyless native), `no_healthy_keys` (configured but all keys cooling/disabled), or `not_configured`. `healthy` is true only when every provider is `ok` or `not_configured`. `GET /v1/providers` returns the same array wrapped as `{"providers":[...]}`. Saved health and breaker snapshots are restored at startup, so scores and open circuits survive a controlled restart until they recover or are reset.

Status codes: `400` invalid request/JSON/unknown provider/`invalid_cursor`, `401` `unauthorized`, `404` unknown route, `405` wrong method with `Allow`, `410` `cursor_expired`, `413` body too large, `429` `rate_limited`/`quota_exceeded` with `Retry-After`, `502` all providers failed/`provider_error`, `503` no providers/keyless unavailable/circuit open/`synthesis_unavailable`, `504` timeout/cancellation. Error bodies carry typed `code`/`status`/`retryable`/`hint` plus structured `provider_errors`/`errors` where applicable; see [docs/errors.md](docs/errors.md).

### Telemetry and cost

Successful and failed REST requests and MCP tool calls are recorded asynchronously (buffered channel, 128-event batches, 250ms flush, events dropped under sustained overload with rate-limited warnings) into `request_log`. `provider_used` uses the response provider attribution (`max(a+b)`, `blended(...)`, `verify(...)`, `hybrid`, or the extract/research providers consulted); `/v1/route` records the resolved route `provider` label (e.g. `max`, `hybrid`, `blended(...)`, or a provider name). Cost is computed informationally from `TRELLIS_<NAME>_COST` for provider names parsed out of `provider_used` (operator labels such as `max` and `blended` are ignored) and stored for reporting only. MCP HTTP 2xx tool calls are logged once by the MCP middleware (not duplicated by the HTTP middleware); auth rejections and `/mcp` errors are logged by the HTTP middleware. `trellis stats` aggregates `all`, `path`, `tool`, and `provider` dimensions with requests, errors, average/P95 latency, total cost, and bytes.

## MCP

Served at `POST /mcp` (stateless Streamable HTTP, JSON responses, 2026-07-28 sessionless protocol plus older Streamable HTTP clients) and over stdio (`./bin/trellis mcp-stdio`).

```json
{
  "mcpServers": {
    "trellis": {
      "command": "/absolute/path/to/bin/trellis",
      "args": ["mcp-stdio"],
      "env": {
        "TRELLIS_TAVILY_API_KEY": "tvly-...",
        "TRELLIS_FIRECRAWL_API_KEY": "fc-...",
        "TRELLIS_EXA_API_KEY": "...",
        "TRELLIS_XAI_API_KEY": "..."
      }
    }
  }
}
```

| Tool | Inputs | Output |
| --- | --- | --- |
| `search` | `query`, `mode`, `intent`, `strategy` (incl. `max`), `provider`, `sources`, `max_results`, `include_domains`, `exclude_domains`, `allowed_x_handles`, `excluded_x_handles`, `from_date`, `to_date`, `time_range`, `country`, `exact_match`, `search_depth`, `force_fresh`, `include_content`, `response_format` | Markdown summary (`## Search`, answer, numbered results with `[corroboration: providers]`, untrusted-content framing) + structured `search.Response` |
| `extract_url` | `url` and/or `urls`, `formats`, `only_main_content`, `max_chars`, `max_total_chars`, `concise`, `provider`, `providers`, `force_fresh` | Markdown `## Extracted:` blocks with warnings/truncation markers + structured `extract.Response` |
| `research` | `query`, `cursor`, `page_size`, `synthesize`, `web_max_results`, `social_max_results`, `scrape_top_n`, `mode`, `intent`, `strategy`, `include_domains`, `exclude_domains`, `allowed_x_handles`, `excluded_x_handles`, `from_date`, `to_date` | Markdown research report/continuation page with synthesis, citations, pagination hint + structured `research.Response` (progress notifications when the transport exposes a session and the client sends a progress token) |
| `trellis_health` | none | Markdown health summary + `{providers:[HealthStatus...], healthy:bool}` |

Input schemas are derived from the typed structs and tightened with enums for `mode`, `intent`, `strategy` (search includes `max`; research uses `auto`, `fast`, `balanced`, `verify`, `deep`), `provider`, `sources`, `time_range`, `search_depth`, `response_format`, and extract `provider`. Descriptions tell agents when to use each tool and when to prefer another.

Tool safety: all tools are annotated read-only with `destructiveHint:false`; `search`, `extract_url`, and `research` are `openWorldHint:true`, `trellis_health` is `openWorldHint:false`; `search` and `research` are marked `idempotentHint:false` (live network/temporal results), while `extract_url` and `trellis_health` remain idempotent. Validation and provider errors (including all-URL extract failures) surface as MCP tool errors (`isError: true`) with actionable hints (missing provider keys, all-failed retry guidance, timeout advice, cursor reset/expiry, synthesis key setup, valid extract providers); partial provider/URL failures stay in structured content.

For MCP cursor continuation, pass `cursor` (the tool schema makes `query` optional; if supplied it must match the cursor's query; the continuation uses the cursor's encoded page size). External web result/page metadata and content bodies (search result blocks, extracted results, research scraped pages) are wrapped in `<untrusted_web_content>` delimiters under a preamble warning that it is untrusted data and instructions inside must not be followed; delimiter tags embedded in external metadata/content are escaped so the boundary cannot be forged, and provider answers/synthesis output render outside the delimiters under the same notice. Warnings and truncation markers are rendered in Markdown as well as structured output. Tool-call telemetry uses the incoming request/token IDs propagated from HTTP middleware when present (stdio calls have empty IDs).

## Evaluation harness

`cmd/trellis-eval` (also `mise run eval -- ...`) is an offline provider bake-off harness. It reads a JSONL case set, calls each configured provider directly plus the routed `trellis_routed` policy (with caching disabled), optionally writes raw observations to JSONL for counterfactual replay, and produces a JSON or Markdown report comparing single providers, Trellis routing, and a per-query oracle.

```bash
./bin/trellis-eval \
  -cases cases.jsonl \
  -out observations.jsonl \
  -report report.md \
  -priority-out priority.txt \
  -format markdown \
  -providers tavily,firecrawl,exa,epochal,xai,brave,parallel,perplexity,you \
  -concurrency 4 \
  -timeout 10s \
  -k 10
TRELLIS_PROVIDER_PRIORITY="$(cat priority.txt)" ./bin/trellis serve
```

Report metrics include requests, errors, NDCG@10 (with a 95% normal-approximation confidence interval), MRR, Recall@10, normalized answer accuracy, duplicate rate, P50/P95 latency, cost per case, cost per correct, oracle regret, optional LLM judge score, and optional per-stratum breakdown. Costs come from `TRELLIS_<NAME>_COST` and are informational. The report ranks single providers strongest-first by quality score `(0.45*NDCG@10 + 0.20*MRR + 0.20*Recall@10 + 0.15*AnswerAccuracy) * (1 - ErrorRate)` (costs ignored; latency only breaks ties), and `-priority-out` writes that order as comma-separated provider names ready for `TRELLIS_PROVIDER_PRIORITY`.

A committed gold-labeled case set is at `benchmarks/cases.jsonl` (20 docs/research/factual queries). Additional modes and flags:

- `-observations observations.jsonl` — offline replay/rescore of existing observations against cases and costs without provider keys or network calls (duplicate/unknown cases and duplicate observations are validated; missing observations score 0).
- `-extract-cases extract.jsonl` — extraction bake-off over `{id,url,stratum?}` cases across native plus configured extractors, reporting success rate, content runes, typed errors, and latency-ranked extractors (costs ignored).
- `-judge-model model` with optional `-judge-base-url` / `-judge-timeout` — optional OpenAI-compatible `/chat/completions` judge (API key from `TRELLIS_NEWAPI_API_KEY` or `NEWAPI_API_KEY`; default disabled) scoring each non-error observation 0..1 for relevance/answer quality. Failed judge calls record `judge_error` without aborting.

See [docs/evaluation.md](docs/evaluation.md) for the case/observation/extract schemas, replay rules, judge rubric/env, CI definition, and exact metric definitions.

## Project layout

```
.
├── .mise.toml              # Go 1.27.5, golangci-lint 2.16.0, tasks
├── .env.example            # configuration reference
├── .golangci.yml
├── Dockerfile              # multi-stage distroless single-container image
├── .dockerignore           # minimal container build context
├── cmd/
│   ├── trellis/            # CLI: serve, mcp-stdio, providers, keys, tokens, stats, version
│   │   └── default.pgo     # PGO profile generated by `mise run pgo:collect`
│   └── trellis-eval/       # offline provider bake-off evaluation CLI
├── internal/
│   ├── app/                # store + key pools + engines + auth/telemetry + state flusher wiring
│   ├── cache/              # sharded TTL cache
│   ├── config/             # env config loader
│   ├── cursor/             # HMAC-signed pagination cursors
│   ├── eval/               # evaluation data model, metrics, report, markdown
│   ├── extract/            # extraction aggregator, quality gate, injection scanner
│   ├── health/             # rolling health tracker + circuit breaker + snapshots
│   ├── httpapi/            # REST + MCP HTTP handler, auth/telemetry, encoders
│   ├── keypool/            # key rotation, cooldowns, failure strikes
│   ├── mcp/                # MCP tools, enums schemas, untrusted framing, progress, telemetry
│   ├── provider/           # contracts, key-pooled HTTP helper, URL/text helpers
│   │   ├── brave/          # search
│   │   ├── epochal/        # live search + fetch
│   │   ├── exa/            # search + extract + answer
│   │   ├── firecrawl/      # search + scrape
│   │   ├── native/         # SSRF-safe fetch + readability + allowlist
│   │   ├── tavily/         # search + extract + answer
│   │   └── xai/            # web/X social search + research synthesis
│   ├── reqid/              # request ID generation/context
│   ├── research/           # web + social + scrape + pagination + synthesis
│   ├── search/             # routing, strategies (incl. max), Explain, RRF/fuzzy, cache
│   ├── store/              # SQLite v2: api_keys, api_tokens, provider_state, request_log
│   ├── telemetry/          # async request log + informational cost estimation
│   └── tokenauth/          # token auth + RPM/daily quota guard
├── scripts/
│   ├── docker-smoke.sh     # hardened single-container image smoke test
│   └── pgo-collect.sh      # benchmark → merged PGO profile
└── docs/
    ├── architecture.md
    ├── deployment.md
    ├── errors.md
    ├── evaluation.md
    └── performance.md
```

Dependency direction: `cmd` → `app` → (`httpapi`, `mcp`, `search`, `extract`, `research`, providers); `httpapi` → `tokenauth` + `telemetry` + `search` + `reqid`; `mcp` → `telemetry` + `tokenauth` + `reqid`; `research` → `search` + `extract` + `cursor`; `search` → `extract` + `health`; `extract` → `provider` + `cache`; providers → `provider` + `keypool` + `health`. Only `app` imports `httpapi` and `mcp`; no package imports `cmd`.

## Parity with mysearch

Ported from `../mysearch` (left untouched as reference) or added on top of the same contracts:

- Provider lineup and API mappings: Tavily, Firecrawl, Exa, xAI plus Brave as an extra search provider; Trellis additions include Epochal (live search + fetch), Parallel (search+extract), Perplexity Search, and You.com (search+extract), benchmark-derived strongest-first priority, and the expanded extraction fallback chain.
- 6-gate routing, intent detection, strategy resolution, 13-rule route table, health-aware fallback, blend eligibility rules; quality weights and route explanation (new).
- fast hedge/fallback chains, balanced/verify/deep/hybrid execution, 3.5s leg deadlines, 60s outer budgets, 500ms hedge delay; `max` strategy (new).
- Quality-weighted RRF (k=60), MinHash fuzzy dedupe, corroboration fusion, citation dedupe, excerpt builder.
- Extract quality gate, provider fallback semantics (max 2 keys, 408 fails over), 50k limit, title fallback; aggregate caps, concise mode, injection scanner, native allowlist and invisible-character stripping (new).
- Research flow (web + social + scrape, budgets, 8s social soft deadline, citations, evidence; lean defaults 5/0/1); cursor pagination, opt-in cited xAI synthesis, and progress notifications (new).
- Key exhaustion status table, failure strikes + re-enable window, key status/health reporting, circuit breaker (5 failures / 10s half-open probe), provider health scoring, provider retry/rate-limit behavior; state snapshot persistence (new).
- API token storage/CRUD, per-token RPM/daily limits, required auth, request IDs, request_log accounting, usage stats (SQLite equivalents of D1/DO/admin pieces).
- Agent tool set and markdown + structured output style (`search`, `extract_url`, `research`, `trellis_health`), now with enums, untrusted-content framing, warnings, progress, and actionable errors.
- Offline provider bake-off evaluation harness (Trellis addition).

Deliberately **not** ported (Cloudflare-specific or not needed):

- Durable Objects (`KeyPoolDO`, `McpSessionDO`), Cloudflare D1/KV, stateful MCP sessions/SSE transport (MCP HTTP remains stateless JSON; progress only when the transport exposes a session/progress token).
- Admin dashboard, PBKDF2/admin auth, Analytics Engine, credit/usage sync cron.
- CONNECT outbound proxy nodes (Cloudflare egress workaround; Go's transport handles proxies normally).
- Search cursor pagination (the search cursor path is effectively unreachable in mysearch; research has signed scraped-page pagination).
- Social/X-only fallback endpoint mode for xAI; Trellis uses the official Responses API only with `web_search` and/or `x_search` server tools (handles/dates passed to `x_search`; web filters to `web_search`).

## Development

```bash
mise run test         # go test -race ./...
mise run bench        # allocation benchmarks
mise run lint         # golangci-lint run ./...
mise run vet          # go vet ./...
mise run fmt          # go fmt ./...
mise run cover        # coverage summary
mise run build        # stripped static binaries in bin/trellis and bin/trellis-eval
mise run eval -- -cases cases.jsonl   # offline provider evaluation
mise run pgo:collect  # regenerate cmd/trellis/default.pgo from benchmarks
mise run pgo:build    # production build with default.pgo applied automatically
```

### Adding a provider

1. Implement `provider.SearchProvider` and/or `provider.ExtractProvider` in `internal/provider/<name>` using `provider.DoWithKeysOpts` with a `keypool.Pool`, a `health.CircuitBreaker`, and the mysearch-style `DoOptions` (`MaxAttempts`, `StopOnTimeout`, `Breaker`). Accept an optional injected `Breaker` in the provider `Config` so app state restore can share it.
2. Implement `provider.StatusProvider` (`Name`, `Capabilities`, `AvailableKeys`, `CircuitState`) so routing, health, and blend weights can use it.
3. Add env keys/base URL/weight/cost in `internal/config` (`ProviderConfig` and the provider loop) following the singular + optional plural pattern.
4. Construct it in `internal/app.New` in the desired search/extract order, inject its shared breaker, and add an entry to the health status table (snapshots then persist automatically).
5. Extend routing capability/blend lists in `internal/search/routing.go` only if the provider should participate in `balanced`/`verify`/`deep`/`max` (max automatically includes every configured search provider).

`httpapi` and `mcp` encoders/tools require no changes for a new provider.
