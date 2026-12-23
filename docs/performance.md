# Trellis performance

Trellis keeps the local hot path thin because real search/research latency is dominated by upstream providers. The numbers below cover the full roadmap: routing, quality-weighted RRF, MinHash dedupe, corroboration, citations, research pagination, health, auth/request-ID middleware, telemetry capture, and the hand-written JSON encoders.

- **CPU**: Apple M1 Pro (8 cores), darwin/arm64
- **Go**: 1.27.5 (pinned by mise), `go test -bench` with `-benchmem -benchtime=1s`
- **Command**: `mise run bench`

## Measured results

| Benchmark | ns/op | B/op | allocs/op |
| --- | ---: | ---: | ---: |
| `BenchmarkEncodeSearchResponse/naive` — `encoding/json/v2.Marshal` + write | 10,401 | 6,531 | 1 |
| `BenchmarkEncodeSearchResponse/optimized` — pooled hand-written encoder | 4,520 | 0 | 0 |
| `BenchmarkHandleSearch` — full `ServeHTTP` path with stub aggregator | 5,587 | 1,094 | 14 |
| `BenchmarkFuse` — weighted RRF + MinHash fuzzy dedupe, 3 × 10 overlapping results | 119,799 | 58,474 | 491 |

These are representative numbers from one `mise run bench` run; `ns/op` varies with CPU load and repeated runs can differ substantially (a fresh independent audit measured roughly 10.7k / 4.4k / 9.0k / 109.6k ns/op for the same four benchmarks), while `B/op` and `allocs/op` are stable. Use same-machine before/after runs for regression decisions.

What the numbers mean:

