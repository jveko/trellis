# Key and token management in the web console — design

**Date:** 2026-12-22
**Status:** Proposed — awaiting approval before planning/building.

## Intent

Let an authenticated administrator manage provider API keys and API tokens from the
embedded Trellis console instead of the CLI. Adding a provider key in the UI must make
that provider usable immediately, and revoking a token in the UI must reject that token
immediately. The UI must never expose a secret after it is saved (except a newly created
API token, shown once), and non-admin callers must not be able to read or mutate secrets.

The current console's Providers page is read-only, while `SearchView` already tells users
to "add a provider key on the Providers page" (`web/src/views/SearchView.tsx:503,593`).
This design makes that copy true and adds the missing management surface.

## Goals

- Manage provider API keys from the console: list (masked), add, enable/disable, remove.
- Manage API tokens from the console: list metadata, create (shown once), enable/disable,
  remove.
- Apply key and token changes to the running server immediately — no restart for UI changes.
- Make the first key for a previously unconfigured provider work without a restart.
- Require an admin role for management even when `TRELLIS_REQUIRE_AUTH=false`.
- Keep all responses, errors, logs, and telemetry secret-free.
- Match the existing console's visual language, accessibility patterns, and mobile behavior.

## Non-goals

- Encrypting provider keys or hashing API tokens at rest (current documented personal-use,
  file-mode-0600 threat model; see docs/architecture.md). Call this out in docs.
- Upstream key validation / "test key" probe. Keys are validated by real requests and health
  feedback; avoiding provider-specific probes avoids SSRF surface.
- Managing provider base URLs, costs, weights, priority, or keyless toggles in the UI.
- Bulk key import or editing an existing key value/label.
- MCP tools for key/token management (HTTP console + CLI only).
- CLI live reload: CLI mutations still apply on restart as today.
- New role hierarchy beyond `standard` and `admin`; token expiry; audit subsystem beyond
  request_log + slog lines.
- Frontend unit/e2e test framework (existing checks are `tsc`, `vp check`, `vp build`, and
  Go tests for `internal/webui`).

## Anti-goals

- A management screen that writes SQLite and tells the user to restart while claiming the
  key is active.
- Returning `KeyRecord`/`TokenRecord` directly (they contain raw secrets) or echoing keys in
  errors/telemetry.
- Making management endpoints part of the normal authenticated API surface where any
  standard token — or anonymous callers when auth is off — can use them.
- Auto-saving a newly created token into `localStorage` or replacing the current token.

## Current state (evidence)

- Provider keys live plaintext in `api_keys` (schema v4, `internal/store/store.go:125-139`),
  managed by CLI `trellis keys add|enable|disable|remove`
  (`cmd/trellis/keys.go:46-143`). Env keys (`TRELLIS_<NAME>_API_KEY[S]`) are imported on
  every startup via `ImportKeys` (`internal/app/app.go:161-171`, `internal/store/store.go:300`).
- Key pools are fixed-slice, lock-free round-robin pools; no add/remove/enable/disable
  (`internal/keypool/keypool.go:60-228`). Pools are built once in `app.New`
  (`internal/app/app.go:187-210`); providers are constructed only when keys exist at
  startup; aggregator provider slices/maps are fixed at construction
  (`internal/search/search.go:151-153,198-245`, `internal/extract/extract.go:323-325,362-385`).
- Search has no key-availability filter (`canServe` checks only lookup + capability,
  `internal/search/search.go:434-440`); extract/map selection has no availability filter
  (`internal/extract/extract.go:1108-1158,854-912`). Registering empty-pool providers
  unchanged would pollute health and return `ErrNoKeys` errors.
- Tokens and provider keys share one flat role: no admin/standard distinction
  (`internal/store/store.go:148-158`, `internal/tokenauth/tokenauth.go:25-35`). With
  `TRELLIS_REQUIRE_AUTH=false` (default), all API routes are unauthenticated.
- `tokenauth.Guard` caches positive token records for 60 s with no invalidation API
  (`internal/tokenauth/tokenauth.go:18-21,169-205`), so disabling a token would remain
  effective up to 60 s. `TouchToken` exists (`internal/store/tokens.go:112-120`) but is
  never called by auth, so `last_used_at` is stale.
- `httpapi.ServeHTTP` uses an exact-path switch and inline auth middleware; `Options` has
  no store/key manager (`internal/httpapi/server.go:72-98,102-254`). `writeAPIError`
  persists `message` to `request_log` and logs it on failures
  (`internal/httpapi/observe.go:34-52,213-258`) — error messages must be fixed strings.
