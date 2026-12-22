# Key and Token Management — Console Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add admin-authorized provider-key management to the Providers page and an API tokens page to the embedded Trellis web console, consuming the backend from `2026-12-23-key-management-backend.md`.

**Architecture:** Extend the typed API client with PATCH/DELETE and management endpoints; introduce an auth epoch so React Query keys don't contain raw tokens; add native-dialog management surfaces (`AdminUnlockDialog`, `ProviderKeysDialog`, `CreateTokenDialog`, `ConfirmDialog`, `SecretInput`) reusing existing modal/table/field/token styles; add `TokensView` under System nav and make Providers rows/actions manage keys. Non-admin users see an unlock flow and no secret controls. New tokens are shown once in transient component state and never stored in the browser.

**Tech Stack:** Vite+ 1.11.1 (`vp`), React 19, TypeScript strict, TanStack Router (hash history), TanStack Query, TanStack Form (existing forms only; dialogs use local state like AuthGate/ConnectDialog), lucide-react, plain CSS with design tokens (no Tailwind). No new dependencies.

**Spec:** `docs/superpowers/specs/2026-12-22-key-management-ui-design.md` (read with this plan and the backend plan).

## Global Constraints

- `web/tsconfig.json` is strict with `noUnusedLocals`/`noUnusedParameters`; keep code clean, no dead imports.
- No new npm dependencies, no external assets/fonts, no inline HTML rendering of server data; preserve CSP (`default-src 'self'`, `style-src 'self' 'unsafe-inline'`, no external connections).
- Secret handling: provider keys and newly created API tokens live only in component state, cleared on close/unmount; never write them to `localStorage`/`sessionStorage` (only the existing current API token `trellis.token` is persisted by the auth flow). Password-style inputs with show/hide; no autocomplete/spellcheck.
- Admin API calls use `silentUnauthorized: true`; a 401 on management surfaces renders an unlock prompt instead of forcing the full-page AuthGate (unless general auth is required and a general API call 401s). 403 renders as "not admin", 429 via existing error text, 409/404 handled inline and list refetched where stale.
- Reuse design tokens and existing classes (`.panel`, `.modal`, `.field`, `.input`, `.select`, `.toggle`, `.btn`, `.status-pill`, `.chip`, `.callout`, `.table-scroll`, `.providers-table`, `.skeleton`, `.auth-token-row`, `.auth-token-toggle`, `.code-block`, `.field-error`, `.field-hint`). Both themes must work; no server data interpolated into `style` attributes.
- Frontend repo has no unit/e2e test framework (spec non-goal). Each task's red/green check is `cd web && npm run typecheck` (and `mise run ui:check` where noted); the final task rebuilds committed `internal/webui/dist` and runs browser smoke verification.
- Copy in the spec is exact where quoted; keep labels concise. Do not change the Providers health columns/data semantics beyond the Keys cell and header actions.
- Conventional commits, one task per commit; commit only source files until the final task (which commits rebuilt `internal/webui/dist`).

## Review Focus

- **Secret persistence/leaks:** key input or created token accidentally left in state when dialog closes/reopens, stored in localStorage, included in React Query keys/cache, or rendered in error text; masked value must come only from the server `masked` field.
- **Auth epoch / stale token behavior:** raw token still in query keys; cache not cleared on token change; `/v1/me` 401 with auth off forcing AuthGate; admin unlock flipping `authRequired`; invalid stored token not cleared in open mode; general API 401 still gating when auth is required.
- **Non-admin gating:** management buttons/dialogs reachable when `can_manage` is false; 403 mutation responses shown as raw error instead of locked state; TokensView showing an empty table instead of the unlock panel.
- **Key/token row edge states:** env-sourced key Remove disabled with env var hint; disabled/cooling pills accurate; duplicate/validation errors inline on the right field; 404 after external deletion refetches; self token and last-active-admin actions disabled with explanatory titles; 429 display.
- **Dialog accessibility/mobile:** focus trap and focus return, Escape/backdrop close blocked while pending, Cancel focused by default in destructive confirms, labels/aria-describedby/aria-invalid, `aria-live` success messages, nested confirm dialog above key dialog, bottom-sheet mobile ≤639px and stacked token cards ≤820px with no overflow for long names/tokens.

---

### Task 1: Console types and API client methods

**Files:**
- Modify: `web/src/types.ts`, `web/src/api.ts`
- Check: `cd web && npm run typecheck`

