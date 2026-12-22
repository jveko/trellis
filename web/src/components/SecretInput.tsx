import { useState, type RefObject } from "react";
import { Eye, EyeOff } from "lucide-react";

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

export function SecretInput({
  id,
  label,
  value,
  onChange,
  hint,
  error,
  placeholder,
  disabled = false,
  autoFocus = false,
  inputRef,
}: SecretInputProps) {
  const [revealed, setRevealed] = useState(false);
  const hintId = hint ? `${id}-hint` : undefined;
  const errorId = error ? `${id}-error` : undefined;
  const describedBy = [hintId, errorId].filter(Boolean).join(" ");

  return (
    <div className="field">
      <label className="field-label" htmlFor={id}>
        {label}
      </label>
      <div className="auth-token-row">
        <input
          ref={inputRef}
          id={id}
          className="input"
          type={revealed ? "text" : "password"}
          value={value}
          onChange={(event) => onChange(event.target.value)}
          placeholder={placeholder}
          disabled={disabled}
          autoFocus={autoFocus}
          autoComplete="off"
          autoCapitalize="none"
          spellCheck={false}
          aria-invalid={Boolean(error)}
          aria-describedby={describedBy || undefined}
        />
        <button
          type="button"
          className="icon-btn icon-btn--bordered auth-token-toggle"
          onClick={() => setRevealed((current) => !current)}
          aria-label={revealed ? "Hide value" : "Show value"}
          aria-pressed={revealed}
          title={revealed ? "Hide value" : "Show value"}
          disabled={disabled}
        >
          {revealed ? <EyeOff aria-hidden="true" /> : <Eye aria-hidden="true" />}
        </button>
      </div>
      {hint ? (
        <p className="field-hint" id={hintId}>
          {hint}
        </p>
      ) : null}
      {error ? (
        <p className="field-error" id={errorId} role="alert">
          {error}
        </p>
      ) : null}
    </div>
  );
}