- Console: no mutations beyond search/extract/etc.; `api.ts` method union is `GET|POST`;
  no toast or confirm dialog components; native `<dialog>` + `.modal` + show/hide secret
  input pattern exist (`web/src/components/ConnectDialog.tsx`, `AuthGate.tsx`); Providers
  page table is read-only (`web/src/views/ProvidersView.tsx:155-296`); tokens are CLI-only
  (`AuthGate.tsx:151`, `ConnectDialog.tsx:253-256`).

## Approaches considered

### Backend key application

1. **Persist-only API + restart banner.** Reuse store methods, add `/v1/keys` writes, show
   "restart to apply". Smallest change, but violates the core intent: adding a key does
   nothing until restart, and a "disabled" label would be false while the server still uses
   the key. Rejected.
2. **Live mutable key pool + runtime provider readiness + admin role (chosen).** Rewrite
   the key pool around stable slots, construct all keyed providers with empty pools at
   startup, add a configured-provider predicate to search/extract/map, and add an admin
   role/guard. Delivers immediate apply and first-key activation without rebuilding
   providers or aggregators; preserves breaker/health/pacing state and `*keypool.Pool`
   identity used by pacing maps (`internal/provider/provider.go:132-146,207-210`).
3. **Rebuild providers and aggregators on mutation, swap handlers atomically.** Avoids pool
   mutation but loses in-memory health/breaker/pacing state, requires coordination with
   flusher snapshots, and swaps in-flight request semantics. Too complex and fragile. Rejected.

### Console information architecture

1. **Provider management on Providers page + separate API tokens page (chosen).** Provider
   keys are contextual to provider health and missing-key states; an "Add key" action and
   per-provider key manager dialog fit the existing page. API tokens are a separate access
   resource and get a new System nav item. Discoverability matches "#/providers" copy.
2. **Single "Keys & tokens" page with tabs.** Central but splits provider keys away from
   provider status and duplicates navigation for a page users reach from provider rows.
3. **Inline key table on Providers page.** Mixes health metrics with secret management and
   is dense on mobile. A native dialog reuses the established ConnectDialog pattern.

### Authorization model

1. **Admin role on existing tokens + fail-closed admin guard (chosen).** One credential
   type, explicit `standard`/`admin` roles, admin routes enforce admin even when general
   auth is off. Bootstrap via CLI. Existing tokens default to `standard`.
2. **Separate admin password/env secret.** New auth path and separate session; more
   moving parts for little gain over token roles.
3. **Treat all tokens as admins.** Rejected: any agent token could mint tokens or swap
   provider keys; open-auth mode would expose management anonymously.

## Design

### 1. Roles and authorization

**Schema (migration v5):** add `role TEXT NOT NULL DEFAULT 'standard'` to `api_tokens`
(`'standard' | 'admin'`). `TokenRecord` gains `Role string`. Store validates the enum;
existing tokens migrate as `standard`.

**CLI:** `trellis tokens add [--admin] [-rpm N] [-daily N] <name>`; `tokens list` prints
`role`. Bootstrap command to document and show in the UI:
`trellis tokens add --admin console`.

**Guard (`internal/tokenauth`):**

- Token records carry role in the cache.
- Existing general API behavior stays: `Authorize(r)` enforces authentication only when
  `RequireAuth` is true; when false, general API routes remain open as today.
- Add admin authorization for management routes: resolve the supplied bearer token
  (same extractors), require an active token with role `admin`. It must **fail closed**
  when `RequireAuth` is false — a valid admin token is still required. Return:
  - missing/invalid/inactive token → `401 unauthorized` with `WWW-Authenticate: Bearer`;
  - valid active non-admin token → `403 admin_required` with message
    `"admin access required"`.
- Evaluate admin auth in `httpapi.ServeHTTP` for `/v1/keys` and `/v1/tokens` prefixes
  **before** the normal auth middleware so the token is counted/checked once. `/v1/me`
  resolves the supplied token without requiring it (when a token is supplied and is
  invalid/inactive, return 401; when none is supplied, return an anonymous payload).
  Management endpoints apply the token's normal RPM/daily limits (429 with `Retry-After`
  when exceeded); `/v1/me` validates the token but does not consume quota.
- Add `Guard.InvalidateTokens()` (or equivalent clear-cache method). Call after any HTTP
  token mutation so enable/disable/remove takes effect immediately. CLI changes keep the
  existing "restart to apply" policy. (If `RequireAuth=false`, admin routes already
  resolve tokens fresh/through cache; invalidation still applies.)
- Sampled `last_used_at`: after successful token authorization, call `store.TouchToken`
  at most once per minute per token ID (in-memory throttle). This makes CLI/UI "last used"
  meaningful with bounded SQLite writes.
