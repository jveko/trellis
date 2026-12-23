import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { CircleCheck, X } from "lucide-react";
import { api, asApiError } from "../api";
import { useAuth } from "../auth";
import type { TokenView } from "../types";
import { CopyButton } from "./CopyButton";

type RotateTokenDialogProps = {
  token: TokenView | null;
  onClose: () => void;
  onRotated: () => void;
};

type Step = "confirm" | "reveal";

export function RotateTokenDialog({ token, onClose, onRotated }: RotateTokenDialogProps) {
  const queryClient = useQueryClient();
  const { replaceToken } = useAuth();
  const dialogRef = useRef<HTMLDialogElement>(null);
  const previousFocusRef = useRef<HTMLElement | null>(null);
  const emittedCloseRef = useRef(false);
  const requestRef = useRef(0);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;
  const onRotatedRef = useRef(onRotated);
  onRotatedRef.current = onRotated;

  const [step, setStep] = useState<Step>("confirm");
  const [newToken, setNewToken] = useState("");
  const [createPending, setCreatePending] = useState(false);
  const [createError, setCreateError] = useState("");
  const [switchPending, setSwitchPending] = useState(false);
  const [switchError, setSwitchError] = useState("");

  const open = token !== null;
  const pending = createPending || switchPending;

  function reset() {
    requestRef.current += 1;
    setStep("confirm");
    setNewToken("");
    setCreatePending(false);
    setCreateError("");
    setSwitchPending(false);
    setSwitchError("");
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
    if (pending || emittedCloseRef.current) return;
    reset();
    emittedCloseRef.current = true;
    const dialog = dialogRef.current;
    if (dialog?.open) closeDialogElement(dialog);
    else restoreFocus();
    onCloseRef.current();
  }

  async function handleCreate() {
    if (!token || createPending || switchPending) return;
    const requestId = requestRef.current + 1;
    requestRef.current = requestId;
    setCreatePending(true);
    setCreateError("");
    try {
      const result = await api.tokens.create({
        name: token.name,
        role: token.role,
        rpm_limit: token.rpm_limit,
        daily_limit: token.daily_limit,
      });
      if (requestRef.current !== requestId) return;
      setNewToken(result.token);
      setStep("reveal");
      setCreatePending(false);
      void queryClient.invalidateQueries({ queryKey: ["tokens"] });
    } catch (caught) {
      if (requestRef.current !== requestId) return;
      const apiError = asApiError(caught);
      if (apiError.status === 401 || apiError.status === 403) {
        void queryClient.invalidateQueries({ queryKey: ["me"] });
        setCreateError(apiError.message || "Admin access is required to rotate tokens.");
      } else {
        setCreateError(apiError.message || "Could not create the replacement token. Try again.");
      }
      setCreatePending(false);
    }
  }

  async function handleSwitch() {
    if (!token || !newToken || switchPending || createPending) return;
    const requestId = requestRef.current + 1;
    requestRef.current = requestId;
    setSwitchPending(true);
    setSwitchError("");
    try {
      const me = await api.me({ tokenOverride: newToken, silentUnauthorized: true });
      if (requestRef.current !== requestId) return;
      if (token.role === "admin" && !me.can_manage) {
        throw new Error(
          "The replacement token does not have admin access. The old token is still active.",
        );
      }
      try {
        await api.tokens.remove(token.id, { tokenOverride: newToken });
      } catch (caught) {
        const apiError = asApiError(caught);
        if (apiError.status !== 404) throw caught;
      }
      if (requestRef.current !== requestId) return;
      replaceToken(newToken);
      void queryClient.invalidateQueries({ queryKey: ["me"] });
      void queryClient.invalidateQueries({ queryKey: ["health"] });
      void queryClient.invalidateQueries({ queryKey: ["keys"] });
      void queryClient.invalidateQueries({ queryKey: ["tokens"] });
      setSwitchPending(false);
      reset();
      emittedCloseRef.current = true;
      const dialog = dialogRef.current;
      if (dialog?.open) closeDialogElement(dialog);
      else restoreFocus();
      onCloseRef.current();
      onRotatedRef.current();
    } catch (caught) {
      if (requestRef.current !== requestId) return;
      const apiError = asApiError(caught);
      if (apiError.status === 401) {
        setSwitchError(
          "The replacement token was not accepted by the server. The old token is still active; copy the new token and try again.",
        );
      } else if (apiError.status === 403) {
        setSwitchError(
          apiError.message ||
            "The replacement token does not have admin access. The old token is still active.",
        );
      } else {
        setSwitchError(
          apiError.message ||
            "Could not revoke the old token. The new token is active and shown above; copy it before closing.",
        );
      }
      setSwitchPending(false);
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
        reset();
        if (typeof dialog.showModal === "function") dialog.showModal();
        else dialog.setAttribute("open", "");
      }
      return;
    }
    if (dialog.open) {
      reset();
      emittedCloseRef.current = true;
      closeDialogElement(dialog);
    }
  }, [open]);

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    const handleClose = () => {
      restoreFocus();
      reset();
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

  const showReveal = step === "reveal" && newToken !== "";

  return (
    <dialog
      ref={dialogRef}
      className="modal"
      aria-labelledby="rotate-token-title"
      onClick={(event) => {
        if (event.target === event.currentTarget && !pending) requestClose();
      }}
      onCancel={(event) => {
        event.preventDefault();
        if (!pending) requestClose();
      }}
    >
      {token && showReveal ? (
        <div className="modal__form">
          <div className="modal__head">
            <div className="token-reveal__head">
              <span className="token-reveal__icon" aria-hidden="true">
                <CircleCheck />
              </span>
              <div>
                <h2 className="modal__title" id="rotate-token-title">
                  Replacement token created
                </h2>
                <p className="modal__lead">Copy this token now. It will not be shown again.</p>
              </div>
            </div>
            <button
              type="button"
              className="icon-btn"
              onClick={requestClose}
              aria-label="Close rotate token dialog"
              disabled={switchPending}
            >
              <X aria-hidden="true" />
            </button>
          </div>

          <div className="modal__body">
            <div className="code-block token-reveal">
              <div className="code-block__bar">
                <span className="code-block__label">Replacement token</span>
                <CopyButton value={newToken} label="Copy replacement token" />
              </div>
              <pre>
                <code>{newToken}</code>
              </pre>
            </div>
            <p className="modal__help">
              Switching verifies the new token, revokes “{token.name}”, and uses the new token in
              this browser. If you close without switching, the old token stays active.
            </p>
            {switchError ? (
              <div className="callout callout--error" role="alert">
                <div className="callout__body">
                  <span className="callout__detail">{switchError}</span>
                </div>
              </div>
            ) : null}
          </div>

          <div className="modal__actions">
            <button
              type="button"
              className="btn btn--secondary"
              onClick={requestClose}
              disabled={switchPending}
            >
              Close
            </button>
            <button
              type="button"
              className="btn btn--primary"
              onClick={() => void handleSwitch()}
              disabled={switchPending}
              aria-busy={switchPending || undefined}
            >
              {switchPending ? <span className="btn__spinner" aria-hidden="true" /> : null}
              {switchPending ? "Switching…" : "Switch to new token"}
            </button>
          </div>
        </div>
      ) : (
        <div className="modal__form">
          <div className="modal__head">
            <div>
              <h2 className="modal__title" id="rotate-token-title">
                {token ? `Rotate token “${token.name}”?` : "Rotate token"}
              </h2>
              <p className="modal__lead">
                Creates a replacement token with the same name, role, and limits, then lets you
                verify it, revoke the old token, and switch this browser.
              </p>
            </div>
            <button
              type="button"
              className="icon-btn"
              onClick={requestClose}
              aria-label="Close rotate token dialog"
              disabled={createPending}
            >
              <X aria-hidden="true" />
            </button>
          </div>

          <div className="modal__body">
            {token ? (
              <p className="modal__help">
                The replacement is shown once after creation. The current token keeps working until
                you confirm the switch.
              </p>
            ) : null}
            {createError ? (
              <div className="callout callout--error" role="alert">
                <div className="callout__body">
                  <span className="callout__detail">{createError}</span>
                </div>
              </div>
            ) : null}
          </div>

          <div className="modal__actions">
            <button
              type="button"
              className="btn btn--secondary"
              onClick={requestClose}
              disabled={createPending}
            >
              Cancel
            </button>
            <button
              type="button"
              className="btn btn--primary"
              onClick={() => void handleCreate()}
              disabled={!token || createPending}
              aria-busy={createPending || undefined}
            >
              {createPending ? <span className="btn__spinner" aria-hidden="true" /> : null}
              {createPending ? "Creating…" : "Create replacement"}
            </button>
          </div>
        </div>
      )}
    </dialog>
  );
}
