# Key and Token Management — Backend Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add admin-authorized, live provider-key and API-token management to Trellis's backend (store, auth, mutable key pools, dynamic provider readiness, admin manager, HTTP API, CLI).

**Architecture:** Extend `api_tokens` with `standard`/`admin` roles and a fail-closed admin authorization path. Rewrite `keypool.Pool` around append-only stable slots so pools mutate in place; construct every keyed provider at startup with its pool and add a dynamic configured predicate to search/extract/map so unconfigured providers behave exactly as before. A new `internal/admin` manager serializes key/token mutations, keeps SQLite + live pools + auth cache consistent, and exposes secret-free DTOs used by new `/v1/keys`, `/v1/tokens`, and `/v1/me` endpoints.

**Tech Stack:** Go 1.27.5, pure-Go SQLite (`modernc.org/sqlite`), `encoding/json/v2`, stdlib `testing`, `net/http` + `net/http/httptest`.

**Spec:** `docs/superpowers/specs/2026-12-22-key-management-ui-design.md` (read it alongside this plan; the frontend plan is `2026-12-23-key-management-console.md`).

## Global Constraints

- Go 1.27.5; gofmt; use repo `mise` tasks or `go test -race`/`go vet` directly. No new Go dependencies.
- No live provider/network calls in tests: `httptest` servers, temp SQLite, stubs only. Close stores/apps with `t.Cleanup`.
- Secret rule: no raw provider key or API token may appear in any list response, error message/hint, log line, telemetry field, or non-creation response. API token plaintext appears only in `POST /v1/tokens` 201 response. Use fixed error strings; remember `writeAPIError` persists messages to `request_log`.
- Existing behavior parity is mandatory: never-configured vs configured-but-disabled provider errors, Jina keyless behavior, extract allowlist/order, map no-provider `ErrNoProviders`, search provider-name ordering, health JSON shape. Existing test suites must stay green (update only assertions that pin changed singletons like schema version or new constructor signatures).
- Admin management routes require an active `admin` token even when `TRELLIS_REQUIRE_AUTH=false`; missing/invalid → 401, valid non-admin → 403 `admin_required`; fail closed (404 along the normal route path if manager/guard are nil). `/v1/me` never consumes quotas.
- HTTP admin DTO timestamps are RFC3339 UTC strings; nullable timestamps are JSON `null`. JSON tags are snake_case. List DTOs always encode empty slices as `[]`, never `null`.
- Manager lookups (`HasKeys`, validation) normalize provider names with `strings.ToLower(strings.TrimSpace(name))`.
- Follow package test style: `package foo_test` by default; in-package only where existing tests do (`app`, `httpapi`, `keypool`, `tokenauth`, CLI).
- One logical change per commit, conventional commit subjects (lowercase imperative, no period). No `--no-verify`.

## Review Focus

- **Secret leakage (most likely):** `KeyRecord`/`TokenRecord` or `KeyView` accidentally including raw values; error paths wrapping raw DB/validation input into `writeAPIError`; token creation response cached/repeated; CLI printing an unmasked token on list.
- **Admin boundary fail-open:** `/v1/keys` and `/v1/tokens` reachable with no token when `RequireAuth=false`, or a standard token allowed; 401 vs 403 wrong; `/v1/me` consuming RPM quotas or forcing auth; invalid stored token behavior.
- **Provider parity during dynamic readiness:** unconfigured providers selected by auto routing/extract/map (health pollution, wrong 502 vs 503/400); configured-all-disabled no longer returning 502 `provider_error`; Jina keyless-with-disabled-key status; map returning `MapError` instead of `ErrNoProviders`; names ordering.
- **In-flight key races:** late `Success/Fail` on a disabled/removed slot writing stale state to a re-enabled/re-added row; callbacks invoked under a pool lock; round-robin bias after tombstones; `Sync` dropping retained failure/cooldown state.
- **Token lifecycle:** cached active token still accepted after disable/remove (60 s TTL); self-disable/delete and last-admin lockout; `daily_limit: 0` effective semantics vs server default; sampled `last_used_at` writing on every request.

**Task order note:** Task 8 (HTTP API) adds `httpapi.Options.Admin`, which Task 7 (app wiring) imports. Implement **Task 8 before Task 7** (or treat Server-vs-app wiring as one integration unit, committing Task 8's HTTP tests against the stub first and then Task 7's app integration). All other tasks run in numeric order. The frontend plan depends on the completed backend plan.

---

### Task 1: Store — token roles, admin invariants, key state by record ID

**Files:**
- Modify: `internal/store/store.go`, `internal/store/tokens.go`
- Test: `internal/store/store_test.go`, `internal/store/tokens_test.go`, `internal/store/request_log_test.go` (version expectations only if affected)

**Interfaces:**
- Consumes: existing schema v4/migrations, `KeyRecord`, `TokenRecord`, `rowScanner`.
- Produces:
  - `const TokenRoleStandard = "standard"`, `const TokenRoleAdmin = "admin"`; `TokenRecord.Role string`
  - `var ErrInvalidTokenRole`, `var ErrLastAdminToken`
  - `func (s *Store) CreateToken(name string, rpmLimit, dailyLimit int) (TokenRecord, error)` — unchanged behavior, delegates with `TokenRoleStandard`
  - `func (s *Store) CreateTokenWithRole(name, role string, rpmLimit, dailyLimit int) (TokenRecord, error)`
  - `func (s *Store) KeyByID(id int64) (KeyRecord, error)`
  - `func (s *Store) UpdateKeyStateByID(id int64, failures int, cooldownUntil time.Time) error` (remove `UpdateKeyState(provider, key, ...)`)
  - `schemaVersion = 5`

- [ ] **Step 1: Write failing store tests**