**Interfaces:**
- Consumes: existing `request<T>`, `ApiError`, `RequestOptions`, `api.health/search/extract/research/map/route`.
- Produces in `web/src/types.ts`:
```ts
export type UserRole = "" | "admin" | "standard";
export type MeResponse = {
  authenticated: boolean;
  role: UserRole;
  can_manage: boolean;
  auth_required: boolean;
};
export type KeySource = "env" | "managed";
export type KeyView = {
  id: number;
  provider: string;
  label: string;
  masked: string;
  active: boolean;
  available: boolean;
  source: KeySource;
  failure_count: number;
  cooldown_until: string | null;
  created_at: string;
  updated_at: string;
};
export type KeyedProvider = { name: string; env_vars: string[] };
export type KeysResponse = { keys: KeyView[]; providers: KeyedProvider[] };
export type AddKeyRequest = { provider: string; key: string; label?: string };
export type TokenRole = "standard" | "admin";
export type TokenView = {
  id: number;
  name: string;
  role: TokenRole;
  active: boolean;
  rpm_limit: number;
  daily_limit: number;
  effective_rpm_limit: number;
  effective_daily_limit: number;
  created_at: string;
  updated_at: string;
  last_used_at: string | null;
  is_current: boolean;
};
export type TokenDefaults = { rpm_limit: number; daily_limit: number };
export type TokensResponse = { tokens: TokenView[]; defaults: TokenDefaults };
export type CreateTokenRequest = {
  name: string;
  role?: TokenRole;
  rpm_limit?: number;
  daily_limit?: number;
};
export type CreateTokenResponse = { token: string; token_meta: TokenView };
```
- Produces in `web/src/api.ts`:
  - `RequestOptions.method?: "GET" | "POST" | "PATCH" | "DELETE"` (DELETE/PATCH bodies serialized like POST; Content-Type only when `body !== undefined` — DELETE sends no body/header).
  - `request<T>` returns `undefined` for 204/empty body without JSON-parse errors (existing `payload` empty path already yields `undefined`; make explicit `if (response.status === 204 || text === "") return undefined as T` when `response.ok`).
  - `api.me(opts?: { signal?: AbortSignal; tokenOverride?: string; silentUnauthorized?: boolean })` — `GET /v1/me`; default `silentUnauthorized: true` unless caller sets it.
  - `api.keys`: `list(signal?)`, `add(req: AddKeyRequest)`, `setActive(id: number, active: boolean)`, `remove(id: number)` mapping to `GET/POST /v1/keys`, `PATCH/DELETE /v1/keys/{id}`, all `silentUnauthorized: true`.
  - `api.tokens`: `list(signal?)`, `create(req: CreateTokenRequest)`, `setActive(id: number, active: boolean)`, `remove(id: number)` mapping to `GET/POST /v1/tokens`, `PATCH/DELETE /v1/tokens/{id}`, all `silentUnauthorized: true`.
  - Typed response wrappers: `Promise<KeysResponse>`, `Promise<{ key: KeyView }>`, `Promise<TokensResponse>`, `Promise<CreateTokenResponse>`, `Promise<{ token: TokenView }>`, `Promise<void>` for deletes.

- [ ] **Step 1: Red check** — Add the types and method signatures before implementations; run `cd web && npm run typecheck` and confirm missing methods/union errors (if implementing in one pass, run typecheck after edits as the green gate).

- [ ] **Step 2: Implement client changes** — Extend the method union; add the `api` methods using `request`; ensure `DELETE` passes `{ method: "DELETE", silentUnauthorized: true }` with no body; `PATCH` sends `{ active }`; admin methods all pass `silentUnauthorized: true`; `api.me` sends `tokenOverride` when provided and defaults silent.

- [ ] **Step 3: Verify** — Run `cd web && npm run typecheck`; expected PASS.

- [ ] **Step 4: Commit** — `feat(web): add admin key and token API client methods`

---

### Task 2: Auth epoch, query hooks, and AppShell token/capability state

**Files:**
- Modify: `web/src/auth.tsx`, `web/src/queries.ts`, `web/src/components/AppShell.tsx`
- Check: `cd web && npm run typecheck`

**Interfaces:**
- Consumes: task 1 types/API (`api.me`, `api.keys`, `api.tokens`).
- Produces `web/src/auth.tsx`:
```ts
export type AuthContextValue = {
  token: string;
  authRequired: boolean;
  authEpoch: number;
  setToken: (token: string) => void;
  replaceToken: (token: string) => void;
  forgetToken: () => void;
};
```
- Produces `web/src/queries.ts`:
  - `healthQueryOptions(epoch: number)` — queryKey `["health", epoch]`; existing queryFn/settings.
  - `meQueryOptions(epoch: number)` — queryKey `["me", epoch]`; `queryFn: () => api.me()`, `staleTime: 15_000`, `retry: false`, `refetchOnWindowFocus: false`.
  - `keysQueryOptions(epoch: number)` — queryKey `["keys", epoch]`; `queryFn: () => api.keys.list()`, `staleTime: 10_000`, `retry:false`, `refetchOnWindowFocus:false`.
  - `tokensQueryOptions(epoch: number)` — queryKey `["tokens", epoch]`; `queryFn: () => api.tokens.list()`, same settings.
  - `useHealthQuery()` uses `authEpoch` from `useAuth()`; `useHealth()` unchanged return shape.
  - `useMe(): { data: MeResponse | undefined; error: ApiError | null; isLoading: boolean; isFetching: boolean; refetch: () => Promise<unknown> }`.
  - `useKeysQuery(enabled: boolean)` and `useTokensQuery(enabled: boolean)` returning the raw TanStack query result with `queryOptions(epoch)` spread and `enabled`; views normalize errors with `asApiError`.
  - `isForbiddenError(error: unknown): boolean` — `ApiError`/status 403 or code `admin_required`.
  - `estimated daily/rpm defaults` come from `TokensResponse.defaults` (no extra hook).
