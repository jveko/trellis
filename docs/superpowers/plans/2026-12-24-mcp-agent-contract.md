# MCP Agent Contract Implementation Plan

> **For agentic workers:** Execute tasks with the swarm/subagent workflow. Tasks 1-3 have disjoint file ownership and run in parallel; Task 4 runs after Task 1. Each implementer reads its brief and the spec at `docs/superpowers/specs/2026-12-24-mcp-agent-contract-design.md`; do not edit files owned by another task.

**Goal:** Make Trellis's five MCP tools truthful, compact, and reliable for agents: narrow effective schemas, fix silent correctness bugs, refresh provider metadata from live configuration, and make errors/output deterministic and tested.

**Architecture:** Keep the five tool names and REST API compatibility. Build MCP provider enums/hints/health from effective `ProviderSets`; validate semantic constraints in handlers; fix aggregator behavior (soft-404, continuation validation, research page caps); render Markdown with explicit provenance/truncation/cursor preservation; rebuild the MCP server when effective provider sets change.

**Tech Stack:** Go 1.27.5, `github.com/modelcontextprotocol/go-sdk v1.9.1`, `github.com/google/jsonschema-go`, standard `testing`, `httptest`, existing SQLite/stubs.

**Spec:** `docs/superpowers/specs/2026-12-24-mcp-agent-contract-design.md`

## Global Constraints

- Keep tool names exactly `search`, `extract_url`, `trellis_map`, `research`, `trellis_health`; five tools only.
- No new dependencies; Go 1.27.5; gofmt + `go vet` + race tests.
- REST behavior stays stable except: `research` accepts optional `max_page_chars`; research continuation rejects mismatched/extra fields; extract soft-404 rejection applies in the quality gate.
- No live provider/network calls in tests.
- Never expose secrets or raw upstream bodies in errors, descriptions, logs, or health output.
- Do not edit `internal/webui/dist` or generated web assets.
- Follow existing error sentinels/typed errors and JSON naming (`snake_case`).

## Review Focus

- `extract_url` with `concise=true` and omitted `max_chars` must actually cap at 1200, not 8000.
- A cursor-bearing `research` call with extra/mismatched fields must return a typed invalid_request with `param`, not silently ignore; truncating Markdown must never drop the pagination cursor.
- Provider enums and unknown-provider hints must reflect live admin key changes and effective `TRELLIS_EXTRACT_PRIORITY` (including native), not a stale registry snapshot.
- Obvious short 404/not-found shells must become per-URL `not_found` errors without rejecting long documentation pages that mention HTTP 404.
- Every `ToolError` Markdown summary must contain a retry marker consistent with `retryable`, and `extract_url` all-URL failure must satisfy the published error output schema.

---

## Task 1: MCP contract core, errors, and health (owner: mcp-core)

**Files (exclusive owner):**
- Modify: `internal/mcp/schema.go`, `internal/mcp/server.go`, `internal/mcp/errors.go`, `internal/mcp/server_test.go`
- Modify: `internal/provider/types.go` (only `HealthStatus` `Map` field)
- Do not modify: `internal/mcp/format.go`, `internal/extract/*`, `internal/research/*`, `internal/app/*`, `docs/**`

**Interfaces produced (other tasks depend on these):**
- `internal/provider`: `HealthStatus.Map bool` JSON `"map,omitempty"`.
- `internal/mcp/server.go`:
  ```go
  type ProviderSets struct {
      Search  []string
      Extract []string // effective configured extractors in chain order, including "native" last
      Map     []string
  }
  type HealthCapabilities struct {
      Search  []string `json:"search"`
      Extract []string `json:"extract"`
      Map     []string `json:"map"`
  }
  type HealthResult struct {
      Providers           []provider.HealthStatus `json:"providers"`
      Healthy             bool                    `json:"healthy"`
      ConfiguredProviders int                     `json:"configured_providers"`
      Capabilities        HealthCapabilities      `json:"capabilities"`
  }
  ```
  Add `ProviderSets *ProviderSets` to `Options`; nil falls back to registry priority filtered by `Configured` (extract appends `native`).
- `internal/mcp/errors.go`: `ToolError.URLErrors []extract.URLError` JSON `"url_errors,omitempty"`.
- `internal/mcp` classifier handles `*research.InvalidContinuationError` from Task 3:
  ```go
  type InvalidContinuationError struct {
      Param    string
      Message  string
      HintText string
  }
  func (e *InvalidContinuationError) Error() string
  func (e *InvalidContinuationError) Hint() string
  ```
  (Task 3 adds the type; this task references it and must compile once both land.)

