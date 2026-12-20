# Repository Guidelines

## Project Overview

Trellis is a single static Go binary (`github.com/jveko/trellis`) that exposes multi-provider web search, URL extraction, site mapping, deep research, and an MCP server over JSON HTTP and MCP (stateless Streamable HTTP + stdio). State lives in local SQLite (`trellis.db` or `/data/trellis.db` in Docker).

Primary surfaces:
- HTTP API: `/v1/search`, `/v1/extract`, `/v1/map`, `/v1/research`, `/v1/route`, `/v1/health`, `/v1/providers`, `/mcp`, `/healthz`, `/live`.
- CLI: `bin/trellis` (`serve`, `mcp-stdio`, `providers`, `keys`, `tokens`, `stats`, `healthcheck`, `version`) and `bin/trellis-eval` (offline provider/extraction bake-off and replay).
- Five MCP tools: `search`, `extract_url`, `trellis_map`, `research`, `trellis_health`.

## Architecture & Data Flow

```
HTTP (/v1/*, /mcp) → httpapi.Server → tokenauth.Guard → telemetry capture ─┐
MCP (stdio/HTTP)  → mcp.Server (go-sdk) ──────────────────────────────────┤
                                                                          ▼
              search.Aggregator | extract.Aggregator | research.Aggregator
                    │                   │                    │
                    ▼                   ▼                    ▼
              routing/strategies   provider chain      2 search legs + ExtractOne
              RRF + MinHash        quality gate        cursor page cache + synthesis
                    └──────────── provider/* adapters ────────────┘
                          providers.DoWithKeysOpts + keypool + CircuitBreaker
                                            ▼
                 SQLite store (api_keys, api_tokens, provider_state, request_log)
                                      ▲
                         telemetry.Logger (async batches)
```

- **Composition root:** `internal/app.New(cfg, version, logger)` in `internal/app/app.go` is the only place providers, key pools, breakers, aggregators, HTTP/MCP servers, store, and telemetry are wired. Dependencies are explicit structs/interfaces — no DI framework or package globals.
- **Contracts:** `internal/provider/types.go` defines `SearchProvider`, `ExtractProvider`, `MapProvider`, `StatusProvider`, query/result models, and `StringList` (string-or-array JSON). No provider package imports `search`/`extract`; `health` avoids importing `provider`.
- **Search:** `internal/search` owns 6-gate routing, intent/strategy resolution, `fast`/`balanced`/`verify`/`deep`/`hybrid`/`max` execution, weighted RRF + MinHash dedupe, cache/singleflight, and `Explain`. Explicit `TRELLIS_PROVIDER_PRIORITY` changes routing/blend order and disables hedging; `strategy=max` bypasses the route table and health filtering.
- **Extraction:** `internal/extract` tries `native` first, then `TRELLIS_EXTRACT_PRIORITY`, then a hardcoded tail. It applies URL validation, quality gate, injection scanning, rune truncation, per-URL cache/singleflight, aggregate char caps, Firecrawl JSON-schema support (`schema`/`prompt`/`extraction_depth`), and map discovery.
- **Research:** `internal/research` runs concurrent web + optional social legs, scrapes top pages, and optionally synthesizes a cited answer (NEWAPI preferred over xAI; `[n]` citations are validated). Cursor pagination is HMAC-signed and uses a **process-local, 120s page cache**; continuations make no provider calls and keep the original snapshot/providers.
- **Resilience:** `provider.DoWithKeysOpts` centralizes key rotation, per-provider token-bucket pacing, concurrency semaphores, `Retry-After` handling, 5xx/transport exponential backoff + jitter, team cooldown, and circuit-breaker accounting. Keyless providers must call `provider.AcquireSlot(ctx, name)` themselves.
- **Persistence/telemetry:** `internal/store` is pure-Go SQLite (schema v3, one connection, WAL, `0600`). `provider_state` persists health/breaker snapshots; `request_log` receives async telemetry with error/rate-limit fields. Response caches, cursor snapshots, key rotation position, and token rate windows are process-local.

## Key Directories