- Produces AppShell behavior:
  - `authEpoch` state (start 0); increment on every token change (`handleUnlock`, `handleReplaceToken`, `handleForgetToken`); `healthQuery = useQuery(healthQueryOptions(authEpoch))`; `meQuery = useQuery(meQueryOptions(authEpoch))`.
  - `handleReplaceToken(next)` (admin unlock path): `storeToken(next); setToken(next); setForcedAuth(false); bump epoch; queryClient.removeQueries()` — must NOT set `authRequired=true` or write the auth flag.
  - `handleUnlock` (AuthGate path): keep existing behavior plus bump epoch and remove/invalidate queries so no stale epoch cache remains.
  - `handleForgetToken`: clear token, bump epoch, remove queries, keep existing authRequired/writeAuthFlag behavior.
  - AuthRequired sync from `meQuery`: when `meQuery.isSuccess`, set `authRequired(meQuery.data.auth_required)` and write flag (server-authoritative). Keep existing health-based AuthGate detection.
  - Stale stored token in open mode: effect when `token && !authRequired && isUnauthorizedError(meQuery.error)` → `storeToken(""); setToken(""); bump epoch; queryClient.removeQueries();` (no forcedAuth/AuthGate).
  - Pass `authEpoch` and `replaceToken` in `authValue`.
  - Token status label in sidebar + mobile nav: `meQuery.data?.role === "admin" ? "Admin token" : token ? "Token set" : authRequired ? "Token needed" : "Open access"` (extract a small local helper/label variable to avoid duplication).
  - `useHealth`/queries still work; raw token must not appear in any query key.

- [ ] **Step 1: Implement auth/query changes** — update `auth.tsx`, `queries.ts`, then `AppShell.tsx` as specified. Run `cd web && npm run typecheck` (red if types mismatch; fix).

- [ ] **Step 2: Verify** — `cd web && npm run typecheck`; expected PASS. Grep the changed query keys to confirm no `["health", token]`/raw token key remains.

- [ ] **Step 3: Commit** — `refactor(web): key queries by auth epoch and expose admin capability`

---

### Task 3: Shared dialog/secret components and styles

**Files:**
- Create: `web/src/components/SecretInput.tsx`, `web/src/components/ConfirmDialog.tsx`, `web/src/components/AdminUnlockDialog.tsx`
- Modify: `web/src/styles/components.css` (only add `.modal__actions`/confirm/secret helper styles if existing classes are insufficient)
- Check: `cd web && npm run typecheck`

**Interfaces:**
- Consumes: `useAuth().replaceToken`, `api.me`, `CopyButton`, `ErrorNotice`/`asApiError`, existing `.modal/.field/.btn/.auth-token-row/.auth-token-toggle` classes.
- Produces:
  - `SecretInput`:
```ts
type SecretInputProps = {
  id: string;
  label: string;
  value: string;
  onChange: (value: string) => void;
  hint?: string;
  error?: string;
  placeholder?: string;
  disabled?: boolean;
  autoFocus?: boolean;
  inputRef?: RefObject<HTMLInputElement | null>;
};
```
Renders `.field` with label `htmlFor`, `.auth-token-row` containing `<input className="input" type={revealed ? "text" : "password"} autoComplete="off" autoCapitalize="none" spellCheck={false} aria-invalid={Boolean(error)} aria-describedby=... ref={inputRef}>` and `.auth-token-toggle` `<button type="button" aria-label={revealed ? "Hide value" : "Show value"} aria-pressed={revealed}>` with `Eye`/`EyeOff`; hint `.field-hint`; error `.field-error role="alert"`.
  - `ConfirmDialog`:
