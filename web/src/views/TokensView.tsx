import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, Plus, RefreshCw, ShieldCheck } from "lucide-react";
import { api, asApiError } from "../api";
import { AdminUnlockDialog } from "../components/AdminUnlockDialog";
import { StatusPill } from "../components/Badges";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { CreateTokenDialog } from "../components/CreateTokenDialog";
import { EnvTokenSetup } from "../components/EnvTokenGuidance";
import { ErrorNotice } from "../components/ErrorNotice";
import { RotateTokenDialog } from "../components/RotateTokenDialog";
import {
  isCapabilityError,
  isForbiddenError,
  useCapabilityRecovery,
  useMe,
  useTokensQuery,
} from "../queries";
import type { TokenView } from "../types";
import { formatInteger, formatTimestamp, pluralize, relativeTime } from "../utils";

type PendingAction = "toggle" | "remove";

export function TokensView() {
  const queryClient = useQueryClient();
  const me = useMe();
  const meCanManage = Boolean(me.data?.can_manage);
  const tokensQuery = useTokensQuery(meCanManage);
  const capabilityLost = useCapabilityRecovery([me.error, tokensQuery.error]);
  const canManage = meCanManage && !capabilityLost;
  const [createOpen, setCreateOpen] = useState(false);
  const [unlockOpen, setUnlockOpen] = useState(false);
  const [rowPending, setRowPending] = useState<{ id: number; action: PendingAction } | null>(null);
  const [actionError, setActionError] = useState("");
  const [notice, setNotice] = useState("");
  const [removeTarget, setRemoveTarget] = useState<TokenView | null>(null);
  const [removeError, setRemoveError] = useState("");
  const [removePending, setRemovePending] = useState(false);
  const [rotateTarget, setRotateTarget] = useState<TokenView | null>(null);
  const mutationRef = useRef(0);
  const busyRef = useRef(false);

  useEffect(() => {
    return () => {
      mutationRef.current += 1;
    };
  }, []);

  const tokens = tokensQuery.data?.tokens ?? [];
  const defaults = tokensQuery.data?.defaults ?? { rpm_limit: 0, daily_limit: 0 };
  const tokensError = tokensQuery.error ? asApiError(tokensQuery.error) : null;
  const meFailure = me.error && !isCapabilityError(me.error) ? me.error : null;
  const forbidden = isForbiddenError(tokensQuery.error) || isForbiddenError(me.error);
  const showAccess = !me.isLoading && (!canManage || forbidden) && !(meFailure && !me.data);
  const showAdmin = !me.isLoading && canManage && !forbidden;
  const activeAdminCount = tokens.filter((token) => token.active && token.role === "admin").length;
  const refreshing = tokensQuery.isFetching || me.isFetching;

  useEffect(() => {
    if (!showAdmin) {
      setCreateOpen(false);
      setRemoveTarget(null);
      setRemoveError("");
      setRemovePending(false);
      setRotateTarget(null);
      setRowPending(null);
    }
  }, [showAdmin]);

  async function refresh() {
    await Promise.all([tokensQuery.refetch(), me.refetch()]);
  }

  function handleUnlocked() {
    void queryClient.invalidateQueries({ queryKey: ["me"] });
    void queryClient.invalidateQueries({ queryKey: ["tokens"] });
  }

  function handleCreated() {
    void queryClient.invalidateQueries({ queryKey: ["tokens"] });
  }

  async function toggleToken(token: TokenView) {
    if (busyRef.current || removeTarget) return;
    busyRef.current = true;
    const requestId = mutationRef.current + 1;
    mutationRef.current = requestId;
    setRowPending({ id: token.id, action: "toggle" });
    setActionError("");
    setNotice("");
    try {
      await api.tokens.setActive(token.id, !token.active);
      if (mutationRef.current !== requestId) return;
      await queryClient.invalidateQueries({ queryKey: ["tokens"] });
    } catch (caught) {
      if (mutationRef.current !== requestId) return;
      const apiError = asApiError(caught);
      if (apiError.status === 404) {
        setActionError("");
        setNotice("That token no longer exists. The list was refreshed.");
        void tokensQuery.refetch();
      } else if (apiError.status === 401 || apiError.status === 403) {
        void queryClient.invalidateQueries({ queryKey: ["me"] });
        setActionError(apiError.message || "Admin access is required to manage API tokens.");
      } else {
        setActionError(apiError.message || "Could not update the token. Try again.");
        void tokensQuery.refetch();
      }
    } finally {
      if (mutationRef.current === requestId) {
        busyRef.current = false;
        setRowPending(null);
      }
    }
  }

  function openRemove(token: TokenView) {
    if (busyRef.current) return;
    setActionError("");
    setNotice("");
    setRemoveError("");
    setRemoveTarget(token);
  }

  function openRotate(token: TokenView) {
    if (busyRef.current) return;
    setActionError("");
    setNotice("");
    setRotateTarget(token);
  }

  function closeRotateDialog() {
    setRotateTarget(null);
  }

  function handleRotated() {
    setNotice("This browser is now using the replacement token. The previous token was revoked.");
  }

  function closeRemoveDialog() {
    if (removePending) return;
    setRemoveTarget(null);
    setRemoveError("");
  }

  async function confirmRemove() {
    const target = removeTarget;
    if (!target || removePending || busyRef.current) return;
    busyRef.current = true;
    const requestId = mutationRef.current + 1;
    mutationRef.current = requestId;
    setRemovePending(true);
    setRowPending({ id: target.id, action: "remove" });
    setRemoveError("");
    try {
      await api.tokens.remove(target.id);
      if (mutationRef.current !== requestId) return;
      setRemoveTarget(null);
      setRemoveError("");
      setActionError("");
      setNotice("");
      await queryClient.invalidateQueries({ queryKey: ["tokens"] });
    } catch (caught) {
      if (mutationRef.current !== requestId) return;
      const apiError = asApiError(caught);
      if (apiError.status === 404) {
        setRemoveTarget(null);
        setRemoveError("");
        setActionError("");
        setNotice("That token no longer exists. The list was refreshed.");
        void tokensQuery.refetch();
      } else if (apiError.status === 401 || apiError.status === 403) {
        setRemoveTarget(null);
        setRemoveError("");
        void queryClient.invalidateQueries({ queryKey: ["me"] });
        setActionError(apiError.message || "Admin access is required to manage API tokens.");
      } else {
        setRemoveError(apiError.message || "Could not revoke the token. Try again.");
        void tokensQuery.refetch();
      }
    } finally {
      if (mutationRef.current === requestId) {
        busyRef.current = false;
        setRemovePending(false);
        setRowPending(null);
      }
    }
  }

  return (
    <div className="view tokens-view">
      <header className="page-head">
        <div>
          <h1>API tokens</h1>
          <p className="page-lead">
            Tokens authenticate API and MCP requests. A token is shown once at creation — copy it
            then.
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
            <button
              type="button"
              className="btn btn--primary btn--sm"
              onClick={() => setCreateOpen(true)}
            >
              <Plus aria-hidden="true" />
              Create token
            </button>
          </div>
        ) : null}
      </header>

      {me.isLoading ? <TokensSkeleton /> : null}

      {!me.isLoading && meFailure ? (
        <ErrorNotice
          error={meFailure}
          title="Admin access could not be checked"
          onRetry={() => void me.refetch()}
        />
      ) : null}

      {showAccess ? (
        <>
          <section className="panel tokens-access" aria-labelledby="tokens-access-title">
            <div className="tokens-access__head">
              <span className="tokens-access__icon" aria-hidden="true">
                <ShieldCheck />
              </span>
              <div>
                <h2 className="tokens-access__title" id="tokens-access-title">
                  Admin access is required
                </h2>
                <p className="tokens-access__text">Managing API tokens needs an admin token.</p>
              </div>
            </div>
            <div className="modal__section">
              <span className="modal__label">Configure an admin token</span>
              <p className="modal__help">
                <EnvTokenSetup short />
              </p>
            </div>
            <div className="tokens-access__actions">
              <button
                type="button"
                className="btn btn--primary"
                onClick={() => setUnlockOpen(true)}
              >
                Unlock admin
              </button>
            </div>
          </section>
          <AdminUnlockDialog
            open={unlockOpen}
            onClose={() => setUnlockOpen(false)}
            onUnlocked={handleUnlocked}
          />
        </>
      ) : null}

      {showAdmin ? (
        <>
          {tokensQuery.isPending ? <TokensSkeleton /> : null}

          {!tokensQuery.isPending && tokensError && !tokensQuery.data ? (
            <ErrorNotice
              error={tokensError}
              title="API tokens could not be loaded"
              onRetry={() => void refresh()}
            />
          ) : null}

          {tokensQuery.data ? (
            <>
              {tokensError ? (
                <div className="callout callout--warn tokens-callout" role="status">
                  <AlertTriangle aria-hidden="true" />
                  <div className="callout__body">
                    <span className="callout__title">Showing the last successful token list</span>
                    <span className="callout__detail">{tokensError.message}</span>
                  </div>
                </div>
              ) : null}

              {actionError ? (
                <div className="callout callout--error tokens-callout" role="alert">
                  <AlertTriangle aria-hidden="true" />
                  <div className="callout__body">
                    <span className="callout__title">Token action failed</span>
                    <span className="callout__detail">{actionError}</span>
                  </div>
                </div>
              ) : null}

              {notice ? (
                <div className="callout callout--info tokens-callout" role="status">
                  <div className="callout__body">
                    <span className="callout__detail">{notice}</span>
                  </div>
                </div>
              ) : null}

              <section className="panel tokens-panel" aria-labelledby="tokens-list-title">
                <div className="panel__header">
                  <div>
                    <h2 className="panel__title" id="tokens-list-title">
                      Tokens
                    </h2>
                    <p className="panel__sub">{pluralize(tokens.length, "token")}</p>
                  </div>
                </div>

                {tokens.length === 0 ? (
                  <div className="panel__body">
                    <div className="callout callout--info tokens-empty">
                      <div className="callout__body">
                        <span className="callout__title">No API tokens yet.</span>
                        <span className="callout__detail">
                          Use the Create token action above to issue one.
                        </span>
                      </div>
                    </div>
                  </div>
                ) : (
                  <div className="table-scroll">
                    <table className="providers-table tokens-table">
                      <thead>
                        <tr>
                          <th scope="col">Name</th>
                          <th scope="col">Role</th>
                          <th scope="col">Status</th>
                          <th scope="col">Rate limit</th>
                          <th scope="col">Daily limit</th>
                          <th scope="col">Created</th>
                          <th scope="col">Last used</th>
                          <th scope="col">Actions</th>
                        </tr>
                      </thead>
                      <tbody>
                        {tokens.map((token) => (
                          <TokenRow
                            key={token.id}
                            token={token}
                            activeAdminCount={activeAdminCount}
                            pendingAction={rowPending?.id === token.id ? rowPending.action : null}
                            onToggle={(next) => void toggleToken(next)}
                            onRemove={openRemove}
                            onRotate={openRotate}
                          />
                        ))}
                      </tbody>
                    </table>
                  </div>
                )}
              </section>
            </>
          ) : null}

          <CreateTokenDialog
            open={createOpen}
            defaults={defaults}
            onClose={() => setCreateOpen(false)}
            onCreated={handleCreated}
          />

          <RotateTokenDialog
            token={rotateTarget}
            onClose={closeRotateDialog}
            onRotated={handleRotated}
          />

          <ConfirmDialog
            open={Boolean(removeTarget)}
            title={removeTarget ? `Revoke token “${removeTarget.name}”?` : "Revoke token"}
            confirmLabel="Revoke token"
            pending={removePending}
            error={removeError || undefined}
            onConfirm={() => void confirmRemove()}
            onClose={closeRemoveDialog}
          >
            Any client using this token will be rejected immediately. This cannot be undone.
          </ConfirmDialog>
        </>
      ) : null}
    </div>
  );
}