Add tests (exact assertions):
- `TestMigrationV4AddsTokenRoleDefaultStandard`: create a temp DB using `sql.Open("sqlite", path)` with `schema_migrations` rows 1..4, a v4 `api_tokens` table (no `role` column) and one inserted token row, close raw DB, then `store.Open(path)`. Assert `ListTokens()[0].Role == store.TokenRoleStandard`; assert a `CreateTokenWithRole("admin-console", store.TokenRoleAdmin, 0, 0)` returns `Role == "admin"`; assert reopening preserves role.
- `TestCreateTokenWithRole`: round-trips `standard` and `admin`; `CreateToken` defaults to `standard`; `CreateTokenWithRole("x", "owner", 0, 0)` returns `ErrInvalidTokenRole` (use `errors.Is`); name/limit validation unchanged.
- `TestLastActiveAdminTokenProtected`: `CreateTokenWithRole("a1", store.TokenRoleAdmin, 0, 0)`; `SetTokenActive(a1.ID, false)` → `ErrLastAdminToken`; `DeleteToken(a1.ID)` → `ErrLastAdminToken`; create standard token and confirm it does not satisfy the invariant; create `a2` admin → disabling/deleting `a1` succeeds; then disabling/deleting `a2` fails; inactive admin (`a3` disabled while `a2` active then delete `a2`? cover: an inactive admin does not count as active). Assert `TokenByValue` still finds `a1` active after rejected calls.
- `TestUpdateKeyStateByID`: add key, `UpdateKeyStateByID(rec.ID, 2, cooldown)` updates list result; missing ID returns nil; negative failures clamp to 0. Replace existing `UpdateKeyState` calls in store tests with `UpdateKeyStateByID(record.ID, ...)` (`TestStorePersistence` around lines 94-121/169-171/405-407/472-476).
- Update `TestOpenRejectsNewerSchema` to insert schema version `6` and expect `"6"`; update any `MAX(version)` assertion to expect `5`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/store -run 'Test(MigrationV4AddsTokenRole|CreateTokenWithRole|LastActiveAdminToken|UpdateKeyStateByID|OpenRejectsNewer)'`
Expected: compile/test failures (`Role` undefined, `CreateTokenWithRole` undefined, version mismatch).

- [ ] **Step 3: Implement store changes**

- Bump `schemaVersion` to `5`. In `migrate`, after the `version < 4` block add `version < 5`: inspect `api_tokens` columns (reuse/generalize column check), add `ALTER TABLE api_tokens ADD COLUMN role TEXT NOT NULL DEFAULT 'standard'` if missing, insert `schema_migrations` row 5.
- Add role constants and errors; update `TokenRecord`, `tokenColumns` (`..., role, ...`), `CreateTokenWithRole`, `scanToken`, `INSERT` statement.
- `CreateToken` calls `CreateTokenWithRole(name, TokenRoleStandard, rpm, daily)`.
- Implement last-admin checks inside a transaction in `SetTokenActive` (when deactivating) and `DeleteToken`: read target row (`role`, `active`); missing → existing not-found error; if target is active admin and `SELECT COUNT(*) FROM api_tokens WHERE role = 'admin' AND active = 1` ≤ 1 → `ErrLastAdminToken`; otherwise perform update/delete and commit; return refreshed record for `SetTokenActive`.
- Export `KeyByID` (wrap `keyByID`; remove duplicate private method if replaced).
- Replace `UpdateKeyState` with `UpdateKeyStateByID(id int64, failures int, cooldownUntil time.Time) error` (`UPDATE api_keys SET failure_count=?, cooldown_until=?, updated_at=? WHERE id=?`, clamp negatives, missing rows ignored).

- [ ] **Step 4: Run store tests to verify pass**

Run: `go test -race ./internal/store`
Expected: PASS.

- [ ] **Step 5: Commit**

`feat(store): add token roles, last-admin guard, and key state by id`

---

### Task 2: Token auth — admin authorization, identify, invalidation, sampled last-used

**Files:**
- Modify: `internal/tokenauth/tokenauth.go`
- Test: `internal/tokenauth/tokenauth_test.go`

**Interfaces:**
- Consumes: `store.CreateTokenWithRole`, `store.TokenRoleAdmin`, `store.TokenRoleStandard`, `store.TouchToken`, `store.SetTokenActive`, `store.TokenByValue`.
- Produces:
  - `AuthResult.Role string`
  - `func (g *Guard) RequireAuth() bool`
  - `func (g *Guard) AuthorizeAdmin(r *http.Request) AuthResult`
  - `func (g *Guard) Identify(r *http.Request) AuthResult`
  - `func (g *Guard) InvalidateTokens()`
  - unexported test seam `now func() time.Time` on `Guard` (default `time.Now`), `touchInterval = time.Minute`

- [ ] **Step 1: Write failing tests**

Add helpers `mustCreateAdminToken(t, st, name)` and keep existing `mustCreateToken` (standard). Tests:
- `TestAuthorizeAdminRequiresAdminEvenWhenAuthDisabled`: `guard := newTestGuard(t, false, 0, 0)`; admin token → `Allowed=true, TokenID=admin.ID, Role="admin"`; standard token → `Allowed=false, Status=403, Code="admin_required", Message="admin access required", TokenID=standard.ID`; no token → 401 `unauthorized`; invalid token → 401; inactive admin → 401.
- `TestAuthorizeAdminAppliesLimits`: admin token with `rpm=1`; first `AuthorizeAdmin` allowed; second → 429 `rate_limited` with `RetryAfter > 0`; `Authorize` still sees role.
- `TestIdentify`: requireAuth=false and true cases: no token → `Allowed=true, TokenID=0, Role=""`; valid standard/admin → TokenID + matching Role; invalid/inactive → 401 `unauthorized`. With rpm=1, call `Identify` 3 times → never 429 (no quota increments).
- `TestInvalidateTokensImmediateRevocation`: requireAuth=true guard; token authorized (populates cache); `st.SetTokenActive(id,false)` (ignore last-admin rule by using standard token); assert cached guard still allows once (documents 60 s cache) OR skip that nuance; call `guard.InvalidateTokens()`; next `Authorize` → 401.
- `TestSampledTouchToken`: use white-box package; `guard.now = func() time.Time { return now }`; create standard token; `Authorize` at `T0` → `TokenByValue(...).LastUsedAt` equals `T0.Truncate`/millis match; `st.TouchToken(id, T0.Add(-time.Hour))` as sentinel; set `now = T0+30s`; `Authorize`; last-used still sentinel; set `now = T0+61s`; `Authorize`; last-used equals `T0+61s` (compare `UnixMilli()`).
- `TestRequireAuthGetter`: `NewGuard(st,true,...)` true, false case false, nil guard? (method on nil guard returns false or guard not called; define `if g==nil { return false }`).

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/tokenauth -run 'Test(AuthorizeAdmin|Identify|InvalidateTokens|SampledTouch|RequireAuth)'`
Expected: compile failures for missing methods/fields.

- [ ] **Step 3: Implement**

- Add `Role` to `AuthResult`; populate in `checkLimits` results (allowed and rate-limited) from `record.Role`. Keep existing unauthorized helper behavior (`TokenID: 0, Role: ""`).
- Add `now func() time.Time` initialized to `time.Now` in `NewGuard`; use `g.now().UTC()` in `Authorize`/`AuthorizeAdmin` and `checkLimits` timestamp usage. Keep existing tests compatible (wall clock).
- `AuthorizeAdmin`: nil guard → unauthorized; extract token; empty → `unauthorized("missing API token")`; lookup; `!found || !record.Active` → unauthorized; `record.Role != store.TokenRoleAdmin` → `{Allowed:false, TokenID: record.ID, Role: record.Role, Status:403, Code:"admin_required", Message:"admin access required"}`; otherwise `res := g.checkLimits(record, g.now().UTC())`; if `res.Allowed` call `g.touch(record.ID, g.now().UTC())`; return res.
- `Authorize`: after allowed `checkLimits`, call `g.touch(record.ID, now)` (only when requireAuth true and allowed; open-auth anonymous has no ID). Do not touch on `Identify`.
- `Identify`: nil guard or empty token → `AuthResult{Allowed:true, Status:200}`; lookup; `!found || !record.Active` → `unauthorized("invalid API token")`; else `{Allowed:true, TokenID: record.ID, Role: record.Role, Status:200}`. Never call `checkLimits`.
- `InvalidateTokens`: under `g.mu`, replace `g.cache` with empty map (keep rate/daily windows). `RequireAuth()` returns `g != nil && g.requireAuth`.
- `touch(id, now)`: under `g.mu`, if `touches[id]` exists and `now.Sub(last) < time.Minute` return; else set `touches[id]=now`; unlock; call `g.store.TouchToken(id, now)` ignoring error (nil store safe). Add `touches map[int64]time.Time` initialized in `NewGuard`; prune stale entries during existing cache sweep (optional: delete entries older than 10m while sweeping) — keep it simple and bounded per token count.
- Ensure `lookup` caches `record` including `Role` (record already carries it).

- [ ] **Step 4: Run tests**

Run: `go test -race ./internal/tokenauth`
Expected: PASS.

- [ ] **Step 5: Commit**

`feat(tokenauth): add admin guard, identify, cache invalidation, and sampled last-used`

---

### Task 3: Key pool — stable-slot mutable pool

**Files:**
- Modify: `internal/keypool/keypool.go`
- Test: `internal/keypool/keypool_test.go`

**Interfaces:**
- Consumes: existing provider `DoWithKeysOpts` call sites (`Acquire`, `Len`, `Available`, `RetryAfter`, `Success`, `Fail`, `Cool`, `Exhaust`, `Failures`).
- Produces:
  - `Key.ID int64` (store record ID; 0 for test/non-DB keys)
  - `Options.OnChange func(handle int, keyID int64, key string, fails uint32, cooldownUntil time.Time)` — called outside locks
  - `func (p *Pool) Sync(keys []Key)` — reconcile active set from `keys`; preserve state for retained slots; tombstone missing; append new slots; never call `OnChange`
  - `func (p *Pool) IsActiveHandle(handle int) bool`
  - existing method signatures unchanged; `Len()` = active enabled slots; `Acquire` returns stable slot handle; handles never reused; inactive handles make `Success/Fail/Cool/Exhaust/Failures` no-op without callback.

