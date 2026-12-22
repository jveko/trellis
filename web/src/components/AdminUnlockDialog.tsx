import { useEffect, useId, useRef, useState, type SyntheticEvent } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { X } from "lucide-react";
import { api, asApiError } from "../api";
import { useAuth } from "../auth";
import { CopyButton } from "./CopyButton";
import { SecretInput } from "./SecretInput";

type AdminUnlockDialogProps = {
  open: boolean;
  onClose: () => void;
  onUnlocked?: () => void;
};

const ADMIN_COMMAND = "trellis tokens add --admin console";

export function AdminUnlockDialog({ open, onClose, onUnlocked }: AdminUnlockDialogProps) {
  const dialogRef = useRef<HTMLDialogElement>(null);
  const inputRef = useRef<HTMLInputElement>(null);
  const previousFocusRef = useRef<HTMLElement | null>(null);
  const emittedCloseRef = useRef(false);
  const requestRef = useRef(0);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;
  const onUnlockedRef = useRef(onUnlocked);
  onUnlockedRef.current = onUnlocked;
  const { replaceToken } = useAuth();
  const queryClient = useQueryClient();
  const titleId = useId();
  const [token, setToken] = useState("");
  const [error, setError] = useState("");
  const [submitting, setSubmitting] = useState(false);

  function resetForm() {
    requestRef.current += 1;
    setToken("");
    setError("");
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
    const trimmed = token.trim();
    if (!trimmed) {
      setError("Enter an admin token to continue.");
      inputRef.current?.focus();
      return;
    }
    const requestId = requestRef.current + 1;
    requestRef.current = requestId;
    setSubmitting(true);
    setError("");
    try {
      const result = await api.me({ tokenOverride: trimmed, silentUnauthorized: true });
      if (requestRef.current !== requestId) return;
      if (!result.can_manage) {
        setError(
          "This token is valid but does not have admin access. Create an admin token with trellis tokens add --admin console.",
        );
        setSubmitting(false);
        inputRef.current?.focus();
        return;
      }
      replaceToken(trimmed);
      void queryClient.invalidateQueries({ queryKey: ["me"] });
      void queryClient.invalidateQueries({ queryKey: ["health"] });
      void queryClient.invalidateQueries({ queryKey: ["keys"] });
      void queryClient.invalidateQueries({ queryKey: ["tokens"] });
      resetForm();
      emittedCloseRef.current = true;
      const dialog = dialogRef.current;
      if (dialog?.open) closeDialogElement(dialog);
      else restoreFocus();
      onCloseRef.current();
      onUnlockedRef.current?.();
    } catch (caught) {
      if (requestRef.current !== requestId) return;
      const apiError = asApiError(caught);
      if (apiError.status === 401) {
        setError(
          "That token was not accepted. Check that it was copied in full and is still active.",
        );
      } else if (apiError.status === 429) {
        setError(
          apiError.message || "This token has reached its rate limit. Wait a moment and try again.",
        );
      } else {
        setError(
          apiError.message || "Could not verify the token. Check that the server is reachable.",
        );
      }
      setSubmitting(false);
      inputRef.current?.focus();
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
        inputRef.current?.focus();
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
      <form className="modal__form" onSubmit={handleSubmit} noValidate>
        <div className="modal__head">
          <div>
            <h2 className="modal__title" id={titleId}>
              Unlock admin access
            </h2>
            <p className="modal__lead">Key and token management needs an admin token.</p>
          </div>
          <button
            type="button"
            className="icon-btn"
            onClick={requestClose}
            aria-label="Close unlock admin dialog"
            disabled={submitting}
          >
            <X aria-hidden="true" />
          </button>
        </div>

        <div className="modal__body">
          <div className="modal__section">
            <span className="modal__label">Create an admin token</span>
            <div className="endpoint-row">
              <code>{ADMIN_COMMAND}</code>
              <CopyButton value={ADMIN_COMMAND} label="Copy admin token command" />
            </div>
            <p className="modal__help">
              Admin tokens can manage provider keys and API tokens. Standard tokens keep working for
              search, extract, research, map, and route.
            </p>
          </div>

          <SecretInput
            id="admin-unlock-token"
            label="Admin token"
            value={token}
            onChange={(next) => {
              setToken(next);
              if (error) setError("");
            }}
            hint="Verified against this server, then stored in this browser only."
            placeholder="Paste an admin token"
            disabled={submitting}
            inputRef={inputRef}
          />

          {error ? (
            <div className="callout callout--error" role="alert">
              {error}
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
            {submitting ? "Checking token…" : "Unlock"}
          </button>
        </div>
      </form>
    </dialog>
  );
}