```ts
type ConfirmDialogProps = {
  open: boolean;
  title: string;
  children: ReactNode;
  confirmLabel: string;
  cancelLabel?: string;       // default "Cancel"
  pending?: boolean;
  error?: string;
  onConfirm: () => void;
  onClose: () => void;
};
```
Native `<dialog ref className="modal" aria-labelledby={titleId}>`; open via `showModal()` with fallback `setAttribute("open","")`; listen for `close` and call `onClose` guarded against double-fire (ConnectDialog pattern); backdrop click closes only when `!pending`; `onCancel` (Escape) prevents default and calls `onClose` only when `!pending` (or leave native close if not pending); capture `document.activeElement` before opening and restore focus to it on close; focus the Cancel button (`.btn.btn--secondary`, autoFocus ref) when opened; body `children`, optional error `.callout.callout--error role="alert"`, footer `.modal__actions` with Cancel and Confirm (`.btn.btn--danger`, disabled+busy when pending, `.btn__spinner`).
  - `AdminUnlockDialog`:
```ts
type AdminUnlockDialogProps = {
  open: boolean;
  onClose: () => void;
  onUnlocked?: () => void;
};
```
Native dialog, title "Unlock admin access", lead "Key and token management needs an admin token.", help with CopyButton for `trellis tokens add --admin console`, SecretInput label "Admin token", submit primary "Unlock" + secondary Close/Cancel. Submit:
  1. trim; empty → error "Enter an admin token to continue." and refocus input.
  2. `await api.me({ tokenOverride: trimmed, silentUnauthorized: true })`.
  3. `res.can_manage` → `replaceToken(trimmed)` from `useAuth()`, invalidate/remove queries (`["me"]`, `["health"]`, `["keys"]`, `["tokens"]` via `invalidateQueries`), reset/close, call `onUnlocked?.()`, return.
  4. `!res.can_manage` → error "This token is valid but does not have admin access. Create an admin token with `trellis tokens add --admin console`."
  5. Catch `asApiError`: 401 → "That token was not accepted. Check that it was copied in full and is still active."; 429 → `apiError.message || "This token has reached its rate limit. Wait a moment and try again."`; else `apiError.message || "Could not verify the token. Check that the server is reachable."`; refocus.
  Clear token/error when closing or unmounting; restore focus.
- CSS additions in `components.css`: `.modal__actions` (flex end gap wrap, full-width stacked at ≤639px), `.modal__actions .btn` mobile block; `.confirm-dialog__body` spacing if needed. Reuse `.auth-token-row`/`.auth-token-toggle` for SecretInput.

- [ ] **Step 1: Implement components + CSS** — create files, run `cd web && npm run typecheck`; fix strict TS issues.

- [ ] **Step 2: Verify** — `cd web && npm run typecheck`; expected PASS. (Components are used starting Tasks 4-5.)

- [ ] **Step 3: Commit** — `feat(web): add confirm, secret input, and admin unlock dialogs`

---

### Task 4: API tokens page and route

**Files:**
- Create: `web/src/views/TokensView.tsx`, `web/src/components/CreateTokenDialog.tsx`
- Modify: `web/src/router.tsx`, `web/src/components/AppShell.tsx` (NavPath/NAV_ITEMS/TITLES/icon), `web/src/views/NotFoundView.tsx`, `web/src/styles/views.css` (tokens page layout/reveal panel if needed)
- Check: `cd web && npm run typecheck`

**Interfaces:**
- Consumes: `useAuth`, `useMe`, `useTokensQuery`, `useQueryClient`, `api.tokens.*`, `SecretInput`/`ConfirmDialog`/`AdminUnlockDialog`, `CopyButton`, `ErrorNotice`, `asApiError`, `isForbiddenError`, formatting utils (`formatTimestamp`, `relativeTime`, `formatInteger`).
- Produces:
  - Route `TokensView` at `#/tokens`; nav item `{ to: "/tokens", label: "API tokens", icon: ShieldCheck, section: "system" }`, `NavPath` adds `"/tokens"`, `TITLES["/tokens"] = "API tokens"`, `NotFoundView` copy lists "API tokens" (e.g., "Search, Extract, Research, Map, Route, Providers, and API tokens").
  - `CreateTokenDialog`:
