import { useEffect, useId, useRef, useState, type SyntheticEvent } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { CircleCheck, X } from "lucide-react";
import { api, asApiError } from "../api";
import type { TokenDefaults, TokenRole } from "../types";
import { CopyButton } from "./CopyButton";

type CreateTokenDialogProps = {
  open: boolean;
  defaults: TokenDefaults;
  onClose: () => void;
  onCreated: () => void;
};

type Step = "form" | "reveal";

function parseLimit(raw: string): number | null {
  const trimmed = raw.trim();
  if (!trimmed) return 0;
  if (!/^\d+$/.test(trimmed)) return null;
  const value = Number(trimmed);
  return Number.isSafeInteger(value) ? value : null;
}

export function CreateTokenDialog({ open, defaults, onClose, onCreated }: CreateTokenDialogProps) {
  const queryClient = useQueryClient();
  const dialogRef = useRef<HTMLDialogElement>(null);
  const nameInputRef = useRef<HTMLInputElement>(null);
  const previousFocusRef = useRef<HTMLElement | null>(null);
  const emittedCloseRef = useRef(false);
  const requestRef = useRef(0);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;
  const onCreatedRef = useRef(onCreated);
  onCreatedRef.current = onCreated;
  const baseId = useId();
  const titleId = `${baseId}-title`;
  const nameId = `${baseId}-name`;
  const roleHintId = `${baseId}-role-hint`;
  const rpmId = `${baseId}-rpm`;
  const rpmHintId = `${baseId}-rpm-hint`;
  const dailyId = `${baseId}-daily`;
  const dailyHintId = `${baseId}-daily-hint`;

  const [step, setStep] = useState<Step>("form");
  const [name, setName] = useState("");
  const [role, setRole] = useState<TokenRole>("standard");
  const [rpm, setRpm] = useState("");
  const [daily, setDaily] = useState("");
  const [nameError, setNameError] = useState("");
  const [roleError, setRoleError] = useState("");
  const [rpmError, setRpmError] = useState("");
  const [dailyError, setDailyError] = useState("");
  const [formError, setFormError] = useState("");
  const [createdToken, setCreatedToken] = useState("");
  const [submitting, setSubmitting] = useState(false);

  function resetForm() {
    requestRef.current += 1;
    setStep("form");
    setName("");
    setRole("standard");
    setRpm("");
    setDaily("");
    setNameError("");
    setRoleError("");
    setRpmError("");
    setDailyError("");
    setFormError("");
    setCreatedToken("");
    setSubmitting(false);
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
    if (submitting || emittedCloseRef.current) return;
    resetForm();
    emittedCloseRef.current = true;
    const dialog = dialogRef.current;
    if (dialog?.open) closeDialogElement(dialog);
    else restoreFocus();
    onCloseRef.current();
  }

  async function handleSubmit(event: SyntheticEvent<HTMLFormElement>) {
    event.preventDefault();
    if (submitting) return;
    const trimmedName = name.trim();
    const nameLength = Array.from(trimmedName).length;
    const nextNameError = !trimmedName
      ? "Enter a token name."
      : nameLength > 64
        ? "Token name must be 64 characters or fewer."
        : "";
    const rpmValue = parseLimit(rpm);
    const dailyValue = parseLimit(daily);
    const nextRpmError = rpmValue === null ? "Enter a whole number of 0 or more." : "";
    const nextDailyError = dailyValue === null ? "Enter a whole number of 0 or more." : "";

    setNameError(nextNameError);
    setRpmError(nextRpmError);
    setDailyError(nextDailyError);
    setRoleError("");
    setFormError("");
    if (nextNameError) {
      nameInputRef.current?.focus();
      return;
    }
    if (nextRpmError || nextDailyError) return;
    if (rpmValue === null || dailyValue === null) return;

    const requestId = requestRef.current + 1;
    requestRef.current = requestId;
    setSubmitting(true);
    try {
      const result = await api.tokens.create({
        name: trimmedName,
        role,
        rpm_limit: rpmValue,
        daily_limit: dailyValue,
      });
      if (requestRef.current !== requestId) return;
      setCreatedToken(result.token);
      setStep("reveal");
      setSubmitting(false);
      onCreatedRef.current();
    } catch (caught) {
      if (requestRef.current !== requestId) return;
      const apiError = asApiError(caught);
      if (apiError.code === "invalid_name") {
        setNameError(apiError.message || "Enter a valid token name.");
        nameInputRef.current?.focus();
      } else if (apiError.code === "invalid_role") {
        setRoleError(apiError.message || "Choose a valid role.");
      } else if (apiError.code === "invalid_limit") {
        const message = apiError.message || "Check the rate and daily limits.";
        if (/rpm/i.test(message)) setRpmError(message);
        else if (/daily/i.test(message)) setDailyError(message);
        else setFormError(message);
      } else if (apiError.status === 401 || apiError.status === 403) {
        void queryClient.invalidateQueries({ queryKey: ["me"] });
        resetForm();
        onCloseRef.current();
        return;
      } else {
        setFormError(
          apiError.message || "Could not create the token. Check that the server is reachable.",
        );
      }
      setSubmitting(false);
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
        resetForm();
        if (typeof dialog.showModal === "function") dialog.showModal();
        else dialog.setAttribute("open", "");
        nameInputRef.current?.focus();
      }
      return;
    }
    if (dialog.open) {
      resetForm();
      emittedCloseRef.current = true;
      closeDialogElement(dialog);
    }
  }, [open]);

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    const handleClose = () => {
      restoreFocus();
      resetForm();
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
      restoreFocus();
    };
  }, []);

  const roleHint =
    role === "admin"
      ? "Everything a standard token can do, plus manage provider keys and API tokens."
      : "Can call search, extract, map, research, and health.";
  const rpmHint = `0 uses the server default (${defaults.rpm_limit}/min)`;
  const dailyHint = `0 uses the server default (${
    defaults.daily_limit === 0 ? "unlimited" : `${defaults.daily_limit}/day`
  })`;
  const showReveal = step === "reveal" && createdToken !== "";
  const roleErrorId = `${baseId}-role-error`;

  return (
    <dialog
      ref={dialogRef}
      className="modal"
      aria-labelledby={titleId}
      onClick={(event) => {
        if (event.target === event.currentTarget && !submitting) requestClose();
      }}
      onCancel={(event) => {
        event.preventDefault();
        if (!submitting) requestClose();
      }}
    >
      {showReveal ? (
        <div className="modal__form">
          <div className="modal__head">
            <div className="token-reveal__head">
              <span className="token-reveal__icon" aria-hidden="true">
                <CircleCheck />
              </span>
              <div>
                <h2 className="modal__title" id={titleId}>
                  Token created
                </h2>
                <p className="modal__lead">Copy this token now. It will not be shown again.</p>
              </div>
            </div>
            <button
              type="button"
              className="icon-btn"
              onClick={requestClose}
              aria-label="Close create token dialog"
            >
              <X aria-hidden="true" />
            </button>
          </div>

          <div className="modal__body">
            <div className="code-block token-reveal">
              <div className="code-block__bar">
                <span className="code-block__label">API token</span>
                <CopyButton value={createdToken} label="Copy token" />
              </div>
              <pre>
                <code>{createdToken}</code>
              </pre>
            </div>
          </div>

          <div className="modal__actions">
            <button type="button" className="btn btn--primary" onClick={requestClose}>
              Done
            </button>
          </div>
        </div>
      ) : (
        <form className="modal__form" onSubmit={handleSubmit} noValidate>
          <div className="modal__head">
            <div>
              <h2 className="modal__title" id={titleId}>
                Create token
              </h2>
              <p className="modal__lead">
                Name the token and choose its role and limits. It is shown once after creation.
              </p>
            </div>
            <button
              type="button"
              className="icon-btn"
              onClick={requestClose}
              aria-label="Close create token dialog"
              disabled={submitting}
            >
              <X aria-hidden="true" />
            </button>
          </div>

          <div className="modal__body">
            <div className="field">
              <label className="field-label" htmlFor={nameId}>
                Name
              </label>
              <input
                ref={nameInputRef}
                id={nameId}
                className="input"
                type="text"
                value={name}
                onChange={(event) => {
                  setName(event.target.value);
                  if (nameError) setNameError("");
                  if (formError) setFormError("");
                }}
                maxLength={64}
                autoFocus
                autoComplete="off"
                spellCheck={false}
                placeholder="e.g. laptop-cli"
                disabled={submitting}
                aria-invalid={nameError ? true : undefined}
                aria-describedby={nameError ? `${nameId}-error` : undefined}
              />
              {nameError ? (
                <p className="field-error" id={`${nameId}-error`} role="alert">
                  {nameError}
                </p>
              ) : null}
            </div>

            <div className="field">
              <span className="field-label" id={`${baseId}-role-label`}>
                Role
              </span>
              <div
                className="segmented"
                role="group"
                aria-labelledby={`${baseId}-role-label`}
                aria-describedby={roleError ? `${roleHintId} ${roleErrorId}` : roleHintId}
              >
                <button
                  type="button"
                  className="segmented__btn"
                  aria-pressed={role === "standard"}
                  disabled={submitting}
                  onClick={() => {
                    setRole("standard");
                    if (roleError) setRoleError("");
                    if (formError) setFormError("");
                  }}
                >
                  Standard
                </button>
                <button
                  type="button"
                  className="segmented__btn"
                  aria-pressed={role === "admin"}
                  disabled={submitting}
                  onClick={() => {
                    setRole("admin");
                    if (roleError) setRoleError("");
                    if (formError) setFormError("");
                  }}
                >
                  Admin
                </button>
              </div>
              <p className="field-hint" id={roleHintId}>
                {roleHint}
              </p>
              {roleError ? (
                <p className="field-error" id={roleErrorId} role="alert">
                  {roleError}
                </p>
              ) : null}
            </div>

            <div className="form-grid">
              <div className="field">
                <label className="field-label" htmlFor={rpmId}>
                  Rate limit RPM
                </label>
                <input
                  id={rpmId}
                  className="input"
                  type="number"
                  min={0}
                  step={1}
                  inputMode="numeric"
                  value={rpm}
                  onChange={(event) => {
                    setRpm(event.target.value);
                    if (rpmError) setRpmError("");
                    if (formError) setFormError("");
                  }}
                  placeholder="Server default"
                  disabled={submitting}
                  aria-invalid={rpmError ? true : undefined}
                  aria-describedby={
                    [rpmError ? `${rpmId}-error` : null, rpmHintId].filter(Boolean).join(" ") ||
                    undefined
                  }
                />
                <p className="field-hint" id={rpmHintId}>
                  {rpmHint}
                </p>
                {rpmError ? (
                  <p className="field-error" id={`${rpmId}-error`} role="alert">
                    {rpmError}
                  </p>
                ) : null}
              </div>

              <div className="field">
                <label className="field-label" htmlFor={dailyId}>
                  Daily limit
                </label>
                <input
                  id={dailyId}
                  className="input"
                  type="number"
                  min={0}
                  step={1}
                  inputMode="numeric"
                  value={daily}
                  onChange={(event) => {
                    setDaily(event.target.value);
                    if (dailyError) setDailyError("");
                    if (formError) setFormError("");
                  }}
                  placeholder="Server default"
                  disabled={submitting}
                  aria-invalid={dailyError ? true : undefined}
                  aria-describedby={
                    [dailyError ? `${dailyId}-error` : null, dailyHintId]
                      .filter(Boolean)
                      .join(" ") || undefined
                  }
                />
                <p className="field-hint" id={dailyHintId}>
                  {dailyHint}
                </p>
                {dailyError ? (
                  <p className="field-error" id={`${dailyId}-error`} role="alert">
                    {dailyError}
                  </p>
                ) : null}
              </div>
            </div>

            {formError ? (
              <div className="callout callout--error" role="alert">
                <div className="callout__body">
                  <span className="callout__detail">{formError}</span>
                </div>
              </div>
            ) : null}
          </div>

          <div className="modal__actions">
            <button
              type="button"
              className="btn btn--secondary"
              onClick={requestClose}
              disabled={submitting}
            >
              Cancel
            </button>
            <button
              type="submit"
              className="btn btn--primary"
              disabled={submitting}
              aria-busy={submitting || undefined}
            >
              {submitting ? <span className="btn__spinner" aria-hidden="true" /> : null}
              {submitting ? "Creating…" : "Create token"}
            </button>
          </div>
        </form>
      )}
    </dialog>
  );
}