**Steps:**
- [ ] Update server instructions and all five tool descriptions/titles/annotations per design section 1; publish `ProviderSets`-derived enums/examples/capability notes and configurable defaults.
- [ ] Narrow schemas per design section 2: remove search `mode=research`, `strategy=deep/max`, `search_depth`, `response_format`; keep REST unaffected; narrow research strategy to `auto|balanced|verify`; add `query` minLength, `max_page_chars` (default 8000), extract `url` minLength + `urls` minItems, remove `max_chars` default, add provider defaults; set tool top-level titles and annotations.
- [ ] Add handler validation: provider/provider-conflict rejection for search/extract/map (`param: "providers"`); real calendar date validation for search/research (`provider.ValidDate`) with `from_date`/`to_date` params; extract combined URL count max 20 and `param: "url"` vs `"urls"` selection; research `max_page_chars` bounds and pass to `research.Request.MaxPageChars` (Task 3 field).
- [ ] Implement uniform `extract_url` all-URL failure: `isError:true`, `structuredContent.error` aggregate ToolError with `url_errors`, aggregate code `not_found` when all errors are not_found else `provider_error`, retryability any/min retry-after; keep Markdown summary.
- [ ] Make error classification tool-aware and effective-provider-aware per design section 4: retry marker always matches; internal_error non-retryable; tool-specific hints/timeouts/no_providers/unknown provider values; param extraction; cursor continuation mapping; schema validation hint/message fixes (no `tools/list`, string-or-array wording when identifiable).
- [ ] Implement health result fields: configured count, capabilities lists (configured + `IsHealthy()` + Search/Extract/Map), healthy only when `provider.HealthyStatuses` and configured > 0; health description updated. `formatHealthMarkdown` is owned by Task 2 and consumes these fields.
- [ ] Update `server_test.go` for changed schemas/descriptions/validation/health/error expectations; add focused tests for every new rule (concise default schema absence, conflict params, real date validation, extract failure schema, retryable prose, provider-set-derived hints/enums, health capability counts).
- [ ] Verify: `gofmt -w internal/mcp internal/provider/types.go`, `go vet ./internal/mcp/... ./internal/provider/...`, `go test -race ./internal/mcp ./internal/provider`. Report status, commits, and any failures caused by waiting on Task 2/3 interfaces.

## Task 2: MCP Markdown formatting (owner: mcp-format)

**Files (exclusive owner):**
- Modify: `internal/mcp/format.go`
- Create: `internal/mcp/format_test.go`
- Do not modify: `internal/mcp/server.go`, `schema.go`, `errors.go`, `server_test.go`, other packages.

**Interfaces consumed:** `HealthResult` fields from Task 1 (`ConfiguredProviders`, `Capabilities`, `Providers` with `Map`/`IsHealthy()`), existing `search.Response`, `extract.Response`, `research.Response`/`ScrapedPage`/`Pagination`, `extract.MapResponse`, `provider.HealthStatus`.

**Steps:**
- [ ] Search Markdown: answer inside `<untrusted_web_content>`; citations immediately after answer; results with provider attribution when present; snippet truncation marker; citation cap shows "showing X of N"; provider errors include code/hint/retryable/retry-after when present.
- [ ] Extract Markdown: provider attribution per result; explicit truncation markers; per-URL errors include code/hint/retryable/retry-after/attempt count; all-failure summary lists URL errors.
- [ ] Research Markdown: reserve pagination footer (cursor hint) before truncating body and append it after truncation; close untrusted tags; answer inside untrusted frame; citations after answer on page 1; "showing X of N" for capped citations/web sources; page X of Y; scraped-page error hint/retryable/retry-after; respect `page.Truncated`/page cap.
- [ ] Health Markdown: icon based on `IsHealthy()`; show `Configured: N`, healthy verdict, capability lists (`search`/`extract`/`map`), and unhealthy reasons (circuit/quota/no keys/last error code/time) without leaking secrets; keep map capability visibility.
- [ ] Map Markdown unchanged except any provider/count clarity consistent with design.
- [ ] Add `format_test.go` covering answer framing, citation order/count, cursor survives truncation, health reasons/capabilities, provider errors, truncation markers.
- [ ] Verify: `gofmt -w internal/mcp/format.go internal/mcp/format_test.go`, `go vet ./internal/mcp/...`, `go test -race ./internal/mcp -run 'TestFormat|TestResearch|TestHealth'` (adjust if tests wait on Task 1 fields). Report status/commits/concerns.

## Task 3: Aggregator correctness and research caps (owner: aggregators)