```ts
type CreateTokenDialogProps = {
  open: boolean;
  defaults: TokenDefaults;
  onClose: () => void;
  onCreated: () => void;
};
```
Behavior:
  - On open: reset to step `"form"` with name `""`, role `"standard"`, rpm `""`, daily `""`, errors cleared; on close/unmount clear created token from state; never persist it.
  - Fields: Name required (`.input`, `maxLength={64}`, autoFocus); Role segmented control (Standard / Admin, buttons with `aria-pressed`, hints "Can call search, extract, map, research, and health." / "Everything a standard token can do, plus manage provider keys and API tokens."); Rate limit RPM `<input type="number" min={0}>` optional with hint `0 uses the server default ({defaults.rpm_limit}/min)`; Daily limit optional with hint `0 uses the server default ({defaults.daily_limit === 0 ? "unlimited" : `${defaults.daily_limit}/day`})`.
  - Validate locally: trimmed name non-empty ≤64 runes; rpm/daily parse as non-negative integers (empty → 0); inline `.field-error role="alert"`. Submit calls `api.tokens.create({name, role, rpm_limit, daily_limit})`; pending disables submit with `.btn__spinner`; error maps `asApiError` message (field-specific for invalid_name/invalid_limit/invalid_role if desired; top callout otherwise).
  - Success: `onCreated()`; switch to reveal panel: check icon, h2 "Token created", copy "Copy this token now. It will not be shown again.", `.code-block` monospace token + `CopyButton value={token} label="Copy token"`, primary "Done" calls `onClose()`. No auto-copy, no localStorage, no console token replacement.
  - Native dialog mechanics like ConnectDialog; Escape/close disabled? allow close (discards token) — if closing from reveal panel, clear token; restore focus.
  - `TokensView` behavior:
    - `const me = useMe(); const canManage = Boolean(me.data?.can_manage); const tokensQuery = useTokensQuery(canManage);` plus `useAuth()` for context if needed.
    - If `me.isPending`: page skeleton. If not canManage: page head (h1 "API tokens", lead) + panel access state: title "Admin access is required", text "Managing API tokens needs an admin token.", code `trellis tokens add --admin console`, button "Unlock admin" opening `AdminUnlockDialog` (`onUnlocked` invalidates `["me"]`/`["tokens"]`). If `me.error` and not 401: show ErrorNotice. If `tokensQuery` returns 403/`isForbiddenError`: treat as non-admin access panel.
    - Admin page: header h1 "API tokens", lead "Tokens authenticate API and MCP requests. A token is shown once at creation — copy it then.", actions: "Refresh" secondary (refetch tokens + me) and "Create token" primary opening `CreateTokenDialog` with `defaults={tokensQuery.data?.defaults ?? {rpm_limit: 0, daily_limit: 0}}`.
    - Loading skeleton; error `ErrorNotice` with retry; stale-data `.callout--warn` when error + cached data.
    - Empty list state: panel/callout "No API tokens yet." + hint mentioning `trellis tokens add` and the Create token action.
    - Table `<table className="providers-table tokens-table">` with `.table-scroll`, columns: Name, Role, Status, Rate limit, Daily limit, Created, Last used, Actions (each td `data-label` for mobile card CSS). Row content:
      - Name + `is_current` → `<span className="chip chip--accent">This token</span>`.
      - Role: `.chip chip--accent` Admin, `.chip` Standard.
      - Status: `StatusPill tone={active ? "ok" : "neutral"}` "Active"/"Disabled".
      - Rate limit: `{effective_rpm_limit} / min` + `<span className="muted"> default</span>` when `rpm_limit === 0`.
      - Daily limit: `effective_daily_limit === 0 ? "Unlimited" : formatInteger(effective_daily_limit) / day` + default hint when `daily_limit === 0`.
      - Created: `formatTimestamp(created_at)`; Last used: `last_used_at ? relativeTime(last_used_at) : "—"`.
      - Actions: Enable/Disable button (`.btn.btn--secondary.btn--sm`) + Remove (`.btn.btn--ghost.btn--sm` danger text); disabled when `is_current` (title "You're using this token. Switch tokens to change it.") or when token is active admin and `activeAdminCount <= 1` (title "At least one active admin token is required."); while row mutation pending disable both and show spinner. `aria-label` includes token name.
    - Mutations (`PATCH active`, `DELETE`): local pending/error state; on success invalidate `["tokens"]`; on error `asApiError`: 404 → refetch tokens and clear/neutral notice; 401/403 → invalidate `["me"]` and show access state/callout; 429/409/other → inline `.callout.callout--error role="alert"` with message then refetch. Remove opens `ConfirmDialog` title `Revoke token “{name}”?`, body "Any client using this token will be rejected immediately. This cannot be undone.", confirm "Revoke token"; error shown inside dialog; pending disabled.
    - Create success `onCreated` invalidates `["tokens"]`.
- CSS: `.tokens-view`/`.tokens-table` additions only where needed; `providers-table` mobile stacked-card rules (≤820px) apply; ensure `.modal__actions`/reveal code block fit mobile.

- [ ] **Step 1: Implement route/nav + dialogs/view** — add route/nav/title/NotFound, `CreateTokenDialog`, `TokensView`, CSS. Run `cd web && npm run typecheck` (fix as needed).

- [ ] **Step 2: Verify** — `cd web && npm run typecheck`; expected PASS.

- [ ] **Step 3: Commit** — `feat(web): add API tokens management page`

---

### Task 5: Provider keys management on Providers page

