import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { useAuth } from "../auth";
import { AlertTriangle, ChevronDown, RefreshCw, ShieldCheck } from "lucide-react";
import { api, asApiError } from "../api";
import { AdminUnlockDialog } from "../components/AdminUnlockDialog";
import { ErrorNotice } from "../components/ErrorNotice";
import { isCapabilityError, isForbiddenError, useCapabilityRecovery, useMe } from "../queries";
import type { RequestStat } from "../types";
import { formatCost, formatInteger, formatMs, pluralize } from "../utils";

const SINCE_OPTIONS = [
  { value: "1h", label: "Last hour" },
  { value: "24h", label: "Last 24 hours" },
  { value: "168h", label: "Last 7 days" },
  { value: "720h", label: "Last 30 days" },
];

const DIMENSION_ORDER = ["all", "path", "tool", "provider"];

const DIMENSION_LABELS: Record<string, string> = {
  all: "All requests",
  path: "By path",
  tool: "By tool",
  provider: "By provider",
};

function formatBytes(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return "0 B";
  if (value < 1024) return `${Math.round(value)} B`;
  const units = ["KB", "MB", "GB", "TB"];
  let size = value / 1024;
  let unit = 0;
  while (size >= 1024 && unit < units.length - 1) {
    size /= 1024;
    unit += 1;
  }
  return `${size >= 100 ? size.toFixed(0) : size >= 10 ? size.toFixed(1) : size.toFixed(2)} ${units[unit]}`;
}

function dimensionLabel(dimension: string): string {
  return (
    DIMENSION_LABELS[dimension] ??
    dimension.replace(/_/g, " ").replace(/^\w/, (character) => character.toUpperCase())
  );
}

function groupStats(stats: RequestStat[]): Array<{ dimension: string; rows: RequestStat[] }> {
  const groups = new Map<string, RequestStat[]>();
  for (const row of stats) {
    const key = row.dimension || "all";
    const existing = groups.get(key);
    if (existing) existing.push(row);
    else groups.set(key, [row]);
  }
  const ordered: Array<{ dimension: string; rows: RequestStat[] }> = [];
  for (const dimension of DIMENSION_ORDER) {
    const rows = groups.get(dimension);
    if (rows) {
      ordered.push({ dimension, rows });
      groups.delete(dimension);
    }
  }
  for (const [dimension, rows] of groups) {
    ordered.push({ dimension, rows });
  }
  return ordered;
}

