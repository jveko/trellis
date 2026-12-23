# Trellis

Trellis is a single-binary Go service that aggregates web search, URL extraction, and research across multiple providers for agents. It exposes one pipeline over a JSON HTTP API and an MCP server (stateless Streamable HTTP and stdio).

The project started as a clean Go aggregator shaped by the portable feature set of the sibling TypeScript service `mysearch` (5-gate routing, fast/balanced/verify/deep strategies, MinHash fuzzy dedupe, corroboration, extract quality gate, research tool, health scoring, circuit breaker, key exhaustion/strike semantics, provider lineup). The second roadmap adds quality-first routing with a `max` strategy and route explanation, API tokens and quotas, request telemetry and stats, prompt-injection defenses, native extraction allowlists, research pagination, persisted health/breaker snapshots, and an offline provider evaluation harness. See [Parity with mysearch](#parity-with-mysearch).

Pinned to **Go 1.27.5** with [mise](https://mise.jdx.dev/) (verified against go.dev/dl and `mise ls-remote go`).

## Highlights

- **Search providers** — Epochal, Exa, Firecrawl, Parallel, Tavily, You.com, and arXiv (keyless, opt-in), with registry capability metadata (`search`, `extract_content`, `answer`, `news_topic`, plus per-operation feature flags). Extraction adds keyless `native` and Jina Reader.
- **Quality-first routing** — one priority planner over the provider registry: explicit provider, content/answer capability gates, strategy resolution, and health-aware fallback. Provider weights tune blend/fusion quality; costs are recorded for telemetry/explanation only and never choose providers.
- **Strategies** — `fast` (single provider + priority fallback chain), `balanced` (top-2 priority weighted RRF blend), `verify` (up to top-3 priority providers with corroboration counts, answer suppressed), `deep` (priority blend + scrape top-3 pages), and `max` (every configured search provider concurrently, corroboration fusion, top-5 content scrape). arXiv is not an automatic fallback/blend/max member; it is used only when explicitly requested or when it is the sole configured search provider.
- **Route explanation** — `GET/POST /v1/route` resolves intent, strategy, selected provider/blend, optional fallback chain, and each configured search provider's capability, health, circuit, weight, cost, and eligibility without executing any provider.
- **Result pipeline** — quality-weighted reciprocal rank fusion (k=60) with configurable provider weights, then MinHash fuzzy near-duplicate removal, then truncation to `max_results`; normalized-URL dedupe, provider attribution (`corroborated_by`), deduplicated citations, and the first non-empty answer from answer-capable providers.
- **Extraction** — configured paid extractors first in the `TRELLIS_EXTRACT_PRIORITY` allowlist order (default `firecrawl,parallel,you,exa,epochal,tavily,jina`), then keyless `native` fetch + HTML text extraction as a last-resort fallback; providers include Firecrawl, Parallel, You.com, Exa, Epochal, Tavily, and Jina Reader (keyed or opt-in keyless). Capability negotiation hard-gates `schema`/`prompt`/`json` to capable providers (Firecrawl for schema/prompt) and reports soft capability gaps as warnings instead of silently ignoring them. Content quality gate rejects anti-bot, captcha, empty, and too-short pages; `formats`, `only_main_content`, `force_fresh`, provider filter, batch up to 20 URLs with 8 workers; aggregate `max_total_chars` bounds both content and JSON, `concise` mode, injection-pattern `warnings`, native domain allowlist, and invisible/control character stripping. Map discovery uses registry map order (`firecrawl`, `tavily`) with host-scope filtering and fallback on empty results. Native cannot execute JavaScript; JS-heavy pages should use a JS-capable provider.
- **Research** — web search (including provider answer and citations when returned) plus top-N page scraping with a 60s budget, deduplicated citations, providers-consulted evidence with partial markers, per-page provider/truncation/warning metadata, provider error lists, and HMAC-signed cursor pagination with total counts; MCP progress notifications when the transport supports a session. Research synthesis is not configured: `synthesize=true` returns `503 synthesis_unavailable` before any provider call.
- **Health and resilience** — rolling 100-sample health scoring, per-provider circuit breaker (5 provider faults → open, 10s half-open probe), proactive per-provider token-bucket pacing and concurrency semaphores scaled by the pool's key count (capped at 8× and 64 concurrent), exponential backoff with jitter on 5xx/transport failures without striking keys, per-key 429/credit cooldown with rotation, persisted/restored health snapshots with last-error/rate-limit/quota fields, ready checks that treat open circuits and exhausted quotas as unhealthy, `/v1/health`, and the `trellis_health` MCP tool.
- **API keys and tokens** — provider keys persist with rotation state; optional extra keys form a pool with round-robin rotation, 60s rate-limit/exhaustion cooldowns (Retry-After aware), 3 auth-failure strikes disabled for the re-enable window (default 24h), and automatic recovery on success. Client API tokens carry per-token RPM and daily quotas, roles (`standard`/`admin`), and optional required auth (`TRELLIS_REQUIRE_AUTH=true`). An env-managed admin token (`TRELLIS_ADMIN_TOKEN` or `TRELLIS_ADMIN_TOKEN_FILE`, source `env`) bootstraps the console on first boot and cannot be disabled/deleted via the admin API/UI (`409 env_managed_token`); the console manages provider keys and tokens live via `/v1/keys`, `/v1/tokens`, `/v1/stats`, and `/v1/errors`.
- **Telemetry and stats** — every HTTP request and MCP tool call is recorded asynchronously in SQLite (`request_log`) with request/token IDs, route, provider, status, latency, bytes, informational cost, error message, typed error code, rate-limit flag, retry-after seconds, provider error count, and compact provider failure details; failed/degraded requests also emit one structured `slog` line, with provider retry/cooldown/circuit events and per-attempt logs available at debug level; prune by retention and max rows; inspect admin-only Stats and Request errors views in the console (`GET /v1/stats`, `GET /v1/errors`) or offline with optional `trellisctl stats|errors`.
- **SQLite storage** — schema v6 stores `api_keys`, `api_tokens` (with `standard`/`admin` role and `source` `env`/`managed`), `provider_state`, and `request_log` (with error message, error_code, rate_limited, retry_after_seconds, provider_errors, provider_error_details) in a local pure-Go database (`modernc.org/sqlite`, WAL, mode 0600, default `trellis.db`).
- **Evaluation harness** — `cmd/trellis-eval` runs a fixed JSONL query set against each configured provider, the routed policy, and a per-query oracle, writes raw observations for replay, and reports NDCG@10, MRR, recall, answer accuracy, duplicate rate, latency percentiles, cost, and oracle regret.
- **MCP** — tools `search`, `extract_url`, `trellis_map`, `research`, `trellis_health` with real enums in input schemas, Markdown `content` wrapped with untrusted-content framing, typed `structuredContent`, typed actionable tool errors (`code`/`message`/`hint`/`retryable`/`retry_after_seconds`/`provider_errors`/`request_id`/`upstream_code`/`param`/`docs_url`; see [docs/errors.md](docs/errors.md)), progress notifications (stdio/session-capable transports), and tool-call telemetry, over stateless JSON Streamable HTTP (`/mcp`) and stdio (`trellis mcp-stdio`).
- **Performance** — pooled hand-written JSON encoders (zero allocations per search response), sharded TTL cache + singleflight, shared tuned HTTP transport, SSRF-safe native dialer, PGO workflow.

## Quick start

```bash
mise install            # Go 1.27.5, golangci-lint 2.16.0, and Node 24
cp .env.example .env    # optional: add provider keys
mise run dev            # race-enabled local server on :8080
```

Open `http://localhost:8080` for the embedded web console: search, extract, research, site mapping, route explanation, and provider health in one browser UI. The console is served by the same single binary; no Node runtime is needed in production.

Production binary (no subcommand; `trellis` with no arguments serves, configured only by environment variables):

```bash
mise run build
TRELLIS_ADMIN_TOKEN=tok-... \
TRELLIS_EPOCHAL_API_KEY=... TRELLIS_EXA_API_KEY=... TRELLIS_FIRECRAWL_API_KEY=fc-... TRELLIS_TAVILY_API_KEY=tvly-... \
./bin/trellis
```

Generate an admin token (`tok-` + base64url of exactly 32 random bytes, 47 chars total):

```bash
python3 -c 'import base64,os; print("tok-"+base64.urlsafe_b64encode(os.urandom(32)).decode().rstrip("="))'
```

Trellis starts without API keys: `/healthz`, `/live`, `/v1/health`, native extraction, `/v1/route` error reporting, and MCP work; search returns `503 no_providers` listing the required variables. Open `http://localhost:8080`, click Unlock, paste the admin token, and manage provider keys, client tokens, Stats, and Request errors in the console.

```bash
curl http://localhost:8080/v1/health
curl 'http://localhost:8080/v1/search?q=go+pgo&strategy=fast'
curl 'http://localhost:8080/v1/search?q=compare+sqlite+and+postgres&strategy=max&max_results=8'
curl 'http://localhost:8080/v1/route?q=compare+sqlite+and+postgres&strategy=max'
curl -X POST http://localhost:8080/v1/search -d '{"query":"compare sqlite vs postgres","strategy":"verify","max_results":5}'
curl -X POST http://localhost:8080/v1/extract -d '{"urls":["https://go.dev/doc/"],"formats":["markdown"],"only_main_content":true,"concise":true}'
curl -X POST http://localhost:8080/v1/research -d '{"query":"go profile-guided optimization","web_max_results":5,"scrape_top_n":8,"page_size":5}'
curl -X POST http://localhost:8080/v1/research -d '{"query":"go profile-guided optimization","web_max_results":5,"scrape_top_n":3}'
```

Admin bootstrap and required auth (env-first; the admin token is declarative and managed from env on every boot):

```bash
# Put the token in the environment, or point TRELLIS_ADMIN_TOKEN_FILE at a
# mounted secret file (mutually exclusive; file contents are whitespace-trimmed).
TRELLIS_ADMIN_TOKEN=tok-... TRELLIS_REQUIRE_AUTH=true ./bin/trellis
curl -H 'Authorization: Bearer tok-...' http://localhost:8080/v1/health
# Create a standard token in the console (or POST /v1/tokens) and use it with clients.
```

`trellis` has no `serve`, `keys`, `tokens`, `stats`, `errors`, or `providers` subcommands: the server binary serves by default and keeps `healthcheck`, `mcp-stdio`, `version`, and `help`. Optional offline administration lives in the separate `trellisctl` binary (`mise run build` builds `bin/trellisctl`; not shipped in the container image). It opens SQLite directly (single-writer), so stop the server before running it against the database; changes apply on the next server start (newly added tokens work on first presentation). For example:

```bash
TRELLIS_DB_PATH=trellis.db ./bin/trellisctl keys list
TRELLIS_DB_PATH=trellis.db ./bin/trellisctl tokens list
TRELLIS_DB_PATH=trellis.db ./bin/trellisctl stats -since 24h
TRELLIS_DB_PATH=trellis.db ./bin/trellisctl errors -since 24h -limit 20
```

## Web console

The browser console at `/` is a Vite+ (VoidZero) and React + TypeScript app in `web/`, built with TanStack Router, TanStack Query, and TanStack Form. Its production bundle is embedded into the Go binary from `internal/webui/dist` and served without a separate web server.

- **Views:** Search (strategy, mode, provider, filters, answer, citations, corroboration, provider coverage, cURL export, route handoff), Extract (multi-URL, fallback chain, reader/raw/JSON views, warnings, per-URL attempts), Research (cited brief, scraped pages, signed-cursor pagination, evidence), Map (URL inventory with client filter and Extract handoff), Route (eligibility, health, circuit, weight, cost, and Search handoff), Providers (health summary, key availability, circuit state, requests, errors, plus live admin provider-key management: add, enable/disable, remove), API tokens (admin token list, create with one-time reveal, enable/disable, revoke, and a rotation helper for the current non-env token), Stats (admin-only summary with error-code, rate-limit, and provider-error breakdowns), and Request errors (admin-only failed/degraded request log with filters).
- **Auth:** `/`, `/assets/*`, `/favicon.svg`, `/site.webmanifest`, and `/robots.txt` are public so the console shell can load. First-boot guidance is env-first: set `TRELLIS_ADMIN_TOKEN` or `TRELLIS_ADMIN_TOKEN_FILE`, start the server, then unlock the console with that admin token. When `TRELLIS_REQUIRE_AUTH=true`, the console prompts for an API token, verifies it against `GET /v1/health`, and keeps it in browser `localStorage`; every regular `/v1/*` and `/mcp` request remains behind `tokenauth.Guard`. The console reads role and admin capability from `GET /v1/me` (`authenticated`, `role`, `can_manage`, `auth_required`): management controls render only for `can_manage`, non-admins can unlock an admin token in place, and `/v1/keys`, `/v1/tokens`, `/v1/stats`, and `/v1/errors` always require an active admin token (401 during management returns the unlock prompt, 403 means not admin). Env-managed tokens (`source:"env"`) are read-only in the UI: change or remove the env var and restart; enable/disable/delete returns `409 env_managed_token`.
- **Connect panel:** the sidebar Connect dialog shows the current base URL, MCP Streamable HTTP + stdio client config, REST cURL examples, and an Access tab with the stored token's role and a Forget-token control.
- **Security:** embedded assets are served with a self-only Content-Security-Policy, immutable cache headers for hashed assets, `nosniff`, `Referrer-Policy: no-referrer`, and `X-Frame-Options: DENY`. Remote images inside extracted markdown are not rendered; markdown is sanitized and rendered without raw HTML.

Frontend development (Vite+ CLI `vp`, with `/v1` and `/mcp` proxied to `:8080`):

```bash
mise run ui:install     # npm ci in web/
mise run ui:dev         # Vite+ dev server on :5173
mise run ui:check       # Oxfmt + Oxlint + type-aware checks
mise run ui:build       # typecheck + production bundle into internal/webui/dist
```

`mise run build` and `mise run build:release` rebuild the console before the Go binaries. `internal/webui/dist` is committed so plain `go build` and GoReleaser jobs keep producing a single binary without a Node toolchain. The Docker build ignores that committed bundle and rebuilds the console from `web/` in a Node 24 stage before compiling the Go binary.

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

The image is based on `gcr.io/distroless/static-debian12:nonroot` (uid/gid `65532`, CA certificates, no shell), has `ENTRYPOINT ["/usr/local/bin/trellis"]` with no `CMD` (the container serves with no arguments; `TRELLIS_ADDR` controls the listen address), builds only `./cmd/trellis` (no `trellisctl` in the image), includes a built-in `HEALTHCHECK` that runs `trellis healthcheck`, and supports a read-only root filesystem with a writable `/data` volume. Set `TRELLIS_ADMIN_TOKEN` (or mount a secret and set `TRELLIS_ADMIN_TOKEN_FILE`) in the env file/mount to bootstrap admin access, then open the console. The multi-stage Docker build compiles the console in Node 24, embeds the fresh bundle in the Go binary, then discards the build stages, so the final image stays distroless and Node-free. `bash scripts/docker-smoke.sh trellis:local` runs a hardened smoke test covering the console shell, API, and env-admin bootstrap with required auth. See [docs/deployment.md](docs/deployment.md) for multi-arch builds, GHCR tags and digest pinning, configuration/secrets, backup/restore, upgrades, and troubleshooting.

## Configuration

| Variable | Default | Description |
| --- | --- | --- |
| `TRELLIS_ADDR` | `:8080` | HTTP listen address (env only) |
| `TRELLIS_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `TRELLIS_LOG_FORMAT` | `text` | Log output format (`text` or `json`) |
| `TRELLIS_SHUTDOWN_TIMEOUT` | `5s` | Graceful HTTP shutdown timeout |
| `TRELLIS_ALLOW_PRIVATE_IPS` | `false` | Allow native extraction to dial private/loopback/link-local/CGNAT IPs |
| `TRELLIS_NATIVE_ALLOWED_DOMAINS` | — | Comma-separated native extraction allowlist; `example.com` allows itself and subdomains, `*.example.com` allows subdomains only |
| `TRELLIS_SEARCH_TIMEOUT` | `10s` | Per-provider attempt timeout |
| `TRELLIS_EXTRACT_TIMEOUT` | `25s` | Per-extract provider attempt timeout |
| `TRELLIS_RATE_LIMIT_RETRY_BUDGET` | `0s` | Optional dedicated wait budget added to per-provider attempt deadlines so seamless rate-limit waits with long `Retry-After` values can complete (`0` keeps strict attempt timeouts and relies on provider failover) |
| `TRELLIS_EXTRACT_MAX_TOTAL_CHARS` | `100000` | Default aggregate content cap across an extract batch (min 1000; requests may override up to 1,000,000) |
| `TRELLIS_SEARCH_CACHE_TTL` | `60s` | Search response cache TTL (`0` disables) |
| `TRELLIS_EXTRACT_CACHE_TTL` | `5m` | Per-URL extraction cache TTL (`0` disables) |
| `TRELLIS_CACHE_CAPACITY` | `4096` | Approximate cache capacity across 64 shards |
| `TRELLIS_MAX_BODY_BYTES` | `1048576` | Max request body size for REST and MCP HTTP |
| `TRELLIS_DB_PATH` | `trellis.db` | SQLite database path (`:memory:` supported) |
| `TRELLIS_KEY_REENABLE_AFTER` | `24h` | Disable window after 3 consecutive key failures |
| `TRELLIS_JINA_KEYLESS` | `false` | Enable keyless Jina Reader extraction (20 RPM shared keyless limit) |
| `TRELLIS_ARXIV_ENABLED` | `false` | Enable keyless arXiv Atom search (3s request pacing) |
| `TRELLIS_ADMIN_TOKEN` | — | Bootstrap/admin token in `tok-` + base64url(32 bytes) format (47 chars); mutually exclusive with `TRELLIS_ADMIN_TOKEN_FILE`; declarative on every boot as an active admin with source `env`; visible in container inspect, so prefer the file variant in production |
| `TRELLIS_ADMIN_TOKEN_FILE` | — | Path to a file containing the admin token (read at startup, whitespace-trimmed; mutually exclusive with `TRELLIS_ADMIN_TOKEN`); suitable for a mounted secret |
| `TRELLIS_REQUIRE_AUTH` | `false` | Require a valid stored API token on all paths except `/healthz`, `/live`, and `/v1/me`; `/v1/keys`, `/v1/tokens`, `/v1/stats`, and `/v1/errors` always require an active admin token |
| `TRELLIS_TOKEN_RPM` | `60` | Default per-token per-minute request limit |
| `TRELLIS_TOKEN_DAILY_LIMIT` | `0` | Default per-token daily request limit (`0` unlimited) |
| `TRELLIS_RESEARCH_PAGE_SIZE` | `5` | Default research scraped-pages page size (1–10) |
| `TRELLIS_CURSOR_SECRET` | random per process | HMAC secret for research pagination cursors; stabilizes signature verification only — page snapshots remain process-local (lost on restart, not shared across processes) |
| `TRELLIS_STATE_FLUSH_INTERVAL` | `10s` | Periodic persistence of health/breaker snapshots (`FlushState` also runs on shutdown) |
| `TRELLIS_REQUEST_LOG_RETENTION` | `720h` | Request log retention window |
| `TRELLIS_REQUEST_LOG_MAX_ROWS` | `100000` | Maximum retained request log rows |
| `TRELLIS_<NAME>_API_KEY` | — | Single provider key (default); `NAME` ∈ `EPOCHAL`, `EXA`, `FIRECRAWL`, `PARALLEL`, `TAVILY`, `YOU`, `JINA` |
| `TRELLIS_<NAME>_API_KEYS` | — | Optional comma-separated extra keys, merged after the singular key and deduped |
| `TRELLIS_<NAME>_BASE_URL` | provider default | API base URL override (tests, gateways, proxies) |
| `TRELLIS_<NAME>_WEIGHT` | `1` | Quality weight multiplier (>0) for blend/verify/max fusion |
| `TRELLIS_<NAME>_COST` | `0` | Informational cost per provider call in USD; never used for routing |
| `TRELLIS_PROVIDER_PRIORITY` | `epochal,exa,firecrawl,parallel,tavily,you,arxiv` | Comma-separated strongest-first order of search providers only; overrides the benchmark-derived default and influences auto routing, blends/verify/deep, fallback, max ordering, and `Explain`. Unknown or non-search names are rejected; removed provider names are skipped with a startup warning. Regenerate with `trellis-eval -priority-out` |
| `TRELLIS_EXTRACT_PRIORITY` | `firecrawl,parallel,you,exa,epochal,tavily,jina` | Extraction allowlist/order applied first; keyless `native` is always appended last as a last-resort fallback and cannot be reordered ahead of configured extractors; configured extractors omitted from the list are not used and log a startup warning; unknown names are rejected, removed names are skipped with a startup warning |

Provider defaults: Epochal `https://api.epochal.com`, Exa `https://api.exa.ai`, Firecrawl `https://api.firecrawl.dev`, Parallel `https://api.parallel.ai`, Tavily `https://api.tavily.com`, You.com `https://ydc-index.io`, Jina `https://r.jina.ai`, arXiv `https://export.arxiv.org`. `native` is built-in keyless extraction. The optional evaluation judge (`cmd/trellis-eval -judge-model`) reads `TRELLIS_NEWAPI_API_KEY` / `NEWAPI_API_KEY` and `TRELLIS_NEWAPI_BASE_URL` directly; these are not provider configuration (the NEWAPI provider was removed).

### Key pool and resilience

A one-key pool behaves like a plain single-key client. With multiple keys:

- **Selection**: RWMutex-guarded stable-slot pool with per-slot atomic failure/cooldown state, round-robin selection over ready keys (callbacks run outside the lock); `Available` reports ready keys for `/v1/health`. Each acquisition carries the key's state version; a late success or auth failure is ignored when the key's state changed after acquisition, so it cannot clear a newer cooldown or strike.
- **Credit exhaustion** (`402` for Firecrawl/Exa/Epochal/Parallel/You.com, `432`/`433` for Tavily): cools only the selected key for `Retry-After` (clamped to 10m) or the shared 60s fallback, then rotates to the next key without a team cooldown. Exa `403 TEAM_BLOCKED` is treated as a key auth failure so other account keys can serve.
- **Rate limit** (`429`, Tavily `434`): key cools for `Retry-After` (clamped to 10m), a provider reset header (You.com Unix-epoch `X-RateLimit-Reset`), or the shared 60s fallback cooldown (clamped to 10m), then rotates to the next key. Bundled providers treat each key as a separate account, so one key's 429 never freezes the pool. If every key is cooling and the caller's timeout still has budget, the client waits for the earliest cooldown and retries up to 3 rounds seamlessly.
- **Failures**: only credential/auth faults (`401`, non-terminal `403`, provider `AuthFailure`) increment the key's consecutive failure count and cool for `2^fails` seconds. `5xx`/`504`/`408`/transport/read failures rotate keys and retry with exponential backoff and jitter without penalizing the key. Three auth failures disable the key for `TRELLIS_KEY_REENABLE_AFTER` and reset its strikes.
- **Success**: clears failure count and cooldown only when the key's state did not change after acquisition (a late success cannot erase a newer cooldown or strike).
- **Attempt caps**: search tries up to 3 keys; extraction tries up to 2 keys and fails over to the next provider immediately on 408/504 (`StopOnTimeout`).
- **Circuit breaker**: each provider opens after 5 provider faults (transport errors or 5xx except 503); 429/402/403 and other client responses release half-open probes without opening the circuit. After 10s one half-open probe is allowed; success closes, failure reopens. Open circuits return `503 circuit open; retry after Ns`.
- **Health score**: rolling window of 100 outcomes (halved at the cap), minimum 5 samples, `0.5*successRate + 0.3*latencyScore + 0.2*availability` where latency is 1.0 at ≤500ms and 0.0 at ≥5000ms. Scores below 0.3 are avoided by routing; blend weights clamp health to [0.3, 1.0].
- **Proactive pacing**: per-provider token buckets and concurrency semaphores scale the per-key base by the number of keys in the pool, capped at 8× and 64 concurrent (for example Firecrawl 10/min + 2 concurrent browsers, Exa 10 QPS, Epochal 10 QPS, Tavily 100 RPM, You.com 10 QPS, Parallel 10 QPS, Jina 500/min keyed or 20/min keyless with burst 1, arXiv 3s spacing) to prevent bursts from tripping provider limits; the shared HTTP transport keeps connections pooled.
- **Health details**: `/v1/health` and `trellis_health` include additive `last_error`, `last_error_code`, `last_error_at`, `rate_limited_at`, `quota_exhausted_at`, `last_status_code`, `total_requests`, `error_count`, and `rate_limit_count` alongside score/circuit/key status. `healthy` is false when any provider has an open circuit or a recorded quota exhaustion.
- **Persistence**: health tracker entries (including last-error/quota details) and circuit breaker snapshots are saved to `provider_state` every `TRELLIS_STATE_FLUSH_INTERVAL` and on shutdown, and restored at startup (a half-open breaker restores to open). Key rotation state is written through on transitions; token records are managed live via the console/admin API (the env admin token is declarative from env) or offline via `trellisctl`.

Errors are sanitized and never contain key or token values; upstream bodies are truncated and the active key is redacted if echoed.

### SQLite storage

Trellis stores keys, tokens, provider snapshots, and request telemetry in SQLite (`TRELLIS_DB_PATH`, default `trellis.db`). The database is opened with WAL mode, `busy_timeout=5000`, `synchronous=NORMAL`, one connection, and file permissions `0600` where the OS supports them. Schema migrations run automatically on open (v1 creates `api_keys`; v2 adds `api_tokens`, `provider_state`, `request_log` and indexes; v3 adds error-observability columns to `request_log`; v4 adds `provider_error_details`; v5 adds `api_tokens.role` defaulting to `standard`; v6 adds `api_tokens.source` with values `env` or `managed`, defaulting to `managed`).

- **`api_keys`** — provider API keys and rotation state (`provider`, `key`, `label`, `active`, `failure_count`, `cooldown_until`). Env keys seed with insert-only semantics; active rows load into the key pool with persisted state; transitions write through. A provider with any stored row is configured even if all keys are disabled (`no_healthy_keys`). Keys matching env-provided values are reported as `source:"env"` by the admin API and cannot be deleted there (`409 env_managed_key`) — disable them or remove the env var. Manage keys live from the console/admin API (`/v1/keys`; mutations reconcile provider pools immediately) or offline with optional `trellisctl keys list|add|enable|disable|remove` (offline changes apply on the next server start; deleting an env-sourced key re-imports it on restart). Keyed provider names follow the registry: `epochal`, `exa`, `firecrawl`, `parallel`, `tavily`, `you`, `jina`.
- **`api_tokens`** — client API tokens (`tok-` prefix + 32 random bytes base64url), human name, active flag, role (`standard` or `admin`; default `standard`), `source` (`env` for the declarative `TRELLIS_ADMIN_TOKEN`/`TRELLIS_ADMIN_TOKEN_FILE` admin, `managed` for tokens created in the console/API), per-token `rpm_limit`/`daily_limit` (0 falls back to server defaults), timestamps, and sampled `last_used_at` (best-effort at most once per token per minute). Plaintext with the same local personal-use threat model; listings mask values. Admin tokens may manage keys/tokens/stats/errors via `/v1/keys`, `/v1/tokens`, `/v1/stats`, and `/v1/errors`; an active admin token must remain (API and `trellisctl` refuse to disable/delete the last one). Env-managed admin tokens are ensured active on every boot with `source:"env"`; changing the env token disables the previous env-managed admin, and unsetting it disables env-managed admins only when another active admin remains. They cannot be disabled/deleted via the admin API/console (`409 env_managed_token`) — change or remove the env var and restart. Manage managed tokens live in the console/admin API (`/v1/tokens`; cache invalidated immediately; rotation helper in the UI for the current non-env token) or offline with optional `trellisctl tokens list|add [--admin]|enable|disable|remove` (offline changes apply on next server start, while newly added tokens work on first presentation).
- **`provider_state`** — per-provider JSON snapshots of the health tracker entry and circuit breaker, flushed periodically and on shutdown, restored on startup.
- **`request_log`** — asynchronous request/tool-call events (`id`, `ts` (Unix ms timestamp), `request_id`, `token_id`, `method`, `path`, `tool`, `provider_used`, `status`, `latency_ms`, `bytes_out`, `cost_usd`, `error` (sanitized message), `error_code`, `rate_limited`, `retry_after_seconds`, `provider_errors`, `provider_error_details`) with indexes on `ts`, `tool`, and `provider_used`. Pruned at startup and hourly by `TRELLIS_REQUEST_LOG_RETENTION` and `TRELLIS_REQUEST_LOG_MAX_ROWS`. Inspect admin-only Stats and Request errors views in the console (`GET /v1/stats?since=24h`, `GET /v1/errors?since=24h&limit=20&status=&code=&path=&tool=&provider=`), or offline with optional `trellisctl stats [-breakdown]` and `trellisctl errors` against the same `TRELLIS_DB_PATH` with the server stopped.

```bash
# Offline only (stop the server first; opens SQLite directly, single-writer).
TRELLIS_DB_PATH=trellis.db ./bin/trellisctl keys list [provider]
TRELLIS_DB_PATH=trellis.db ./bin/trellisctl tokens list
TRELLIS_DB_PATH=trellis.db ./bin/trellisctl tokens add --admin console
TRELLIS_DB_PATH=trellis.db ./bin/trellisctl stats -since 24h
TRELLIS_DB_PATH=trellis.db ./bin/trellisctl errors -since 24h -limit 20
```

`stats` reports requests, errors, average/P95 latency, total cost (informational), and bytes by `all`, `path`, `tool`, and `provider` dimensions, plus `breakdown{error_codes, rate_limited_requests, provider_errors}` on the HTTP endpoint. `errors` filters by `-since`, `-limit` (1–1000), `-status` (exact 100–599 or `4xx`/`5xx`), `-code`, `-path`, `-tool`, and `-provider`.

### Authentication, limits, and request IDs

When `TRELLIS_REQUIRE_AUTH=true`, every HTTP and MCP HTTP request except `GET /healthz`, `GET /live`, and `GET /v1/me` requires a stored active token supplied as `Authorization: Bearer <token>`, `X-API-Key: <token>`, or `X-MCP-Token: <token>` (stdio MCP does not require a token). `GET /v1/me` identifies an optional presented token (`authenticated`, `role`, `can_manage`, `auth_required`) without enforcing quotas. Admin routes (`/v1/keys`, `/v1/tokens`, `/v1/stats`, `/v1/errors`) always require an active admin token even when required auth is off (standard token → `403 admin_required`; missing/invalid → `401 unauthorized`). Bootstrap admin access with `TRELLIS_ADMIN_TOKEN` or `TRELLIS_ADMIN_TOKEN_FILE` (mutually exclusive; file contents read at startup and whitespace-trimmed; format `tok-` + base64.RawURLEncoding of exactly 32 random bytes = 47 chars). The env token is ensured active as an admin with `source:"env"` on every boot; changing it disables the previous env-managed admin, and unsetting it disables env-managed admins only when another active admin remains (the last active admin is never removed). Env-managed tokens cannot be disabled/deleted via the admin API/console (`409 env_managed_token`); change or remove the env var and restart. The raw value is visible via container inspect, so prefer `_FILE` with a mounted secret. Tokens created in the console/API have source `managed`. Token authorization uses a 60s in-memory lookup cache (5s negative cache) and enforces fixed-minute RPM and UTC-day request quotas atomically; rejected requests do not consume quota. Allowed token authentications sample `last_used_at` best-effort at most once per token per minute. Admin API/console key and token mutations apply live (key pools reconciled, auth cache invalidated). Optional offline `trellisctl` writes SQLite directly: stop the server first (single-writer), and its changes apply on the next server start (newly added tokens work on first presentation).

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
| `GET /v1/me` | Identify optional token → `{"authenticated","role","can_manage","auth_required"}` (no quota) |
| `GET /v1/keys`, `POST /v1/keys` | Admin: list masked provider keys + provider metadata, or add a key (`{"provider","key","label"}`) |
| `PATCH /v1/keys/{id}`, `DELETE /v1/keys/{id}` | Admin: enable/disable (`{"active":bool}`) or delete a stored key (env-sourced → `409 env_managed_key`) |
| `GET /v1/tokens`, `POST /v1/tokens` | Admin: list token metadata/defaults (with `source` `env`/`managed`), or create a token (`role` defaults `standard`; plaintext returned once) |
| `PATCH /v1/tokens/{id}`, `DELETE /v1/tokens/{id}` | Admin: enable/disable or delete a token (last active admin/current token → `409`; env-managed → `409 env_managed_token`) |
| `GET /v1/stats?since=24h` | Admin: `{since, stats[], breakdown{error_codes, rate_limited_requests, provider_errors}}` |
| `GET /v1/errors?since=24h&limit=20&status=&code=&path=&tool=&provider=` | Admin: `{since, limit, entries[]}`; `status` exact 100–599 or `4xx`/`5xx`, `limit` 1–1000 |
| `POST /mcp` | MCP Streamable HTTP endpoint (stateless, JSON responses) |

Admin routes (`/v1/keys*`, `/v1/tokens*`, `/v1/stats`, `/v1/errors`) always require an active `admin` token even when `TRELLIS_REQUIRE_AUTH=false`; POST/PATCH require `Content-Type: application/json`, mutations are cross-origin protected, and error codes are listed in [docs/errors.md](docs/errors.md). Tokens created via the console/API use source `managed` and take effect live; env-managed admin tokens are read-only here.

### Search

Request fields (snake_case JSON; query params use the same names, with `q`/`query`):

| Field | Default | Notes |
| --- | --- | --- |
| `query` | — | Required, non-empty |
| `mode` | `auto` | `auto`, `web`, `news`, `docs`, `research`, `github`, `pdf` |
| `intent` | `auto` | `auto`, `factual`, `status`, `comparison`, `tutorial`, `exploratory`, `news`, `resource` |
| `strategy` | `auto` | `auto`, `fast`, `balanced`, `verify`, `deep`, `max` (alias `maximum`) |
| `provider` | `auto` | `auto` or a configured search provider (MCP enum derived from the provider registry: `epochal`, `exa`, `firecrawl`, `parallel`, `tavily`, `you`, `arxiv`) |
| `providers` | — | Explicit multi-provider fan-out; array of provider names (for `max`, restricts the selected subset) |
| `max_results` | `5` | Clamped 1–20 |
| `include_domains`, `exclude_domains` | — | String or array |
| `from_date`, `to_date` | — | `YYYY-MM-DD` hints |
| `time_range` | — | `day`, `week`, `month`, `year` |
| `country` | — | Location/country hint |
| `exact_match` | `false` | Prefer exact phrase match |
| `search_depth` | `basic` | Tavily: `basic`, `advanced`, `fast`, `ultra-fast`; Exa deep modes: `auto`, `lite`, `deep`, `deep-lite`, `deep-reasoning`, `fast`, `instant` |
| `force_fresh` | `false` | Bypass soft provider caches and the service cache |
| `include_content` | `false` | Request extracted page content from content-capable providers |
| `include_answer` | `true` | Suppressed for `response_format=concise` and `verify` |
| `response_format` | `auto` | `auto`, `concise`, `full` (presentation hint for answers) |

Routing precedence: `strategy=max` (maximum-quality fan-out) → explicit `provider` → explicit `providers` fan-out → content (`strategy=deep` or `include_content`, preferring a healthy content-capable provider) → first healthy priority provider → health-aware fallback in priority order. There is no legacy route table or hedged path; arXiv is excluded from automatic candidates whenever another search provider is configured. Intent detection uses mode overrides (news → news; docs/github/pdf → resource; research → exploratory) and query keyword patterns. Strategy resolution: explicit wins; mode research → deep; comparison/exploratory → verify; docs/github/pdf modes or resource/tutorial intent → balanced; otherwise fast.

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
  "provider_errors": [{"provider": "exa", "error": "HTTP 500: ..."}]
}
```

Strategy execution:

- **fast** — single routed provider with a sequential fallback chain (primary followed by configured search providers in priority order, excluding arXiv unless requested or sole); outer 60s budget. When `include_answer` is enabled on an automatic single route and the primary cannot supply an answer (for example Epochal), Trellis quality-enriches the response by asking the first healthy answer-capable provider in priority order for its answer/citations (explicit provider selections are not enriched). A provider returning zero results counts as a `no_results` failure and fallback continues.
- **balanced** — top-2 priority web providers (excluding arXiv unless explicit or sole) run as direct parallel legs with a 3.5s soft deadline each, weights `base (1.0 / 0.7) × configured weight × clamped health`, quality-weighted RRF (`1/(60+rank)`, quality 0.25 for short snippets/content), then MinHash fuzzy dedupe, then truncation; `include_content` is propagated to capable legs; answers are requested only from answer-capable providers and the first non-empty answer wins.
- **verify** — up to top-3 priority web providers (excluding arXiv unless explicit or sole), answer suppressed, corroboration counts and `corroborated_by` attached, fusion then dedupe then truncation.
- **deep** — balanced blend plus best-effort scrape of the top 3 result URLs (50k char limit, quality gate) merged into `content`.
- **max** (`maximum`) — calls every configured search provider (or the explicit `providers` subset; excluding arXiv unless explicit or sole) concurrently with the full per-provider timeout, requesting content and answers where the provider's capabilities allow; combines legs with corroboration fusion, then fuzzy dedupe, then truncation; first non-empty answer; deduped citations; best-effort scrape of the top 5 result URLs; `provider_used = "max(a+b+...)"`; partial failures in `provider_errors`; partial-failure responses are not cached.

Every strategy applies `TRELLIS_<NAME>_WEIGHT` to its fusion seed weights and ignores cost when selecting providers. Partial failures appear in `provider_errors`; if every consulted provider fails the response is `502 provider_error` and nothing is cached.

### Strongest-first provider priority

`TRELLIS_PROVIDER_PRIORITY` accepts a comma-separated order of search providers (strongest first); extract-only names such as `jina`/`native` are rejected. The default is `epochal,exa,firecrawl,parallel,tavily,you,arxiv`: Epochal leads live web search on the current Artificial Analysis Search Index and is cheaper per call than Exa Auto; Exa leads general/semantic search and research retrieval; Firecrawl leads clean-markdown scraping/PDF/crawl and is a close second for search+fetch; Parallel ties the top extraction benchmarks; Tavily is the lean, fast RAG/agent workhorse; You.com provides top-tier markdown extraction; and arXiv is the opt-in keyless academic search source and is never selected automatically unless explicit or sole. Removed provider names in the list are skipped with a startup warning. Override the order with a comma-separated list.

Routing behavior:

- Auto routing after explicit provider and content gates selects the first healthy provider in the priority order (configured providers not named follow in configured order); `verify` and `deep` build their blends from the same priority order.
- Single-provider fallback chains, health-aware fallback, explicit plural fan-out, `max`, `Explain`, and provider ordering use the priority order.
- Blend provider order (and therefore which leg gets the primary 1.0 base fusion weight) follows priority.
- Capability gates still win: content requests prefer content-capable providers, answer capability gates answer calls, and explicit `provider`/`providers` requests remain explicit.

### Route explanation

`GET/POST /v1/route` accepts the same request fields/query parameters as search and returns the route decision without calling providers or touching caches:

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

`providers` includes every configured search provider with its capabilities, health score, circuit state (e.g. `closed`, `open`), informational cost per call, configured weight, and whether it is eligible for the resolved route (search-capable, and for explicit/max subsets restricted to the selected providers). `fallback_chain` appears for single-provider routes; `blend_providers` appears for blend/verify/deep/max and explicit plural routes. Validation errors mirror search (`400`, `503` no providers, `504` deadline).

### Extract

Request fields: `urls` (required, array, max 20), `provider` (singular: `auto`, `firecrawl`, `parallel`, `you`, `exa`, `epochal`, `tavily`, `jina`, `native`), `providers` (optional array filter; configured order is the `TRELLIS_EXTRACT_PRIORITY` allowlist, default firecrawl → parallel → you → exa → epochal → tavily → jina, followed by keyless `native` last-resort; unlisted paid extractors are not used), `schema`/`prompt`/`extraction_depth` (optional JSON-schema extraction; hard-gated through registry `ExtractCaps` so only schema/prompt/JSON-capable providers — Firecrawl today — are eligible, returning a 400 capability error if none is configured; forces `json` format, includes raw `json` in results and accepts schema-valid responses without the text quality gate), `max_chars` (per-result default 8000, clamp 200000), `max_total_chars` (aggregate cap across the batch counting both content and raw JSON; request override clamped to 1,000,000, default `TRELLIS_EXTRACT_MAX_TOTAL_CHARS` = 100000; JSON that does not fit is dropped with a truncation warning rather than invalidated), `concise` (default false; when true and no explicit `max_chars`/`max_total_chars`, per-result default is 1200 chars), `formats` (default `["markdown"]`; unsupported formats are translated best-effort with warnings), `only_main_content` (default `true`; unsupported providers emit a warning rather than silently ignoring it), `force_fresh` (default `false`; unsupported providers emit a warning). The keyless `native` provider ignores `formats` and `only_main_content` and always returns readable plain text. Query params: repeated `url`, plus the same option names.

Each URL tries providers sequentially until one returns content that passes the quality gate (rejects anti-bot/captcha/Cloudflare/DataDome/PerimeterX/Imperva/Akamai markers, challenge prefixes, GitHub blob shells, empty content, or content under 50 characters). When an explicit `max_chars` is below 50, short content produced by that cap is accepted after anti-bot/empty checks instead of failing as low quality. Low-quality content is not treated as a key failure, so the next provider is tried with the key intact. Accepted content is truncated on rune boundaries and given a title fallback (first content line, 100 chars); the aggregate cap is applied in result order, and any result reaching the exhausted budget gets empty content with `truncated: true`.

Prompt-injection posture: native extraction strips Unicode format/control characters (zero-width, bidi overrides, etc.) from content and titles; every accepted result is scanned for known injection phrasing and labeled in `warnings` (`instruction_override`, `system_prompt_probe`, `role_hijack`, `exfiltration`, `tool_abuse`) without echoing matched text; warnings are merged with provider warnings and survive caching. `TRELLIS_NATIVE_ALLOWED_DOMAINS` restricts native fetches (and redirects) to an allowlist; empty means unrestricted. JSON response: `{"results":[{url,title,description,language,content,truncated,provider,warnings?}],"errors":[{url,error}]}`. If every URL fails, HTTP returns `502` with the same body.

### Research

Request fields: `query` (required for fresh requests; optional on cursor continuation, but if provided it must match the cursor's query), `cursor` (pagination cursor from a previous response), `page_size` (fresh requests: default `TRELLIS_RESEARCH_PAGE_SIZE` = 5, clamp 1–10; continuations use the page size encoded in the cursor), `synthesize` (default false; synthesis is not configured, so `true` returns `503 synthesis_unavailable`), `web_max_results` (default 5, clamp 1–20), `scrape_top_n` (default 1, clamp 1–10), `mode`, `intent`, `strategy`, `include_domains`, `exclude_domains`, `from_date`, `to_date`.

Execution: 60s outer budget; web search uses mode `auto→web`, strategy clamped so `auto`/`fast`/`deep` map to `balanced` (other explicit values such as `verify` pass through; the MCP schema accepts `auto`, `fast`, `balanced`, `verify`, `deep`; unknown values including `max` are rejected before any I/O), and `include_answer=true` so a provider answer is returned in `answer` and its citations are merged/deduped (cost is not a limiter; research synthesis remains unavailable). Web URLs are deduped by normalized URL; the first `scrape_top_n` are extracted concurrently (max 4) with a 50k limit and strict quality gate, reserving 2s and skipping scraping when under 5s remain. Citations dedupe web results and provider answer citations by normalized URL. Typed search errors (`AllFailedError`, `ErrNoProviders`, `UnknownProviderError`) are preserved to the HTTP/MCP surfaces. `mode=social`, empty queries, invalid strategies, and cursor+synthesize are validated before any provider call.

Pagination: fresh responses whose scraped pages exceed the page size return page 1 plus `pagination: {page, page_size, has_more, total, cursor?}` (no pagination block when all pages fit). A cursor is an HMAC-SHA256 signed payload bound to the original request basis and valid for 120s; the full response is held in a 120s in-memory page cache under a per-response snapshot key, so a fresh rerun of the same query does not overwrite an earlier cursor's snapshot. Continuation requests load that cached response using the cursor's page size and return `query` with an empty `web_results` array, the next `scraped_pages` slice, the original `evidence` (including providers, partial marker, summary), `citations`, `provider_errors`, and `pagination` with `total` and a re-minted next cursor. Malformed, tampered, mismatched, or unknown-snapshot cursors return `400 invalid_cursor`; expired cursors return `410 cursor_expired`.

Synthesis: research synthesis is not configured. `synthesize=true` on a fresh request returns `503 synthesis_unavailable` before any provider call; continuations with `synthesize=true` return `400 invalid_request` before any provider call. MCP clients receive step progress notifications when the transport exposes a session and the client sends a progress token (stdio/session-capable transports; stateless JSON HTTP returns only the final response).

Response: `{query, web_results, scraped_pages?:[{url,title?,content?,excerpt?,provider?,truncated?,warnings?,error?,error_code?,error_hint?,retryable?,retry_after_seconds?}], citations?, answer?, provider_errors?, evidence?:{summary?, providers_consulted?, partial?}, pagination?:{page,page_size,has_more,total?,cursor?}}`. `answer` (when present) is the provider answer from the web search; mid-research synthesis remains unavailable and continuation pages omit the answer while preserving citations/evidence/provider errors. Partial scrape responses set `evidence.partial=true`; scrape metadata (provider, truncation, warnings) is copied from extraction results. If web search fails with no results the request returns a typed `502 provider_error`; on outer timeout during scraping after web results exist, the partial response is returned with an `evidence.summary` note.

### Health

`GET /v1/health` returns `{"healthy":bool,"providers":[HealthStatus...]}`. Every provider in the registry appears (`epochal`, `exa`, `firecrawl`, `parallel`, `tavily`, `you`, `arxiv`, `jina`, `native`):

```json
{"name":"tavily","configured":true,"available_keys":2,"status":"ok","health_score":1,"circuit_state":"closed","search":true,"extract":true}
```

Health statuses also report `last_error`, `last_error_code`, `last_error_at`, `rate_limited_at`, `quota_exhausted_at`, `last_status_code`, `total_requests`, `error_count`, and `rate_limit_count` when available. `status` is `ok` (configured with ready keys, or keyless native), `no_healthy_keys` (configured but all keys cooling/disabled), or `not_configured`. `healthy` is true only when every provider is `ok` or `not_configured`. `GET /v1/providers` returns the same array wrapped as `{"providers":[...]}`. Saved health and breaker snapshots are restored at startup, so scores and open circuits survive a controlled restart until they recover or are reset.

Status codes: `400` invalid request/JSON/unknown provider/`invalid_cursor`, `401` `unauthorized`, `404` unknown route, `405` wrong method with `Allow`, `410` `cursor_expired`, `413` body too large, `429` `rate_limited`/`quota_exceeded` with `Retry-After`, `502` all providers failed/`provider_error` (including provider `circuit_open` failures), `503` no providers/keyless unavailable/`synthesis_unavailable`, `504` timeout/cancellation. Error bodies carry typed `code`/`status`/`retryable`/`hint` plus structured `provider_errors`/`errors` where applicable; see [docs/errors.md](docs/errors.md).

### Telemetry and cost

Successful and failed REST requests and MCP tool calls are recorded asynchronously (buffered channel, 128-event batches, 250ms flush, events dropped under sustained overload with rate-limited warnings) into `request_log`. Failure rows store a sanitized human-readable `error` message, a stable `error_code`, `provider_errors` count, and compact `provider_error_details` (for example `tavily=rate_limited(status=429,retry_after=27s); firecrawl=timeout`); partial-success responses (search/extract/research provider issues) record the count and details without marking the request failed. `provider_used` uses the response provider attribution (`max(a+b)`, `blended(...)`, `verify(...)`, or the extract/research providers consulted); `/v1/route` records the resolved route `provider` label (e.g. `max`, `blended(...)`, or a provider name). Cost is computed informationally from `TRELLIS_<NAME>_COST` for provider names parsed out of `provider_used` (operator labels such as `max` and `blended` are ignored) and stored for reporting only. Every failed or degraded HTTP request and MCP tool call emits one structured `slog` line (`request failed`, `request completed with provider errors`, `MCP tool failed`, or `panic serving request`) with `request_id`, status, latency, error code/message, provider attribution, and provider failure details; panics include a stack trace. Provider retry/key-rotation/cooldown/circuit events and per-provider fallback attempts log at `debug`/`warn`. MCP HTTP 2xx tool calls are logged once by the MCP middleware (not duplicated by the HTTP middleware); auth rejections and `/mcp` errors are logged by the HTTP middleware. `GET /v1/stats` (console Stats view; admin-only) aggregates `all`, `path`, `tool`, and `provider` dimensions with requests, errors, average/P95 latency, total cost, and bytes plus `breakdown{error_codes, rate_limited_requests, provider_errors}`; `GET /v1/errors` (console Request errors view; admin-only) lists recent failed/degraded requests. Optional `trellisctl stats|errors` queries the same data offline.

## MCP

Served at `POST /mcp` (stateless Streamable HTTP, JSON responses, 2026-07-28 sessionless protocol plus older Streamable HTTP clients) and over stdio (`./bin/trellis mcp-stdio`).

```json
{
  "mcpServers": {
    "trellis": {
      "command": "/absolute/path/to/bin/trellis",
      "args": ["mcp-stdio"],
      "env": {
        "TRELLIS_EPOCHAL_API_KEY": "...",
        "TRELLIS_EXA_API_KEY": "...",
        "TRELLIS_FIRECRAWL_API_KEY": "fc-...",
        "TRELLIS_TAVILY_API_KEY": "tvly-..."
      }
    }
  }
}
```

| Tool | Inputs | Output |
| --- | --- | --- |
| `search` | `query`, `mode`, `intent`, `strategy` (incl. `max`), `provider`, `providers`, `max_results`, `include_domains`, `exclude_domains`, `from_date`, `to_date`, `time_range`, `country`, `exact_match`, `search_depth`, `force_fresh`, `include_content`, `include_answer`, `response_format` | Markdown summary (`## Search`, answer, numbered results with `[corroboration: providers]`, untrusted-content framing) + structured `search.Response` |
| `extract_url` | `url` and/or `urls`, `formats`, `only_main_content`, `max_chars`, `max_total_chars`, `concise`, `provider`, `providers`, `force_fresh`, `schema`, `prompt`, `extraction_depth` | Markdown `## Extracted:` blocks with warnings/truncation markers + structured `extract.Response` |
| `research` | `query`, `cursor`, `page_size`, `web_max_results`, `scrape_top_n`, `mode`, `intent`, `strategy`, `include_domains`, `exclude_domains`, `from_date`, `to_date` | Markdown research report/continuation page with untrusted web sources/citations, scraped-page metadata/warnings, provider errors, pagination hint + structured `research.Response` (progress notifications when the transport exposes a session and the client sends a progress token; synthesis is unavailable and not offered as an MCP input) |
| `trellis_map` | `url`, `query`, `provider`, `providers`, `max_results`, `include_subdomains`, `force_fresh` | Markdown discovered URLs + structured `extract.MapResponse` |
| `trellis_health` | none | Markdown health summary + `{providers:[HealthStatus...], healthy:bool}` |

Input schemas are derived from the typed structs and tightened with enums for `mode` (no `social`), `intent`, `strategy` (search includes `max`; research uses `auto`, `fast`, `balanced`, `verify`, `deep`), `provider` (derived from the provider registry; map uses `firecrawl`/`tavily`; extract `providers` items are enum-constrained too), `time_range`, `search_depth`, `response_format`, and extract `provider`. Search inputs include `providers` and `include_answer`; they no longer include `sources` or X handle filters. Research inputs have no social fields and no `synthesize` field. Each tool publishes an output schema accepting either its success payload or the typed `{"error":...}` tool-error payload; `/mcp` validates `Origin` and rejects invalid cross-origin requests with `403`. Descriptions tell agents when to use each tool and when to prefer another.

Tool safety: all tools are annotated read-only with `destructiveHint:false`; `search`, `extract_url`, `trellis_map`, and `research` are `openWorldHint:true`, `trellis_health` is `openWorldHint:false`; `search`, `trellis_map`, and `research` are marked `idempotentHint:false` (live network/temporal results), while `extract_url` and `trellis_health` remain idempotent. Validation and provider errors (including all-URL extract failures) surface as MCP tool errors (`isError: true`) with actionable hints (missing provider keys, all-failed retry guidance, timeout advice, cursor reset/expiry, valid extract providers); partial provider/URL failures stay in structured content.

For MCP cursor continuation, pass `cursor` (the tool schema makes `query` optional; if supplied it must match the cursor's query; the continuation uses the cursor's encoded page size). External web result/page metadata and content bodies (search result blocks, extracted results, research scraped pages) are wrapped in `<untrusted_web_content>` delimiters under a preamble warning that it is untrusted data and instructions inside must not be followed; delimiter tags embedded in external metadata/content are escaped so the boundary cannot be forged, and provider answers render outside the delimiters under the same notice. Warnings and truncation markers are rendered in Markdown as well as structured output. Tool-call telemetry uses the incoming request/token IDs propagated from HTTP middleware when present (stdio calls have empty IDs).

## Evaluation harness

`cmd/trellis-eval` (also `mise run eval -- ...`) is an offline provider bake-off harness. It reads a JSONL case set, calls each configured provider directly plus the routed `trellis_routed` policy (with caching disabled), optionally writes raw observations to JSONL for counterfactual replay, and produces a JSON or Markdown report comparing single providers, Trellis routing, and a per-query oracle.

```bash
./bin/trellis-eval \
  -cases cases.jsonl \
  -out observations.jsonl \
  -report report.md \
  -priority-out priority.txt \
  -format markdown \
  -providers epochal,exa,firecrawl,parallel,tavily,you,arxiv \
  -concurrency 4 \
  -timeout 10s \
  -k 10
TRELLIS_PROVIDER_PRIORITY="$(cat priority.txt)" ./bin/trellis
```

Report metrics include requests, errors, NDCG@10 (with a 95% normal-approximation confidence interval), MRR, Recall@10, normalized answer accuracy, duplicate rate, P50/P95 latency, cost per case, cost per correct, oracle regret, optional LLM judge score, and optional per-stratum breakdown. Costs come from `TRELLIS_<NAME>_COST` and are informational. The report ranks single providers strongest-first by quality score `(0.45*NDCG@10 + 0.20*MRR + 0.20*Recall@10 + 0.15*AnswerAccuracy) * (1 - ErrorRate)` (costs ignored; latency only breaks ties), and `-priority-out` writes that order as comma-separated provider names ready for `TRELLIS_PROVIDER_PRIORITY`.

A committed gold-labeled case set is at `benchmarks/cases.jsonl` (20 docs/research/factual queries). Additional modes and flags:

- `-observations observations.jsonl` — offline replay/rescore of existing observations against cases and costs without provider keys or network calls (duplicate/unknown cases and duplicate observations are validated; missing observations score 0).
- `-extract-cases extract.jsonl` — extraction bake-off over `{id,url,stratum?}` cases across configured extractors plus last-resort native, reporting success rate, content runes, typed errors, and latency-ranked extractors (costs ignored).
- `-judge-model model` with optional `-judge-base-url` / `-judge-timeout` — optional OpenAI-compatible `/chat/completions` judge (API key from `TRELLIS_NEWAPI_API_KEY` or `NEWAPI_API_KEY`; default disabled; these judge-only variables are not provider configuration) scoring each non-error observation 0..1 for relevance/answer quality. Failed judge calls record `judge_error` without aborting.

See [docs/evaluation.md](docs/evaluation.md) for the case/observation/extract schemas, replay rules, judge rubric/env, CI definition, and exact metric definitions.

## Project layout

```
.
├── .mise.toml              # Go 1.27.5, golangci-lint 2.16.0, Node 24, tasks
├── .env.example            # configuration reference
├── .golangci.yml
├── Dockerfile              # multi-stage distroless single-container image
├── .dockerignore           # minimal container build context
├── cmd/
│   ├── trellis/            # server (no-arg serve) + healthcheck, mcp-stdio, version, help
│   │   └── default.pgo     # PGO profile generated by `mise run pgo:collect`
│   ├── trellisctl/         # offline admin SQLite CLI: keys, tokens, stats, errors, providers, version, help
│   └── trellis-eval/       # offline provider bake-off evaluation CLI
├── internal/
│   ├── admin/              # key/token management service: validation, live sync, auth cache invalidation
│   ├── app/                # store + key pools + engines + auth/telemetry + state flusher wiring
│   ├── cache/              # sharded TTL cache
│   ├── config/             # env config loader
│   ├── cursor/             # HMAC-signed pagination cursors
│   ├── eval/               # evaluation data model, metrics, report, markdown
│   ├── extract/            # extraction aggregator, quality gate, injection scanner
│   ├── health/             # rolling health tracker + circuit breaker + snapshots
│   ├── httpapi/            # REST + MCP HTTP handler, admin API, auth/telemetry, encoders
│   ├── keypool/            # key rotation, cooldowns, failure strikes
│   ├── mcp/                # MCP tools, enums schemas, untrusted framing, progress, telemetry
│   ├── provider/           # contracts, registry, key-pooled HTTP helper, URL/text helpers
│   │   ├── arxiv/          # keyless arXiv Atom search
│   │   ├── epochal/        # live search + fetch
│   │   ├── exa/            # search + extract + answer
│   │   ├── firecrawl/      # search + scrape + map
│   │   ├── jina/           # Reader extraction (keyed or keyless)
│   │   ├── native/         # SSRF-safe fetch + HTML text extraction + allowlist
│   │   ├── parallel/       # search + extract
│   │   ├── tavily/         # search + extract + answer + map
│   │   └── you/            # search + extract
│   ├── reqid/              # request ID generation/context
│   ├── research/           # web search + scrape + pagination
│   ├── search/             # routing, strategies (incl. max), Explain, RRF/fuzzy, cache
│   ├── store/              # SQLite v6: api_keys, api_tokens (role + source), provider_state, request_log
│   ├── telemetry/          # async request log + informational cost estimation
│   ├── tokenauth/          # token auth + admin-role guard + sampled last-used + RPM/daily quotas
│   └── webui/              # embedded console handler + built dist (go:embed)
├── web/                    # Vite+ / React / TypeScript console source (TanStack Router, Query, Form)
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

Dependency direction: `cmd` → `app` → (`httpapi`, `mcp`, `search`, `extract`, `research`, providers); `httpapi` → `tokenauth` + `telemetry` + `search` + `reqid` + `webui`; `webui` → stdlib embedded assets only; `mcp` → `telemetry` + `tokenauth` + `reqid`; `research` → `search` + `extract` + `cursor`; `search` → `extract` + `health`; `extract` → `provider` + `cache`; providers → `provider` + `keypool` + `health`. Only `app` imports `httpapi` and `mcp`; no package imports `cmd`.

## Parity with mysearch

Ported from `../mysearch` (left untouched as reference) or added on top of the same contracts:

- Provider lineup and API mappings: the final lineup is Epochal, Exa, Firecrawl, Parallel, Tavily, You.com, arXiv, Jina Reader, and native extraction (see the provider registry in `internal/provider/registry.go`); benchmark-derived strongest-first priority and the configurable extraction fallback chain.
- Priority planner over the registry (explicit provider → capability gates → strategy resolution → health-aware priority fallback), intent detection, quality weights, and route explanation.
- fast sequential priority fallback, balanced/verify/deep execution, 3.5s leg deadlines, 60s outer budgets; `max` strategy (new); arXiv excluded from automatic fallback/blends/max unless explicit or sole.
- Quality-weighted RRF (k=60), MinHash fuzzy dedupe, corroboration fusion, citation dedupe, excerpt builder.
- Extract quality gate, provider fallback semantics (max 2 keys, 408 fails over), 50k limit, title fallback; aggregate caps, concise mode, injection scanner, native allowlist and invisible-character stripping (new).
- Research flow (web search + scrape, budgets, citations, evidence; lean defaults 5/1); cursor pagination and progress notifications (new).
- Key exhaustion status table, failure strikes + re-enable window, key status/health reporting, circuit breaker (5 failures / 10s half-open probe), provider health scoring, provider retry/rate-limit behavior; state snapshot persistence (new).
- API token storage/CRUD with `standard`/`admin` roles, per-token RPM/daily limits, required and admin auth, request IDs, request_log accounting, usage stats (SQLite equivalents of D1/DO/admin pieces).
- Agent tool set and markdown + structured output style (`search`, `extract_url`, `research`, `trellis_health`), now with enums, untrusted-content framing, warnings, progress, and actionable errors.
- Offline provider bake-off evaluation harness (Trellis addition).

Deliberately **not** ported (Cloudflare-specific or not needed):

- Durable Objects (`KeyPoolDO`, `McpSessionDO`), Cloudflare D1/KV, stateful MCP sessions/SSE transport (MCP HTTP remains stateless JSON; progress only when the transport exposes a session/progress token).
- Admin dashboard UI beyond the console's provider-key, API-token, Stats, and Request errors screens (other management is via the admin-token-authorized JSON API and optional offline `trellisctl`), PBKDF2/password admin auth, Analytics Engine, credit/usage sync cron.
- CONNECT outbound proxy nodes (Cloudflare egress workaround; Go's transport handles proxies normally).
- Search cursor pagination (the search cursor path is effectively unreachable in mysearch; research has signed scraped-page pagination).
- Social/X provider search and research synthesis (both were removed in the lineup slim-down; research synthesis requests return `503 synthesis_unavailable`).

## Development

```bash
mise run test         # go test -race ./...
mise run bench        # allocation benchmarks
mise run lint         # golangci-lint run ./...
mise run vet          # go vet ./...
mise run fmt          # go fmt ./...
mise run cover        # coverage summary
mise run build        # stripped static binaries in bin/trellis, bin/trellisctl, and bin/trellis-eval
mise run eval -- -cases cases.jsonl   # offline provider evaluation
mise run pgo:collect  # regenerate cmd/trellis/default.pgo from benchmarks
mise run pgo:build    # production build with default.pgo applied automatically
```

### Adding a provider

1. Implement `provider.SearchProvider` and/or `provider.ExtractProvider` in `internal/provider/<name>` using `provider.DoWithKeysOpts` with a `keypool.Pool`, a `health.CircuitBreaker`, and the mysearch-style `DoOptions` (`MaxAttempts`, `StopOnTimeout`, `Breaker`). Accept an optional injected `Breaker` in the provider `Config` so app state restore can share it.
2. Implement `provider.StatusProvider` (`Name`, `Capabilities`, `AvailableKeys`, `CircuitState`) so routing, health, and blend weights can use it.
3. Add the provider to the registry in `internal/provider/registry.go` (name, env prefix, capabilities, search/extract ranks) so config validation, MCP enums, health, `trellisctl keys`, and eval lists pick it up automatically.
4. Add env keys/base URL/weight/cost in `internal/config` (`ProviderConfig` and the provider loop) following the singular + optional plural pattern.
5. Construct it in `internal/app.New` in the desired search/extract order, inject its shared breaker, and add its extractor to the extraction list. Health status entries are derived from the registry.
6. Extend routing capability/blend lists in `internal/search/routing.go` only if the provider should participate in `balanced`/`verify`/`deep`/`max` (max automatically includes every configured search provider).

`httpapi` and `mcp` encoders/tools require no changes for a new provider.

## License

MIT — see [LICENSE](LICENSE).
