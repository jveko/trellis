import { useRef, useState, type SyntheticEvent } from "react";
import { ArrowRight, Eye, EyeOff, Moon, Sun } from "lucide-react";
import { api, asApiError } from "../api";
import type { Theme } from "../theme";
import { BrandLockup, LatticeArt } from "./Brand";
import { CopyButton } from "./CopyButton";

type AuthGateProps = {
  onUnlock: (token: string) => void;
  theme: Theme;
  onToggleTheme: () => void;
};

export function AuthGate({ onUnlock, theme, onToggleTheme }: AuthGateProps) {
  const [token, setToken] = useState("");
  const [showToken, setShowToken] = useState(false);
  const [error, setError] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const inputRef = useRef<HTMLInputElement>(null);

  async function handleSubmit(event: SyntheticEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmed = token.trim();
    if (!trimmed) {
      setError("Enter an API token to continue.");
      inputRef.current?.focus();
      return;
    }
    setSubmitting(true);
    setError("");
    try {
      await api.health({ tokenOverride: trimmed, silentUnauthorized: true });
      onUnlock(trimmed);
    } catch (caught) {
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

  return (
    <div className="auth-screen">
      <section className="auth-art" aria-label="About Trellis Console">
        <div className="auth-art__brand">
          <BrandLockup />
        </div>
        <LatticeArt />
        <div className="auth-art__copy">
          <h1 className="auth-art__title">Every provider, one ranked answer.</h1>
          <p className="auth-art__text">
            Search, extract, research, map, and inspect routes across your Trellis instance from one
            console.
          </p>
        </div>
      </section>

      <main className="auth-panel">
        <div className="auth-panel__top">
          <button
            type="button"
            className="icon-btn icon-btn--bordered"
            onClick={onToggleTheme}
            aria-label={theme === "dark" ? "Switch to light theme" : "Switch to dark theme"}
            title={theme === "dark" ? "Switch to light theme" : "Switch to dark theme"}
          >
            {theme === "dark" ? <Sun aria-hidden="true" /> : <Moon aria-hidden="true" />}
          </button>
        </div>

        <div className="auth-form-wrap">
          <div className="auth-mobile-brand">
            <BrandLockup />
          </div>
          <h2 className="auth-form-title">Unlock this console</h2>
          <p className="auth-form-lead">
            This Trellis instance requires an API token. Enter one created for your account.
          </p>

          <form className="auth-form" onSubmit={handleSubmit} noValidate>
            <div className="field">
              <label className="field-label" htmlFor="auth-token">
                API token
              </label>
              <div className="auth-token-row">
                <input
                  ref={inputRef}
                  id="auth-token"
                  name="token"
                  type={showToken ? "text" : "password"}
                  className="input"
                  value={token}
                  onChange={(event) => {
                    setToken(event.target.value);
                    if (error) setError("");
                  }}
                  autoComplete="off"
                  autoCapitalize="off"
                  spellCheck={false}
                  placeholder="Paste your token"
                  aria-invalid={error ? true : undefined}
                  aria-describedby={error ? "auth-token-error" : "auth-token-hint"}
                  disabled={submitting}
                />
                <button
                  type="button"
                  className="icon-btn icon-btn--bordered auth-token-toggle"
                  onClick={() => setShowToken((value) => !value)}
                  aria-label={showToken ? "Hide token" : "Show token"}
                  title={showToken ? "Hide token" : "Show token"}
                >
                  {showToken ? <EyeOff aria-hidden="true" /> : <Eye aria-hidden="true" />}
                </button>
              </div>
              {error ? (
                <p className="field-error" id="auth-token-error" role="alert">
                  {error}
                </p>
              ) : (
                <p className="field-hint" id="auth-token-hint">
                  Kept in this browser only and sent as a Bearer token to this instance.
                </p>
              )}
            </div>

            <button
              type="submit"
              className="btn btn--primary btn--lg btn--block"
              disabled={submitting}
            >
              {submitting ? <span className="btn__spinner" aria-hidden="true" /> : null}
              {submitting ? "Checking token…" : "Unlock console"}
              {!submitting ? <ArrowRight aria-hidden="true" /> : null}
            </button>
          </form>

          <div className="auth-hint">
            <p>
              Create or manage tokens from the CLI: <code>trellis tokens add console</code> (use{" "}
              <code>--admin</code> for key and token management).
            </p>
          </div>

          <div className="auth-cli-hint">
            <span className="muted">Use from an agent instead?</span>
            <code>trellis mcp-stdio</code>
            <CopyButton
              value="trellis mcp-stdio"
              label="Copy stdio command"
              className="auth-copy"
            />
          </div>
        </div>
      </main>
    </div>
  );
}