- [ ] **Step 1: Write failing tests + update existing callback signatures**

Update existing `Options{OnChange: func(...)}` tests (`keypool_test.go:466-470,552-556`) to the new 5-arg signature. Add tests:
- `TestPoolSyncMembershipPreservesState`: create pool with keys `A(ID=1), B(ID=2)`; `idxA,_,_ := Acquire()`; `Fail(idxA)`; `Sync` with `A(ID=1), B(ID=2), C(ID=3)`; assert `Len()==3`, `Failures(idxA)==1`, acquiring yields A/B/C (order/round-robin), new C usable; `Sync` with only `C`; assert `Len()==1`, acquiring A/B handles fails, only C; `Sync(nil)` → `Len()==0, Acquire ok=false, Available()==0, RetryAfter()==0`; `Sync` with A again creates a handle different from `idxA` and `Failures(new)==0`.
- `TestPoolRemovedHandleIsInert`: after removing a key via `Sync`, calling `Fail/Success/Cool/Exhaust` with old handle does not panic, does not fire `OnChange`, and `Failures(old)==0`; re-adding same value doesn't see old state.
- `TestPoolRoundRobinAfterTombstones`: pool 3 keys, remove key 0 via `Sync`; 100 `Acquire` calls distribute exactly 50/50 across remaining handles and return matching key values; `Available`/`RetryAfter` ignore removed/cooling tombstones.
- `TestPoolOnChangeCarriesHandleAndRecordID`: callback records `(handle,keyID,key,fails,cooldown)` and calls `p.Available()` inside callback (proves outside lock); `Fail` first two strikes report failures 1,2; third reports `fails=0` and 24h cooldown; `Success` notifies only when state changed; a removed slot produces no callback.
- `TestPoolConcurrentSyncAndAcquire`: workers loop `Acquire`/`Success`/`Fail`/`Failures` while another goroutine calls `Sync` alternating 2-key/1-key/empty sets; run under `-race`, assert no panic and final `Len()` matches last sync.
- Keep all existing static-pool tests passing (initial handles `0..n-1`, order, fairness, cooldown boundaries, empty pool).

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/keypool`
Expected: compile errors (`ID`, `Sync`, `IsActiveHandle`, OnChange arity).

- [ ] **Step 3: Implement stable-slot pool**

Structure suggestion:
```go
type slot struct {
    id            int64
    key           string
    active        bool
    failures      atomic.Uint32
    cooldownUntil atomic.Int64
}
type Pool struct {
    mu            sync.RWMutex
    slots         []*slot // index = stable handle, append-only
    active        []int   // active handles in slot order
    next          atomic.Uint64
    now           func() time.Time
    reenableAfter time.Duration
    onChange      func(handle int, keyID int64, key string, fails uint32, cooldownUntil time.Time)
}
```
- Constructor: normalize/trim/dedupe values preserving first occurrence; assign initial handles `0..n-1`, `ID` from `Key.ID`, restore failures/cooldown; no `OnChange` calls.
- `Sync`: take write lock; normalize/trim/skip empty/dedupe `keys` preserving input order; build lookup of currently active slots by record ID when `Key.ID != 0`, else by value for `ID==0`; retained slots keep their handle and current atomics (ignore incoming Fails/Cooldown for retained); new keys append a `*slot` with provided Fails/Cooldown (fresh zeros for re-enabled records); any previously active slot not retained becomes `active=false`; rebuild `active` handles by ascending handle (so existing order preserved, new appended); unlock. Never invoke callback.
- `Acquire`: RLock; n := len(active); if 0 → false (never index `next % 0`); start := (next.Add(1)-1) % n; scan `active` starting at start; choose first slot with cooldownUntil <= now; return handle, key, true (unlock before return).
- `cool`/`notify`: slot methods validate `handle` range, `slots[handle].active`; atomics for cooldown/failures. `notify`: RLock, verify handle active, snapshot id/key/fails/cooldown, RUnlock, call onChange outside lock. `Success`: only clear/notify if active and state changed. `Fail`: increment; if >=3 reset failures 0, cool reenableAfter, notify; else cool min(1<<fails s, 1h), notify. `Failures` returns 0 for inactive/out-of-range.
- `Len()` under RLock returns `len(active)`; `Available()` iterates active slots with cooldown<=now; `RetryAfter()` iterates active slots: if any ready return 0; if none active or all cooling compute min wait (no active → 0).
- `IsActiveHandle(handle)`: validate index and `slot.active` under RLock.
- Keep `New`, `NewWithReenable`, `NewWithOptions` semantics; `Options.ReenableAfter<=0` fallback 24h; `now` default `time.Now`.

- [ ] **Step 4: Run tests**

Run: `go test -race ./internal/keypool`
Expected: PASS. Also `go test ./internal/provider/...` still compiles (method signatures unchanged).

- [ ] **Step 5: Commit**

`refactor(keypool): support live membership with stable slots`

---

### Task 4: Provider — distinguish emptied pool from cooling keys mid-call

**Files:**
- Modify: `internal/provider/provider.go`
- Test: `internal/provider/provider_test.go` (or `resilience_test.go`)

**Interfaces:**
- Consumes: `keypool.Pool.Len()`, `RetryAfter()`.
- Produces: `DoWithKeysOpts` returns `ErrNoKeys` when the pool becomes empty during a call; retains 429 "all API keys are cooling down" when active keys remain but all are cooling.

- [ ] **Step 1: Write failing test**

`TestDoWithKeysPoolEmptiedByAdminReturnsNoKeys`: build a pool with 2 keys; fake `http.Client` whose `RoundTripper` on its first request calls `pool.Sync(nil)` and returns a 429 response with a small body (avoids 5xx backoff sleeps); call `provider.DoWithKeysOpts` with a simple newRequest builder and `DoOptions{MaxAttempts: 2}`; assert `errors.Is(err, provider.ErrNoKeys)` (not a 5xx/429 error). Keep an existing all-cooling test asserting a 429 `HTTPError` "all API keys are cooling down" when `pool.Len()>0` but all active keys are cooled (e.g. pool with one key, `pool.Cool(0, time.Hour)`).

- [ ] **Step 2: Run test to verify failure**

Run: `go test ./internal/provider -run 'TestDoWithKeys(PoolEmptiedByAdmin|AllKeysCooling)'`
Expected: new test fails (returns last 5xx error instead of `ErrNoKeys`).

- [ ] **Step 3: Implement**

In `DoWithKeysOpts`'s `if !ok` branch after `keys.Acquire()` failure (around `provider.go:706-726`):
- If `breaker != nil` release probe as today.
- If `keys.Len() == 0`: `return fmt.Errorf("%s: %w", name, ErrNoKeys)` (regardless of prior `lastErr`, so an admin disabling the last key mid-retry surfaces as not configured).
- Otherwise keep existing `lastErr == nil` → 429 cooling path with `RetryAfter()`.
Do not change the initial `keys == nil || keys.Len() == 0` guard.

- [ ] **Step 4: Run tests**

Run: `go test -race ./internal/provider -run 'TestDoWithKeys'` then `go test -race ./internal/provider`
Expected: PASS.

- [ ] **Step 5: Commit**

`fix(provider): report ErrNoKeys when live pool empties mid-call`

---

### Task 5: Search/extract — dynamic configured predicate

**Files:**
- Modify: `internal/search/search.go`, `internal/search/routing.go`, `internal/search/execution.go`, `internal/search/explain.go`; `internal/extract/extract.go`
- Test: `internal/search/search_test.go`, `internal/extract/extract_test.go`

**Interfaces:**
- Consumes: existing provider slices/stubs.
- Produces (both aggregators):
  - `func (a *Aggregator) SetConfigured(fn func(string) bool)` — nil means every registered provider is configured (preserves tests/custom usage).
  - internal `isConfigured(name string) bool` (trim/lower, call predicate).
- Semantics:
  - Search: `canServe` requires configured; explicit provider lists and `resolveExplicitProvider` treat unconfigured as `UnknownProviderError`; `providerOrderNames` filters unconfigured (so auto routing, fallback chains, max, `Search`/`Explain` empty checks all exclude them); `providerExplanations` skips unconfigured; configured predicates returning true still call the provider even if all its keys are disabled (matching today's 502 provider_error behavior).
  - Extract/map: explicit `provider` or `Providers` filter entry that is known but unconfigured returns `providerLookupError` ("... is not configured", 400 `UnknownProviderError`); auto selection skips unconfigured providers without calling them or recording health errors; all-unconfigured auto with no capability request returns `ErrNoProviders` (map too); configured-disabled remains callable and surfaces its typed error.

- [ ] **Step 1: Write failing tests**

Search tests (use existing `stubProvider`/`capabilityProvider`; add a configurable map with `atomic.Bool` or local closure):
- `TestSearchConfiguredPredicateFiltersProviders`: register A and B search stubs; `SetConfigured(func(name string) bool { return enabled[name] })`. With both false: `Search` and `Explain` return `ErrNoProviders`; explicit `provider: "A"` returns `UnknownProviderError`; max returns `ErrNoProviders`. Enable A: `Search` succeeds, B's stub call count stays 0; `Explain` lists only A in fallback/blend/providers; `max` selects only A. Verify health tracker did not record failures for unconfigured B (record calls or score).
- `TestSearchExplicitProvidersSkipsUnconfigured`: request with `providers: ["A","B"]` where B unconfigured → `UnknownProviderError`; filter only A works; when A configured=false and B configured=true with only B, A explicit returns error.
- Extract tests:
  - `TestExtractConfiguredPredicateSkipsUnconfigured`: extract provider stubs A,B + native; predicate false for A,B, true native; auto extraction on a URL calls only native, no `RecordProviderError` for A/B (assert health tracker/provider stub calls); explicit `Provider:"A"` returns `UnknownProviderError` containing "not configured"; enable A → auto uses A only; filter `Providers:["A"]` unconfigured → error, configured → works; aggregator without native and all unconfigured → `ErrNoProviders`.
  - `TestMapConfiguredPredicate`: map-capable stubs firecrawl/tavily; both predicate false → `Map` returns `ErrNoProviders`, neither called; explicit firecrawl unconfigured → `UnknownProviderError`; enable tavily → auto uses tavily only; filter validation same.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/search ./internal/extract -run 'Test(SearchConfigured|SearchExplicitProvidersSkips|ExtractConfigured|MapConfigured)'`