- **Response encoding**: the benchmark payload is a realistic `search.Response` with 10 results (title, URL, snippet, content, published, author, score, source, provider, corroboration, corroborated_by), an answer, two citations, route_debug, and one provider error. The pooled encoder (`appendSearchResponse` into a `sync.Pool` buffer using `jsontext.AppendQuote` / `strconv.Append*`, one `Write` with explicit `Content-Length`) is **~2.3× faster** than the fastest stdlib JSON path (`encoding/json/v2.Marshal`) and removes **~6.5 KB and 1 allocation per response**.
- **Full HTTP handler**: routing, request-ID generation/echo, auth guard check (disabled path), pooled body read, `encoding/json/v2` request decode, stub search aggregation, telemetry capture/event context (enqueue skipped because the benchmark uses a nil logger), zero-alloc response encoding, and header writing cost **5.6 µs / 1,094 B / 14 allocs** per request. The added allocations versus the pre-middleware baseline come from request-ID generation, the telemetry event/capture context and capture writer, and request-ID response header handling; they are bounded per request and negligible against upstream calls. JSON encoding of the response itself remains zero-allocation.
- **Fusion + fuzzy dedupe**: `BenchmarkFuse` measures the full result pipeline used by blend/verify/max: weighted RRF (`1/(60+rank)`, 0.25 quality factor for thin snippets/content, configured provider weights, health clamp) followed by MinHash fuzzy dedupe (64 signatures, 3-word shingles, Jaccard ≥0.7, exact + normalized-URL stages) over 3 sources × 10 overlapping results. At ~0.12 ms per request it is negligible against network-bound provider calls; it is the main CPU cost in the local pipeline and the first place to optimize if search throughput ever becomes CPU-bound. `CorroborationFusion` (used by verify/max) calls the same `fuseLists` implementation as weighted RRF, so there is no separate second fusion pass before `FuzzyDedupe`.
- **Auth and rate limiting**: disabled auth (default) performs no store lookup for regular API/MCP requests (admin routes always authenticate). With auth enabled, or on admin routes, `tokenauth.Guard` extracts the token from headers, uses a 60s positive token cache (5s negative cache) so SQLite is read only on cache miss/refresh, and enforces per-token fixed-minute RPM and UTC-day daily quotas atomically in memory; rejected requests do not consume quota. Allowed token authentications (including admin auth) write `last_used_at` best-effort at most once per token per minute per process, throttled in memory; write errors are ignored, so auth never fails on them. Other authenticated requests perform no database writes.
- **Telemetry**: request/tool events are written to a 1024-event buffered channel and flushed by a background worker in batches of up to 128 every 250ms (or on `Close`) into SQLite `request_log`. The request hot path never waits on SQLite; sustained overload drops events with rate-limited warnings instead of blocking requests. `EstimateCost` maps parsed provider attribution labels onto the configured cost map (0 when unset).
- **SQLite persistence**: `internal/store` opens one connection with WAL/`synchronous=NORMAL`, seeds/loads keys at startup, and writes key state only on transitions (exhaustion cooldown, failure strike/disable, or success clearing non-zero state). Health/breaker snapshots flush every `TRELLIS_STATE_FLUSH_INTERVAL` (10s) and on shutdown; request-log retention pruning runs at startup and hourly. Normal healthy provider calls perform no database I/O; keypool membership/rotation is guarded by an RWMutex with per-slot atomics for failure/cooldown state and no callbacks under lock, while other in-memory state uses tiny mutex critical sections.
- **Research**: budgets and concurrency bound work rather than raw throughput. Web search runs under the 60s outer budget; scraping is capped at 4 workers and stops when fewer than 5s remain. The 3.5s blend-leg deadlines cap stragglers. Pagination keeps the full response in a sharded TTL page cache (120s) and slices cached scraped pages on continuation; cursors are HMAC-signed base64url JSON. Research synthesis is not configured; `synthesize=true` returns `503 synthesis_unavailable` without provider calls.
- **Extraction**: per-URL cache/singleflight; aggregate caps are applied after the batch in result order using rune truncation; injection scanning is a small fixed set of lowercase substring rules per accepted result; native extraction strips invisible/control runes in the text writer in a single pass.
- **Evaluation harness**: scoring and report generation are pure in-memory functions over JSONL cases/observations; only provider calls are concurrent (bounded worker pool, default 4). Observations written to JSONL allow offline counterfactual re-scoring with `eval.ComputeReport` without network calls.
- **Build**: `mise run build` builds stripped static `bin/trellis` (server), `bin/trellisctl` (offline admin CLI), and `bin/trellis-eval`; `mise run pgo:build` builds `bin/trellis` with the collected profile (the Docker image builds only `cmd/trellis`). The server binary is **~14.8 MB** (14,818,050 bytes measured; `bin/trellis-eval` 8,074,594 bytes) with `CGO_ENABLED=0 -trimpath -buildvcs=false -ldflags="-s -w"` including the pure-Go SQLite driver (`modernc.org/sqlite`); no CGO is required. `trellisctl` shares the same static build flags and pure-Go SQLite driver. The refreshed PGO profile `cmd/trellis/default.pgo` is **20,007 bytes (~20 KB)**.

## PGO workflow

```bash
mise run pgo:collect   # benchmarks with -cpuprofile, merges to cmd/trellis/default.pgo
mise run pgo:build     # production build; Go applies cmd/trellis/default.pgo automatically
```

`scripts/pgo-collect.sh` runs `Benchmark(EncodeSearchResponse|HandleSearch)` in `internal/httpapi` and `BenchmarkFuse` in `internal/search` with `-cpuprofile`, merges the profiles with `go tool pprof -proto`, and writes the profile. Go's default `-pgo=auto` picks up `default.pgo` from the `cmd/trellis` main package directory without extra flags. Regenerate after hot-path changes.

## Where the performance comes from

