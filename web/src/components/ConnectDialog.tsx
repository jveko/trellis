import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { X } from "lucide-react";
import type { UserRole } from "../types";
import { buildCurl } from "../utils";
import { CopyButton } from "./CopyButton";

type TabId = "mcp" | "rest" | "access";

type ConnectDialogProps = {
  open: boolean;
  onClose: () => void;
  authRequired: boolean;
  hasToken: boolean;
  role: UserRole;
  onForgetToken: () => void;
};

const TABS: Array<{ id: TabId; label: string }> = [
  { id: "mcp", label: "MCP" },
  { id: "rest", label: "REST" },
  { id: "access", label: "Access" },
];

export function ConnectDialog({
  open,
  onClose,
  authRequired,
  hasToken,
  role,
  onForgetToken,
}: ConnectDialogProps) {
  const dialogRef = useRef<HTMLDialogElement>(null);
  const [tab, setTab] = useState<TabId>("mcp");

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    if (open && !dialog.open) {
      setTab("mcp");
      if (typeof dialog.showModal === "function") dialog.showModal();
      else dialog.setAttribute("open", "");
    } else if (!open && dialog.open) {
      dialog.close();
    }
  }, [open]);

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    const handleClose = () => onClose();
    dialog.addEventListener("close", handleClose);
    return () => dialog.removeEventListener("close", handleClose);
  }, [onClose]);

  function closeDialog() {
    dialogRef.current?.close();
    onClose();
  }

  function handleTabKeys(event: KeyboardEvent<HTMLDivElement>) {
    if (event.key !== "ArrowRight" && event.key !== "ArrowLeft") return;
    event.preventDefault();
    const index = TABS.findIndex((item) => item.id === tab);
    const delta = event.key === "ArrowRight" ? 1 : -1;
    const next = TABS[(index + delta + TABS.length) % TABS.length];
    setTab(next.id);
    const tabs = Array.from(
      event.currentTarget.querySelectorAll<HTMLButtonElement>('[role="tab"]'),
    );
    const target = tabs.find((button) => button.dataset.tab === next.id);
    target?.focus();
  }

  const origin = window.location.origin;
  const mcpUrl = `${origin}/mcp`;
  const headersLine = authRequired
    ? ',\n        "headers": { "Authorization": "Bearer <your-token>" }'
    : "";
  const mcpConfig = `{
  "mcpServers": {
    "trellis": {
      "type": "http",
      "url": "${mcpUrl}"${headersLine}
    }
  }
}`;
  const stdioConfig = `{
  "mcpServers": {
    "trellis": {
      "command": "trellis",
      "args": ["mcp-stdio"]
    }
  }
}`;
  const searchCurl = buildCurl(
    origin,
    "/v1/search",
    { query: "Go profile-guided optimization", strategy: "balanced", max_results: 5 },
    authRequired,
  );
  const extractCurl = buildCurl(
    origin,
    "/v1/extract",
    { urls: ["https://go.dev/doc/"], formats: ["markdown"], only_main_content: true },
    authRequired,
  );
  const routeCurl = buildCurl(
    origin,
    "/v1/route",
    { query: "SQLite vs Postgres for analytics", strategy: "verify" },
    authRequired,
  );

  return (
    <dialog
      ref={dialogRef}
      className="modal"
      aria-labelledby="connect-title"
      onClick={(event) => {
        if (event.target === event.currentTarget) closeDialog();
      }}
    >
      <div className="modal__head">
        <div>
          <h2 className="modal__title" id="connect-title">
            Connect to Trellis
          </h2>
          <p className="modal__lead">Use the same instance from MCP clients, agents, or scripts.</p>
        </div>
        <button
          type="button"
          className="icon-btn"
          onClick={closeDialog}
          aria-label="Close connect dialog"
        >
          <X aria-hidden="true" />
        </button>
      </div>

      <div className="modal__body">
        <div className="modal__section">
          <span className="modal__label">Base URL</span>
          <div className="endpoint-row">
            <code>{origin}</code>
            <CopyButton value={origin} label="Copy base URL" />
          </div>
        </div>

        <div
          className="connect-tabs"
          role="tablist"
          aria-label="Connection method"
          onKeyDown={handleTabKeys}
        >
          {TABS.map((item) => (
            <button
              key={item.id}
              type="button"
              role="tab"
              id={`connect-tab-${item.id}`}
              data-tab={item.id}
              aria-selected={tab === item.id}
              aria-controls={`connect-panel-${item.id}`}
              tabIndex={tab === item.id ? 0 : -1}
              className={tab === item.id ? "connect-tab is-active" : "connect-tab"}
              onClick={() => setTab(item.id)}
            >
              {item.label}
            </button>
          ))}
        </div>

        {tab === "mcp" ? (
          <div
            className="connect-panel"
            role="tabpanel"
            id="connect-panel-mcp"
            aria-labelledby="connect-tab-mcp"
            tabIndex={0}
          >
            <div className="modal__section">
              <span className="modal__label">Streamable HTTP endpoint</span>
              <div className="endpoint-row">
                <code>{mcpUrl}</code>
                <CopyButton value={mcpUrl} label="Copy MCP URL" />
              </div>
              <p className="modal__help">
                Stateless MCP over HTTP with JSON responses. Exposes search, extract_url, research,
                trellis_map, and trellis_health.
              </p>
            </div>
            <CodeBlock label="MCP client config" code={mcpConfig} />
            <div className="modal__section">
              <span className="modal__label">Local stdio transport</span>
              <CodeBlock label="mcp-stdio config" code={stdioConfig} />
              <p className="modal__help">
                Requires the trellis binary on PATH and provider keys available in its environment.
              </p>
            </div>
          </div>
        ) : null}

        {tab === "rest" ? (
          <div
            className="connect-panel"
            role="tabpanel"
            id="connect-panel-rest"
            aria-labelledby="connect-tab-rest"
            tabIndex={0}
          >
            <div className="modal__section">
              <span className="modal__label">Search</span>
              <CodeBlock label="POST /v1/search" code={searchCurl} />
            </div>
            <div className="modal__section">
              <span className="modal__label">Extract</span>
              <CodeBlock label="POST /v1/extract" code={extractCurl} />
            </div>
            <div className="modal__section">
              <span className="modal__label">Explain a route</span>
              <CodeBlock label="POST /v1/route" code={routeCurl} />
            </div>
            {authRequired ? (
              <p className="modal__help">
                Replace <code>&lt;token&gt;</code> with a value from <code>trellis tokens add</code>
                .
              </p>
            ) : (
              <p className="modal__help">
                Authentication is off for this instance, so requests do not need a token.
              </p>
            )}
          </div>
        ) : null}

        {tab === "access" ? (
          <div
            className="connect-panel"
            role="tabpanel"
            id="connect-panel-access"
            aria-labelledby="connect-tab-access"
            tabIndex={0}
          >
            {authRequired ? (
              <>
                <div className="callout callout--info">
                  <div className="callout__body">
                    <span className="callout__title">Token access is required</span>
                    <span className="callout__detail">
                      {hasToken
                        ? "This browser holds an API token and sends it with every console request."
                        : "No token is stored in this browser."}
                    </span>
                    {hasToken && role ? (
                      <div className="connect-access-role">
                        {role === "admin" ? (
                          <span className="chip chip--accent">Admin token</span>
                        ) : (
                          <span className="chip">Standard token</span>
                        )}
                      </div>
                    ) : null}
                  </div>
                </div>
                <p className="modal__help">
                  The console stores the token in localStorage under <code>trellis.token</code>.
                  Create or revoke tokens with <code>trellis tokens list</code> and{" "}
                  <code>trellis tokens add</code> (use{" "}
                  <code>trellis tokens add --admin &lt;name&gt;</code> for an admin token, or manage
                  them in the console under API tokens).
                </p>
                {hasToken ? (
                  <div>
                    <button
                      type="button"
                      className="btn btn--danger btn--sm"
                      onClick={onForgetToken}
                    >
                      Forget token in this browser
                    </button>
                  </div>
                ) : null}
              </>
            ) : (
              <>
                <div className="callout callout--ok">
                  <div className="callout__body">
                    <span className="callout__title">Authentication is off</span>
                    <span className="callout__detail">
                      This instance accepts API requests without a token. Enable{" "}
                      <code>TRELLIS_REQUIRE_AUTH=true</code> to require tokens for API and console
                      requests.
                    </span>
                    {hasToken ? (
                      <span className="callout__detail">
                        This browser holds an API token and sends it with console requests.
                      </span>
                    ) : null}
                    {hasToken && role ? (
                      <div className="connect-access-role">
                        {role === "admin" ? (
                          <span className="chip chip--accent">Admin token</span>
                        ) : (
                          <span className="chip">Standard token</span>
                        )}
                      </div>
                    ) : null}
                  </div>
                </div>
                <p className="modal__help">
                  {role === "admin" ? (
                    <>
                      The console stores the token in localStorage under <code>trellis.token</code>.
                      This admin token can manage provider keys and API tokens from the Providers
                      and API tokens pages.
                    </>
                  ) : (
                    <>
                      {role === "standard"
                        ? "The stored standard token can call the API but not manage keys or tokens. "
                        : ""}
                      Key and token management still needs an admin token: create one with{" "}
                      <code>trellis tokens add --admin console</code>, then unlock it on the
                      Providers or API tokens page.
                    </>
                  )}
                </p>
                {hasToken ? (
                  <div>
                    <button
                      type="button"
                      className="btn btn--danger btn--sm"
                      onClick={onForgetToken}
                    >
                      Forget token in this browser
                    </button>
                  </div>
                ) : null}
              </>
            )}
          </div>
        ) : null}
      </div>
    </dialog>
  );
}

function CodeBlock({ label, code }: { label: string; code: string }) {
  return (
    <div className="code-block">
      <div className="code-block__bar">
        <span className="code-block__label">{label}</span>
        <CopyButton value={code} label={`Copy ${label}`} />
      </div>
      <pre tabIndex={0}>
        <code>{code}</code>
      </pre>
    </div>
  );
}