Expected: compile failure (`SetConfigured` missing).

- [ ] **Step 3: Implement**

Search:
- Add `configured func(string) bool` field to `Aggregator`; `SetConfigured` sets it (called during wiring before serving; no lock needed); `isConfigured` helper returns true when nil.
- `search.go`: `canServe(name)` → `p, ok := lookupProvider(name); if !ok || !supportsSearch(p) || !isConfigured(name) { return false }`. In `selectExplicitProviders`, lookup loop must also reject `!isConfigured(name)` (same `UnknownProviderError`). `providerOrderNames` (routing.go) skip `name == "" || !supportsSearch(p) || !isConfigured(name)`. `resolveExplicitProvider` already uses `canServe`. `maxSelection` uses `providerOrderNames`/`selectExplicitProviders` (no extra change except ensure `resolveExplicitProvider` path). `providerExplanations` (explain.go) skip unconfigured providers (`if !a.isConfigured(prov.Name()) { continue }`). `Search`/`Explain` top checks remain `len(a.providerOrderNames()) == 0` (now configured count). `fallbackChain`/`autoOrderNames`/`webBlendCandidates` derive from filtered names; ensure any direct `a.providers` iteration filters (search `providerExplanations`, `maxSelection`, `providerOrderNames`, `webBlendCandidates`).
Extract:
- Add `configured func(string) bool` + `SetConfigured` + `isConfigured` to `extract.Aggregator`.
- `selectProviders`: explicit path requires `ok && isConfigured(key)` else `providerLookupError(key,"extract")`; filter loop requires configured else `providerLookupError`; auto loop skips `!isConfigured(key)`; existing missing-capability/ErrNoProviders logic remains.
- `selectMapProviders`: same for explicit (`p, ok` and configured), filter validation, auto ordered loop skip unconfigured.
- Keep `orderedMapProviders`, `providerLookupError` messages unchanged.

- [ ] **Step 4: Run tests**

Run: `go test -race ./internal/search ./internal/extract`
Expected: PASS (all existing tests also green with nil predicate).

- [ ] **Step 5: Commit**

`feat(search,extract): add dynamic configured-provider predicate`

---

### Task 6: Admin manager — key/token operations, validation, DTOs, live sync, audit

**Files:**
- Create: `internal/admin/types.go`, `internal/admin/manager.go`
- Test: `internal/admin/manager_test.go` (`package admin_test`)

**Interfaces:**
- Consumes: `store` task 1 methods/errors/roles, `keypool.Pool.Sync/IsActiveHandle`, `tokenauth.Guard.InvalidateTokens`, `provider.KeyedProviders()` metadata passed in via options.
- Produces:
  - Errors: `ErrInvalidProvider`, `ErrInvalidKey`, `ErrInvalidLabel`, `ErrInvalidName`, `ErrInvalidRole`, `ErrInvalidLimit`, `ErrEnvManagedKey`, `ErrCurrentToken` (store errors `ErrDuplicateKey`, `ErrKeyNotFound`, `ErrTokenNotFound`, `ErrLastAdminToken` pass through).
  - DTOs with json tags:
    - `KeyView{ID int64; Provider, Label, Masked string; Active, Available bool; Source string; FailureCount int; CooldownUntil *string; CreatedAt, UpdatedAt string}`
    - `ProviderOption{Name string; EnvVars []string}`; `KeyList{Keys []KeyView; Providers []ProviderOption}`
    - `TokenView{ID int64; Name, Role string; Active bool; RPMLimit, DailyLimit, EffectiveRPMLimit, EffectiveDailyLimit int; CreatedAt, UpdatedAt string; LastUsedAt *string; IsCurrent bool}`
    - `TokenDefaults{RPMLimit, DailyLimit int}`; `TokenList{Tokens []TokenView; Defaults TokenDefaults}`
    - `TokenCreateRequest{Name, Role string; RPMLimit, DailyLimit int}`; `TokenCreateResult{Token string; TokenMeta TokenView}`
  - `type Options struct { Store *store.Store; Guard *tokenauth.Guard; Logger *slog.Logger; KeyedProviders []string; EnvVars map[string][]string; EnvKeys map[string][]string; Pools map[string]*keypool.Pool; DefaultRPM, DefaultDaily int; MaxTokenLimit int }`
  - `func New(opts Options) (*Manager, error)` — validates Store non-nil, every `KeyedProviders` entry has a pool, loads `store.ListKeys("")` to seed `hasKeys` counts per provider.
  - Methods:
    - `func (m *Manager) HasKeys(provider string) bool`
    - `func (m *Manager) PersistKeyState(provider string, handle int, keyID int64, fails uint32, cooldownUntil time.Time)`
    - `func (m *Manager) ListKeys() (KeyList, error)`
    - `func (m *Manager) AddKey(ctx context.Context, actor int64, provider, key, label string) (KeyView, error)`
    - `func (m *Manager) SetKeyActive(ctx context.Context, actor, id int64, active bool) (KeyView, error)`
    - `func (m *Manager) DeleteKey(ctx context.Context, actor, id int64) error`
    - `func (m *Manager) ListTokens(actor int64) (TokenList, error)`
    - `func (m *Manager) CreateToken(ctx context.Context, actor int64, req TokenCreateRequest) (TokenCreateResult, error)`
    - `func (m *Manager) SetTokenActive(ctx context.Context, actor, id int64, active bool) (TokenView, error)`
    - `func (m *Manager) DeleteToken(ctx context.Context, actor, id int64) error`