**Files:**
- Create: `web/src/components/ProviderKeysDialog.tsx`
- Modify: `web/src/views/ProvidersView.tsx`, `web/src/views/SearchView.tsx`, `web/src/styles/views.css` / `web/src/styles/components.css`
- Check: `cd web && npm run typecheck`

**Interfaces:**
- Consumes: `useMe`, `useKeysQuery`, `useAuth` (via AdminUnlockDialog), `api.keys.*`, `SecretInput`, `ConfirmDialog`, `AdminUnlockDialog`, `ProviderChip`, `StatusPill`, formatting utils, `useQueryClient`, `asApiError`.
- Produces `ProviderKeysDialog`:
```ts
type ProviderKeysDialogProps = {
  open: boolean;
  provider: string | null; // null: opened from header "Add key" with provider selector
  onClose: () => void;
};
```
Behavior:
  - Internally `const keysQuery = useKeysQuery(open); const providers = keysQuery.data?.providers ?? [];` state `selectedProvider` initial `provider ?? ""`. On open change reset `selectedProvider` to `provider ?? ""`; when `provider === null` and `selectedProvider === ""` and providers load, set to first provider's name (or render a select; choose auto-select first + selector always visible when `provider === null`). When `provider` prop is non-null, no selector; title `${capitalize(provider)} keys` + `ProviderChip`.
  - Rendering: native `.modal` dialog (ConnectDialog mechanics); header title + close icon; lead "Keys rotate automatically. Disabled keys stay saved but are skipped."; provider select (`.field` label "Provider", `.select`) when `provider === null`. Loading skeleton rows / ErrorNotice with retry for keys query.
  - Key list for selected provider (`keys.filter(k => k.provider === selectedProvider)`):
    - Empty: "No keys yet. Add one below."
    - Row card/list item with: label or "Unlabeled key"; status pill exact:
      - `active && available` → `StatusPill tone="ok"` "Ready"
      - `active && !available` → `StatusPill tone="warn"` "Cooling down" + `cooldown_until ? ` · retries ${relativeTime(cooldown_until)}` : ""`
      - `!active` → `StatusPill tone="neutral"` "Disabled"
    - `source === "env"` → `<span className="chip chip--info">Environment</span>`.
    - masked `key.masked` in `.mono`; "Added {formatTimestamp(key.created_at)}"; if `failure_count > 0` show `{failure_count} consecutive failure(s)`.
    - Enable/disable switch: `<button type="button" role="switch" aria-checked={key.active} aria-label={`Enable ${label} key`}...>` (or inverse label when disabling) styled using `.toggle` track/thumb classes; disabled while pending; calls `api.keys.setActive(key.id, !key.active)`; on success invalidate `["keys"]` and `["health"]`.
    - Remove button (`.btn.btn--ghost.btn--sm`): disabled when `source==="env"` with title/hint; on click sets `confirmKey`; opens `ConfirmDialog` (nested, top layer): title `Remove ${providerLabel} key?`, body "Requests will stop using this key immediately. This does not revoke it at {Provider}.", confirm "Remove key"; onConfirm calls `api.keys.remove(key.id)` with pending/error; success closes confirm and invalidates `["keys"]`+`["health"]`.
    - Env hint under row (when `source==="env"`): "Set by an environment variable (`{env_vars[0]}` or `{env_vars[1]}`). Remove it from the environment to delete it; you can disable it here." Use provider option `env_vars`; if missing show generic "Set by an environment variable."
  - Add form (always visible below list; focused when dialog opened for unconfigured provider):
    - `SecretInput` id/label "API key", value controlled, hint "Stored in this Trellis instance. Never shown again after saving.", error `keyError`, autoFocus when `provider !== null && keysForProvider.length === 0`? Focus behavior: focus secret input on open when opened for a provider; when header Add key, focus provider select/first field.
    - Optional label `<input className="input" placeholder="Work key" maxLength={64}>` with label "Label (optional)".
    - Submit button primary "Add key"; pending spinner; validate secret non-empty locally ("Enter an API key."); call `api.keys.add({ provider: selectedProvider, key: secret.trim(), label: label.trim() || undefined })`; field errors: duplicate_key → "This key is already saved for {ProviderLabel}."; invalid_key/invalid_label message inline; other errors `.callout.callout--error role="alert"`; on success clear secret+label+errors, invalidate `["keys"]` + `["health"]`, announce via `aria-live="polite"` status ("Key added."), refocus secret input. On mutation pending disable form.
  - Clear secret/label/error/confirm state on close/unmount; closing disabled while mutation pending? Allow closing; pending request can complete but ignore state update if unmounted (avoid setState after unmount warnings? React 19 no warning; still guard).
