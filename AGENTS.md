# Repository Guidelines

## Project Overview

Trellis is a single Go service (`github.com/jveko/trellis`) that aggregates multiple web-search and URL-extraction providers behind a JSON HTTP API, an MCP server, an optional offline admin CLI, and an embedded browser console. It also ships `cmd/trellisctl` for offline SQLite administration and `cmd/trellis-eval` for offline provider/extraction evaluation and replay. State lives in local SQLite (`trellis.db` or `/data/trellis.db` in Docker).

Primary surfaces:
- **HTTP API:** `/v1/search`, `/v1/extract`, `/v1/map`, `/v1/research`, `/v1/route`, `/v1/health`, `/v1/providers` (GET+POST except health/providers), admin-only `/v1/keys*`, `/v1/tokens*`, `/v1/stats`, `/v1/errors`, `/mcp`, `/healthz`, `/live`.
- **MCP:** five tools (`search`, `extract_url`, `trellis_map`, `research`, `trellis_health`) over stateless Streamable HTTP (`/mcp`, JSON responses) and stdio (`trellis mcp-stdio`).
- **Binaries:** `trellis` (server binary: no-arg serve, `healthcheck`, `mcp-stdio`, `version`, `help`; no admin subcommands), `trellisctl` (offline SQLite admin CLI: `keys`, `tokens`, `stats`, `errors`, `providers`, `version`, `help`; not in the server image), and `trellis-eval`.
- **Browser console:** public shell at `/` (hashed `/assets/*`, `favicon.svg`, `site.webmanifest`, `robots.txt`), built from `web/` into committed `internal/webui/dist`; `/v1/*` and `/mcp` remain behind auth when configured.

## Architecture & Data Flow

```
UI paths (/, /assets/*, ...) → internal/webui (public; bypasses auth/telemetry)
HTTP /v1/*, /mcp, /healthz, /live → httpapi.Server → tokenauth.Guard → handlers
MCP stdio → internal/mcp.Server
                                 │
   search.Aggregator | extract.Aggregator | research.Aggregator
                                 │
             provider/* adapters (registry + capabilities)
                                 │
      DoWithKeysOpts + keypool.Pool + health.CircuitBreaker
                                 │
       SQLite store ← telemetry.Logger (async batches)
```