- Management routes are unavailable/fail closed when the admin guard/manager is missing
  (`httpapi.Options` without it → 404, matching an unknown route).

**Store invariant:** disabling or deleting the last active admin token returns a
sentinel error (`ErrLastAdminToken`) from the store methods so both CLI and HTTP enforce
it. Create the next admin first to rotate. HTTP additionally rejects mutating the token
used by the current request (`409 cannot_modify_current_token`). CLI has no "current
token" so it can still recover from a locked-out session.

**Capability endpoint:** `GET /v1/me` (no admin required):

```json
{"authenticated": true, "role": "admin", "can_manage": true, "auth_required": false}
```

`role` is `"admin"`, `"standard"`, or `""`; `can_manage` is `role == "admin"`.
`authenticated` reflects a valid supplied token (false when none/anonymous open access).

**UI credential handling in open-auth mode:** `authRequired` becomes server-authoritative
from `/v1/me` (`auth_required`). Add an auth-context method (e.g. `replaceToken(token)`)
that stores a token and bumps the auth epoch **without** forcing `authRequired=true`; the
AuthGate unlock path keeps its existing behavior. If `/v1/me` returns 401 for a stored
token while `auth_required=false`, the UI clears the stored token and shows the
locked/unlock state instead of the full-page AuthGate. Management calls use
`silentUnauthorized` and map 401 to "unlock admin" and 403 to "not admin"; only a general
API 401 when auth is required forces AuthGate.

### 2. Live provider key reload

**Key pool (`internal/keypool`) — stable-slot pool:**

- Replace fixed parallel slices with append-only slots. Each slot stores immutable key
  value, the SQLite record ID (`keypool.Key.ID int64`), enabled flag, and atomic
  failure/cooldown state. Slot handles returned by `Acquire` are stable slot IDs, never
  reused for a different key. Initial construction keeps slot IDs `0..n-1` in input order
  so existing index-based tests stay valid; new keys append new IDs.
- Membership mutations (reconcile/sync from the admin layer) take a write lock; `Acquire`
  skips disabled/removed slots and picks round-robin across the active order (cursor
  scanning, not modulo of total slots, so tombstones do not bias fairness). `Len()`
  reports active enabled slots; `Available()`, `RetryAfter()` consider only active slots.
- A disabled/removed slot keeps its tombstone; `Success/Fail/Cool/Exhaust/Failures` on an
  inactive/removed handle are no-ops and do not notify. In-flight requests may finish with
  a key that was just disabled, but their late state changes never touch a re-added key.
- `OnChange` fires outside locks (existing reentrancy contract) and carries the store
  record ID alongside key/fails/cooldown. App persistence uses a new
  `store.UpdateKeyStateByID(id, fails, cooldownUntil)` to eliminate delete/re-add and
  same-value races. Keep provider pacing/team-cooldown keyed by the same `*Pool` pointer.
- Admin-disable is a distinct enabled flag, not the failure cooldown; `RetryAfter` and
  health treat disabled slots as absent, while transient cooldown semantics stay unchanged.
- `DoWithKeysOpts` distinguishes empty/disabled pool (`ErrNoKeys` → `not_configured`) from
  all-cooling (`429`/retryable) when a mutation lands mid-call.
- Reconcile API: `Pool.Sync(keys []Key)` replaces the enabled set from the DB's active
  records while preserving state for retained record IDs, appending new record IDs, and
  tombstoning missing ones. Used by the admin manager after every DB mutation.

**App wiring (`internal/app`, provider readiness):**

- Construct every keyed provider at startup with a non-nil pool (possibly empty), set
  `entry.status` for all of them, and pass all of them into the existing aggregators:
  - search: all search-capable keyed providers + arxiv when enabled, preserving priority;
  - extract: all keyed extract providers permitted by `TRELLIS_EXTRACT_PRIORITY` + native
    (keep omission warning only for configured providers);
  - map: firecrawl + tavily.
  Startup seeding semantics are unchanged; providers with zero stored rows are just
  unconfigured until a key exists.
- Add a dynamic configured predicate shared by health, names, and aggregators:
  `configured(name)` is true for always-on keyless providers (`native`), enabled keyless
  providers (`arxiv` iff `TRELLIS_ARXIV_ENABLED`; `jina` if keyless or any stored key
  records), or keyed providers with at least one stored key record (enabled **or**
  disabled). Only configured providers are visible to health as configured and to routing.
  This preserves existing distinctions:
  - never configured: health `not_configured`; explicit search returns
    `UnknownProviderError`/400; unknown extract explicit returns "not configured" 400;
    empty search set yields `ErrNoProviders`/503;
  - configured but all keys disabled: health `no_healthy_keys`; explicit search attempt
    returns 502 `provider_error`/`not_configured`; map returns the existing error shapes.