| Path | Purpose |
| --- | --- |
| `cmd/trellis/` | Server binaries: CLI, healthcheck, version metadata, HTTP server lifecycle, security headers; `default.pgo` profile. |
| `cmd/trellis-eval/` | Offline eval CLI: search bake-off, extraction eval, replay (`-observations`), optional LLM judge. |
| `internal/app/` | Composition root and integration wiring. |
| `internal/config/` | Env-only config loader (`TRELLIS_*`) with typed validation and provider env loop. |
| `internal/httpapi/` | HTTP router, GET/POST parsers, auth/telemetry capture, error envelopes, hand-written JSON encoders. |
| `internal/mcp/` | MCP tool definitions, JSON-schema enums, Markdown formatting, typed tool errors, progress/telemetry middleware. |
| `internal/search/` | Routing, strategy execution, fusion/dedupe, cache/Explain. |
| `internal/extract/` | Extraction/map aggregators, quality gate, prompt-injection scanner. |
| `internal/research/` | Research orchestration, citations/evidence, synthesis, cursor pagination. |
| `internal/provider/` | Shared contracts, HTTP/retry/pacing/errors core + one adapter package per provider (`tavily`, `firecrawl`, `exa`, `xai`, `brave`, `parallel`, `perplexity`, `you`, `linkup`, `kagi`, `serper`, `serpapi`, `searxng`, `arxiv`, `pubmed`, `semanticscholar`, `jina`, `nimble`, `brightdata`, `apify`, `newapi`, `native`). |
| `internal/health/`, `keypool/`, `store/`, `telemetry/`, `tokenauth/`, `cache/`, `cursor/`, `reqid/`, `eval/` | Supporting infrastructure and metrics. |
| `scripts/` | `ci.sh`, `build-release.sh`, `docker-smoke.sh`, `pgo-collect.sh`. |
| `docs/` | Architecture, errors contract, evaluation, performance, deployment; update docs when contracts change. |

## Development Commands

Prerequisite: `.mise.toml` loads `.env` via `[env] _.file = ".env"`, so create one before running mise tasks: `cp .env.example .env` or `touch .env`.

```bash
mise install                 # Go 1.27.5 + golangci-lint 2.16.0
mise run dev                 # race-enabled server on :8080
mise run fmt                 # go fmt ./...
mise run fmt:check           # fail if any file is unformatted
mise run vet                 # go vet ./...
mise run lint                # golangci-lint run ./...
mise run test                # go test -race ./...
mise run ci                  # full gate: fmt check + vet + lint + race/coverage tests
mise run cover               # coverage summary; cover:html writes coverage.out/html
mise run build               # stripped static bin/trellis + bin/trellis-eval
mise run build:release       # inject main.version/commit/buildDate metadata
mise run bench               # allocation benchmarks (httpapi + search)
mise run pgo:collect         # regenerate cmd/trellis/default.pgo
mise run eval -- -cases benchmarks/cases.jsonl   # offline/manual eval (needs keys)
mise run docker:build        # local single-container image trellis:local
mise run docker:smoke        # hardened container smoke test
```

Run targeted checks while iterating: `go test -race ./internal/app -run TestAppSearch`, `go test -race ./internal/provider/...`, `go test -run='^$' -bench=BenchmarkFuse -benchmem ./internal/search`. CI (`scripts/ci.sh`) is the authoritative gate and runs `gofmt -l .`, `go vet ./...`, `golangci-lint`, then `go test -race -count=1 -covermode=atomic -coverprofile=coverage.out ./...`.

## Code Conventions & Common Patterns