- **Composition root:** `internal/app.New(cfg, version, logger)` in `internal/app/app.go` wires the store, key pools, breakers, provider adapters, aggregators, telemetry, auth guard, MCP server/handler, and HTTP server. Dependencies are explicit structs/interfaces; no DI framework or package globals.
- **Contracts:** `internal/provider/types.go` defines `SearchProvider`, `ExtractProvider`, `MapProvider`, `StatusProvider`, query/result models, and `StringList` (string-or-array JSON). Provider packages do not import `search`/`extract`; `health` avoids importing `provider`.
- **HTTP request flow:** `httpapi.Server.ServeHTTP` routes `webui.IsUIPath` before auth/telemetry, assigns/validates request IDs (`internal/reqid`), rejects unknown non-UI paths with the standard JSON `404 not_found` envelope + `X-Request-ID` before auth and telemetry (no auth challenge, log line, or request-log row), applies `tokenauth.Guard` (except `/healthz` and `/live`), decodes GET/POST inputs, dispatches to aggregators/MCP, and writes hand-encoded JSON or `writeAPIError`. Telemetry capture records status, bytes, latency, cost, errors, and provider failures.
- **Search (`internal/search`):** one priority planner over the registry with strategies `fast`, `balanced`, `verify`, `deep`, `max` and explicit-provider overrides. `verify` blends up to top-3 healthy providers and suppresses answers; `deep` blends top-2 (retaining the content decision provider) plus top-3 content scrape; `max` uses all configured providers plus top-5 scrape. arXiv is excluded from automatic fallback/blends/max unless explicit or sole configured provider. Fusion runs unbounded RRF + MinHash dedupe + truncation. Zero-result provider calls are typed `no_results` failures; answers come only from answer-capable providers.
- **Extraction/map (`internal/extract`):** extractor chain follows the `TRELLIS_EXTRACT_PRIORITY` allowlist (omitted configured extractors warn), with keyless `native` always appended last. Registry `ExtractCaps` hard-gate `schema`/`prompt`/`json` (currently Firecrawl) and soft gaps become warnings. Map discovery iterates map-capable providers (Firecrawl, Tavily) independently of the extract allowlist with host-scope filtering. Applies URL validation (including literal private/loopback/link-local/unspecified/multicast IP and `localhost`/`*.localhost` rejection before provider calls unless `TRELLIS_ALLOW_PRIVATE_IPS=true`) and schema shape validation (JSON Schema object or boolean; `param: schema`), bounded worker pool, per-URL cache/singleflight, quality gate, injection scan, rune truncation, and aggregate content/JSON caps. URL validation errors set `param: urls` (or `url` for single extraction/map).
- **Research (`internal/research`):** validates request errors before I/O, runs search with `include_answer=true` (propagating answers/citations and typed errors), scrapes top pages with a 60s budget, copies per-page metadata, sets partial evidence/provider errors, and paginates via short opaque HMAC-authenticated cursors backed by process-local state and a 120s page cache. Continuations make no provider calls and preserve citations/errors/evidence but omit the answer. Synthesis is not configured (`synthesize=true` → `503 synthesis_unavailable` preflight).
- **Provider resilience:** `provider.DoWithKeysOpts` centralizes key rotation, per-provider token-bucket pacing, concurrency semaphores, `Retry-After`/alternate reset-header handling, 5xx/504/408/transport/read exponential backoff with jitter, team cooldown, and circuit-breaker accounting. Only auth faults strike keys; 5xx/transport/read/timeout rotate keys without strikes; 429/exhaustion applies cooldown/team cooldown; breaker counts transport + 5xx except 503 (429/402/403 neutral). Keyless providers must call `provider.AcquireSlot(ctx, name)`.
- **Persistence/telemetry:** `internal/store` is pure-Go SQLite schema v6 (additive migrations, one connection, WAL, `0600`); v5 added `api_tokens.role`, v6 adds `api_tokens.source` (`env`/`managed`). `provider_state` persists health/breaker snapshots; `request_log` receives async telemetry with error message, `error_code`, rate-limit/retry fields, `provider_errors`, and `provider_error_details`. Response caches, research page snapshots, key rotation position, token lookup cache, and token rate windows are process-local.
- **Error observability:** failed or degraded HTTP/MCP requests emit one structured `slog` line (panic stack traces included); unknown non-UI path 404s are handled before telemetry and emit no log line or request-log row. Provider retry/cooldown/circuit and per-attempt failures log through injected loggers at debug/warn. Recent failed/degraded rows from SQLite are served by admin-only `GET /v1/errors` (console Request errors view; `since`, `limit` 1–1000, `status` exact or `4xx`/`5xx`, `code`, `path`, `tool`, `provider`) and `GET /v1/stats`, or offline with `trellisctl errors`/`trellisctl stats`. Partial-success provider errors are recorded without marking the request failed.

## Key Directories

| Path | Purpose |
| --- | --- |
| `cmd/trellis/` | Server entry point (no-arg serve, `healthcheck`, `mcp-stdio`, `version`, `help`), HTTP lifecycle, security headers, `default.pgo`. |
| `cmd/trellisctl/` | Offline admin SQLite CLI (`keys`, `tokens`, `stats`, `errors`, `providers`, `version`, `help`); not shipped in the server image. |
| `cmd/trellis-eval/` | Evaluation CLI: provider bake-off, extraction eval, offline replay (`-observations`), optional LLM judge. |
| `internal/app/` | Composition root and integration wiring. |
| `internal/config/` | Env-only config loader (`TRELLIS_*`) with typed validation and provider env loop. |
| `internal/httpapi/` | Router, GET/POST parsing, auth/telemetry capture, hand-written JSON encoders, error envelopes; observability in `observe.go`. |
| `internal/webui/` | Embedded console handler (`go:embed all:dist`, CSP, cache headers, content types) and committed build output. |
| `web/` | Vite+ / React / TypeScript console source (`src/views`, `src/components`, `src/styles`, TanStack Router/Query/Form). `web/go.mod` keeps root Go patterns out of `node_modules`. |
| `internal/mcp/` | MCP tool definitions, schema/enums, Markdown formatting, typed tool errors, progress/telemetry/logging middleware. |
| `internal/search/` | Priority planner, intent/strategy execution, fusion/dedupe, cache, `Explain`. |
| `internal/extract/` | Extraction/map aggregators, provider chain, quality gate, prompt-injection scanner. |
| `internal/research/` | Search+scrape orchestration, citations/evidence, cursor pagination, synthesis validation hooks. |
| `internal/provider/` | Shared contracts, registry (`registry.go`), resilience/error core, and adapter packages (`arxiv`, `epochal`, `exa`, `firecrawl`, `jina`, `native`, `parallel`, `tavily`, `you`). |
| `internal/health/`, `keypool/`, `store/`, `telemetry/`, `tokenauth/`, `cache/`, `cursor/`, `reqid/`, `eval/` | Supporting health/breakers, key rotation, SQLite persistence, async logging, auth/quotas, caches, short opaque HMAC-authenticated cursors, request IDs, and evaluation. |
| `scripts/` | `ci.sh`, `build-release.sh`, `docker-smoke.sh`, `pgo-collect.sh`. |
| `docs/` | Authoritative architecture, errors, evaluation, performance, and deployment contracts. |