- [ ] **Step 1: Write failing tests**

Use `store.Open(":memory:")` with cleanup; create keypool pools for keyed providers with callbacks wired to a `var mgr *Manager` closure; `tokenauth.NewGuard(st, true, 60, 0)`; `New` with `KeyedProviders: []string{"tavily","exa"}`, env vars map, pools. Tests:
- `TestKeyLifecycleAndMasking`: `AddKey` rejects uppercase provider? (providers normalized lowercase: accept `" TAVILY "` → `"tavily"`), unknown provider → `ErrInvalidProvider`, empty/whitespace/control-char key (`"a b"`, `"a\nb"`, `""`) → `ErrInvalidKey`, >1024-byte key → `ErrInvalidKey`, >64-rune/control-char label → `ErrInvalidLabel`; add valid key + label → view has `Masked` last-4-only for len ≥ 12 (`"••••"+last4`), full `"••••"` for short key; `json.Marshal(KeyList)` must not contain raw key; `ListKeys` returns provider metadata; `SetKeyActive(id,false)` → view inactive, pool `Len()==0`; `SetKeyActive(id,true)` → pool `Len()==1`; `DeleteKey` → `ErrKeyNotFound` on repeat; duplicate add → `store.ErrDuplicateKey`.
- `TestEnvKeySourceAndDeleteBlocked`: seed store with `AddKey("tavily", envKey, "")`, configure `EnvKeys` containing envKey; `ListKeys` view `Source=="env"`; `DeleteKey` → `ErrEnvManagedKey` and row remains; `SetKeyActive(false)` succeeds; managed key reports `Source=="managed"`.
- `TestTokenLifecycleAndEffectiveLimits`: `CreateToken` with defaults/validation (empty name, >64 runes, role `"owner"` → `ErrInvalidRole`, negative or >1_000_000 limit → `ErrInvalidLimit`); created token view never appears in `ListTokens` JSON (assert `!strings.Contains(marshaled, rec.Token)`); effective limits: raw 0 → manager defaults (RPM 60, daily 0); raw 7 → 7; `is_current` true only for actor's token ID; `SetTokenActive`/`DeleteToken` self (`id == actor`) → `ErrCurrentToken`; `store.ErrLastAdminToken` propagated when deleting/disabling last admin actor!=other; create admin via manager works.
- `TestManagerInvalidatesGuardCache`: create standard token via manager; guard request to populate cache; `Authorize` allowed; disable token via manager (using an admin actor created directly in store so admin guard not needed); immediate `Authorize` (same guard) → 401.
- `TestPersistKeyStateAndStaleHandle`: pool with manager callback; add managed key (get handle via `pool.Acquire`); call `mgr.PersistKeyState("tavily", handle, id, 2, future)` → store record `FailureCount==2`, cooldown set; `DeleteKey`; call `PersistKeyState` with old handle/id → no row resurrected; re-add same value; old handle callback ignored (failure_count stays 0); new handle callback persists by new record ID.
- Timestamp formatting assertions: CreatedAt parses as RFC3339, CooldownUntil nil when zero, non-nil future when set.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/admin`
Expected: package does not exist / compile failure.

- [ ] **Step 3: Implement**

- `types.go`: DTOs + sentinels. Formatting helpers: `formatTime(t time.Time) string` (`t.UTC().Format(time.RFC3339)`), `nullableTime(t) *string` (nil when zero). `maskSecret`: `if len(v) < 12 { return "••••" }; return "••••"+v[len(v)-4:]` (use runes? keys ASCII; use `utf8.RuneCountInString`/runes to avoid split; simplest bytes for ASCII keys; tests expect last 4 bytes).
- `manager.go`:
  - fields: `mu sync.Mutex`, `store`, `guard`, `logger`, `keyed map[string]struct{}`, `envVars map[string][]string`, `envKeys map[string]map[string]struct{}`, `pools map[string]*keypool.Pool`, `hasKeys map[string]int`, `defaultRPM/defaultDaily/maxTokenLimit`, `now func() time.Time` (test seam).
  - `New`: validate; copy maps; seed `hasKeys` from `ListKeys("")` counting records per provider; copy. Default `MaxTokenLimit` to `1_000_000` when ≤0. Default `now` to `time.Now`.
  - validation helpers: `validateProvider`, `validateKey` (trim; non-empty; len ≤1024; reject any rune `<0x20`, `0x7f`, `unicode.IsSpace`), `validateLabel` (trim; ≤64 runes; reject control chars), `validateTokenName` (trim; 1..64 runes; reject control chars), `normalizeRole` (""→standard; lower; only standard/admin), `validateLimits` (≥0, ≤max).
  - key operations under `m.mu`: `AddKey` validate; `store.AddKey`; `refreshPoolLocked(provider)` (load `ActiveKeys`, build `[]keypool.Key` with ID/Value/Fails/Cooldown, `pool.Sync`); increment `hasKeys`; return view; log audit `action=key.add`. `SetKeyActive`: `store.SetActive`; refresh pool; view; audit `key.enable|key.disable`. `DeleteKey`: `rec, err := store.KeyByID(id)`; if env member → `ErrEnvManagedKey`; `store.DeleteKey`; refresh pool; decrement `hasKeys` (floor 0); audit `key.remove`. `ListKeys`: `store.ListKeys("")`; map views (source via envKeys; available via active && (cooldown zero || after now)); build `Providers` from keyed names sorted? preserve `KeyedProviders` order (provider ordering) with env vars; no raw key.
  - `refreshPoolLocked` assumes pool exists; if nil return error? New validates; use nil check.
  - `PersistKeyState`: lock `m.mu`; pool := m.pools[provider]; if pool == nil || !pool.IsActiveHandle(handle) → unlock/return; `m.store.UpdateKeyStateByID(keyID, int(fails), cooldownUntil)`; log warning on error; unlock. (Do not log secret key value.)
  - token ops: `CreateToken`: validate; `store.CreateTokenWithRole`; build view (effective limits using defaults; `is_current` false; timestamps); return `TokenCreateResult{Token: rec.Token, TokenMeta: view}`; audit `token.create` with target id/role only (never token/name? name is fine but skip); `SetTokenActive`: if id == actor → `ErrCurrentToken`; `store.SetTokenActive`; `guard.InvalidateTokens()` if guard != nil; return view (`is_current` true if id==actor? blocked self; other tokens false; compute); audit; `DeleteToken`: self check; `store.DeleteToken`; invalidate; audit. `ListTokens`: map records, effective limits, `is_current` = rec.ID == actor (actor 0 false), defaults; no token values.
  - Audit logging helper: if logger != nil, `logger.Info("admin mutation", "action", action, "actor_token_id", actor, "request_id", reqid.FromContext(ctx), "provider", provider, "key_id", id, ...)` where zero fields omitted or added only when set; never include key/token values or labels.
  - Guard nil handling for tests? `InvalidateTokens` only if guard non-nil; app always passes.

- [ ] **Step 4: Run tests**

Run: `go test -race ./internal/admin`
Expected: PASS.

- [ ] **Step 5: Commit**

`feat(admin): add key and token management service`

---

### Task 7: App wiring — always-constructed providers, live configured state, admin manager

**Files:**
- Modify: `internal/app/app.go`
- Test: `internal/app/app_test.go`

**Interfaces:**
- Consumes: tasks 1-6 APIs (`keypool.Sync`, `admin.New`, `tokenauth.NewGuard`, `search/extract.SetConfigured`, provider constructors).
- Produces (internal/public behavior):
  - App holds dynamic `configured func(string) bool`, ordered registered provider name lists; `SearchProviderNames()`/`ExtractProviderNames()` filter current configured set; `healthFn` dynamic; `httpapi.Options.Admin` set.
  - `preparePool` always returns a non-nil pool; all keyed providers constructed at startup (tavily, firecrawl, exa, epochal, parallel, you, jina); arxiv only if `cfg.ArxivEnabled`; native always. Pool `OnChange` closure calls `admin.Manager.PersistKeyState` via a manager variable set before serving.
  - Admin manager options: `KeyedProviders: provider.KeyedProviders()`, `EnvVars` built from registry `ProviderInfo.Env` (`TRELLIS_<ENV>_API_KEY`, `TRELLIS_<ENV>_API_KEYS`), `EnvKeys` from each provider's `cfg.<Name>.APIKeys`, `Pools` map, `Guard: authGuard`, `DefaultRPM: cfg.TokenRPMLimit`, `DefaultDaily: cfg.TokenDailyLimit`, `Logger`.
  - Configured predicate:
    - `"native"` → true;
    - `"arxiv"` → `cfg.ArxivEnabled` (registered only then);
    - `"jina"` → `cfg.JinaKeyless || manager.HasKeys("jina")`;
    - other keyed providers → `manager.HasKeys(name)`.
  - Jina `keysNeeded` dynamic: `!cfg.JinaKeyless || pool.Len() > 0`.
  - Health: unconfigured → same zero-value `not_configured` early return; configured → existing fields; status `no_healthy_keys` only when keysNeeded && AvailableKeys==0.
  - Aggregators: pass all providers; call `searchAgg.SetConfigured(configured)`, `extractAgg.SetConfigured(configured)`, `mapAgg.SetConfigured(configured)`. Search list all search-capable providers + arxiv-if-enabled (priority sort handles order). Extract list: allowlisted all extract providers in `effectiveExtractPriority` order + native; omission warning only for `configured(name)` providers. Map list both firecrawl+tavily.
  - Startup "no search providers configured" warning when zero search providers are currently configured (not just zero registered).

- [ ] **Step 1: Write failing integration tests**

In `package app` tests (existing helpers `loadTestConfig`, `openApp`, `withStore`, `newMockUpstream`, `newTestApp`; use `httptest.NewServer` mock upstreams and `application.Handler()` via `httptest`):
- `TestAppRuntimeKeyAddEnablesProvider`: configure Tavily base URL to a mock upstream and no keys. Start app; `create admin token` via `application.store.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)` (white-box field access) and use `Authorization: Bearer`. Assert `GET /v1/health` shows tavily `configured=false`, `status="not_configured"`; `SearchProviderNames()` excludes tavily. `POST /v1/keys {"provider":"tavily","key":"tvly-runtime-123456","label":"runtime"}` → 201, response JSON contains no `"tvly-runtime-123456"`. Assert health now shows tavily configured, status ok (or no_healthy_keys? after add active key it should be ok), `SearchProviderNames()` includes tavily; `POST /v1/search` with `provider:"tavily"` hits mock upstream and returns result; `POST /v1/health` shows available_keys ≥1. `PATCH /v1/keys/<id> {"active":false}` → health tavily configured true/status `no_healthy_keys`; explicit search returns 502 `provider_error` code `not_configured` (parity) and auto skips it. `DELETE /v1/keys/<id>` → tavily returns to `configured=false`/`not_configured`; `SearchProviderNames()` excludes it. Also exercise `POST /v1/extract` via mock Firecrawl/Tavily extractor: add a Firecrawl key at runtime and call extract with `provider:"firecrawl"` to prove extract readiness; or include a second provider add test `TestAppRuntimeExtractKeyActivation`.
- `TestAppEnvSourcedKey: delete blocked, disable persists`: config `TRELLIS_TAVILY_API_KEY=env-key-123456` + mock upstream. Start app; `GET /v1/keys` returns env key with `source="env"`; `DELETE /v1/keys/<id>` → 409 `env_managed_key`; `PATCH active:false` → 200; close app; reopen same DB/config; health shows tavily configured true `no_healthy_keys`; key still inactive. Also test removing env var after close makes key `source="managed"` on reopened app (optional).
- `TestAppJinaKeylessDynamicKeyState`: cfg `TRELLIS_JINA_KEYLESS=true`, no Jina keys. Start; health jina configured true status ok AvailableKeys 0. Add Jina key via admin API → health jina configured true; available_keys 1; keysNeeded true. Disable key → health jina status ok AvailableKeys 0 (keysNeeded false). Remove key → jina remains configured (keyless) and ok.
- `TestAppAdminTokenRevocationAndRole`: start with `RequireAuth=true`; seed admin token before/when app running (white-box store or withStore); call `POST /v1/tokens` with admin token → 201 with standard token; use standard token on `/v1/search` (mock upstream) allowed; standard token on `GET /v1/tokens` → 403 `admin_required`; disable standard token via admin `PATCH /v1/tokens/<id> {"active":false}` → 200; immediately use standard token on `/v1/search` → 401 (guard cache invalidated). `DELETE /v1/tokens/<admin id>` → 409 `cannot_modify_current_token`; create second admin, disable/delete first? cover last admin via HTTP.
- Keep existing app tests; update `UpdateKeyState` test calls to `UpdateKeyStateByID(record.ID, ...)` (lines ~2463, 2744). Existing tests that pin zero-key/disabled/jina behavior should pass unchanged—if an assertion fails because behavior intentionally differs, stop and fix implementation, not the assertion, unless it pins startup-only construction (none should).
- Existing tests in `app_test.go` expecting `SearchProviderNames`/`ExtractProviderNames` ordering and configured-only lists remain; verify no adjustment needed.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/app -run 'TestApp(Runtime|EnvSourced|JinaKeylessDynamic|AdminTokenRevocation)'`
Expected: admin endpoints 404/not wired, provider not activated, etc.

