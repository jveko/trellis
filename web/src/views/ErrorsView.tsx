import { useState, type SyntheticEvent } from "react";
import { useQuery } from "@tanstack/react-query";
import { AlertTriangle, ChevronDown, RefreshCw, ShieldCheck } from "lucide-react";
import { api, asApiError } from "../api";
import { useAuth } from "../auth";
import { AdminUnlockDialog } from "../components/AdminUnlockDialog";
import { ProviderChip, StatusPill } from "../components/Badges";
import { ErrorNotice } from "../components/ErrorNotice";
import { isCapabilityError, isForbiddenError, useCapabilityRecovery, useMe } from "../queries";
import type { RequestLogEntry } from "../types";
import { formatMs, formatTimestamp, pluralize, truncate } from "../utils";

const SINCE_OPTIONS = [
  { value: "1h", label: "Last hour" },
  { value: "24h", label: "Last 24 hours" },
  { value: "168h", label: "Last 7 days" },
  { value: "720h", label: "Last 30 days" },
];

const LIMIT_OPTIONS = ["20", "50", "100", "200"];

type ErrorFilters = {
  since: string;
  limit: string;
  status: string;
  code: string;
  path: string;
  tool: string;
  provider: string;
};

const DEFAULT_FILTERS: ErrorFilters = {
  since: "24h",
  limit: "20",
  status: "",
  code: "",
  path: "",
  tool: "",
  provider: "",
};

function sameFilters(a: ErrorFilters, b: ErrorFilters): boolean {
  return (
    a.since === b.since &&
    a.limit === b.limit &&
    a.status === b.status &&
    a.code === b.code &&
    a.path === b.path &&
    a.tool === b.tool &&
    a.provider === b.provider
  );
}