**Files (exclusive owner):**
- Modify: `internal/extract/quality.go`, `internal/extract/extract.go` and extract tests (`internal/extract/*_test.go`)
- Modify: `internal/research/research.go`, `internal/research/pagination.go`, research tests (`internal/research/*_test.go`)
- Modify: `internal/httpapi/server.go` and `internal/httpapi/server_test.go` (only research request parsing/error mapping for new field/error)
- Do not modify: `internal/mcp/*`, `internal/app/*`, `internal/provider/*`.

**Interfaces produced:**
- `internal/research`:
  ```go
  type InvalidContinuationError struct {
      Param    string
      Message  string
      HintText string
  }
  func (e *InvalidContinuationError) Error() string
  func (e *InvalidContinuationError) Hint() string
  ```
  Add `MaxPageChars int` JSON `"max_page_chars,omitempty"` to `Request`.
- `internal/extract` quality gate returns per-URL `provider.ErrorCodeNotFound` for conservative soft-404 shells.
- HTTP `/v1/research` parses optional `max_page_chars` (integer, invalid -> 400 param `max_page_chars`) and maps `*research.InvalidContinuationError` to 400 `invalid_request` with `param`/hint.

**Steps:**
- [ ] Soft-404 detection: add a conservative detector for short pages whose title/leading content is a 404/not-found/error-page shell; reject as per-URL `not_found` with hint, do not return as content; keep long substantive HTTP-404 documentation pages accepted. Add tests for both.
- [ ] Research `MaxPageChars`: validate/clamp 0 -> existing 50000 default; apply as per-page extract max chars in `scrapeTargets`/`scrapeOne`; propagate `Truncated`; include field in continuation rejection checks; add tests for cap and truncated flag.
- [ ] Continuation validation in `continueResearch`: if query supplied and differs -> `InvalidContinuationError{Param:"query", ...}`; if any non-query request field is set (`WebMaxResults`, `ScrapeTopN`, `Mode`, `Intent`, `Strategy`, `IncludeDomains`, `ExcludeDomains`, `FromDate`, `ToDate`, `PageSize`, `MaxPageChars`, `Synthesize`) -> `InvalidContinuationError` with that param and clear hint. Keep malformed/expired token sentinels unchanged. Add tests.
- [ ] HTTP research parsing/mapping for `max_page_chars` and `InvalidContinuationError`; preserve existing API behavior/tests and add focused tests.
- [ ] Verify: `gofmt -w internal/extract internal/research internal/httpapi`, `go vet ./internal/extract/... ./internal/research/... ./internal/httpapi/...`, `go test -race ./internal/extract ./internal/research ./internal/httpapi`. Report status/commits/concerns.

## Task 4: App discovery wiring and docs (owner: app-docs, after Task 1)

**Files (exclusive owner):**
- Modify: `internal/app/app.go`; create `internal/app/mcp_cache.go` if useful; add app tests (new file or existing app MCP tests)
- Modify: `docs/mcp.md` (and any MCP-specific sections in `docs/architecture.md`/`README.md` that document the old schema; keep REST docs accurate)
- Do not modify: `internal/mcp/*`, `internal/extract/*`, `internal/research/*`, `internal/provider/*`.

**Interfaces consumed:** Task 1 `mcp.Options.ProviderSets`, `HealthResult`/`HealthCapabilities`; `provider.HealthStatus.Map`; Task 3 `research.Request.MaxPageChars`.

**Steps:**
- [ ] Compute effective configured provider sets in app: search (`searchOrder` filtered by configured), extract (`extractOrder` filtered, including native), map (configured map provider names in map order). Pass `ProviderSets` to MCP server construction.
- [ ] Add MCP server cache keyed by a deterministic fingerprint of provider sets; HTTP handler factory and `App.MCPServer()` use cache and rebuild when admin key add/enable/disable/delete changes sets. Ensure base `Options`/closures are safe across rebuilds; tests cover key add/remove refresh and effective extract allowlist enum; update app tests for changed health fields.
- [ ] Populate `providerEntry.map` from registry `info.Map` and set `HealthStatus.Map` in `healthFn`.
- [ ] Update MCP docs for narrowed schema/fields (`mode`, `strategy`, removed `search_depth`/`response_format`, research strategy, `max_page_chars`, continuation rules, provider conflict rules, extract URL/concise behavior, health capabilities) and note REST retains deep/max/search_depth/response_format.
- [ ] Verify: `gofmt -w internal/app`, `go vet ./internal/app/...`, `go test -race ./internal/app ./internal/httpapi ./internal/mcp ./internal/provider`. Report status/commits/concerns.