## Development Commands

Prerequisite: `.mise.toml` loads `.env` (`[env] _.file = ".env"`); create it before mise tasks (`cp .env.example .env` or `touch .env`). Install tools with `mise install`.

```bash
mise install                 # Go 1.27.5 + golangci-lint 2.16.0 + Node 24
mise run dev                 # race-enabled server on :8080 (console at /)
mise run ui:dev              # Vite+ dev server on :5173, proxies /v1, /mcp, /healthz
mise run ui:install          # npm ci in web/
mise run ui:check            # Vite+ formatting, lint, type-aware checks
mise run ui:build            # typecheck + bundle into internal/webui/dist (committed)
mise run fmt                 # go fmt ./...
mise run fmt:check           # fail if Go sources outside web/ need gofmt
mise run vet                 # go vet ./...
mise run lint                # golangci-lint run ./...
mise run test                # go test -race ./...
mise run ci                  # full CI gate (web checks + fmt/vet/lint + race/cover tests)
mise run cover               # coverage summary
mise run cover:html          # writes coverage.out and coverage.html
mise run build               # ui:build + stripped bin/trellis, bin/trellisctl and bin/trellis-eval
mise run build:release       # ui:build + version metadata injection
mise run bench               # allocation benchmarks (httpapi + search)
mise run pgo:collect         # regenerate cmd/trellis/default.pgo
mise run pgo:build           # static build with PGO auto-applied
mise run eval -- -cases benchmarks/cases.jsonl   # offline/manual eval (live needs keys)
mise run docker:build        # local single-container image trellis:local
mise run docker:smoke        # hardened container smoke test
```

Run targeted checks while iterating:
- `go test -race ./internal/app -run TestAppAllProviders`
- `go test -race ./internal/provider/...`
- `go test -race ./internal/extract -run TestExtractSingleflightCoalesces`
- `go test -run='^$' -bench=BenchmarkFuse -benchmem ./internal/search`

CI (`scripts/ci.sh`) is the authoritative gate: when `web/package.json` exists it runs `npm ci --no-audit --no-fund`, `npm exec -- vp check`, and `npm run build` in `web/`; then fails on unformatted Go files (excluding `web/`), runs `go vet ./...`, `golangci-lint run ./...`, and `go test -race -count=1 -covermode=atomic -coverprofile=coverage.out ./...`. CI also fails if `mise run ui:build` would change committed `internal/webui/dist`. Plain `go build` works because `internal/webui/dist` is committed; `mise run build` and `build:release` refresh it first.

## Code Conventions & Common Patterns