- Search: `canServe` includes the configured predicate so auto/blend/verify/deep/max/explain
  skip unconfigured providers; explicit provider selection preserves the distinctions above;
  `Search()`'s no-provider check counts configured providers.
- Extract/map: provider selection (`selectProviders`, `selectMapProviders`, ordered map
  chain) filters on the configured predicate so unconfigured providers are never attempted
  and do not write `RecordProviderError`/attempt entries. Keep extract allowlist ordering;
  native remains last-resort.
- Health: `healthFn` reads dynamic configured/available state under a lock (or atomic
  snapshots updated by the manager). `keysNeeded` is dynamic: true for keyed-only
  providers; for jina true only when keyless is off or the pool has active keys (preserves
  keyless-with-disabled-key → `ok`). `AvailableKeys` and circuit state come from the live
  provider. Do not reset provider health tracker or circuit breaker when keys are added,
  toggled, or removed.
- `SearchProviderNames()`/`ExtractProviderNames()` compute from the current configured set
  and order (MCP input schemas are registry-wide and need no change). Startup warning for
  no search providers uses the configured count. Health endpoints/MCP `trellis_health`
  update automatically through `healthFn`.
- **Env-sourced keys:** at startup compute `envSources[provider][key]` from config env
  keys. The admin manager reports `source: "env" | "managed"`. Deleting an env-sourced key
  is rejected (`409 env_managed_key`) because `ImportKeys` would resurrect it on restart;
  disabling it is allowed and persists (`ImportKeys` uses `ON CONFLICT DO NOTHING`).
  Removing the env var makes it managed on the next start. Config merges
  `TRELLIS_<NAME>_API_KEY` and `TRELLIS_<NAME>_API_KEYS` without per-key provenance, so
  `providers[].env_vars` lists both names and the UI names both generically.
- **CLI vs UI:** UI mutations go through the admin manager and update SQLite + live pool
  synchronously. CLI mutations still write a separate process's SQLite connection and
  require restart; keep CLI wording as-is and state the difference in docs.

**Admin manager (new package, e.g. `internal/admin`):**

- Owns the store, per-provider `*keypool.Pool`, provider registry metadata (keyed provider
  names, env prefixes, env-sourced key set), token guard, and a mutex serializing mutations.
- Key operations:
  - `ListKeys` — records merged with live pool state, masked; no raw key.
  - `AddKey(provider, key, label)` — validate provider against `provider.KeyedProviders()`,
    trim/non-empty key, reject control chars/whitespace in key, cap key length (1024) and
    label length (64 runes, no control chars); `store.AddKey`; `pool.Sync` from active
    records; return metadata. Duplicate → `ErrDuplicateKey`.
  - `SetKeyActive(id, active)` — `store.SetActive` (enabling resets failures/cooldown);
    `pool.Sync`; return metadata.
  - `DeleteKey(id)` — reject env-sourced; `store.DeleteKey`; `pool.Sync`.
- Token operations:
  - `ListTokens` — metadata + effective limits + `is_current`; no token values.
  - `CreateToken(name, role, rpm, daily)` — validate name 1..64 runes, role enum, limits
    `>= 0` and reasonably bounded; `store.CreateToken`; return plaintext once + metadata.
  - `SetTokenActive(id, active)` / `DeleteToken(id)` — reject current request token;
    store enforces last-active-admin; call `guard.InvalidateTokens()`.
- `httpapi.Options` gains a narrow `Admin`/management interface; handlers depend on it,
  not the store directly.
- Error messages returned to HTTP are fixed strings (no raw DB/provider errors, no
  secrets); structured logs record request ID, actor token ID, action, target ID/provider,
  outcome — never key/token values.

### 3. HTTP API contract

All management endpoints are JSON, admin-only, and set `Cache-Control: no-store` in the
handler itself. Requests with a body (`POST`, `PATCH`) require `Content-Type:
application/json` (415 otherwise); bodyless `DELETE` needs no Content-Type header. All
mutations use the existing body-size guard and are wrapped in cross-origin protection like
MCP (`http.NewCrossOriginProtection`). Routing adds prefix branches before the exact-path
switch; parse `{id}` strictly as a positive int64 and reject extra segments/trailing junk.