- [ ] **Step 3: Implement app wiring**

- Move `authGuard := tokenauth.NewGuard(st, cfg.RequireAuth, cfg.TokenRPMLimit, cfg.TokenDailyLimit)` before manager/manager-dependent wiring.
- Track `pools := map[string]*keypool.Pool{}`; change `preparePool(name, envKeys) (*keypool.Pool, error)` to always construct pool (even zero rows) using active records including `ID` in `keypool.Key`; OnChange closure calls `manager.PersistKeyState(name, handle, keyID, fails, cooldownUntil)` (manager variable declared before closure; callbacks do not run during construction).
- Construct all keyed providers unconditionally with their pool/breaker/client/logger; set `entry(name).status = p` for all; append search providers (all search-capable providers, plus arxiv when enabled). Jina always constructed with `Keyless: cfg.JinaKeyless`. Keep native as now.
- Build `manager, err := admin.New(admin.Options{...})`; if err return error; env metadata:
  - `keyed := provider.KeyedProviders()`;
  - for each name: `info, _ := provider.ProviderInfoByName(name)`; `envVars[name] = []string{"TRELLIS_"+strings.ToUpper(info.Env)+"_API_KEY", "TRELLIS_"+strings.ToUpper(info.Env)+"_API_KEYS"}`;
  - `envKeys` from `cfg.Tavily.APIKeys`, `cfg.Firecrawl.APIKeys`, `cfg.Exa.APIKeys`, `cfg.Epochal.APIKeys`, `cfg.Parallel.APIKeys`, `cfg.You.APIKeys`, `cfg.Jina.APIKeys` (same names as prep loops).
- Define `configured(name string) bool` and store on App; update `providerEntry` (remove static `configured`/`keysNeeded` fields or keep only `status`, `keyed` flag; implement helper functions `isConfigured`/`keysNeeded` using cfg + manager + pools). HealthFn reads under no lock? manager.HasKeys locks; pools.Len locks; static maps immutable. Ensure `healthFn` doesn't hold any lock while calling status methods.
- Extract builder: include all extract providers (firecrawl, parallel, you, exa, epochal, tavily, jina) in `allExtractors`; priority loop picks from `extractByName` regardless configured; omission warning only when `configured(name)` (for keyless-native ignore); append native; `extractProviders` includes unconfigured providers selected by allowlist/order; call `extractAgg.SetConfigured(configured)`; mapAgg gets both firecrawl/tavily and `SetConfigured(configured)`; searchAgg gets all search providers + `Options.Priority` and `SetConfigured(configured)`.
- App fields: replace `searchNames`/`extractNames` with `searchOrder []string` (from `orderedProviderNames(searchProviders, effectivePriority)`), `extractOrder []string` (from `providerNames(extractProviders)`), and `configured func(string) bool`; methods filter by configured. Startup search warning checks configured search count.
- Wire `httpapi.Options{..., Admin: manager}`.