- **Formatting/lint:** gofmt only; `.golangci.yml` v2 enables standard linters plus `bodyclose`, `errorlint`, `misspell`, `nilerr`, `noctx`, `unconvert` (`bodyclose`/`noctx` excluded in `_test.go`). Use `encoding/json/v2` + `jsontext` where already used.
- **Naming/JSON:** Go exported types `CamelCase`; JSON/query tags `snake_case`; provider names lowercase canonical (`semantic_scholar`). Provider constants like `DefaultBaseURL` are exported; wire structs stay unexported near their HTTP method.
- **Provider pattern:** each adapter has `Config{APIKeys, BaseURL, Client, ReenableAfter, Keys *keypool.Pool, Breaker *health.CircuitBreaker}` plus specifics, `New(cfg Config) *Provider` applying defaults, `Name()`, `Capabilities()`, `AvailableKeys()`, `CircuitState()`. Network calls go through `provider.DoWithKeysOpts` (or `AcquireSlot` for keyless) with explicit `DoOptions` (`MaxAttempts`, `StopOnTimeout`, `ForbiddenTerminal`, `TeamCooldown`, cooldown/headers, `RateLimitTerminal`, `AuthFailure`). Keep request/response mapping tested against `httptest`.
- **Errors:** use package sentinels (`search.ErrEmptyQuery`, `extract.ErrNoProviders`, `provider.ErrNoKeys`/`ErrRateLimited`/`ErrQuotaExhausted`/`ErrCircuitOpen`/`ErrUpstreamUnavailable`, `research.ErrInvalidCursor`/`ErrCursorExpired`/`ErrSynthesisUnavailable`, `cursor.ErrInvalid`/`ErrExpired`) and typed errors (`*provider.HTTPError`, `search.AllFailedError`, `extract.MapError`, `ProviderFailuresError`). Do not parse error strings when `errors.Is`/`errors.As` works. `provider.ClassifyError` is the only sanctioned user-facing error renderer; never leak keys/raw upstream bodies.
- **HTTP/MCP error contract:** HTTP errors use `writeAPIError`/`apiErrorEnvelope` (`error`, `code`, `message`, `status`, `retryable`, `retry_after_seconds`, `hint`, `provider_errors`, metadata fields) and set `Retry-After`. MCP handlers return `errorToolResult(err)` with `IsError: true` and typed `structuredContent.error`; do not return raw Go errors from tool handlers.
- **Config:** env only via `config.Load(getenv)` with typed parse helpers (`parseDuration/Bool/Int/Float`, `parseKeys`); provider env convention `TRELLIS_<NAME>_API_KEY[S]`, `_BASE_URL`, `_COST` (informational only, never routes), `_WEIGHT` (>0). NEWAPI also accepts `NEWAPI_API_KEY`/`NEWAPI_BASE_URL`. Invalid values fail startup.
- **Caching/state:** every request input that changes results must be in `search.cacheKey`/`extract.cacheKey`; return clones of cached values; never mutate cached objects. `force_fresh` skips cache read/write but still uses singleflight. SQLite is single-writer (`MaxOpenConns(1)`); close stores/apps/telemetry in tests with `t.Cleanup`.
- **Routing constraints:** with an explicit priority list, `verify` blends up to top-3 healthy providers, `deep` blends top-2 (retaining content decision provider), `balanced` blends top-2 when the decision is in the pair; with no priority list legacy blends apply and hedging is enabled. `TRELLIS_EXTRACT_PRIORITY` controls extract order after `native`.
- **Wiring a new provider/feature:** add adapter → pacing/exhaustion table in `provider/provider.go` → config struct/env loop/allowlists in `internal/config/config.go` → entry/pool/constructor/extract list in `internal/app/app.go` → routing params/enums in `search/routing.go`, `mcp/schema.go`, `mcp/server.go` → eval lists in `cmd/trellis-eval` → docs/`.env.example`/tests. New HTTP endpoints need GET+POST parsing, encoders, error mapping, and auth is applied globally. New MCP tools update input schema tags/enums, formatter, typed errors, and expected tool count.
- **Pitfalls:** `TRELLIS_CURSOR_SECRET` stabilizes signatures only (snapshots are in-memory, 120s TTL, expire on restart); keyless extractors are opt-in (Jina `TRELLIS_JINA_KEYLESS`, arXiv/PubMed enabled flags, SearXNG base URL, Bright Data zone required); team cooldown is pool-scoped and stops key rotation for that provider; cached partial responses have retry hints cleared; native extraction cannot execute JS.

## Important Files

- `cmd/trellis/main.go` — CLI dispatch, `serve`, `healthcheck`, version metadata (`main.version`/`commit`/`buildDate`), security headers, graceful shutdown (`TRELLIS_SHUTDOWN_TIMEOUT`), `TRELLIS_LOG_FORMAT`.
- `internal/app/app.go` — provider entries, pools, breakers, aggregators, healthFn, research synthesizer precedence, `/v1/map` mapper wiring.
- `internal/config/config.go` — defaults, env parsing, provider key/base/priority/extract-priority validation.
- `internal/provider/provider.go` / `errors.go` / `types.go` — shared HTTP/retry/pacing/cooldown/breaker machinery, typed error classification, provider contracts, pacing table.
- `internal/search/routing.go`, `execution.go`, `search.go`, `pipeline.go` — routing gates, strategy planning/execution, RRF/fuzzy fusion, cache/Explain.
- `internal/extract/extract.go`, `quality.go`, `injection.go` — extraction/map order, quality gate, truncation, cache, injection scanner.
- `internal/research/research.go`, `pagination.go` — orchestration, evidence/citations, synthesis, cursor/page cache.
- `internal/httpapi/server.go`, `json.go` — routes, middleware, pooled encoders, error envelope. `internal/mcp/server.go`, `schema.go`, `format.go`, `errors.go` — tools/schemas/formatting/errors.
- `internal/store/store.go`, `request_log.go`, `provider_state.go` — SQLite schema/migrations, logs/stats, persisted state.
- `internal/health/`, `keypool/`, `tokenauth/`, `telemetry/`, `cache/`, `cursor/` — scoring/breakers, key rotation, quotas, async logs, TTL cache, signed cursors.
- `cmd/trellis-eval/main.go`, `internal/eval/`, `benchmarks/cases.jsonl` — eval CLI/metrics/committed cases (tests enforce ≥20 cases, `max_results:10`, gold URLs, strata).
- `Dockerfile`, `scripts/docker-smoke.sh`, `docs/deployment.md`, `.mise.toml`, `.github/workflows/{ci,docker,release}.yml`, `.goreleaser.yaml` — build/release/deploy definitions.
- `docs/architecture.md`, `docs/errors.md`, `docs/evaluation.md`, `docs/performance.md` — authoritative contracts.