|Method & path|Body|Success|Notes|
|---|---|---|---|
|`GET /v1/me`|—|200 `{authenticated, role, can_manage, auth_required}`|No admin required; 401 if a supplied token is invalid/inactive|
|`GET /v1/keys`|—|200 `{keys:[KeyView], providers:[{name, env_vars}]}`|`providers` = keyed providers; `env_vars` = `[TRELLIS_<ENV>_API_KEY, TRELLIS_<ENV>_API_KEYS]`|
|`POST /v1/keys`|`{provider, key, label?}`|201 `{key: KeyView}`|Never returns the raw key|
|`PATCH /v1/keys/{id}`|`{active: bool}`|200 `{key: KeyView}`|Re-enabling resets strikes/cooldown|
|`DELETE /v1/keys/{id}`|—|204|Env-sourced → 409 `env_managed_key`|
|`GET /v1/tokens`|—|200 `{tokens:[TokenView], defaults:{rpm_limit, daily_limit}}`|No token values|
|`POST /v1/tokens`|`{name, role?, rpm_limit?, daily_limit?}`|201 `{token, token_meta: TokenView}`|Plaintext shown once; `role` defaults `standard`|
|`PATCH /v1/tokens/{id}`|`{active: bool}`|200 `{token: TokenView}`|409 self/last-admin|
|`DELETE /v1/tokens/{id}`|—|204|409 self/last-admin|

`KeyView`:
`{id, provider, label, masked, active, available, source, failure_count,
cooldown_until, created_at, updated_at}`.
`masked` reveals only the last 4 characters when the key is at least 12 characters long,
otherwise `"••••"`; never first+last for short keys. `available` = active and not cooling
down in the live pool. Timestamps ISO RFC3339; `cooldown_until` nullable.

`TokenView`:
`{id, name, role, active, rpm_limit, daily_limit, effective_rpm_limit,
effective_daily_limit, created_at, updated_at, last_used_at, is_current}`.
Limits are raw per-token values where `0` means "use the server default"; effective
values resolve against server defaults (a server default of `0` for daily means
unlimited). "Unlimited" is shown only when the effective daily limit is 0.
`is_current` is true only for the token ID making the request (false otherwise and for
anonymous open access).

Error envelope uses the existing shape (`error`, `code`, `message`, `status`, `retryable`,
`hint`, ...). Codes:

|Status|Code|When|
|---|---|---|
|400|`invalid_provider`|provider not in keyed allowlist|
|400|`invalid_key`|empty/whitespace/control/too long|
|400|`invalid_label`|label too long/control chars|
|400|`invalid_role`|role not standard/admin|
|400|`invalid_name`, `invalid_limit`|token name/limits invalid|
|401|`unauthorized`|missing/invalid/inactive admin token|
|403|`admin_required`|valid non-admin token|
|404|`key_not_found`, `token_not_found`|missing ID (or route absent when manager nil)|
|409|`duplicate_key`|same provider+key exists|
|409|`env_managed_key`|delete an env-sourced key|
|409|`cannot_modify_current_token`|disable/delete the caller's token|
|409|`last_admin_token`|would remove the last active admin|
|415|`unsupported_media_type`|POST/PATCH without JSON content type|
|429|`rate_limited`, `quota_exceeded`|admin token exceeded RPM/daily limit (`Retry-After` set)|

MCP schemas are unchanged; `trellis_health` reflects live health via `healthFn`.

### 4. Console UX/UI

#### Information architecture

- Sidebar **System**: `Providers` (existing, becomes management-capable) and
  `API tokens` (new route `#/tokens`, title "API tokens"). Update `NavPath`, `NAV_ITEMS`,
  `TITLES`, `NotFoundView`.
- Capability query: `useMe()` → `GET /v1/me`, keyed without the raw token in the key
  (use an auth epoch in `AuthContext` that increments when the token changes; clear/remove
  user-scoped queries on token change so the header secret does not linger in cache keys).
- Admin gating in UI: management controls only render for `can_manage`. When not admin,
  Providers shows a compact info callout and both Providers and API tokens offer an
  **Unlock admin** flow (`AdminUnlockDialog`, native `<dialog>`, password-style field with
  show/hide, help text with CopyButton for `trellis tokens add --admin console`).
  - 401 on unlock: "That token was not accepted. Check that it was copied in full and is still active."
  - Valid non-admin: "This token is valid but does not have admin access. Create an admin token with `trellis tokens add --admin console`."
  - Success stores the token through the dedicated auth-context `replaceToken` path
    (replaces the stored credential, bumps the auth epoch, does **not** flip
    `authRequired`), invalidates `me`, `health`, `keys`, `tokens`, and closes.
  - Admin management calls use `silentUnauthorized` so a stale token with auth off shows
    the unlock prompt instead of forcing the full-page AuthGate; a `/v1/me` 401 with
    `auth_required=false` clears the stored token and shows the locked state. When auth is
    required, the existing gate behavior still applies. 429 responses render through the
    existing error notice with the retry hint.