| Area | Mechanism |
| --- | --- |
| HTTP path | Manual path/method switch router, one write per response, explicit `Content-Length`, lightweight capture writer/event context for status/bytes (enqueue skipped when telemetry logger is nil), request-ID validation without allocation on valid inbound IDs |
| JSON response | Pooled `[]byte` buffers (`sync.Pool`), `jsontext.AppendQuote`, `strconv.Append*`, no reflection or intermediate buffers; dedicated byte-level encoders for route explanations, extract warnings, and research pagination/answer |
| Request body | Single pooled-buffer read with `io.LimitReader(max+1)`, pre-checked `Content-Length`, `encoding/json/v2` decode |
| Routing | Regex intent/strategy resolution runs on the query string only; priority planner and capability checks are slice/map lookups with a health score read; `Explain` reuses resolution without provider calls |
| Search fan-out | One goroutine per leg/provider, independent outcome slots (no channels/mutex), per-leg 3.5s soft deadlines (full timeouts for `max`), sequential priority fallback on single-provider dispatch |
| Fusion | Preallocated value slice, quality-weighted RRF (k=60), deterministic sort, MinHash fuzzy dedupe only when >1 result remains |
| Caching | 64-shard TTL cache (RW mutex per shard) + `singleflight` coalescing of identical requests; immutable cached responses cloned per return; `force_fresh` skips cache reads/writes (requests still pass through singleflight); research page cache 120s TTL |
| Upstream HTTP | Shared transport: HTTP/2, 256 idle conns, 32 idle/host, 64 max/host, 90s idle timeout, 32 KiB read/write buffers; per-provider circuit breaker fails fast when open |
| Extraction | Hosted extractors first (Firecrawl/Parallel/You.com/Exa/Epochal/Tavily/Jina in allowlist order), then keyless SSRF-safe native last-resort fallback, quality gate before accepting content, injection scan, rune-safe truncation, 8 URL workers |
| Research | Web search with 4 scrape workers, 60s outer budget, 2s reserve, skip scrape under 5s remaining; signed cursors + cached page slicing |
| Auth | Disabled default is a nil-store pass-through; enabled path uses amortized in-memory token cache, single mutex for atomic RPM/daily windows |
| Telemetry | Lock-light buffered channel enqueue; one background worker batching inserts every 250ms; cost parsing only on provider attribution labels |
| State | Keypool membership/rotation guarded by an RWMutex with per-slot atomic cooldowns/failure counters, version-gated state transitions, and callbacks outside the lock; health tracker and circuit breaker use tiny mutex critical sections; SQLite write-through only on key state transitions; periodic snapshot flush every 10s |
| Persistence | Pure-Go SQLite (WAL, one connection), env-key seed + state load at startup, migrations on open, `0600` database file |
| MCP | Stateless Streamable HTTP with `JSONResponse: true` (no sessions, no SSE) plus stdio over the same server; enum schemas built once at startup; untrusted framing is string concatenation around rendered content |
| Compile | `-trimpath`, `-ldflags="-s -w"`, `CGO_ENABLED=0`, PGO with `default.pgo` |

## Reproduce

```bash
mise install
mise run bench
mise run pgo:collect
mise run pgo:build
```

These microbenchmarks measure the local path only. Real search latency is dominated by upstream providers and is bounded by `TRELLIS_SEARCH_TIMEOUT` (default 10s per attempt), `TRELLIS_EXTRACT_TIMEOUT` (25s per provider attempt; each URL chain is bounded by `2*(TRELLIS_EXTRACT_TIMEOUT + TRELLIS_RATE_LIMIT_RETRY_BUDGET)`), the 60s outer search and research budgets, and the 3.5s blend-leg soft deadlines (`max` uses full per-provider timeouts). Use `TRELLIS_SEARCH_CACHE_TTL`, `TRELLIS_EXTRACT_CACHE_TTL`, and the key pool (`TRELLIS_<NAME>_API_KEYS`) to trade freshness and quota for throughput. Evaluation runs in `cmd/trellis-eval` are bounded by `-concurrency` (default 4) and `-timeout` per provider attempt.