export function ErrorsView() {
  const me = useMe();
  const meCanManage = Boolean(me.data?.can_manage);
  const { authEpoch } = useAuth();
  const [draft, setDraft] = useState<ErrorFilters>(DEFAULT_FILTERS);
  const [applied, setApplied] = useState<ErrorFilters>(DEFAULT_FILTERS);
  const [unlockOpen, setUnlockOpen] = useState(false);

  const errorsQuery = useQuery({
    queryKey: [
      "errors",
      authEpoch,
      applied.since,
      applied.limit,
      applied.status,
      applied.code,
      applied.path,
      applied.tool,
      applied.provider,
    ] as const,
    queryFn: () =>
      api.errors({
        since: applied.since,
        limit: Number(applied.limit) || 20,
        status: applied.status.trim() || undefined,
        code: applied.code.trim() || undefined,
        path: applied.path.trim() || undefined,
        tool: applied.tool.trim() || undefined,
        provider: applied.provider.trim() || undefined,
      }),
    enabled: meCanManage,
    staleTime: 10_000,
    retry: false,
    refetchOnWindowFocus: false,
  });
  const capabilityLost = useCapabilityRecovery([me.error, errorsQuery.error]);
  const canManage = meCanManage && !capabilityLost;
  const forbidden = isForbiddenError(errorsQuery.error) || isForbiddenError(me.error);
  const meFailure = me.error && !isCapabilityError(me.error) ? me.error : null;
  const showAccess = !me.isLoading && (!canManage || forbidden) && !(meFailure && !me.data);
  const showAdmin = !me.isLoading && canManage && !forbidden;
  const errorsError = errorsQuery.error ? asApiError(errorsQuery.error) : null;
  const refreshing = errorsQuery.isFetching || me.isFetching;
  const data = errorsQuery.data;
  const entries = data?.entries ?? [];
  const dirty = !sameFilters(draft, applied);

  function updateFilter(key: keyof ErrorFilters, value: string) {
    setDraft((current) => ({ ...current, [key]: value }));
  }

  function applyFilters(event: SyntheticEvent<HTMLFormElement>) {
    event.preventDefault();
    setApplied({ ...draft });
  }

  function clearFilters() {
    const cleared = { ...DEFAULT_FILTERS, since: applied.since, limit: applied.limit };
    setDraft(cleared);
    setApplied(cleared);
  }

  async function refresh() {
    if (dirty) {
      setApplied({ ...draft });
      return;
    }
    await Promise.all([errorsQuery.refetch(), me.refetch()]);
  }

  return (
    <div className="view errors-view">
      <header className="page-head">
        <div>
          <h1>Error log</h1>
          <p className="page-lead">
            Failed and degraded API requests with status, error codes, and provider details. Admin
            tokens only.
          </p>
        </div>
        {showAdmin ? (
          <div className="page-head-actions">
            <button
              type="button"
              className="btn btn--secondary btn--sm"
              onClick={() => void refresh()}
              disabled={refreshing}
              aria-busy={refreshing || undefined}
            >
              <RefreshCw className={refreshing ? "is-spinning" : undefined} aria-hidden="true" />
              {refreshing ? "Refreshing…" : "Refresh"}
            </button>
          </div>
        ) : null}
      </header>

      {me.isLoading ? <ErrorsSkeleton /> : null}

      {!me.isLoading && meFailure ? (
        <ErrorNotice
          error={meFailure}
          title="Admin access could not be checked"
          onRetry={() => void me.refetch()}
        />
      ) : null}

      {showAccess ? (
        <section className="panel tokens-access" aria-labelledby="errors-access-title">
          <div className="tokens-access__head">
            <span className="tokens-access__icon" aria-hidden="true">
              <ShieldCheck />
            </span>
            <div>
              <h2 className="tokens-access__title" id="errors-access-title">
                Admin access is required
              </h2>
              <p className="tokens-access__text">Request error logs need an admin token.</p>
            </div>
          </div>
          <div className="tokens-access__actions">
            <button
              type="button"
              className="btn btn--primary"
              onClick={() => setUnlockOpen((open) => !open)}
            >
              Unlock admin
            </button>
          </div>
        </section>
      ) : null}

      {showAccess ? (
        <AdminUnlockDialog
          open={unlockOpen}
          onClose={() => setUnlockOpen(false)}
          onUnlocked={() => void errorsQuery.refetch()}
        />
      ) : null}

      {showAdmin ? (
        <>
          <form className="panel errors-filters-panel" onSubmit={applyFilters} noValidate>
            <div className="errors-filters">
              <div className="field">
                <label className="field-label" htmlFor="errors-since">
                  Time window
                </label>
                <div className="select-wrap">
                  <select
                    id="errors-since"
                    className="select select--sm"
                    value={draft.since}
                    onChange={(event) => updateFilter("since", event.target.value)}
                  >
                    {SINCE_OPTIONS.map((option) => (
                      <option key={option.value} value={option.value}>
                        {option.label}
                      </option>
                    ))}
                  </select>
                  <ChevronDown className="select-wrap__icon" aria-hidden="true" />
                </div>
              </div>

              <div className="field">
                <label className="field-label" htmlFor="errors-limit">
                  Limit
                </label>
                <div className="select-wrap">
                  <select
                    id="errors-limit"
                    className="select select--sm"
                    value={draft.limit}
                    onChange={(event) => updateFilter("limit", event.target.value)}
                  >
                    {LIMIT_OPTIONS.map((option) => (
                      <option key={option} value={option}>
                        {option}
                      </option>
                    ))}
                  </select>
                  <ChevronDown className="select-wrap__icon" aria-hidden="true" />
                </div>
              </div>

              <div className="field">
                <label className="field-label" htmlFor="errors-status">
                  Status
                </label>
                <input
                  id="errors-status"
                  className="input"
                  type="text"
                  value={draft.status}
                  placeholder="e.g. 5xx or 404"
                  onChange={(event) => updateFilter("status", event.target.value)}
                />
              </div>

              <div className="field">
                <label className="field-label" htmlFor="errors-code">
                  Error code
                </label>
                <input
                  id="errors-code"
                  className="input"
                  type="text"
                  value={draft.code}
                  placeholder="e.g. rate_limited"
                  onChange={(event) => updateFilter("code", event.target.value)}
                />
              </div>

              <div className="field">
                <label className="field-label" htmlFor="errors-path">
                  Path
                </label>
                <input
                  id="errors-path"
                  className="input"
                  type="text"
                  value={draft.path}
                  placeholder="e.g. /v1/search"
                  onChange={(event) => updateFilter("path", event.target.value)}
                />
              </div>

              <div className="field">
                <label className="field-label" htmlFor="errors-tool">
                  Tool
                </label>
                <input
                  id="errors-tool"
                  className="input"
                  type="text"
                  value={draft.tool}
                  placeholder="e.g. search"
                  onChange={(event) => updateFilter("tool", event.target.value)}
                />
              </div>

              <div className="field">
                <label className="field-label" htmlFor="errors-provider">
                  Provider
                </label>
                <input
                  id="errors-provider"
                  className="input"
                  type="text"
                  value={draft.provider}
                  placeholder="e.g. tavily"
                  onChange={(event) => updateFilter("provider", event.target.value)}
                />
              </div>

              <div className="errors-filters__actions">
                <button type="submit" className="btn btn--primary btn--sm">
                  Apply filters
                </button>
                <button type="button" className="btn btn--ghost btn--sm" onClick={clearFilters}>
                  Clear
                </button>
              </div>
            </div>
          </form>

          {errorsQuery.isPending ? <ErrorsSkeleton /> : null}

          {!errorsQuery.isPending && errorsError && !data ? (
            <ErrorNotice
              error={errorsError}
              title="Error log could not be loaded"
              onRetry={() => void refresh()}
            />
          ) : null}

          {data ? (
            <>
              {errorsError ? (
                <div className="callout callout--warn tokens-callout" role="status">
                  <AlertTriangle aria-hidden="true" />
                  <div className="callout__body">
                    <span className="callout__title">Showing the last successful error log</span>
                    <span className="callout__detail">{errorsError.message}</span>
                  </div>
                </div>
              ) : null}

              <section className="panel errors-panel" aria-labelledby="errors-list-title">
                <div className="panel__header">
                  <div>
                    <h2 className="panel__title" id="errors-list-title">
                      Failed and degraded requests
                    </h2>
                    <p className="panel__sub">
                      {pluralize(entries.length, "entry", "entries")} · window {data.since} · limit{" "}
                      {data.limit}
                    </p>
                  </div>
                </div>

                {entries.length === 0 ? (
                  <div className="panel__body">
                    <div className="callout callout--info tokens-empty">
                      <div className="callout__body">
                        <span className="callout__title">No matching errors.</span>
                        <span className="callout__detail">
                          Only failed or degraded requests are shown. Widen the time window or clear
                          filters to see more.
                        </span>
                      </div>
                    </div>
                  </div>
                ) : (
                  <div className="table-scroll">
                    <table className="providers-table errors-table">
                      <thead>
                        <tr>
                          <th scope="col">Time</th>
                          <th scope="col">Status</th>
                          <th scope="col">Error code</th>
                          <th scope="col">Request</th>
                          <th scope="col">Provider</th>
                          <th scope="col" className="num">
                            Latency
                          </th>
                          <th scope="col">Request ID</th>
                          <th scope="col">Error</th>
                          <th scope="col">Provider details</th>
                        </tr>
                      </thead>
                      <tbody>
                        {entries.map((entry) => (
                          <ErrorRow key={entry.id} entry={entry} />
                        ))}
                      </tbody>
                    </table>
                  </div>
                )}
              </section>
            </>
          ) : null}
        </>
      ) : null}
    </div>
  );
}