- Sidebar token status button text: `Admin token` when role admin, `Token set` for a
  standard token, `Token needed` / `Open access` as today. ConnectDialog Access tab shows
  the current role and mentions that management is available with an admin token.

#### Providers page (enhanced)

- Lead copy: "Live key availability, circuit state, health scores, and recent errors for
  every provider. Add and manage provider keys here."
- Header actions when admin: **Add key** (primary, opens key dialog with provider select)
  and **Refresh health** (existing secondary). When not admin: info callout
  "Admin access is needed to manage provider keys. Create one with
  `trellis tokens add --admin console`, then unlock." with **Unlock admin** button.
- `Keys` column becomes actionable:
  - configured rows: button-like count "`{available_keys} ready`" with chevron, accessible
    label `Manage keys for {provider}`;
  - unconfigured rows: **Add key** action (opens the dialog for that provider, add form focused);
  - row itself stays otherwise unchanged; no health-column changes.
- **ProviderKeysDialog** (native `<dialog>`, `.modal`, mobile bottom sheet):
  - Title "`{Provider} keys`", provider chip, close icon button; lead "Keys rotate
    automatically. Disabled keys stay saved but are skipped."
  - Key list (cards/rows, scrolls if long):
    - label or "Unlabeled key"; status pill: **Ready** (`ok`), **Cooling down** with
      relative retry (`warn`), **Disabled** (neutral); **Environment** chip when `source=env`.
    - monospace masked value (`••••4f2a`), "Added {date}", "`{n}` consecutive failures"
      when applicable.
    - actions: enable/disable toggle (reversible, immediate; no confirm) with accessible
      labels "Enabled"; **Remove** ghost/danger button. Disabled for env keys with hint
      "Set by an environment variable (`{first_env_var}` or `{second_env_var}`). Remove it
      from the environment to delete it; you can disable it here."
  - Add key form (always visible in dialog; first focus for unconfigured providers):
    - API key: password-style input with show/hide, autocomplete off, spellcheck off,
      hint "Stored in this Trellis instance. Never shown again after saving."
    - Label (optional, max 64), placeholder "Work key".
    - Primary **Add key**; pending disables controls; duplicate inline field error
      "This key is already saved for {Provider}."; other errors inline callout.
    - On success: clear form, update list, announce via `aria-live="polite"`, refresh health.
  - Empty list: "No keys yet. Add one below."
  - Remove confirm uses reusable **ConfirmDialog**: title "Remove {Provider} key?", body
    "Requests will stop using this key immediately. This does not revoke it at {Provider}.",
    actions Cancel / **Remove key** (danger). Pending state; focus Cancel by default;
    restore focus to trigger on close.
- Load/error states: key list loads inside the dialog (skeleton rows, inline ErrorNotice
  with Retry). If a mutation returns 404 (deleted elsewhere), refetch list and show a
  neutral notice.

#### API tokens page (`#/tokens`)

- When not admin: access panel with the same explanation + `AdminUnlockDialog` trigger
  (no token table).
- Header: title "API tokens", lead "Tokens authenticate API and MCP requests. A token is
  shown once at creation — copy it then." Primary **Create token**.
- Table (`.providers-table`-style, card layout ≤820px): **Name**, **Role** (Admin/Standard
  pill), **Status** (Active/Disabled), **Rate limit** (effective RPM + "default" hint when
  per-token is 0), **Daily limit** (effective value; "Unlimited" only when effective is 0;
  "default" hint when per-token is 0), **Created**, **Last used** (relative; "—" if never),
  **Actions** (enable/disable, remove). Stale-data warning callout + Refresh action like
  Providers.
- Row states:
  - `is_current`: badge **This token**; disable/remove actions disabled with title
    "You're using this token. Switch tokens to change it."
  - Active admin that is the only active admin (UI derives from list when possible; the
    server enforces authoritatively): disable/remove disabled with title "At least one
    active admin token is required."