- **Formatting/lint:** gofmt only; `.golangci.yml` v2 enables standard linters plus `bodyclose`, `errorlint`, `misspell`, `nilerr`, `noctx`, `unconvert` (`bodyclose`/`noctx` excluded in `_test.go`). Use `encoding/json/v2` + `jsontext` where already used.
- **Naming/JSON:** Go exported types `CamelCase`; JSON/query tags `snake_case`; provider names lowercase canonical (`firecrawl`). Provider constants like `DefaultBaseURL` are exported; wire structs stay unexported near their HTTP method.
- **Provider adapter pattern:** each adapter has `Config{APIKeys, BaseURL, Client, ReenableAfter, Keys *keypool.Pool, Breaker *health.CircuitBreaker, Logger *slog.Logger}` plus specifics, `New(cfg) *Provider` defaults, `Name()`, `Capabilities()`, `AvailableKeys()`, `CircuitState()`. Network calls go through `provider.DoWithKeysOpts` (or `AcquireSlot`) with explicit `DoOptions`. Keep request/auth/response/error mapping tested against `httptest`.
- **Wiring a provider/feature:** add adapter → `internal/provider/registry.go` entry → pacing/exhaustion policy in `provider/provider.go` → `internal/config` env/config struct → pool/constructor/extract/map lists in `internal/app/app.go` → routing if needed → docs/`.env.example`/tests. MCP enums, health entries, `trellisctl keys`, and eval lists derive from the registry; MCP enums are filtered to providers configured in the current deployment (`auto`/`native` remain where applicable), and descriptions/instructions reflect missing Firecrawl capabilities.
- **Error handling:** use package sentinels (`search.ErrEmptyQuery`, `extract.ErrNoProviders`, `provider.ErrNoKeys`/`ErrRateLimited`/`ErrQuotaExhausted`/`ErrCircuitOpen`/`ErrUpstreamUnavailable`, `research.Err*`, `cursor.ErrInvalid`/`ErrExpired`) and typed errors (`*provider.HTTPError`, `search.AllFailedError`, `extract.MapError`/`ProviderFailuresError`, research mode/strategy errors). Do not parse error strings when `errors.Is`/`errors.As` works. `provider.ClassifyError` is the sanctioned user-facing renderer; never leak keys or raw upstream bodies. Native `blocked private address` and disallowed-domain errors classify as non-retryable `invalid_request` with `TRELLIS_ALLOW_PRIVATE_IPS`/`TRELLIS_NATIVE_ALLOWED_DOMAINS` hints, not `unknown`.
- **HTTP/MCP error contract:** HTTP errors use `writeAPIError`/`apiErrorEnvelope` (`error`, `code`, `message`, `status`, `retryable`, `retry_after_seconds`, `request_id`, `param`, `upstream_code`, `docs_url`, `hint`, `provider_errors`, `attempts`) and set `Retry-After` for positive delays. Deterministic codes (`invalid_request`, `invalid_json`, `not_found`, `method_not_allowed`, `payload_too_large`, `invalid_cursor`, `cursor_expired`, `no_providers`, `synthesis_unavailable`, `unavailable`, auth/admin validation codes) always return `retryable:false` even at `503`/`504`-like statuses; only transient failures (429, retryable provider attempts, timeout/canceled where appropriate) are `retryable:true`. MCP handlers return `errorToolResult(err)` (`IsError: true` + typed `structuredContent.error`), never raw Go errors; schema validation failures use concise single-line messages preserving `param`, hint, and structured error, and `invalid_request` includes `Not retryable.`. Preserve GET/POST parsing equivalence and hand-written encoder parity when adding fields.
- **Observability:** failed/degraded HTTP and MCP requests log one structured `slog` line with request ID, status, latency, error code/message, provider attribution, and provider failure details; panics include stack traces. Provider retries/cooldowns/circuits and per-attempt failures log at debug/warn via injected loggers. Telemetry stores sanitized human-readable `error`, stable `error_code`, and compact `provider_error_details` (e.g. `tavily=rate_limited(status=429,retry_after=11s); firecrawl=timeout`). Never log credentials or raw upstream response bodies.
- **Config:** env only via `config.Load(getenv)` with typed parse helpers (`parseDuration/Bool/Int/Float`, `parseKeys`); provider env convention `TRELLIS_<NAME>_API_KEY[S]`, `_BASE_URL`, `_COST` (informational only, never routes), `_WEIGHT` (>0). Invalid values fail startup; removed provider names in priority envs are skipped with a warning. The eval judge alone reads `TRELLIS_NEWAPI_API_KEY`/`TRELLIS_NEWAPI_BASE_URL` directly.
- **Caching/concurrency/state:** every request input that changes results must be in `search.cacheKey`/`extract.cacheKey`; return clones of cached values, never mutate cached objects. `force_fresh` skips cache read/write but still coalesces through singleflight. Failed/partial-failure search responses are not cached. SQLite is single-writer (`MaxOpenConns(1)`); close stores/apps/telemetry in tests with `t.Cleanup`.
- **Routing/search constraints:** effective search priority is `TRELLIS_PROVIDER_PRIORITY` or `provider.SearchPriority()` when empty; there is no legacy route table or hedging path. Preserve strategy semantics and deterministic fusion order: fuse unbounded, then fuzzy dedupe, then truncate; RRF is `weight × quality / (60 + rank)` with health clamping. Capability gates (`SearchCaps`/`ExtractCaps`) win over ordinary ordering; costs never route. `Explain` must not execute providers or touch caches. Regenerate `TRELLIS_PROVIDER_PRIORITY` with `trellis-eval -priority-out` after routing/provider changes.
- **Extraction/research constraints:** `TRELLIS_EXTRACT_PRIORITY` is an allowlist with keyless `native` always last; map providers are independent. Preserve pre-provider private/localhost target rejection unless `TRELLIS_ALLOW_PRIVATE_IPS=true` (native still does DNS/dial SSRF checks), JSON Schema object/boolean shape validation (`param: schema`), quality-gate thresholds, rune-boundary truncation, aggregate JSON/content caps, injection labels/warnings, and native SSRF/domain/redirect/invisible-character rules. Research validation happens before I/O; keep the 60s budget, page metadata/citations, partial markers, and continuation semantics. Synthesis is unavailable.
- **Web console:** `web/` uses Vite+ 1.11.1 (`vp` CLI), React 19, TypeScript, TanStack Router (hash history)/Query/Form; no Tailwind. Never hand-edit `internal/webui/dist`; change `web/src`, run `mise run ui:build`, and commit the bundle. Console API client (`web/src/api.ts`) uses `Authorization: Bearer` from localStorage key `trellis.token` and handles `trellis:unauthorized`.
- **Pitfalls:** `TRELLIS_ALLOW_PRIVATE_IPS=true` now allows private/localhost targets in extract/map preflight as well as native (native still resolves/dials validated IPs and domain-checks redirects); `schema` accepts a JSON Schema object or boolean schema in REST (MCP accepts an object); unknown non-UI paths return JSON 404 before auth/telemetry with no log/request-log row; `TRELLIS_CURSOR_SECRET` authenticates short cursor tokens only (cursor state and page snapshots are in-memory, 120s TTL, expire on restart/other processes); keyless extractors are opt-in (Jina `TRELLIS_JINA_KEYLESS`, arXiv `TRELLIS_ARXIV_ENABLED`); team cooldown is pool-scoped and stops key rotation for that provider; native extraction cannot execute JS; cached partial responses have retry hints cleared. `coverage.html` is not gitignored; schema migrations are forward-only (back up `/data` before rollback).