export function StatsView() {
  const me = useMe();
  const meCanManage = Boolean(me.data?.can_manage);
  const { authEpoch } = useAuth();
  const [since, setSince] = useState("24h");
  const [unlockOpen, setUnlockOpen] = useState(false);

  const statsQuery = useQuery({
    queryKey: ["stats", authEpoch, since],
    queryFn: () => api.stats({ since }),
    enabled: meCanManage,
    staleTime: 10_000,
    retry: false,
    refetchOnWindowFocus: false,
  });
  const capabilityLost = useCapabilityRecovery([me.error, statsQuery.error]);
  const canManage = meCanManage && !capabilityLost;
  const forbidden = isForbiddenError(statsQuery.error) || isForbiddenError(me.error);
  const meFailure = me.error && !isCapabilityError(me.error) ? me.error : null;
  const showAccess = !me.isLoading && (!canManage || forbidden) && !(meFailure && !me.data);
  const showAdmin = !me.isLoading && canManage && !forbidden;
  const statsError = statsQuery.error ? asApiError(statsQuery.error) : null;
  const refreshing = statsQuery.isFetching || me.isFetching;
  const data = statsQuery.data;
  const groups = data ? groupStats(data.stats ?? []) : [];
  const errorCodes = data
    ? Object.entries(data.breakdown?.error_codes ?? {}).sort((a, b) => b[1] - a[1])
    : [];

  function toggleUnlock() {
    setUnlockOpen((open) => !open);
  }

  return (
    <div className="view stats-view">
      <header className="page-head">
        <div>
          <h1>Request stats</h1>
          <p className="page-lead">
            Request volume, errors, latency, and provider cost over time. Admin tokens only.
          </p>
        </div>
        {showAdmin ? (
          <div className="page-head-actions">
            <button
              type="button"
              className="btn btn--secondary btn--sm"
              onClick={() => void statsQuery.refetch()}
              disabled={refreshing}
              aria-busy={refreshing || undefined}
            >
              <RefreshCw className={refreshing ? "is-spinning" : undefined} aria-hidden="true" />
              {refreshing ? "Refreshing…" : "Refresh"}
            </button>
          </div>
        ) : null}
      </header>

      {me.isLoading ? <StatsSkeleton /> : null}

      {!me.isLoading && meFailure ? (
        <ErrorNotice
          error={meFailure}
          title="Admin access could not be checked"
          onRetry={() => void me.refetch()}
        />
      ) : null}

      {showAccess ? (
        <section className="panel tokens-access" aria-labelledby="stats-access-title">
          <div className="tokens-access__head">
            <span className="tokens-access__icon" aria-hidden="true">
              <ShieldCheck />
            </span>
            <div>
              <h2 className="tokens-access__title" id="stats-access-title">
                Admin access is required
              </h2>
              <p className="tokens-access__text">
                Request stats and error logs need an admin token.
              </p>
            </div>
          </div>
          <div className="tokens-access__actions">
            <button type="button" className="btn btn--primary" onClick={toggleUnlock}>
              Unlock admin
            </button>
          </div>
        </section>
      ) : null}

      {showAccess ? (
        <AdminUnlockDialog
          open={unlockOpen}
          onClose={() => setUnlockOpen(false)}
          onUnlocked={() => void statsQuery.refetch()}
        />
      ) : null}

      {showAdmin ? (
        <>
          <section className="panel stats-controls-panel" aria-label="Stats window">
            <div className="stats-controls">
              <div className="field">
                <label className="field-label" htmlFor="stats-since">
                  Time window
                </label>
                <div className="select-wrap">
                  <select
                    id="stats-since"
                    className="select select--sm"
                    value={since}
                    onChange={(event) => setSince(event.target.value)}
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
            </div>
          </section>

          {statsQuery.isPending ? <StatsSkeleton /> : null}

          {!statsQuery.isPending && statsError && !data ? (
            <ErrorNotice
              error={statsError}
              title="Request stats could not be loaded"
              onRetry={() => void statsQuery.refetch()}
            />
          ) : null}

          {data ? (
            <>
              {statsError ? (
                <div className="callout callout--warn tokens-callout" role="status">
                  <AlertTriangle aria-hidden="true" />
                  <div className="callout__body">
                    <span className="callout__title">Showing the last successful stats</span>
                    <span className="callout__detail">{statsError.message}</span>
                  </div>
                </div>
              ) : null}

              <dl className="metric-band panel stats-summary" aria-label="Request summary">
                <div>
                  <dt>Total requests</dt>
                  <dd className="mono">
                    {formatInteger(
                      groups
                        .find((group) => group.dimension === "all")
                        ?.rows.reduce((sum, row) => sum + (row.requests ?? 0), 0),
                    )}
                  </dd>
                </div>
                <div>
                  <dt>Errors</dt>
                  <dd className="mono">
                    {formatInteger(
                      groups
                        .find((group) => group.dimension === "all")
                        ?.rows.reduce((sum, row) => sum + (row.errors ?? 0), 0),
                    )}
                  </dd>
                </div>
                <div>
                  <dt>Rate-limited requests</dt>
                  <dd className="mono">
                    {formatInteger(data.breakdown?.rate_limited_requests ?? 0)}
                  </dd>
                </div>
                <div>
                  <dt>Provider errors</dt>
                  <dd className="mono">{formatInteger(data.breakdown?.provider_errors ?? 0)}</dd>
                </div>
              </dl>

              <section className="panel stats-breakdown" aria-labelledby="stats-breakdown-title">
                <div className="panel__header">
                  <div>
                    <h2 className="panel__title" id="stats-breakdown-title">
                      Error codes
                    </h2>
                    <p className="panel__sub">
                      {errorCodes.length === 0
                        ? "No error codes in this window"
                        : pluralize(errorCodes.length, "error code")}
                    </p>
                  </div>
                </div>
                {errorCodes.length > 0 ? (
                  <div className="panel__body">
                    <div className="breakdown-chips">
                      {errorCodes.map(([code, count]) => (
                        <span className="chip chip--danger" key={code}>
                          {code} · {formatInteger(count)}
                        </span>
                      ))}
                    </div>
                  </div>
                ) : null}
              </section>

              {groups.length === 0 ? (
                <section className="panel" aria-label="No request stats">
                  <div className="panel__body">
                    <div className="callout callout--info tokens-empty">
                      <div className="callout__body">
                        <span className="callout__title">No request activity in this window.</span>
                        <span className="callout__detail">
                          Try a longer time window or send some requests through the API.
                        </span>
                      </div>
                    </div>
                  </div>
                </section>
              ) : (
                groups.map((group) => <StatsTable key={group.dimension} group={group} />)
              )}
            </>
          ) : null}
        </>
      ) : null}
    </div>
  );
}

function StatsTable({ group }: { group: { dimension: string; rows: RequestStat[] } }) {
  const label = dimensionLabel(group.dimension);
  const isAll = group.dimension === "all";
  return (
    <section className="panel stats-table-panel" aria-labelledby={`stats-${group.dimension}`}>
      <div className="panel__header">
        <div>
          <h2 className="panel__title" id={`stats-${group.dimension}`}>
            {label}
          </h2>
          <p className="panel__sub">{pluralize(group.rows.length, "row")}</p>
        </div>
      </div>
      <div className="table-scroll">
        <table className="providers-table stats-table">
          <thead>
            <tr>
              {isAll ? null : <th scope="col">Name</th>}
              <th scope="col" className="num">
                Requests
              </th>
              <th scope="col" className="num">
                Errors
              </th>
              <th scope="col" className="num">
                Avg latency
              </th>
              <th scope="col" className="num">
                P95 latency
              </th>
              <th scope="col" className="num">
                Cost
              </th>
              <th scope="col" className="num">
                Bytes
              </th>
            </tr>
          </thead>
          <tbody>
            {group.rows.map((row, index) => (
              <tr key={`${row.name}-${index}`}>
                {isAll ? null : (
                  <td data-label="Name">
                    <span className="mono stats-table__name">{row.name || "—"}</span>
                  </td>
                )}
                <td data-label="Requests" className="num mono">
                  {formatInteger(row.requests)}
                </td>
                <td data-label="Errors" className="num mono">
                  {row.errors > 0
                    ? `${formatInteger(row.errors)} (${((row.errors / Math.max(row.requests, 1)) * 100).toFixed(1)}%)`
                    : "0"}
                </td>
                <td data-label="Avg latency" className="num mono">
                  {formatMs(row.avg_latency_ms)}
                </td>
                <td data-label="P95 latency" className="num mono">
                  {formatMs(row.p95_latency_ms)}
                </td>
                <td data-label="Cost" className="num mono">
                  {formatCost(row.total_cost_usd)}
                </td>
                <td data-label="Bytes" className="num mono">
                  {formatBytes(row.total_bytes)}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  );
}

function StatsSkeleton() {
  return (
    <div className="results-stack" aria-busy="true" aria-live="polite">
      <span className="sr-only">Loading request stats…</span>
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