- Empty state: "No API tokens yet." with Create token and CLI hint `trellis tokens add`.
- **CreateTokenDialog**:
  - Fields: Name (required, autofocus, max 64); Role segmented **Standard** / **Admin**
    with hints "Can call search, extract, map, research, and health." and "Everything a
    standard token can do, plus manage provider keys and API tokens." (default Standard);
    Rate limit RPM (optional number, hint "0 uses the server default ({n}/min)");
    Daily limit (optional number, hint "0 uses the server default ({n}/day or unlimited)").
  - Submit **Create token**. Validation errors inline; mutation pending state.
  - Success replaces dialog content with reveal-once panel: check icon, title "Token
    created", copy "Copy this token now. It will not be shown again."; monospace code block
    with the token + **Copy** (`CopyButton`); **Done** closes. Token stays only in component
    state, clears on close/unmount; never written to localStorage, never auto-applied as
    the console token.
- **Revoke token** confirm (ConfirmDialog): title `Revoke token “{name}”?`, body "Any client
  using this token will be rejected immediately. This cannot be undone.", confirm
  **Revoke token**. Disable/enable is immediate, no confirm.
- Errors: 409 self/last-admin shown inline and refetch list; 404 refetch; 403 shows locked
  admin state; 401 shows unlock prompt.

#### Cross-page polish and feedback

- No new toast/notification system. Success is reflected by updated lists and an
  `aria-live="polite"` status line in each dialog/page; errors use existing `.callout--error`
  / `ErrorNotice` and field errors with `role="alert"`. Pending buttons disable and show
  `.btn__spinner`; no optimistic rollback complexity (refetch on settle).
- Existing copy fixes:
  - `SearchView.tsx:503`: link "Add a provider key in Providers" (`#/providers`);
  - `SearchView.tsx:593-594`: same, mention Providers;
  - `AppShell.tsx:503-507`: sidebar warning copy stays, link to Providers (status button
    already navigates there);
  - `AuthGate.tsx:151`, `ConnectDialog.tsx:221-224,253-256,281-283`: mention
    `trellis tokens add --admin` for management and that tokens can also be managed in the
    console with an admin token;
  - `ProvidersView` footnote: note UI key changes apply immediately and env-sourced keys
    are managed by environment variables.
- Styling: reuse tokens, `.panel`, `.modal`, `.field`, `.input`, `.select`, `.toggle`,
  `.btn`, `.status-pill`, `.chip`, `.callout`, `.table-scroll`, `.providers-table`,
  `.skeleton`, `.field-error`; add a small set of CSS classes for key rows/secret input/
  reveal panel in `components.css` and token page layout in `views.css`. Both themes via
  tokens only; no inline style interpolation of server data.
- Accessibility: native dialog focus trap/Escape/backdrop close (reuse ConnectDialog
  mechanics incl. double-close safety), labels tied to inputs, `aria-invalid`/
  `aria-describedby`, show/hide toggle has `aria-label` + `aria-pressed`, icon buttons
  labelled, focus restored to trigger, tab list/segmented controls follow existing
  patterns, reduced motion untouched.
- Responsive: dialogs become bottom sheets ≤639px; token table becomes stacked cards
  ≤820px with `data-label`; 44px touch targets; forms stack full width on mobile; long
  labels/tokens wrap safely (no layout overflow).

### 5. Security and operational requirements

- Admin endpoints are admin-only regardless of `TRELLIS_REQUIRE_AUTH`; never rely on UI
  hiding; no admin MCP tools; no wildcard CORS; no cookie auth; no token-in-query.
- Secret-free DTOs; provider keys never returned after creation; API token plaintext only
  in the `POST /v1/tokens` 201 response with `Cache-Control: no-store`; all admin handler
  responses set `no-store`; raw `KeyRecord`/`TokenRecord` never encoded.
- Fixed/generic error strings only; never include secrets, raw DB errors, or upstream
  bodies in `writeAPIError`/hints; remember messages are persisted in `request_log` and
  logged.
- Browser stores only the current API token (`trellis.token`) as today; provider keys and
  newly created tokens stay in transient component state, cleared on close; password-style
  inputs with reveal toggle; query cache cleared/rotated on token change.
- JSON `Content-Type` required for mutations; cross-origin protection on management routes;
  mutation actions audited through automatic request_log (token ID, method, path, status,
  request ID) plus one slog line per mutation with actor/token ID, action, target
  provider/ID, outcome — never secrets.
- Document HTTPS/reverse-proxy requirement for admin use; no encryption-at-rest migration
  in this scope (explicit non-goal, preserve SQLite 0600). No CSP weakening; new UI uses
  the existing self-only CSP. No new external assets/fonts/dependencies.
- Input bounds: key length ≤1024, label ≤64 runes, token name ≤64 runes, limits ≥0 and
  bounded, IDs positive int64, provider allowlist, reject control characters/embedded
  whitespace in keys where applicable, body-size limits.
