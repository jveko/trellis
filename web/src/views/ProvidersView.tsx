import { useEffect, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, CircleCheck, Plus, RefreshCw } from "lucide-react";
import { AdminUnlockDialog } from "../components/AdminUnlockDialog";
import { healthStatusLabel, healthStatusTone, StatusPill } from "../components/Badges";
import { EnvTokenSetup } from "../components/EnvTokenGuidance";
import { ErrorNotice } from "../components/ErrorNotice";
import { ProviderKeysDialog } from "../components/ProviderKeysDialog";
import { useCapabilityRecovery, useHealth, useKeysQuery, useMe } from "../queries";
import type { HealthStatus } from "../types";
import {
  cx,
  formatCompact,
  formatInteger,
  formatTimestamp,
  relativeTime,
  truncate,
} from "../utils";

export function ProvidersView() {
  const queryClient = useQueryClient();
  const health = useHealth();
  const me = useMe();
  const meCanManage = Boolean(me.data?.can_manage);
  const keysQuery = useKeysQuery(meCanManage);
  const capabilityLost = useCapabilityRecovery([me.error, keysQuery.error]);
  const canManage = meCanManage && !capabilityLost;
  const keyedProviders = new Set(
    (keysQuery.data?.providers ?? []).map((provider) => provider.name),
  );
  const [unlockOpen, setUnlockOpen] = useState(false);
  const [keysDialog, setKeysDialog] = useState<{ open: boolean; provider: string | null }>({
    open: false,
    provider: null,
  });
  const { data, summary, error, isFetching, refetch } = health;

  useEffect(() => {
    if (!me.isLoading && !canManage && keysDialog.open) {
      setKeysDialog({ open: false, provider: null });
    }
  }, [canManage, keysDialog.open, me.isLoading]);

  const totalRequests = summary.providers.reduce(
    (sum, provider) => sum + (provider.total_requests ?? 0),
    0,
  );
  const totalErrors = summary.providers.reduce(
    (sum, provider) => sum + (provider.error_count ?? 0),
    0,
  );
  const availableKeys = summary.providers.reduce(
    (sum, provider) => sum + (provider.configured ? provider.available_keys : 0),
    0,
  );
  const errorRate =
    totalRequests > 0 ? `${((totalErrors / totalRequests) * 100).toFixed(1)}%` : "—";
  const updatedLabel = health.updatedAt
    ? formatTimestamp(new Date(health.updatedAt).toISOString())
    : "";

  async function refresh() {
    await refetch();
  }

  function openKeys(provider: string) {
    if (!canManage || !keyedProviders.has(provider)) return;
    setKeysDialog({ open: true, provider });
  }

  function closeKeysDialog() {
    setKeysDialog({ open: false, provider: null });
  }

  function handleUnlocked() {
    void queryClient.invalidateQueries({ queryKey: ["me"] });
    void queryClient.invalidateQueries({ queryKey: ["keys"] });
    void queryClient.invalidateQueries({ queryKey: ["health"] });
  }

  return (
    <div className="view providers-view">
      <header className="page-head">
        <div>
          <h1>Provider health</h1>
          <p className="page-lead">
            Live key availability, circuit state, health scores, and recent errors for every
            provider. Add and manage provider keys here.
          </p>
        </div>
        <div className="page-head-actions">
          {updatedLabel ? <span className="updated-label">Updated {updatedLabel}</span> : null}
          <button
            type="button"
            className="btn btn--secondary btn--sm"
            onClick={() => void refresh()}
            disabled={isFetching}
            aria-busy={isFetching}
          >
            <RefreshCw className={isFetching ? "is-spinning" : undefined} aria-hidden="true" />
            {isFetching ? "Refreshing…" : "Refresh health"}
          </button>
          {canManage ? (
            <button
              type="button"
              className="btn btn--primary btn--sm"
              onClick={() => setKeysDialog({ open: true, provider: null })}
            >
              <Plus aria-hidden="true" />
              Add key
            </button>
          ) : null}
        </div>
      </header>

      {!me.isLoading && !canManage ? (
        <div className="callout callout--info providers-admin-callout">
          <div className="callout__body">
            <span className="callout__title">Admin access is needed to manage provider keys.</span>
            <span className="callout__detail">
              <EnvTokenSetup short />
            </span>
          </div>
          <button
            type="button"
            className="btn btn--secondary btn--sm"
            onClick={() => setUnlockOpen(true)}
          >
            Unlock admin
          </button>
        </div>
      ) : null}

      {health.isLoading ? <ProvidersSkeleton /> : null}

      {!health.isLoading && error && !data ? (
        <ErrorNotice
          error={error}
          title="Provider health could not be loaded"
          onRetry={() => void refresh()}
          retryLabel="Retry health check"
        />
      ) : null}

      {data ? (
        <>
          <section
            className={cx(
              "status-banner panel",
              summary.healthy ? "status-banner--ok" : "status-banner--warn",
            )}
            aria-labelledby="system-status-title"
          >
            <span className="status-banner__icon" aria-hidden="true">
              {summary.healthy ? <CircleCheck /> : <AlertTriangle />}
            </span>
            <div className="status-banner__copy">
              <h2 className="status-banner__title" id="system-status-title">
                {summary.healthy
                  ? summary.providers.length === 0
                    ? "No providers reported"
                    : "All configured providers are ready"
                  : `${summary.attentionCount} ${summary.attentionCount === 1 ? "provider needs" : "providers need"} attention`}
              </h2>
              <p className="status-banner__text">
                {summary.readyCount} of {summary.configuredCount} configured providers are ready
                {summary.attentionCount > 0 ? `; ${summary.attentionCount} require attention` : ""}.
                Unconfigured providers are listed below so you can see which keys are missing.
              </p>
            </div>
            <div className="status-banner__aside">
              <span
                className={
                  summary.healthy ? "status-pill status-pill--ok" : "status-pill status-pill--warn"
                }
              >
                {summary.healthy ? "Healthy" : "Attention"}
              </span>
            </div>
          </section>

          <dl className="metric-band panel" aria-label="Health summary">
            <div>
              <dt>Providers ready</dt>
              <dd className="mono">
                {summary.readyCount}
                <span className="metric-band__unit"> / {summary.configuredCount}</span>
              </dd>
            </div>
            <div>
              <dt>Ready keys</dt>
              <dd className="mono">{formatInteger(availableKeys)}</dd>
            </div>
            <div>
              <dt>Total requests</dt>
              <dd className="mono">{formatCompact(totalRequests)}</dd>
            </div>
            <div>
              <dt>Error rate</dt>
              <dd className="mono">{errorRate}</dd>
            </div>
          </dl>

          {error ? (
            <div className="callout callout--warn refresh-warning">
              <AlertTriangle aria-hidden="true" />
              <div className="callout__body">
                <span className="callout__title">Showing the last successful health snapshot</span>
                <span className="callout__detail">{error.message}</span>
              </div>
            </div>
          ) : null}

          <section className="panel providers-panel" aria-labelledby="providers-list-title">
            <div className="panel__header">
              <div>
                <h2 className="panel__title" id="providers-list-title">
                  All providers
                </h2>
                <p className="panel__sub">{summary.providers.length} providers in the registry</p>
              </div>
            </div>

            {summary.providers.length === 0 ? (
              <div className="panel__body">
                <div className="callout callout--info">
                  <div className="callout__body">
                    <span className="callout__title">No provider status was returned</span>
                    <span className="callout__detail">
                      Check that the Trellis server is configured and reachable, then refresh.
                    </span>
                  </div>
                </div>
              </div>
            ) : (
              <div className="table-scroll">
                <table className="providers-table">
                  <thead>
                    <tr>
                      <th scope="col">Provider</th>
                      <th scope="col">Status</th>
                      <th scope="col" className="num">
                        Keys
                      </th>
                      <th scope="col">Health</th>
                      <th scope="col">Circuit</th>
                      <th scope="col" className="num">
                        Requests
                      </th>
                      <th scope="col">Last error</th>
                    </tr>
                  </thead>
                  <tbody>
                    {summary.providers.map((provider) => (
                      <ProviderRow
                        provider={provider}
                        key={provider.name}
                        canManage={canManage}
                        keyed={keyedProviders.has(provider.name)}
                        onManageKeys={openKeys}
                        onAddKey={openKeys}
                      />
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </section>

          <p className="field-hint providers-footnote">
            Health scores and circuit states are persisted across restarts. Requests counts are
            provider-level totals collected by the server. Key changes made here apply immediately.
            Keys set through environment variables are managed in the environment.
          </p>
        </>
      ) : null}

      <ProviderKeysDialog
        open={canManage && keysDialog.open}
        provider={keysDialog.provider}
        onClose={closeKeysDialog}
      />
      <AdminUnlockDialog
        open={unlockOpen}
        onClose={() => setUnlockOpen(false)}
        onUnlocked={handleUnlocked}
      />
    </div>
  );
}

function ProviderRow({
  provider,
  canManage,
  keyed,
  onManageKeys,
  onAddKey,
}: {
  provider: HealthStatus;
  canManage: boolean;
  keyed: boolean;
  onManageKeys: (provider: string) => void;
  onAddKey: (provider: string) => void;
}) {
  const statusTone = healthStatusTone(provider.status, provider.circuit_state);
  const circuit = provider.circuit_state || (provider.configured ? "closed" : "—");
  const circuitTone =
    circuit === "open"
      ? "danger"
      : circuit === "closed"
        ? "ok"
        : circuit === "half-open" || circuit === "half_open"
          ? "warn"
          : "neutral";
  const score = Math.max(0, Math.min(1, provider.health_score ?? 0));
  const requests = provider.total_requests ?? 0;
  const errors = provider.error_count ?? 0;
  const muted = !provider.configured;
  const actionable = canManage && keyed;

  return (
    <tr className={muted ? "is-unconfigured" : undefined}>
      <td data-label="Provider">
        <div className="provider-cell">
          <strong className="provider-cell__name">{provider.name}</strong>
          <div className="provider-cell__caps">
            {provider.search ? <span className="chip">Search</span> : null}
            {provider.extract ? <span className="chip">Extract</span> : null}
            {!provider.search && !provider.extract ? (
              <span className="chip chip--outline">Status</span>
            ) : null}
          </div>
        </div>
      </td>
      <td data-label="Status">
        <StatusPill tone={statusTone}>{healthStatusLabel(provider.status)}</StatusPill>
      </td>
      <td
        data-label="Keys"
        className={cx("num", !actionable && "mono", muted && !actionable && "provider-optional")}
      >
        {actionable ? (
          provider.configured ? (
            <button
              type="button"
              className="link-btn"
              aria-label={`Manage keys for ${provider.name}`}
              onClick={() => onManageKeys(provider.name)}
            >
              {provider.available_keys} ready
            </button>
          ) : (
            <button
              type="button"
              className="btn btn--secondary btn--sm"
              aria-label={`Add key for ${provider.name}`}
              onClick={() => onAddKey(provider.name)}
            >
              Add key
            </button>
          )
        ) : provider.configured ? (
          provider.available_keys
        ) : (
          "—"
        )}
      </td>
      <td data-label="Health" className={muted ? "provider-optional" : undefined}>
        <div className="health-cell">
          <span className="health-meter" aria-hidden="true">
            <span
              className={cx(
                "health-meter__fill",
                score < 0.5 && score > 0 && "health-meter__fill--warn",
                score === 0 && "health-meter__fill--off",
              )}
              style={{ width: `${Math.round(score * 100)}%` }}
            />
          </span>
          <span className="mono health-cell__value">
            {provider.configured || score > 0 ? score.toFixed(2) : "—"}
          </span>
        </div>
      </td>
      <td data-label="Circuit" className={muted ? "provider-optional" : undefined}>
        {circuit === "—" ? (
          <span className="muted">—</span>
        ) : (
          <StatusPill tone={circuitTone}>{circuit}</StatusPill>
        )}
      </td>
      <td data-label="Requests" className={cx("num", muted && "provider-optional")}>
        <div className="requests-cell">
          <span className="mono">{requests > 0 ? formatInteger(requests) : "—"}</span>
          {errors > 0 ? (
            <span className="requests-cell__errors">{formatInteger(errors)} errors</span>
          ) : null}
          {(provider.rate_limit_count ?? 0) > 0 ? (
            <span className="requests-cell__limits">
              {formatInteger(provider.rate_limit_count)} rate limits
            </span>
          ) : null}
        </div>
      </td>
      <td data-label="Last error" className={muted ? "provider-optional" : undefined}>
        {provider.last_error ? (
          <div className="last-error" title={provider.last_error}>
            <span className="last-error__message">{truncate(provider.last_error, 90)}</span>
            <span className="last-error__meta">
              {provider.last_error_code ? (
                <span className="provider-error-row__code">{provider.last_error_code}</span>
              ) : null}
              {provider.last_error_at ? <span>{relativeTime(provider.last_error_at)}</span> : null}
              {provider.last_status_code ? <span>HTTP {provider.last_status_code}</span> : null}
            </span>
          </div>
        ) : (
          <span className="muted">—</span>
        )}
      </td>
    </tr>
  );
}

function ProvidersSkeleton() {
  return (
    <div className="results-stack" aria-busy="true" aria-live="polite">
      <span className="sr-only">Loading provider health…</span>
      <div className="panel skeleton-card">
        <div className="skeleton" style={{ width: 56, height: 56, borderRadius: 16 }} />
        <div className="skeleton" style={{ width: "44%", height: 22 }} />
        <div className="skeleton" style={{ width: "68%", height: 15 }} />
      </div>
      <div className="panel skeleton-card">
        <div className="skeleton" style={{ width: "100%", height: 64, borderRadius: 12 }} />
        {[0, 1, 2, 3, 4].map((item) => (
          <div className="skeleton" style={{ width: "100%", height: 42 }} key={item} />
        ))}
      </div>
    </div>
  );
}