## Important Files

- `cmd/trellis/main.go` — server dispatch (no-arg serve), `healthcheck`, `mcp-stdio`, `version`, `help`, version metadata (`main.version`/`commit`/`buildDate`), security headers, graceful shutdown, logging setup.
- `cmd/trellisctl/main.go` — offline admin CLI (`keys`, `tokens`, `stats`, `errors`, `providers`, `version`, `help`); opens SQLite directly (single-writer; stop the server first), changes apply on next server start.
- `cmd/trellis-eval/main.go`, `extract.go`, `judge.go` — eval CLI, offline replay, extraction eval, optional OpenAI-compatible judge.
- `internal/app/app.go` — provider entries, pools, breakers, aggregators, map wiring, healthFn, telemetry, MCP/HTTP assembly, state flush loop, shutdown.
- `internal/config/config.go` — defaults, env parsing/validation, provider key/base/priority/extract-priority checks.
- `internal/provider/registry.go` — source of truth for names, capabilities, env prefixes, default ordering, removed-provider handling.
- `internal/provider/provider.go`, `errors.go`, `types.go`, `url.go`, `params.go`, `text.go` — resilience engine, typed error classification/codes, contracts, URL/date/text helpers; adapters in `internal/provider/<name>/`.
- `internal/search/routing.go`, `execution.go`, `pipeline.go`, `fuzzy.go`, `explain.go`, `search.go` — planner, strategy execution, fusion/dedupe, route explanation, cache/singleflight.
- `internal/extract/extract.go`, `quality.go`, `injection.go` — extraction/map chains, capability gates, quality/injection/truncation/cache.
- `internal/research/research.go`, `pagination.go`, `synth.go` — orchestration, evidence/citations/progress, cursor/page cache, synthesis validation.
- `internal/httpapi/server.go`, `observe.go`, `json.go` — routes, middleware/auth, request parsing/error mapping, telemetry + structured failure logging, pooled encoders.
- `internal/mcp/server.go`, `errors.go`, `schema.go`, `format.go` — tools, typed errors, JSON schemas/enums, untrusted-content formatting, telemetry/logging middleware.
- `internal/webui/webui.go`, `web/src/api.ts`, `web/src/router.tsx`, `web/src/views/`, `web/src/components/` — embedded console handler and source.
- `internal/store/store.go`, `tokens.go`, `request_log.go`, `provider_state.go` — SQLite v6 schema/migrations, keys/tokens (role+source), logs/stats/breakdown/error queries, snapshots.
- `internal/telemetry/telemetry.go` — async batched request logging, error truncation/sanitization, provider failure formatting, cost estimation; logger wiring in `internal/app` and `internal/httpapi/observe.go`.
- `internal/health/`, `keypool/`, `tokenauth/`, `cache/`, `cursor/`, `reqid/` — scoring/breakers, key rotation, auth/quotas, sharded TTL cache, short opaque HMAC-authenticated cursors, request IDs.
- `internal/eval/`, `benchmarks/cases.jsonl` — metrics/ranking/reports and committed 20-case benchmark set.
- `scripts/ci.sh`, `scripts/build-release.sh`, `scripts/pgo-collect.sh`, `scripts/docker-smoke.sh` — CI, release build, PGO, and hardened-container checks.
- `docs/architecture.md`, `docs/errors.md`, `docs/evaluation.md`, `docs/performance.md`, `docs/deployment.md` — authoritative contracts; update them when behavior changes. `README.md` and `.env.example` document the full API/config surface.
- `Dockerfile`, `.dockerignore`, `.mise.toml`, `.golangci.yml`, `.goreleaser.yaml`, `.github/workflows/{ci,docker,release}.yml` — build, tooling, release, CI/CD definitions.