- Concurrency: serialize admin mutations; DB write then live apply; token cache
  invalidation synchronous; key OnChange persistence keyed by record ID; no stale callback
  resurrection after delete/re-add; no reset of provider breaker/health state on key
  mutations.

### 6. Files and areas affected

- Backend: `internal/store` (migration v5, role, UpdateKeyStateByID, last-admin invariant,
  token methods/scan), `internal/keypool` (stable-slot mutable pool + tests),
  `internal/tokenauth` (roles, admin authorization, cache invalidation, sampled touch),
  `internal/provider` (DoWithKeys empty-vs-cooling distinction), `internal/search` +
  `internal/extract` (configured predicate filtering, names), `internal/app` (construct all
  providers, dynamic health/entries, wiring admin manager & guard), new `internal/admin`
  manager, `internal/httpapi` (routes, admin auth, DTO encoders, error mapping, JSON/media
  guard, cross-origin, /v1/me, prefixed ID parsing, tests), `cmd/trellis` (tokens --admin,
  list role, error handling; keep keys CLI behavior), `docs/architecture.md`,
  `docs/errors.md`, `docs/deployment.md`, `.env.example` hints if applicable.
- Frontend: `web/src/api.ts` (PATCH/DELETE, 204, admin methods), `queries.ts` (me/keys/
  tokens queries hooks), `types.ts`, `auth.tsx`/`AppShell.tsx` (auth epoch, token change
  cleanup, nav/title/status, token role label), new components (`AdminUnlockDialog`,
  `ConfirmDialog`, `SecretInput` or shared field, `ProviderKeysDialog`), new view
  `TokensView` (API tokens), `ProvidersView` enhancements, `SearchView`/`AuthGate`/
  `ConnectDialog`/`NotFoundView` copy, CSS additions; rebuild committed
  `internal/webui/dist` via `mise run ui:build`.

### 7. Testing and verification

- Go unit/integration tests (following existing patterns; no live provider calls):
  - store: v5 migration from v4, role defaults/validation, last-admin sentinel on
    disable/delete, UpdateKeyStateByID, token create/list metadata.
  - keypool: stable slot handles/order round-robin, Sync add/remove/disable/enable,
    preserved state for retained IDs, stale handle no-ops, OnChange identity/outside-lock,
    concurrent Acquire + Sync race, empty vs all-cooling semantics.
  - search/extract: configured predicate filtering and error-shape parity (never
    configured vs configured-disabled); no health-pollution attempts from unconfigured
    providers; map empty→ErrNoProviders; extract allowlist ordering.
  - app: first-key runtime activation for search/extract/map within one process, disable/
    remove effects, health transitions/Jina keyless cases, env-key source/delete block/
    disable persistence across restart, provider names, breaker/health state preserved,
    CLI restart behavior unchanged.
  - tokenauth: admin vs standard, fail-closed when auth off, cache invalidation immediate
    revocation, role cache, sampled last_used.
  - httpapi: 401/403/404 for admin routes, CRUD bodies/statuses/headers (no-store, JSON
    content-type, cross-origin), masked-only key views, token plaintext only on create,
    secret-free errors/telemetry, duplicate/env/self/last-admin errors, DELETE 204,
    /v1/me capability payloads.
  - cmd/trellis: tokens add --admin/list role, last-admin refusal message.
- UI verification: `mise run ui:check`, `mise run ui:build`, `go test ./internal/webui/...`,
  plus browser smoke on desktop and mobile widths against a local server:
  admin unlock (invalid/standard/admin), Providers add/toggle/remove with confirm,
  env-key label/disabled remove, health refresh, create token reveal-once/copy/close
  (not persisted), revoke/disable/self/last-admin states, non-admin locked view, auth-off
  vs auth-required flows, keyboard/Escape/focus return.
- Docs updated for new endpoints/errors/roles, live vs CLI apply, admin bootstrap/HTTPS.

## Compatibility and rollout

- DB migrates automatically to v5; existing tokens become `standard`; existing provider
  keys (env or CLI) keep working. No CLI regression; `keys` still requires restart for CLI
  changes while UI changes are live.
- Default general API behavior is unchanged (`TRELLIS_REQUIRE_AUTH=false` keeps public API
  open), except the new management routes always require an admin token.
- Behavior parity pinned by existing tests (unconfigured vs disabled provider errors,
  Jina keyless, extraction allowlist, names ordering) must remain green.

## Left to the builder

- Exact package/file split inside the new admin manager, method/field naming, CSS class
  names, and small copy/style polish consistent with existing patterns.
- Whether to expose `last_used_at` updating synchronously or asynchronously (must stay
  sampled per token and never block auth on failure).