function ErrorRow({ entry }: { entry: RequestLogEntry }) {
  const tone = entry.status >= 500 ? "danger" : entry.status >= 400 ? "warn" : "neutral";
  const target = entry.tool ? entry.tool : `${entry.method} ${entry.path}`;
  return (
    <tr>
      <td data-label="Time">
        <time dateTime={entry.timestamp} title={entry.timestamp}>
          {formatTimestamp(entry.timestamp)}
        </time>
      </td>
      <td data-label="Status">
        <StatusPill tone={tone}>{entry.status || "—"}</StatusPill>
        {entry.rate_limited ? <span className="muted errors-row__note">Rate limited</span> : null}
      </td>
      <td data-label="Error code">
        {entry.error_code ? (
          <code className="errors-row__code">{entry.error_code}</code>
        ) : (
          <span className="muted">—</span>
        )}
      </td>
      <td data-label="Request">
        <span className="mono errors-row__target">{target || "—"}</span>
        {entry.tool ? (
          <span className="muted errors-row__note">
            {entry.method} {entry.path}
          </span>
        ) : null}
      </td>
      <td data-label="Provider">
        {entry.provider_used ? (
          <ProviderChip name={entry.provider_used} />
        ) : (
          <span className="muted">—</span>
        )}
      </td>
      <td data-label="Latency" className="num mono">
        {formatMs(entry.latency_ms)}
      </td>
      <td data-label="Request ID">
        {entry.request_id ? (
          <span className="mono errors-row__id" title={entry.request_id}>
            {truncate(entry.request_id, 22)}
          </span>
        ) : (
          <span className="muted">—</span>
        )}
      </td>
      <td data-label="Error">
        <span className="errors-row__message">{entry.error || "—"}</span>
        {entry.rate_limited && entry.retry_after_seconds > 0 ? (
          <span className="muted errors-row__note">Retry after {entry.retry_after_seconds}s</span>
        ) : null}
      </td>
      <td data-label="Provider details">
        <span className="mono errors-row__details">
          {entry.provider_error_details ||
            (entry.provider_errors > 0 ? `${entry.provider_errors} provider errors` : "—")}
        </span>
      </td>
    </tr>
  );
}

function ErrorsSkeleton() {
  return (
    <div className="results-stack" aria-busy="true" aria-live="polite">
      <span className="sr-only">Loading error log…</span>
      <div className="panel skeleton-card">
        <div className="skeleton" style={{ width: "36%", height: 20 }} />
        <div className="skeleton" style={{ width: "58%", height: 14 }} />
      </div>
      <div className="panel skeleton-card">
        {[0, 1, 2, 3].map((item) => (
          <div className="skeleton" style={{ width: "100%", height: 44 }} key={item} />
        ))}
      </div>
    </div>
  );
}