- [ ] **Step 4: Run tests**

Run: `go test -race ./internal/app -run 'TestApp(Runtime|EnvSourced|JinaKeylessDynamic|AdminTokenRevocation)'`
then `go test -race ./internal/app`
Expected: PASS (full app suite green).

- [ ] **Step 5: Commit**

`feat(app): wire live key management and dynamic provider readiness`

---

### Task 8: HTTP API — admin auth, `/v1/me`, keys/tokens endpoints

**Files:**
- Modify: `internal/httpapi/server.go`
- Create: `internal/httpapi/admin.go`, `internal/httpapi/admin_test.go`
- Test: add to `internal/httpapi/server_test.go` only if shared helpers need extension (`serve` with headers helper)

**Interfaces:**
- Consumes: `admin.Manager` methods/DTOs/errors; `tokenauth.Guard.AuthorizeAdmin/Identify/RequireAuth/TokenIDFromContext`; existing `readBody`, `writeJSON`, `writeError/writeErrorHint/writeAPIError`, `methodNotAllowed`, `bufPool`, `apiErrorEnvelope`.
- Produces:
  - `type Admin interface { ListKeys() (admin.KeyList, error); AddKey(ctx context.Context, actor int64, provider, key, label string) (admin.KeyView, error); SetKeyActive(ctx context.Context, actor, id int64, active bool) (admin.KeyView, error); DeleteKey(ctx context.Context, actor, id int64) error; ListTokens(actor int64) (admin.TokenList, error); CreateToken(ctx context.Context, actor int64, req admin.TokenCreateRequest) (admin.TokenCreateResult, error); SetTokenActive(ctx context.Context, actor, id int64, active bool) (admin.TokenView, error); DeleteToken(ctx context.Context, actor, id int64) error }`
  - `Options.Admin Admin`
  - `GET /v1/me`, `GET|POST /v1/keys`, `PATCH|DELETE /v1/keys/{id}`, `GET|POST /v1/tokens`, `PATCH|DELETE /v1/tokens/{id}` with contract in spec section 3.
  - All admin responses + `/v1/me` carry `Cache-Control: no-store`; POST/PATCH require `Content-Type: application/json` (415 `unsupported_media_type`); DELETE has no body requirement; admin mutations wrapped in `http.NewCrossOriginProtection().Handler(...)`.

- [ ] **Step 1: Write failing HTTP tests**