- `ProvidersView` changes:
  - `const me = useMe(); const canManage = Boolean(me.data?.can_manage);` state `unlockOpen`, `keysDialog: { open: boolean; provider: string | null }` default `{open:false, provider:null}`. (The dialog fetches its own keys/providers via `useKeysQuery(open)`; ProvidersView does not need a second query.)
  - Header: lead becomes "Live key availability, circuit state, health scores, and recent errors for every provider. Add and manage provider keys here." Actions when admin: primary "Add key" (opens dialog provider null) + existing "Refresh health"; when not admin: keep Refresh health only.
  - Non-admin callout below header: `.callout.callout--info` title "Admin access is needed to manage provider keys." body "Create one with `trellis tokens add --admin console`, then unlock." + button "Unlock admin" opening `AdminUnlockDialog` (`onUnlocked` invalidates `["me"]`, `["keys"]`, `["health"]`).
  - Table Keys cell: pass `canManage`, `onManageKeys`, `onAddKey` to `ProviderRow`. When admin:
    - configured: `<button type="button" className="link-btn" aria-label={`Manage keys for ${provider.name}`} onClick={() => onManageKeys(provider.name)}>{provider.available_keys} ready</button>`
    - unconfigured: `<button type="button" className="btn btn--secondary btn--sm" aria-label={`Add key for ${provider.name}`} onClick={() => onManageKeys(provider.name)}>Add key</button>`
    - non-admin: existing count/— behavior.
  - Mount `ProviderKeysDialog` and `AdminUnlockDialog`; footnote add "Key changes made here apply immediately. Keys set through environment variables are managed in the environment."
  - Add `.link-btn` style (button reset, accent color, underline/hover, focus-visible uses global outline), key row styles, add-form spacing in `views.css`/`components.css`; mobile: key rows stack actions, dialog bottom sheet, buttons wrap.
- `SearchView.tsx` copy fixes:
  - line ~503: `None yet. Add a provider key in <a href="#/providers">Providers</a>.`
  - lines ~593-594: `Try a broader query, switch strategy to fast, or add a provider key in <a href="#/providers">Providers</a>.`
  - Keep existing structure/styles; links styled inline (`className="inline-link"`? Use existing `a` styles; add `.text-link` if fraction fails contrast? existing styles likely cover `a`).

- [ ] **Step 1: Implement dialog + ProvidersView integration + copy** — run `cd web && npm run typecheck` (fix strict errors).

- [ ] **Step 2: Verify** — `cd web && npm run typecheck`; expected PASS. Confirm SearchView references compile and `ProviderKeysDialog` is mounted only in ProvidersView.

- [ ] **Step 3: Commit** — `feat(web): manage provider keys from the Providers page`

---

### Task 6: Cross-console copy and access polish

**Files:**
- Modify: `web/src/components/ConnectDialog.tsx`, `web/src/components/AuthGate.tsx`, `web/src/components/AppShell.tsx`, `web/src/views/NotFoundView.tsx` (if not fully updated), CSS if needed
- Check: `cd web && npm run typecheck`

**Interfaces:**
- Consumes: `UserRole` type, `useMe` data in AppShell, `CopyButton`.
- Produces:
  - `ConnectDialogProps` adds `role: UserRole` (or optional `role?: UserRole`, default `""`); AppShell passes `role={meQuery.data?.role ?? ""}` in both desktop/mobile? ConnectDialog is mounted once.
  - Access tab changes:
    - Auth required block: when `hasToken` show current role (e.g., `<span className="chip chip--accent">Admin token</span>` for admin, `<span className="chip">Standard token</span>` for standard, nothing when role empty); copy: "The console stores the token in localStorage under `trellis.token`. Create or revoke tokens with `trellis tokens list` and `trellis tokens add` (use `trellis tokens add --admin <name>` for an admin token, or manage them in the console under API tokens)." Keep forget-token button.
    - Auth off block: copy "This instance accepts API requests without a token. Key and token management still needs an admin token: create one with `trellis tokens add --admin console`, then unlock it on the Providers or API tokens page." Replace old `tokens add console` line; keep `TRELLIS_REQUIRE_AUTH=true` note.
  - `AuthGate.tsx`: hint line under form updates to "Create or manage tokens from the CLI: `trellis tokens add console` (use `--admin` for key and token management)." Keep `api.health` validation behavior (AuthGate unlock contract unchanged).
  - `AppShell.tsx`:
    - Sidebar/mobile token status labels use role: `Admin token` when `meQuery.data?.role === "admin"`, else `Token set` when token, else `Token needed`/`Open access` as today; title/aria label on the button explains role if admin ("Token and connection settings · admin").
    - `statusCopy` when no providers ready: meta "Add a provider key in Providers"; when attention stays as today.
    - Pass `role` to `ConnectDialog`.
  - `NotFoundView.tsx`: ensure copy lists "Search, Extract, Research, Map, Route, Providers, and API tokens."
