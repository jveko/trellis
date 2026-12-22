import { useEffect, useId, useRef, useState, type SyntheticEvent } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, ChevronDown, X } from "lucide-react";
import { api, asApiError } from "../api";
import { useCapabilityRecovery, useKeysQuery, useMe } from "../queries";
import type { KeyView } from "../types";
import { formatTimestamp, relativeTime } from "../utils";
import { ProviderChip, StatusPill } from "./Badges";
import { ConfirmDialog } from "./ConfirmDialog";
import { ErrorNotice } from "./ErrorNotice";
import { SecretInput } from "./SecretInput";

type ProviderKeysDialogProps = {
  open: boolean;
  provider: string | null;
  onClose: () => void;
};

type PendingAction = "toggle" | "remove";

function capitalize(value: string): string {
  return value ? `${value.charAt(0).toUpperCase()}${value.slice(1)}` : value;
}

export function ProviderKeysDialog({ open, provider, onClose }: ProviderKeysDialogProps) {
  const queryClient = useQueryClient();
  const keysQuery = useKeysQuery(open);
  const me = useMe();
  const capabilityLost = useCapabilityRecovery([keysQuery.error, me.error]);
  const providers = keysQuery.data?.providers ?? [];
  const keys = keysQuery.data?.keys ?? [];
  const dialogRef = useRef<HTMLDialogElement>(null);
  const providerSelectRef = useRef<HTMLSelectElement>(null);
  const secretInputRef = useRef<HTMLInputElement>(null);
  const labelInputRef = useRef<HTMLInputElement>(null);
  const previousFocusRef = useRef<HTMLElement | null>(null);
  const emittedCloseRef = useRef(false);
  const requestRef = useRef(0);
  const busyRef = useRef(false);
  const focusPendingRef = useRef(false);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;
  const baseId = useId();
  const titleId = `${baseId}-title`;
  const providerId = `${baseId}-provider`;
  const labelId = `${baseId}-label`;
  const labelErrorId = `${baseId}-label-error`;

  const [selectedProvider, setSelectedProvider] = useState(provider ?? "");
  const [secret, setSecret] = useState("");
  const [label, setLabel] = useState("");
  const [keyError, setKeyError] = useState("");
  const [labelError, setLabelError] = useState("");
  const [formError, setFormError] = useState("");
  const [status, setStatus] = useState("");
  const [notice, setNotice] = useState("");
  const [actionError, setActionError] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [pendingKeyId, setPendingKeyId] = useState<number | null>(null);
  const [pendingAction, setPendingAction] = useState<PendingAction | null>(null);
  const [confirmKey, setConfirmKey] = useState<KeyView | null>(null);
  const [confirmPending, setConfirmPending] = useState(false);
  const [confirmError, setConfirmError] = useState("");

  const keysForProvider = keys.filter((item) => item.provider === selectedProvider);
  const providerMeta = providers.find((item) => item.name === selectedProvider);
  const envVars = providerMeta?.env_vars ?? [];
  const keysError = keysQuery.error ? asApiError(keysQuery.error) : null;
  const headerProvider = provider ?? selectedProvider;
  const providerLabel = capitalize(selectedProvider || "provider");
  const title = headerProvider ? `${capitalize(headerProvider)} keys` : "Provider keys";
  const rowPending = pendingAction !== null;
  const envHintText =
    envVars.length >= 2
      ? `Set by an environment variable (${envVars[0]} or ${envVars[1]}). Remove it from the environment to delete it; you can disable it here.`
      : envVars.length === 1
        ? `Set by an environment variable (${envVars[0]}). Remove it from the environment to delete it; you can disable it here.`
        : "Set by an environment variable.";

  function resetTransientState() {
    requestRef.current += 1;
    busyRef.current = false;
    focusPendingRef.current = false;
    setSelectedProvider("");
    setSecret("");
    setLabel("");
    setKeyError("");
    setLabelError("");
    setFormError("");
    setStatus("");
    setNotice("");
    setActionError("");
    setSubmitting(false);
    setPendingKeyId(null);
    setPendingAction(null);
    setConfirmKey(null);
    setConfirmPending(false);
    setConfirmError("");
  }

  function restoreFocus() {
    const target = previousFocusRef.current;
    previousFocusRef.current = null;
    if (target && target.isConnected) target.focus();
  }

  function closeDialogElement(dialog: HTMLDialogElement) {
    if (typeof dialog.close === "function") {
      dialog.close();
    } else {
      dialog.removeAttribute("open");
      restoreFocus();
    }
  }

  function requestClose() {
    if (emittedCloseRef.current) return;
    resetTransientState();
    emittedCloseRef.current = true;
    const dialog = dialogRef.current;
    if (dialog?.open) closeDialogElement(dialog);
    else restoreFocus();
    onCloseRef.current();
  }

  async function refreshKeysAndHealth() {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: ["keys"] }),
      queryClient.invalidateQueries({ queryKey: ["health"] }),
    ]);
  }

  async function retryKeys() {
    await Promise.all([keysQuery.refetch(), me.refetch()]);
  }

  async function handleAdd(event: SyntheticEvent<HTMLFormElement>) {
    event.preventDefault();
    if (submitting || busyRef.current) return;
    if (!selectedProvider || !providers.some((item) => item.name === selectedProvider)) {
      setFormError("Choose a provider.");
      providerSelectRef.current?.focus();
      return;
    }
    const trimmedSecret = secret.trim();
    if (!trimmedSecret) {
      setKeyError("Enter an API key.");
      setFormError("");
      secretInputRef.current?.focus();
      return;
    }
    const requestId = requestRef.current + 1;
    requestRef.current = requestId;
    busyRef.current = true;
    setSubmitting(true);
    setKeyError("");
    setLabelError("");
    setFormError("");
    setStatus("");
    setNotice("");
    setActionError("");
    try {
      await api.keys.add({
        provider: selectedProvider,
        key: trimmedSecret,
        label: label.trim() || undefined,
      });
      await refreshKeysAndHealth();
      if (requestRef.current !== requestId) return;
      setSecret("");
      setLabel("");
      setKeyError("");
      setLabelError("");
      setFormError("");
      setStatus("Key added.");
      busyRef.current = false;
      setSubmitting(false);
      secretInputRef.current?.focus();
    } catch (caught) {
      if (requestRef.current !== requestId) return;
      const apiError = asApiError(caught);
      if (apiError.code === "duplicate_key") {
        setKeyError(`This key is already saved for ${providerLabel}.`);
        secretInputRef.current?.focus();
      } else if (apiError.code === "invalid_key") {
        setKeyError(apiError.message || `Enter a valid ${providerLabel} API key.`);
        secretInputRef.current?.focus();
      } else if (apiError.code === "invalid_label") {
        setLabelError(apiError.message || "Enter a valid label.");
        labelInputRef.current?.focus();
      } else if (apiError.status === 401 || apiError.status === 403) {
        void queryClient.invalidateQueries({ queryKey: ["me"] });
        setFormError(apiError.message || "Admin access is required to manage provider keys.");
      } else {
        setFormError(apiError.message || "Could not add the key. Try again.");
      }
      busyRef.current = false;
      setSubmitting(false);
    }
  }

  async function toggleKey(item: KeyView) {
    if (busyRef.current || confirmKey || pendingAction !== null) return;
    const requestId = requestRef.current + 1;
    requestRef.current = requestId;
    busyRef.current = true;
    setPendingKeyId(item.id);
    setPendingAction("toggle");
    setActionError("");
    setNotice("");
    setStatus("");
    try {
      await api.keys.setActive(item.id, !item.active);
      await refreshKeysAndHealth();
      if (requestRef.current !== requestId) return;
      setStatus(item.active ? "Key disabled." : "Key enabled.");
    } catch (caught) {
      if (requestRef.current !== requestId) return;
      const apiError = asApiError(caught);
      if (apiError.status === 404) {
        setNotice("That key no longer exists. The list was refreshed.");
        void keysQuery.refetch();
      } else if (apiError.status === 401 || apiError.status === 403) {
        void queryClient.invalidateQueries({ queryKey: ["me"] });
        setActionError(apiError.message || "Admin access is required to manage provider keys.");
      } else {
        setActionError(apiError.message || "Could not update the key. Try again.");
        void keysQuery.refetch();
      }
    } finally {
      if (requestRef.current === requestId) {
        busyRef.current = false;
        setPendingKeyId(null);
        setPendingAction(null);
      }
    }
  }

  function openConfirm(item: KeyView) {
    if (busyRef.current) return;
    setActionError("");
    setNotice("");
    setStatus("");
    setConfirmError("");
    setConfirmKey(item);
  }

  function closeConfirm() {
    if (confirmPending) return;
    setConfirmKey(null);
    setConfirmError("");
  }

  async function confirmRemove() {
    const target = confirmKey;
    if (!target || confirmPending || busyRef.current) return;
    const requestId = requestRef.current + 1;
    requestRef.current = requestId;
    busyRef.current = true;
    setConfirmPending(true);
    setPendingKeyId(target.id);
    setPendingAction("remove");
    setConfirmError("");
    try {
      await api.keys.remove(target.id);
      await refreshKeysAndHealth();
      if (requestRef.current !== requestId) return;
      setConfirmKey(null);
      setConfirmError("");
      setActionError("");
      setNotice("");
      setStatus("Key removed.");
    } catch (caught) {
      if (requestRef.current !== requestId) return;
      const apiError = asApiError(caught);
      if (apiError.status === 404) {
        setConfirmKey(null);
        setConfirmError("");
        setNotice("That key no longer exists. The list was refreshed.");
        void keysQuery.refetch();
      } else if (apiError.status === 401 || apiError.status === 403) {
        setConfirmKey(null);
        setConfirmError("");
        void queryClient.invalidateQueries({ queryKey: ["me"] });
        setActionError(apiError.message || "Admin access is required to manage provider keys.");
      } else {
        setConfirmError(apiError.message || "Could not remove the key. Try again.");
        void keysQuery.refetch();
      }
    } finally {
      if (requestRef.current === requestId) {
        busyRef.current = false;
        setConfirmPending(false);
        setPendingKeyId(null);
        setPendingAction(null);
      }
    }
  }

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    if (open) {
      if (!dialog.open) {
        const active = document.activeElement;
        previousFocusRef.current = active instanceof HTMLElement ? active : null;
        emittedCloseRef.current = false;
        resetTransientState();
        setSelectedProvider(provider ?? "");
        if (typeof dialog.showModal === "function") dialog.showModal();
        else dialog.setAttribute("open", "");
        if (provider !== null) {
          secretInputRef.current?.focus();
        } else if (providerSelectRef.current && !providerSelectRef.current.disabled) {
          providerSelectRef.current.focus();
        } else {
          focusPendingRef.current = true;
        }
      }
      return;
    }
    if (dialog.open) {
      resetTransientState();
      emittedCloseRef.current = true;
      closeDialogElement(dialog);
    }
  }, [open, provider]);

  useEffect(() => {
    if (!open || provider !== null || selectedProvider !== "") return;
    if (providers.length === 0) return;
    setSelectedProvider(providers[0].name);
  }, [open, provider, selectedProvider, providers]);

  useEffect(() => {
    if (!open || keysQuery.isPending || providers.length === 0) return;
    if (selectedProvider && !providers.some((item) => item.name === selectedProvider)) {
      setSelectedProvider("");
    }
  }, [open, keysQuery.isPending, providers, selectedProvider]);

  useEffect(() => {
    if (!open || provider !== null || providers.length === 0) return;
    if (!focusPendingRef.current) return;
    focusPendingRef.current = false;
    providerSelectRef.current?.focus();
  }, [open, provider, providers]);

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    const handleClose = () => {
      restoreFocus();
      resetTransientState();
      if (emittedCloseRef.current) return;
      emittedCloseRef.current = true;
      onCloseRef.current();
    };
    dialog.addEventListener("close", handleClose);
    return () => dialog.removeEventListener("close", handleClose);
  }, []);

  useEffect(() => {
    return () => {
      requestRef.current += 1;
      busyRef.current = false;
      focusPendingRef.current = false;
      restoreFocus();
    };
  }, []);

  return (
    <>
      <dialog
        ref={dialogRef}
        className="modal key-dialog"
        aria-labelledby={titleId}
        onClick={(event) => {
          if (event.target === event.currentTarget) requestClose();
        }}
        onCancel={(event) => {
          event.preventDefault();
          requestClose();
        }}
      >
        <div className="modal__head">
          <div>
            <div className="key-dialog__title-row">
              <h2 className="modal__title" id={titleId}>
                {title}
              </h2>
              {headerProvider ? <ProviderChip name={headerProvider} /> : null}
            </div>
            <p className="modal__lead">
              Keys rotate automatically. Disabled keys stay saved but are skipped.
            </p>
          </div>
          <button
            type="button"
            className="icon-btn"
            onClick={requestClose}
            aria-label="Close provider keys dialog"
          >
            <X aria-hidden="true" />
          </button>
        </div>

        <div className="modal__body">
          {provider === null ? (
            <div className="field">
              <label className="field-label" htmlFor={providerId}>
                Provider
              </label>
              <div className="select-wrap">
                <select
                  ref={providerSelectRef}
                  id={providerId}
                  className="select"
                  value={selectedProvider}
                  onChange={(event) => {
                    setSelectedProvider(event.target.value);
                    setKeyError("");
                    setLabelError("");
                    setFormError("");
                    setStatus("");
                    setNotice("");
                    setActionError("");
                  }}
                  disabled={submitting || providers.length === 0}
                >
                  {providers.length === 0 ? (
                    <option value="">
                      {keysQuery.isPending ? "Loading providers…" : "No providers available"}
                    </option>
                  ) : null}
                  {providers.map((item) => (
                    <option key={item.name} value={item.name}>
                      {capitalize(item.name)}
                    </option>
                  ))}
                </select>
                <ChevronDown className="select-wrap__icon" aria-hidden="true" />
              </div>
            </div>
          ) : null}

          <section className="key-dialog__section" aria-label={`${providerLabel} keys`}>
            {capabilityLost ? (
              <div className="callout callout--info" role="status">
                <div className="callout__body">
                  <span className="callout__title">Admin access is required</span>
                  <span className="callout__detail">
                    Unlock an admin token on the Providers page to manage provider keys.
                  </span>
                </div>
              </div>
            ) : keysQuery.isPending ? (
              <div className="key-list" aria-busy="true" aria-live="polite">
                <span className="sr-only">Loading provider keys…</span>
                {[0, 1].map((item) => (
                  <div className="skeleton key-skeleton" key={item} />
                ))}
              </div>
            ) : keysError && !keysQuery.data ? (
              <ErrorNotice
                error={keysError}
                title="Provider keys could not be loaded"
                onRetry={() => void retryKeys()}
                retryLabel="Retry keys"
              />
            ) : (
              <>
                {keysError ? (
                  <div className="callout callout--warn" role="status">
                    <AlertTriangle aria-hidden="true" />
                    <div className="callout__body">
                      <span className="callout__title">Showing the last successful key list</span>
                      <span className="callout__detail">{keysError.message}</span>
                    </div>
                  </div>
                ) : null}

                {actionError ? (
                  <div className="callout callout--error" role="alert">
                    <AlertTriangle aria-hidden="true" />
                    <div className="callout__body">
                      <span className="callout__detail">{actionError}</span>
                    </div>
                  </div>
                ) : null}

                {notice ? (
                  <div className="callout callout--info" role="status">
                    <div className="callout__body">
                      <span className="callout__detail">{notice}</span>
                    </div>
                  </div>
                ) : null}

                {keysForProvider.length === 0 ? (
                  <p className="key-empty">No keys yet. Add one below.</p>
                ) : (
                  <ul className="key-list">
                    {keysForProvider.map((item) => {
                      const keyLabel = item.label || "Unlabeled key";
                      const accessibleLabel = item.label || "unlabeled";
                      const itemPending = rowPending && pendingKeyId === item.id;
                      return (
                        <li className="key-row" key={item.id}>
                          <div className="key-row__head">
                            <span className="key-row__label">{keyLabel}</span>
                            {item.active && item.available ? (
                              <StatusPill tone="ok">Ready</StatusPill>
                            ) : item.active ? (
                              <StatusPill tone="warn">
                                Cooling down
                                {item.cooldown_until
                                  ? ` · retries ${relativeTime(item.cooldown_until)}`
                                  : ""}
                              </StatusPill>
                            ) : (
                              <StatusPill tone="neutral">Disabled</StatusPill>
                            )}
                            {item.source === "env" ? (
                              <span className="chip chip--info">Environment</span>
                            ) : null}
                          </div>

                          <div className="key-row__meta">
                            <code className="key-row__masked">{item.masked}</code>
                            <time dateTime={item.created_at}>
                              Added {formatTimestamp(item.created_at)}
                            </time>
                            {item.failure_count > 0 ? (
                              <span className="key-row__failures">
                                {item.failure_count} consecutive{" "}
                                {item.failure_count === 1 ? "failure" : "failures"}
                              </span>
                            ) : null}
                          </div>

                          <div className="key-row__body">
                            <button
                              type="button"
                              role="switch"
                              aria-checked={item.active}
                              aria-label={`${item.active ? "Disable" : "Enable"} ${accessibleLabel} key`}
                              className="toggle toggle--button"
                              onClick={() => void toggleKey(item)}
                              disabled={rowPending}
                              aria-busy={
                                pendingAction === "toggle" && itemPending ? true : undefined
                              }
                            >
                              <span className="toggle__track" aria-hidden="true">
                                <span className="toggle__thumb" />
                              </span>
                              <span className="toggle__copy">
                                <span className="toggle__label">
                                  {item.active ? "Enabled" : "Disabled"}
                                </span>
                              </span>
                            </button>
                            <div className="key-row__actions">
                              <button
                                type="button"
                                className="btn btn--ghost btn--sm key-remove"
                                onClick={() => openConfirm(item)}
                                disabled={rowPending || item.source === "env"}
                                title={item.source === "env" ? envHintText : undefined}
                                aria-label={`Remove ${accessibleLabel} key`}
                                aria-busy={
                                  pendingAction === "remove" && itemPending ? true : undefined
                                }
                              >
                                {pendingAction === "remove" && itemPending ? (
                                  <span className="btn__spinner" aria-hidden="true" />
                                ) : null}
                                Remove
                              </button>
                            </div>
                          </div>

                          {item.source === "env" ? (
                            <p className="key-row__env-hint">
                              {envVars.length >= 2 ? (
                                <>
                                  Set by an environment variable (<code>{envVars[0]}</code> or{" "}
                                  <code>{envVars[1]}</code>). Remove it from the environment to
                                  delete it; you can disable it here.
                                </>
                              ) : envVars.length === 1 ? (
                                <>
                                  Set by an environment variable (<code>{envVars[0]}</code>). Remove
                                  it from the environment to delete it; you can disable it here.
                                </>
                              ) : (
                                "Set by an environment variable."
                              )}
                            </p>
                          ) : null}
                        </li>
                      );
                    })}
                  </ul>
                )}
              </>
            )}
          </section>

          {capabilityLost ? null : (
            <form
              className="key-form"
              onSubmit={handleAdd}
              noValidate
              aria-label={`Add ${providerLabel} key`}
            >
              <SecretInput
                id={`${baseId}-secret`}
                label="API key"
                value={secret}
                onChange={(next) => {
                  setSecret(next);
                  if (keyError) setKeyError("");
                  if (formError) setFormError("");
                  if (status) setStatus("");
                }}
                hint="Stored in this Trellis instance. Never shown again after saving."
                error={keyError || undefined}
                placeholder="Paste a provider API key"
                disabled={submitting}
                inputRef={secretInputRef}
              />

              <div className="field">
                <label className="field-label" htmlFor={labelId}>
                  Label (optional)
                </label>
                <input
                  ref={labelInputRef}
                  id={labelId}
                  className="input"
                  type="text"
                  value={label}
                  onChange={(event) => {
                    setLabel(event.target.value);
                    if (labelError) setLabelError("");
                    if (formError) setFormError("");
                  }}
                  placeholder="Work key"
                  maxLength={64}
                  autoComplete="off"
                  spellCheck={false}
                  disabled={submitting}
                  aria-invalid={labelError ? true : undefined}
                  aria-describedby={labelError ? labelErrorId : undefined}
                />
                {labelError ? (
                  <p className="field-error" id={labelErrorId} role="alert">
                    {labelError}
                  </p>
                ) : null}
              </div>

              {formError ? (
                <div className="callout callout--error" role="alert">
                  {formError}
                </div>
              ) : null}

              <div className="key-form__actions">
                <button
                  type="submit"
                  className="btn btn--primary"
                  disabled={submitting}
                  aria-busy={submitting || undefined}
                >
                  {submitting ? <span className="btn__spinner" aria-hidden="true" /> : null}
                  Add key
                </button>
              </div>
            </form>
          )}

          <p className="key-status" role="status" aria-live="polite">
            {status}
          </p>
        </div>
      </dialog>

      <ConfirmDialog
        open={Boolean(confirmKey)}
        title={confirmKey ? `Remove ${providerLabel} key?` : "Remove key"}
        confirmLabel="Remove key"
        pending={confirmPending}
        error={confirmError || undefined}
        onConfirm={() => void confirmRemove()}
        onClose={closeConfirm}
      >
        {confirmKey
          ? `Requests will stop using this key immediately. This does not revoke it at ${providerLabel}.`
          : "Requests will stop using this key immediately."}
      </ConfirmDialog>
    </>
  );
}
