import { useId, type ReactNode } from "react";
import { ChevronDown } from "lucide-react";
import { cx } from "../utils";

type MetaLike = {
  errors: ReadonlyArray<unknown>;
  isValid?: boolean;
  isTouched?: boolean;
};

export type TextFieldLike = {
  name: string;
  state: { value: string; meta: MetaLike };
  handleChange: (value: string) => void;
  handleBlur: () => void;
};

export type BooleanFieldLike = {
  name: string;
  state: { value: boolean; meta: MetaLike };
  handleChange: (value: boolean) => void;
  handleBlur: () => void;
};

function firstError(field: { state: { meta: MetaLike } }): string | null {
  const first = field.state.meta.errors[0];
  if (first === undefined || first === null || first === "") return null;
  if (typeof first === "string") return first;
  if (typeof first === "object" && first !== null && "message" in first) {
    return String(first.message);
  }
  return "Invalid value.";
}

type BaseFieldProps = {
  id?: string;
  label: string;
  hint?: string;
  hideLabel?: boolean;
  className?: string;
};

export function TextField({
  field,
  id,
  label,
  hint,
  hideLabel = false,
  placeholder,
  type = "text",
  autoComplete,
  inputMode,
  disabled,
  className,
}: BaseFieldProps & {
  field: TextFieldLike;
  placeholder?: string;
  type?: "text" | "url" | "date" | "number" | "search";
  autoComplete?: string;
  inputMode?: "text" | "numeric" | "url" | "search";
  disabled?: boolean;
}) {
  const autoId = useId();
  const inputId = id ?? `${field.name}-${autoId}`;
  const error = firstError(field);
  const hintId = hint ? `${inputId}-hint` : undefined;
  const errorId = error ? `${inputId}-error` : undefined;

  return (
    <div className={cx("field", className)}>
      <label className={cx("field-label", hideLabel && "sr-only")} htmlFor={inputId}>
        {label}
      </label>
      <input
        id={inputId}
        name={field.name}
        type={type}
        className="input"
        value={field.state.value}
        placeholder={placeholder}
        autoComplete={autoComplete}
        inputMode={inputMode}
        disabled={disabled}
        onChange={(event) => field.handleChange(event.target.value)}
        onBlur={field.handleBlur}
        aria-invalid={error ? true : undefined}
        aria-describedby={cx(hintId, errorId) || undefined}
      />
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

export function TextAreaField({
  field,
  id,
  label,
  hint,
  hideLabel = false,
  placeholder,
  rows = 4,
  spellCheck,
  className,
  mono = false,
}: BaseFieldProps & {
  field: TextFieldLike;
  placeholder?: string;
  rows?: number;
  spellCheck?: boolean;
  mono?: boolean;
}) {
  const autoId = useId();
  const inputId = id ?? `${field.name}-${autoId}`;
  const error = firstError(field);
  const hintId = hint ? `${inputId}-hint` : undefined;
  const errorId = error ? `${inputId}-error` : undefined;

  return (
    <div className={cx("field", className)}>
      <label className={cx("field-label", hideLabel && "sr-only")} htmlFor={inputId}>
        {label}
      </label>
      <textarea
        id={inputId}
        name={field.name}
        className={cx("textarea", mono && "textarea--code")}
        value={field.state.value}
        placeholder={placeholder}
        rows={rows}
        spellCheck={spellCheck}
        onChange={(event) => field.handleChange(event.target.value)}
        onBlur={field.handleBlur}
        aria-invalid={error ? true : undefined}
        aria-describedby={cx(hintId, errorId) || undefined}
      />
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

export type SelectOption = { value: string; label: string };

export function SelectField({
  field,
  id,
  label,
  hint,
  hideLabel = false,
  options,
  className,
  small = false,
}: BaseFieldProps & {
  field: TextFieldLike;
  options: SelectOption[];
  small?: boolean;
}) {
  const autoId = useId();
  const inputId = id ?? `${field.name}-${autoId}`;
  const error = firstError(field);
  const hintId = hint ? `${inputId}-hint` : undefined;
  const errorId = error ? `${inputId}-error` : undefined;

  return (
    <div className={cx("field", className)}>
      <label className={cx("field-label", hideLabel && "sr-only")} htmlFor={inputId}>
        {label}
      </label>
      <div className="select-wrap">
        <select
          id={inputId}
          name={field.name}
          className={cx("select", small && "select--sm")}
          value={field.state.value}
          onChange={(event) => field.handleChange(event.target.value)}
          onBlur={field.handleBlur}
          aria-invalid={error ? true : undefined}
          aria-describedby={cx(hintId, errorId) || undefined}
        >
          {options.map((option) => (
            <option key={option.value} value={option.value}>
              {option.label}
            </option>
          ))}
        </select>
        <ChevronDown className="select-wrap__icon" aria-hidden="true" />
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

export function ToggleField({
  field,
  label,
  hint,
  className,
}: {
  field: BooleanFieldLike;
  label: string;
  hint?: string;
  className?: string;
}) {
  return (
    <label className={cx("toggle", className)}>
      <input
        type="checkbox"
        name={field.name}
        checked={field.state.value}
        onChange={(event) => field.handleChange(event.target.checked)}
        onBlur={field.handleBlur}
      />
      <span className="toggle__track" aria-hidden="true">
        <span className="toggle__thumb" />
      </span>
      <span className="toggle__copy">
        <span className="toggle__label">{label}</span>
        {hint ? <span className="toggle__hint">{hint}</span> : null}
      </span>
    </label>
  );
}

export type SegmentedOption<T extends string = string> = {
  value: T;
  label: string;
  title?: string;
};

export function SegmentedControl<T extends string>({
  options,
  value,
  onChange,
  ariaLabel,
  size = "md",
  className,
}: {
  options: Array<SegmentedOption<T>>;
  value: T;
  onChange: (value: T) => void;
  ariaLabel: string;
  size?: "sm" | "md";
  className?: string;
}) {
  return (
    <div
      className={cx("segmented", size === "sm" && "segmented--sm", className)}
      role="group"
      aria-label={ariaLabel}
    >
      {options.map((option) => (
        <button
          key={option.value}
          type="button"
          className="segmented__btn"
          aria-pressed={value === option.value}
          title={option.title}
          onClick={() => onChange(option.value)}
        >
          {option.label}
        </button>
      ))}
    </div>
  );
}

export function FieldStatus({ children }: { children: ReactNode }) {
  return (
    <p className="field-hint" role="status">
      {children}
    </p>
  );
}