- CSS: any chip alignment/role display in connect access tab if needed; no new dependencies.

- [ ] **Step 1: Implement copy/props** — run `cd web && npm run typecheck`; expected PASS.

- [ ] **Step 2: Verify** — `cd web && npm run typecheck`; expected PASS.

- [ ] **Step 3: Commit** — `feat(web): clarify admin access and token copy across console`

---

### Task 7: Build embedded console, verify in browser, commit dist

**Files:**
- Build output: `internal/webui/dist/**` (regenerated by `mise run ui:build`; committed)
- Modify only if verification finds defects in tasks 1-6 files.

**Interfaces:**
- Consumes: backend endpoints from the backend plan running locally.
- Produces: updated hashed assets + `index.html` in `internal/webui/dist` passing `internal/webui` tests.

- [ ] **Step 1: Run frontend checks and embed build**

Run:
```bash
mise run ui:check
mise run ui:build
go test ./internal/webui/...
```
Expected: `ui:check` clean (Oxfmt/Oxlint/type-aware), build writes hashed assets, webui tests PASS (`dist/index.html` references existing assets, CSP unchanged).

- [ ] **Step 2: Browser smoke verification**

Start isolation servers (temp DB, no real provider keys) and verify at desktop and 390px mobile width; paste observed results into the task report. Suggested setup (embedded console, no Vite proxy needed):
```bash
go build -o /tmp/trellis-smoke ./cmd/trellis
TRELLIS_DB_PATH=/tmp/trellis-ui-smoke.db TRELLIS_ADDR=127.0.0.1:18080 /tmp/trellis-smoke serve &
```
Open `http://127.0.0.1:18080/`. Use browser automation (agent-browser/browser tools) for flows, and use `TRELLIS_DB_PATH=/tmp/trellis-ui-smoke.db /tmp/trellis-smoke tokens ...` against the same temp DB:
1. Open `#/providers` on a fresh DB (auth off): health page loads; non-admin callout "Admin access is needed to manage provider keys." visible, no "Add key" buttons; `#/tokens` shows admin access panel.
2. Run `TRELLIS_DB_PATH=/tmp/trellis-ui-smoke.db /tmp/trellis-smoke tokens add --admin console` (and a standard token with `tokens add agent`); in Unlock admin dialog try invalid token → 401 message; standard token → non-admin message; admin token → unlocks, sidebar/mobile label shows "Admin token", Providers header shows "Add key" + row actions.
3. Providers: header "Add key" opens dialog with provider select; add a dummy Tavily key (e.g. `tvly-test-1234567890`) → key appears masked (`••••7890`), status pill, duplicate add shows inline "This key is already saved for Tavily."; health shows Tavily configured; toggle Disable → "Disabled" + health `no_healthy_keys`; toggle Enable → ready; Remove → Cancel keeps, confirm removes; close dialog reopens with cleared secret; keyboard Escape closes and focus returns.
4. Env key: restart server with `TRELLIS_TAVILY_API_KEY=tvly-env-1234567890` (same DB or fresh) → key row shows "Environment" chip, Remove disabled with env var hint, disable/enable works.
5. API tokens: Create token (standard) → reveal-once panel shows token; Copy works; Done closes; reload → full token not shown anywhere and not in `localStorage` (only current console token key `trellis.token`); list shows row with role/status/effective limits; Disable → status Disabled; Enable; Remove → confirm → gone. Current token row shows "This token" and disabled actions. With only one active admin, that admin row actions are disabled with last-admin title. Create a second admin, remove first admin token while using second, then confirm last-admin block. Using a standard token as stored console token (via Forgot/Unlock) shows locked management state, not a crash.
6. Tokens page 429/409 handling: optional quick check by setting `TRELLIS_TOKEN_RPM=1` and rapidly managing → error callout with server message, no logout. (Skip if hard to reproduce; note in report.)
7. Auth-required mode (`TRELLIS_REQUIRE_AUTH=true`): AuthGate accepts admin token; standard token logs in to search but Providers/Tokens show locked admin state; admin unlock works.
8. Layout: 390px width — dialogs render as bottom sheets, token table stacks as cards, controls ≥44px, no horizontal overflow for long names/labels/tokens; dark and light themes render correctly; SearchView empty-provider copy links to `#/providers`.
9. `go test ./internal/webui/...` passes after build; check `git status` dist changes only expected hashed assets/index.

- [ ] **Step 3: Fix any defects found** (in tasks 1-6 files), rerun `mise run ui:check`, `mise run ui:build`, `go test ./internal/webui/...`.

- [ ] **Step 4: Commit** — `chore(web): rebuild console bundle for key management`