Create a `stubAdmin` implementing `Admin` with function fields and call recording. Use `openTestStore(t)` + `tokenauth.NewGuard` + `store.CreateTokenWithRole` for tokens. Tests:
- `TestAdminRoutesFailClosedAndRequireAdmin`: table with `Admin` nil → `/v1/keys` 404; `Auth` nil + Admin set → 404; guard `RequireAuth=false`: `/v1/keys` no token → 401 `unauthorized`, standard token → 403 `admin_required`, admin token → 200, invalid token → 401; `RequireAuth=true`: no token → 401, standard → 403, admin → 200. Same for `/v1/tokens`. Assert `Cache-Control: no-store` on success and error responses. Assert 401 has `WWW-Authenticate: Bearer`. Assert `ev.TokenID`? (optional via request log / stub receives actor id: admin token ID passed to stub `ListTokens(actor)` / `AddKey` actor).
- `TestMeEndpoint`: Auth set, guard requireAuth=false: no token → 200 `{"authenticated":false,"role":"","can_manage":false,"auth_required":false}`; standard token → authenticated true role standard can_manage false; admin → can_manage true; invalid token → 401 `unauthorized`; guard requireAuth=true + no token → 200 authenticated false `auth_required:true` (bypasses global auth); repeated calls with admin token rpm=1 never 429. `/v1/me` POST → 405 Allow GET.
- `TestAdminKeysEndpoints`: stub admin; `GET /v1/keys` → 200 JSON matches `{keys:[...], providers:[...]}`; `POST /v1/keys` JSON body `{"provider":"tavily","key":"tvly-secret","label":"work"}` → 201 `{"key": ...}` and stub received exact args + actor; response must not contain raw key (stub view has only masked); `PATCH /v1/keys/12 {"active":false}` → 200 with view + stub args `(12,false)`; `DELETE /v1/keys/12` → 204 empty body + stub called; `Content-Type` missing/wrong on POST/PATCH → 415 `unsupported_media_type`; malformed JSON → 400 `invalid_json`; PATCH missing `active` → 400 `invalid_request`; `/v1/keys/abc` and `/v1/keys/12/extra` → 404; `PUT /v1/keys` → 405 Allow `GET, POST`; `GET /v1/keys/12` → 405 Allow `PATCH, DELETE`; cross-origin: POST with `Origin: http://evil.example` and `Sec-Fetch-Site: cross-site` → 403 (CrossOriginProtection; body may be plain but assert 403), same-origin/no origin passes.
- `TestAdminTokensEndpoints`: `GET /v1/tokens` → 200 list with defaults; `POST /v1/tokens {"name":"agent"}` → stub receives `TokenCreateRequest{Name:"agent", Role:"", ...}` (or defaults), 201 `{token, token_meta}`; response contains token only here; `PATCH /v1/tokens/5 {"active":true}` → 200; `DELETE /v1/tokens/5` → 204; same content-type/id/method rules; assert `token` absent from GET list output (stub data has no token).
- `TestAdminErrorMapping`: stub returns each of `admin.ErrInvalidProvider`→400 invalid_provider, `ErrInvalidKey`→400 invalid_key, `ErrInvalidLabel`→400 invalid_label, `ErrInvalidName`→400 invalid_name, `ErrInvalidRole`→400 invalid_role, `ErrInvalidLimit`→400 invalid_limit, `store.ErrDuplicateKey`→409 duplicate_key, `store.ErrKeyNotFound`→404 key_not_found, `admin.ErrEnvManagedKey`→409 env_managed_key, `store.ErrTokenNotFound`→404 token_not_found, `store.ErrLastAdminToken`→409 last_admin_token, `admin.ErrCurrentToken`→409 cannot_modify_current_token; errors wrapped with `fmt.Errorf("db secret-ish detail: %w", sentinel)` still map to fixed safe message and response body does not contain "secret-ish". Unknown error → 500 internal_error generic. Assert no secret in request_log row error message (open Telemetry env or check via store? optional: use writeAPIError telemetry test pattern; assert response only).
- `TestAdminAuthRateLimit`: admin token rpm=1; first `GET /v1/tokens` allowed; second → 429 `rate_limited` with `Retry-After`; `GET /v1/me` with same token multiple times never 429 (or if note: after rpm used, `/v1/me` still 200).
- Existing tests: unknown routes still 404; `/v1/health` unchanged.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/httpapi -run 'Test(Admin|Me)'`
Expected: routes 404/compile failure for `Options.Admin`.

- [ ] **Step 3: Implement**

- `server.go`: add `Admin Admin` to `Options`; `Server` add `adminHandler http.Handler`; in `New` initialize cross-origin wrapper around `s.serveAdmin` (only referenced when Admin != nil). Add helper `isAdminPath(path string) bool` (exact `/v1/keys`, prefix `/v1/keys/`, exact `/v1/tokens`, prefix `/v1/tokens/`).
- `ServeHTTP`:
  - After telemetry event/capture writer setup and before auth:
    - if `isAdminPath(path)`: set `Cache-Control: no-store`; if `s.opts.Admin == nil || s.opts.Auth == nil` → `writeError(ctx, cw, 404, "not_found", "not found")`; return (fail closed). Else `res := s.opts.Auth.AuthorizeAdmin(r)`; `ev.TokenID = res.TokenID`; if !Allowed: set `WWW-Authenticate: Bearer` on 401, `writeAPIError(...)` with code/message/status/retryable/RetryAfter; return; set context token ID; call `s.adminHandler.ServeHTTP(cw, r)`; return.
    - else if path == `/v1/me`: set `Cache-Control: no-store`; skip general auth; handle in switch.
    - else existing auth block (skip `/healthz`,`/live`).
  - Add `case "/v1/me": GET only → s.handleMe(cw, r)`.
- `admin.go`:
  - `serveAdmin`: path dispatch as above. Implement helpers `parseAdminID(rest string) (int64, bool)` (single segment, digits only, `strconv.ParseInt`, `>0`), `requireJSON(r) bool` (`mime.ParseMediaType` → `application/json`), `decodeAdminJSON(r, dst) (int, string, string)` returning status/code/message or using `writeError`; read via `acquireBuf`/`readBody(r, s.opts.MaxBodyBytes, buf)`/`releaseBuf`; `json.Unmarshal` (`encoding/json/v2`); `errBodyTooLarge` → 413 `payload_too_large`; malformed → 400 `invalid_json` "invalid JSON request body". Decode `addKeyRequest{Provider, Key, Label}`, `activeRequest{Active *bool}` (nil → 400 `invalid_request` "active is required"), `createTokenRequest{Name, Role string; RPMLimit, DailyLimit int}`.
  - Response writer `writeAdminJSON(w, status, v)`: `json.Marshal(v)` (`encoding/json/v2`); on marshal error write 500 internal_error; `writeJSON`; no-store already set in ServeHTTP (also set in helper for direct calls).
  - `writeAdminError(ctx, w, err)` mapping table with fixed messages:
    - invalid_provider "provider is not supported for API keys"
    - invalid_key "API key is not valid"
    - invalid_label "label is not valid"
    - invalid_name "token name is not valid"
    - invalid_role "token role must be standard or admin"
    - invalid_limit "token limit is out of range"
    - duplicate_key "this key already exists for the provider"
    - key_not_found "key not found"
    - env_managed_key "this key is set by an environment variable; remove it from the environment or disable it"
    - token_not_found "token not found"
    - last_admin_token "at least one active admin token is required"
    - cannot_modify_current_token "the token used for this request cannot be modified"
    - default: log `s.opts.Logger.Error("admin request failed", "request_id", reqid.FromContext(ctx), "error", err)` if logger; `writeError(ctx, w, 500, "internal_error", "internal server error")`.
  - Handlers call Admin methods with actor `tokenauth.TokenIDFromContext(r.Context())`, map errors; set statuses 201 for creates, 200 for GET/PATCH, 204 (`w.WriteHeader(http.StatusNoContent)`) for DELETE.
  - `handleMe`: if `s.opts.Auth == nil` → 200 `{authenticated:false, role:"", can_manage:false, auth_required:false}`; else `res := s.opts.Auth.Identify(r)`; if !res.Allowed → 401 with `WWW-Authenticate: Bearer` + `writeAPIError`; else 200 `{authenticated: res.TokenID != 0, role: res.Role, can_manage: res.Role == store.TokenRoleAdmin, auth_required: s.opts.Auth.RequireAuth()}`. Encode via `writeAdminJSON` (no-store already set). For anonymous role `""`, not null.
  - For POST/PATCH body reading errors use `writeError`/`writeErrorHint`; no raw secrets.
- Test helper: add `serveWithHeaders(t, handler, method, target, body, headers map[string]string)` in admin_test.go or server_test.go; use `httptest.NewRequest`.

- [ ] **Step 4: Run tests**

Run: `go test -race ./internal/httpapi`
Expected: PASS (all existing + new).

- [ ] **Step 5: Commit**

`feat(httpapi): add admin key and token endpoints and /v1/me`

---

### Task 9: CLI roles, docs, and backend verification

**Files:**
- Modify: `cmd/trellis/tokens.go`, `cmd/trellis/main.go`
- Test: create `cmd/trellis/tokens_test.go`
- Docs: modify `docs/architecture.md`, `docs/errors.md`, `docs/deployment.md` (and `.env.example` if it has a tokens/auth section)

**Interfaces:**
- Consumes: `store.CreateTokenWithRole`, `store.ErrLastAdminToken`, `store.ErrInvalidTokenRole`.
- Produces: `trellis tokens add [--admin] [-rpm N] [-daily N] <name>`, `tokens list` includes `role=...`; disable/remove last-admin error message; help text updated.

- [ ] **Step 1: Write failing CLI test**

Create `TestRunTokensAdminRoleAndLastAdminGuard` in `package main` (`cmd/trellis/tokens_test.go`): temp DB path; helper capturing `os.Stdout` via `os.Pipe` (not parallel) around `runTokens(path, 60, 0, args)`:
- `runTokens(path, 60, 0, []string{"add","--admin","console"})` → output contains `"role=admin"` and `"tok-"`; capture printed token.
- `runTokens(..., []string{"list"})` → output contains `role=admin` and masked token (`maskKey`/`"****"`/`"..."`), never the full token.
- `runTokens(..., []string{"add","agent"})` → output contains `role=standard`.
- `runTokens(..., []string{"disable","1"})` (admin id 1) → error mentions `"last active admin"`; `remove 1` same.
- `add --admin second` then `disable 1` succeeds and prints `now disabled`.

- [ ] **Step 2: Run test to verify failure**

Run: `go test ./cmd/trellis -run TestRunTokensAdminRole`
Expected: unknown flag / role output missing / guard not reported.

- [ ] **Step 3: Implement CLI + docs**

- `tokens add`: `admin := fs.Bool("admin", false, "grant admin access (manage keys and tokens)")`; usage string `trellis tokens add [--admin] [-rpm N] [-daily N] <name>`; role = standard/admin; call `st.CreateTokenWithRole(fs.Arg(0), role, *rpm, *daily)`; print `created token %d (%s) role=%s\n...`.
- `tokens list`: include `role=%s` in format string.
- `enable/disable/remove`: if `errors.Is(err, store.ErrLastAdminToken)` return `fmt.Errorf("cannot %s the last active admin token; create another admin token first", ...)`; existing not-found messages unchanged.
- `main.go` usage: `trellis tokens add [--admin] [-rpm N] [-daily N] <name>`.
- Docs:
  - `docs/architecture.md`: add admin role/capability, `/v1/me`, `/v1/keys`, `/v1/tokens`, live UI vs restart-only CLI mutations, sampled `last_used_at`, env-sourced key delete rule, admin auth even when `RequireAuth=false`.
  - `docs/errors.md`: document new admin endpoint codes (`invalid_provider`, `invalid_key`, `invalid_label`, `invalid_name`, `invalid_role`, `invalid_limit`, `invalid_request`, `duplicate_key`, `env_managed_key`, `key_not_found`, `token_not_found`, `last_admin_token`, `cannot_modify_current_token`, `admin_required`, `unsupported_media_type`) with statuses.
  - `docs/deployment.md`: admin bootstrap command `trellis tokens add --admin console`, HTTPS/localhost warning for admin use, UI vs CLI apply behavior, plaintext-at-rest personal-use note unchanged.
- Keep `cmd/trellis/keys.go` restart messaging unchanged; no new flags.

- [ ] **Step 4: Run checks**

Run:
```bash
go test -race ./internal/store ./internal/keypool ./internal/tokenauth ./internal/admin ./internal/httpapi ./internal/provider ./internal/search ./internal/extract ./internal/app ./cmd/trellis
go vet ./...
```
Expected: PASS.

- [ ] **Step 5: Commit**

`feat(cli): add admin token creation and update admin docs`
