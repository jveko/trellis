import { AlertTriangle, Clock, RefreshCw } from "lucide-react";
import type { ApiError } from "../api";
import { cx, formatMs } from "../utils";
import { ProviderChip } from "./Badges";
import { CopyButton } from "./CopyButton";

type ErrorNoticeProps = {
  error: ApiError;
  title?: string;
  onRetry?: () => void;
  retryLabel?: string;
  className?: string;
  compact?: boolean;
};

export function ErrorNotice({
  error,
  title,
  onRetry,
  retryLabel = "Retry",
  className,
  compact = false,
}: ErrorNoticeProps) {
  const providerErrors = error.providerErrors ?? [];
  const attempts = error.attempts ?? [];
  const heading = title ?? errorTitle(error);

  return (
    <div className={cx("error-panel", className)} role="alert">
      <div className="error-panel__head">
        <AlertTriangle aria-hidden="true" />
        <div>
          <p className="error-panel__title">{heading}</p>
          <p className="error-panel__message">{error.message}</p>
          {error.hint ? <p className="error-panel__hint">{error.hint}</p> : null}
        </div>
      </div>

      {!compact &&
      (error.status > 0 ||
        error.code ||
        error.requestId ||
        error.retryable ||
        error.retryAfterSeconds > 0) ? (
        <div className="error-panel__meta">
          {error.status > 0 ? <span>HTTP {error.status}</span> : null}
          {error.code ? <span>{error.code}</span> : null}
          {error.retryable ? <span>Retryable</span> : null}
          {error.retryAfterSeconds > 0 ? (
            <span>
              <Clock
                size={11}
                aria-hidden="true"
                style={{ display: "inline", verticalAlign: "-1px", marginRight: 3 }}
              />
              Retry in {error.retryAfterSeconds}s
            </span>
          ) : null}
          {error.requestId ? <span>Request {error.requestId}</span> : null}
        </div>
      ) : null}

      {providerErrors.length > 0 ? (
        <div className="provider-error-list">
          {providerErrors.map((providerError, index) => (
            <div className="provider-error-row" key={`${providerError.provider}-${index}`}>
              <ProviderChip name={providerError.provider} />
              <span className="provider-error-row__code">{providerError.code || "error"}</span>
              <span>
                {providerError.hint ||
                  providerError.message ||
                  providerError.error ||
                  "Provider failed"}
              </span>
            </div>
          ))}
        </div>
      ) : null}

      {attempts.length > 0 && providerErrors.length === 0 ? (
        <div className="provider-error-list">
          {attempts.map((attempt, index) => (
            <div className="provider-error-row" key={`${attempt.provider ?? "attempt"}-${index}`}>
              {attempt.provider ? <ProviderChip name={attempt.provider} /> : null}
              <span className="provider-error-row__code">{attempt.code || "error"}</span>
              <span>{attempt.hint || attempt.message}</span>
            </div>
          ))}
        </div>
      ) : null}

      <div className="error-panel__actions">
        {onRetry ? (
          <button type="button" className="btn btn--secondary btn--sm" onClick={onRetry}>
            <RefreshCw aria-hidden="true" />
            {retryLabel}
          </button>
        ) : null}
        <CopyButton
          value={() =>
            JSON.stringify(
              {
                code: error.code,
                message: error.message,
                status: error.status,
                detail: error.payload,
              },
              null,
              2,
            )
          }
          label="Copy error"
          showLabel
          className="btn--sm"
        />
      </div>
    </div>
  );
}

function errorTitle(error: ApiError): string {
  if (error.status === 0) return "Could not reach Trellis";
  switch (error.code) {
    case "provider_error":
      return "Providers could not complete this request";
    case "no_providers":
      return "No providers are configured";
    case "invalid_request":
    case "invalid_json":
      return "Check the request";
    case "timeout":
      return "The request timed out";
    case "canceled":
      return "Request canceled";
    case "rate_limited":
    case "quota_exceeded":
      return "Rate limit reached";
    case "cursor_expired":
      return "Page link expired";
    case "synthesis_unavailable":
      return "Synthesis is not configured";
    default:
      return error.status >= 500 ? "Server error" : "Request failed";
  }
}

export function InlineError({ message, className }: { message: string; className?: string }) {
  return (
    <p className={cx("field-error", className)} role="alert">
      <AlertTriangle width={14} height={14} aria-hidden="true" />
      {message}
    </p>
  );
}

export function LoadingState({ label, detail }: { label: string; detail?: string }) {
  return (
    <div className="loading-state" role="status" aria-live="polite">
      <span className="spinner" aria-hidden="true" />
      <span>
        <strong>{label}</strong>
        {detail ? <span className="muted"> {detail}</span> : null}
      </span>
    </div>
  );
}

export function Elapsed({ ms }: { ms: number | null }) {
  if (ms === null) return null;
  return <span className="mono">{formatMs(ms)}</span>;
}