## Runtime/Tooling Preferences

- **Go 1.27.5** is pinned in `go.mod`, `web/go.mod`, `.mise.toml`, and `Dockerfile` (`golang:1.27.5-bookworm`); keep all four in sync. Toolchain/task runner is **mise**; linter is **golangci-lint 2.16.0**; no Makefile.
- **Web toolchain:** Node 24 (`.mise.toml`; Docker `node:24.22.2-bookworm-slim`), npm with committed `web/package-lock.json` (`npm ci --no-audit --no-fund`), Vite+ 1.11.1 (`vite-plus`, CLI `vp`), React 19, TypeScript (strict, noUnused*), TanStack Router/Query/Form. No Tailwind. `web/go.mod` is intentional.
- **Commits/generated files:** `internal/webui/dist/**` and `cmd/trellis/default.pgo` are committed. `bin/`, `*.out`, `*.db*`, `.env`, `web/node_modules/`, and similar artifacts are gitignored. Do not hand-edit generated dist; rebuild and commit it. `coverage.out` is ignored; `coverage.html` is not.
- **Static builds:** `CGO_ENABLED=0` (pure-Go SQLite, no CGO), `-trimpath -buildvcs=false`, stripped `-s -w`; PGO auto-applies `cmd/trellis/default.pgo`. `Dockerfile` builds only `cmd/trellis` inside the image (`ENTRYPOINT ["/usr/local/bin/trellis"]`, no `CMD`, no `trellisctl`); GoReleaser and mise build/include `trellisctl`.
- **Runtime defaults:** `TRELLIS_ADDR=:8080` (env only), `TRELLIS_DB_PATH=trellis.db` (image `/data/trellis.db`), structured/text logs to stderr (`TRELLIS_LOG_FORMAT=text|json`, `TRELLIS_LOG_LEVEL=info`), graceful shutdown `5s`, `TRELLIS_REQUIRE_AUTH=false`, admin bootstrap via `TRELLIS_ADMIN_TOKEN` or `TRELLIS_ADMIN_TOKEN_FILE` (mutually exclusive; env-managed, declarative), search/extract timeouts `10s`/`25s`. HTTP server intentionally has no `WriteTimeout` for long agent calls. Full defaults and provider conventions live in `internal/config/config.go`, `.env.example`, and `README.md`.
- **Deployment is single-container only:** one `trellis` container with embedded SQLite on a `/data` volume; distroless non-root (`65532`), read-only rootfs + `/tmp` tmpfs, built-in healthcheck (`trellis healthcheck`, override `TRELLIS_HEALTHCHECK_URL`). One container per SQLite volume; no Compose/Kubernetes/systemd/sidecars. Do not add them.
- **CI/CD:** `.github/workflows/ci.yml` has `verify` (web checks + gofmt/vet/lint/race coverage + release build) and `docker-smoke`; `docker.yml` builds multi-arch and publishes `ghcr.io/jveko/trellis` on main/tags; `release.yml` runs GoReleaser on `v*` tags. Security workflow and Dependabot are intentionally omitted—don't reintroduce them.