function TokenRow({
  token,
  activeAdminCount,
  pendingAction,
  onToggle,
  onRemove,
  onRotate,
}: {
  token: TokenView;
  activeAdminCount: number;
  pendingAction: PendingAction | null;
  onToggle: (token: TokenView) => void;
  onRemove: (token: TokenView) => void;
  onRotate: (token: TokenView) => void;
}) {
  const envManaged = token.source === "env";
  const isLastActiveAdmin = token.active && token.role === "admin" && activeAdminCount <= 1;
  const selfLocked = token.is_current;
  const pending = pendingAction !== null;
  const actionDisabled = envManaged || selfLocked || isLastActiveAdmin || pending;
  const disabledTitle = envManaged
    ? "Managed by TRELLIS_ADMIN_TOKEN. Change or remove the environment variable instead."
    : isLastActiveAdmin
      ? "At least one active admin token is required."
      : selfLocked
        ? "You're using this token. Switch tokens to change it."
        : undefined;
  const dailyLimit =
    token.effective_daily_limit === 0
      ? "Unlimited"
      : `${formatInteger(token.effective_daily_limit)} / day`;

  return (
    <tr>
      <td data-label="Name">
        <div className="token-name">
          <strong className="token-name__text">{token.name}</strong>
          {envManaged ? (
            <span className="chip chip--outline" title="Managed by TRELLIS_ADMIN_TOKEN">
              Env
            </span>
          ) : null}
          {token.is_current ? <span className="chip chip--accent">This token</span> : null}
        </div>
      </td>
      <td data-label="Role">
        {token.role === "admin" ? (
          <span className="chip chip--accent">Admin</span>
        ) : (
          <span className="chip">Standard</span>
        )}
      </td>
      <td data-label="Status">
        <StatusPill tone={token.active ? "ok" : "neutral"}>
          {token.active ? "Active" : "Disabled"}
        </StatusPill>
      </td>
      <td data-label="Rate limit">
        <span className="token-limit">
          <span className="mono">{formatInteger(token.effective_rpm_limit)} / min</span>
          {token.rpm_limit === 0 ? <span className="muted token-limit__note">default</span> : null}
        </span>
      </td>
      <td data-label="Daily limit">
        <span className="token-limit">
          <span className="mono">{dailyLimit}</span>
          {token.daily_limit === 0 ? (
            <span className="muted token-limit__note">default</span>
          ) : null}
        </span>
      </td>
      <td data-label="Created">
        <time dateTime={token.created_at}>{formatTimestamp(token.created_at)}</time>
      </td>
      <td data-label="Last used">
        {token.last_used_at ? (
          <span>{relativeTime(token.last_used_at)}</span>
        ) : (
          <span className="muted">—</span>
        )}
      </td>
      <td data-label="Actions">
        <div className="token-actions">
          {token.is_current && !envManaged ? (
            <button
              type="button"
              className="btn btn--secondary btn--sm"
              onClick={() => onRotate(token)}
              disabled={pending}
              title="Create a replacement token with the same name, role, and limits."
              aria-label={`Rotate token ${token.name}`}
            >
              Rotate
            </button>
          ) : null}
          <button
            type="button"
            className="btn btn--secondary btn--sm"
            onClick={() => onToggle(token)}
            disabled={actionDisabled}
            title={disabledTitle}
            aria-label={`${token.active ? "Disable" : "Enable"} token ${token.name}`}
            aria-busy={pendingAction === "toggle" || undefined}
          >
            {pendingAction === "toggle" ? (
              <span className="btn__spinner" aria-hidden="true" />
            ) : null}
            {token.active ? "Disable" : "Enable"}
          </button>
          <button
            type="button"
            className="btn btn--ghost btn--sm token-remove"
            onClick={() => onRemove(token)}
            disabled={actionDisabled}
            title={disabledTitle}
            aria-label={`Remove token ${token.name}`}
            aria-busy={pendingAction === "remove" || undefined}
          >
            {pendingAction === "remove" ? (
              <span className="btn__spinner" aria-hidden="true" />
            ) : null}
            Remove
          </button>
        </div>
      </td>
    </tr>
  );
}

function TokensSkeleton() {
  return (
    <div className="results-stack" aria-busy="true" aria-live="polite">
      <span className="sr-only">Loading API tokens…</span>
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