## Runtime/Tooling Preferences

- **Go 1.27.5** is pinned in `go.mod`, `.mise.toml`, and `Dockerfile` (`golang:1.27.5-bookworm`); keep all three in sync. Toolchain manager is **mise**; linter is **golangci-lint 2.16.0**. No Makefile; use mise tasks.
- **Static builds:** `CGO_ENABLED=0` (pure-Go SQLite, no CGO), `-trimpath -buildvcs=false`, stripped `-s -w`; PGO auto-applies `cmd/trellis/default.pgo`.
- **Runtime defaults:** `TRELLIS_ADDR=:8080`, `TRELLIS_DB_PATH=trellis.db` (image `/data/trellis.db`), log to stderr (`TRELLIS_LOG_FORMAT=text|json`), graceful shutdown `5s`. HTTP server intentionally has no `WriteTimeout` for long agent calls.
- **Deployment is single-container only:** one `trellis` container with embedded SQLite and `/data` volume; distroless non-root (`65532`), read-only rootfs + `/tmp` tmpfs, built-in healthcheck (`trellis healthcheck`; override URL with `TRELLIS_HEALTHCHECK_URL` if port changes), no Compose/Kubernetes/systemd/sidecars. Do not add these.
- **CI/CD:** `.github/workflows/ci.yml` has `verify` (fmt/vet/lint/race coverage + release build) and `docker-smoke`; `docker.yml` builds multi-arch and publishes `ghcr.io/jveko/trellis` on main/tags; `release.yml` runs GoReleaser on `v*` tags. Security workflow and Dependabot are intentionally omitted — don't reintroduce them.

## Testing & QA

- **No live provider calls in tests:** everything uses `httptest.NewServer`, stub interfaces, temp SQLite (`t.TempDir()` or `:memory:`), and `t.Cleanup` closes. `internal/app` is the integration suite; provider adapter tests pin request/auth/response/error mapping; `internal/httpapi`/`mcp` pin envelopes/tools; `internal/search` pins routing/fusion/cache; `internal/store` pins migrations.
- **Test package style:** external `package foo_test` by default; in-package tests only for unexported seams (`app`, `httpapi`, `health`, `cache`, `cursor`, `keypool`, `mcp`, `tokenauth`, CLI, eval). Use existing helpers (`newTestApp`, `newMockUpstream`, `loadTestConfig`, `stubProvider`, `stubExtractor`, `serve`, `connectInMemory`, `openMemory`).
- **Parallelism hazards:** `t.Setenv` + `t.Parallel` is illegal; env tests are serial. Global provider pacing/team-cooldown hooks (`SetProviderPacingForTest`/`ResetProviderPacingForTest`/`ResetTeamCooldown`) are serial and isolated per key pool — use unique names and defer resets. Singleflight and concurrency tests deliberately avoid `t.Parallel`. Prefer injected clock seams over sleeps; keep timing tolerances generous.
- **Native/SSRF tests:** loopback extraction requires `TRELLIS_ALLOW_PRIVATE_IPS=true` or `AllowedDomains` including `127.0.0.1`; redirects must allowlist each host.
- **Pinned invariants:** MCP tool count (5) and enum lists; `cmd/trellis` version globals; encoder parity; committed `benchmarks/cases.jsonl` invariants; SQLite migration tests; error envelope fields.
- **Coverage/race:** race is mandatory (`mise run test`/`ci`); coverage is informational (no threshold, no codecov). CI writes/ignores `coverage.out`; `cover:html` creates `coverage.html` (not currently gitignored).
- **Eval:** `-observations` replay must stay offline (no keys/network); judge tests use `httptest` and record `judge_error` without aborting; benchmark case edits must preserve `TestCommittedBenchmarkCases`.
