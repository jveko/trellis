import { useEffect, useId, useRef, type ReactNode } from "react";

type ConfirmDialogProps = {
  open: boolean;
  title: string;
  children: ReactNode;
  confirmLabel: string;
  cancelLabel?: string;
  pending?: boolean;
  error?: string;
  onConfirm: () => void;
  onClose: () => void;
};

export function ConfirmDialog({
  open,
  title,
  children,
  confirmLabel,
  cancelLabel = "Cancel",
  pending = false,
  error,
  onConfirm,
  onClose,
}: ConfirmDialogProps) {
  const dialogRef = useRef<HTMLDialogElement>(null);
  const cancelRef = useRef<HTMLButtonElement>(null);
  const previousFocusRef = useRef<HTMLElement | null>(null);
  const emittedCloseRef = useRef(false);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;
  const titleId = useId();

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
    emittedCloseRef.current = true;
    const dialog = dialogRef.current;
    if (dialog?.open) closeDialogElement(dialog);
    else restoreFocus();
    onCloseRef.current();
  }

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    if (open) {
      if (!dialog.open) {
        const active = document.activeElement;
        previousFocusRef.current = active instanceof HTMLElement ? active : null;
        emittedCloseRef.current = false;
        if (typeof dialog.showModal === "function") dialog.showModal();
        else dialog.setAttribute("open", "");
        cancelRef.current?.focus();
      }
      return;
    }
    if (dialog.open) {
      emittedCloseRef.current = true;
      closeDialogElement(dialog);
    }
  }, [open]);

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    const handleClose = () => {
      restoreFocus();
      if (emittedCloseRef.current) return;
      emittedCloseRef.current = true;
      onCloseRef.current();
    };
    dialog.addEventListener("close", handleClose);
    return () => dialog.removeEventListener("close", handleClose);
  }, []);

  useEffect(() => {
    return () => restoreFocus();
  }, []);

  return (
    <dialog
      ref={dialogRef}
      className="modal"
      aria-labelledby={titleId}
      onClick={(event) => {
        if (event.target === event.currentTarget && !pending) requestClose();
      }}
      onCancel={(event) => {
        event.preventDefault();
        if (!pending) requestClose();
      }}
    >
      <div className="modal__head">
        <div>
          <h2 className="modal__title" id={titleId}>
            {title}
          </h2>
        </div>
      </div>

      <div className="modal__body">
        <div className="confirm-dialog__body">{children}</div>
        {error ? (
          <div className="callout callout--error" role="alert">
            {error}
          </div>
        ) : null}
      </div>

      <div className="modal__actions">
        <button
          ref={cancelRef}
          type="button"
          className="btn btn--secondary"
          onClick={requestClose}
          disabled={pending}
          autoFocus
        >
          {cancelLabel}
        </button>
        <button
          type="button"
          className="btn btn--danger"
          onClick={onConfirm}
          disabled={pending}
          aria-busy={pending || undefined}
        >
          {pending ? <span className="btn__spinner" aria-hidden="true" /> : null}
          {confirmLabel}
        </button>
      </div>
    </dialog>
  );
}