## Testing & QA

- **Framework/style:** standard Go `testing` only; no assertion libraries. Colocated `*_test.go` files; use `httptest`, custom stubs, fake `RoundTripper`s, and real temp SQLite. `internal/app` is the integration suite; provider adapter tests pin request/auth/response/error mapping; `httpapi`/`mcp` pin envelopes/tools/telemetry; `search`/`extract`/`research` pin routing/fusion/cache/singleflight; `store` pins migrations. No web unit-test suite exists—`web/` uses `vp check`, `tsc --noEmit`, and `vp build`.
- **Package convention:** external `package foo_test` by default; in-package tests only for unexported seams (`app`, `httpapi`, `health`, `cache`, `cursor`, `keypool`, `mcp`, `tokenauth`, the `cmd/*` CLIs, and specific provider internals). Use existing helpers: `newTestApp`/`newMockUpstream`/`loadTestConfig`/`openApp` (`internal/app`), `serve`/`assertEncoderParity`/`assertErrorResponse` (`internal/httpapi`), `connectInMemory` (`internal/mcp`), `stubProvider`/`stubExtractor`, `openMemory`, `stubSearcher`. Helpers are colocated per package, not shared in a test package.
- **No live provider/network calls:** mock upstream HTTP with `httptest.NewServer` or `RoundTripper`; use temp SQLite (`t.TempDir()` or `:memory:`) and `t.Cleanup` to close stores/apps/telemetry. App/open tests close explicitly to verify persistence/restart and telemetry flush. Extract/map private-target preflight tests need `TRELLIS_ALLOW_PRIVATE_IPS=true` to exercise allowed targets, and native/SSRF loopback tests require `TRELLIS_ALLOW_PRIVATE_IPS=true` or `AllowedDomains` including `127.0.0.1`/`localhost`; every redirect host must also be allowed.
- **Parallelism/clock hazards:** `t.Parallel()` is not allowed with `t.Setenv`; env tests are serial. Global provider pacing/team-cooldown hooks (`SetProviderPacingForTest`, `ResetProviderPacingForTest`, `ResetTeamCooldown`, `EnablePacing`/`DisablePacing`) are serial and must be reset; use unique names and defer resets. Singleflight tests inspect goroutines and deliberately avoid `t.Parallel`. Prefer injected clock seams (`now func() time.Time` in cache/cursor/health/keypool) and `DoOptions` backoff controls over sleeps; keep timing tolerances generous.
- **Pinned invariants:** MCP tool count (5), annotations, enums, and removed-field absence; provider registry/adapter/capability agreement; SQLite schema v6 migrations and `0600` permissions; hand-written encoder parity, control-byte safety, `Content-Length`, error envelope fields, `X-Request-ID`, `WWW-Authenticate: Bearer`, `Retry-After`; public console shell/assets vs protected `/v1/*`/`/mcp`; admin routes require an active admin token; `internal/webui/webui_test.go` referencing existing dist assets; committed `benchmarks/cases.jsonl` (≥20 cases, `max_results:10`, gold URLs, strata, gold answers); offline `-observations` replay and judge `judge_error` behavior; untrusted-content framing/escaping; API key non-leakage; native SSRF/domain/redirect checks.
- **Coverage/race:** race is mandatory (`mise run test`/`ci`); coverage is informational (no threshold, no codecov). CI writes/ignores `coverage.out`; `cover:html` also writes `coverage.html` (not gitignored). Run targeted package tests while iterating; run `mise run ci` for the exact gate. If changing `web/`, run `mise run ui:check`, `mise run ui:build`, and commit `internal/webui/dist`.
- **Eval:** live eval consumes provider quotas; `-observations` replay must stay offline (no keys/network). Judge tests use `httptest` and record `judge_error` without aborting; benchmark case edits must preserve `TestCommittedBenchmarkCases`. Run `mise run eval -- -cases benchmarks/cases.jsonl` only when keys are available; `mise run bench` is separate from `go test`.
