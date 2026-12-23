import { Suspense, useCallback, useEffect, useRef, useState, type MouseEvent } from "react";
import { Outlet, useRouter, useRouterState } from "@tanstack/react-router";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Activity,
  BarChart3,
  BookOpenText,
  CircleAlert,
  FileText,
  KeyRound,
  Menu,
  Moon,
  Plug,
  Route as RouteIcon,
  Search,
  ShieldCheck,
  Sun,
  Waypoints,
  X,
} from "lucide-react";
import { getStoredToken, storeToken, UNAUTHORIZED_EVENT } from "../api";
import { AuthProvider } from "../auth";
import {
  healthQueryOptions,
  isCapabilityError,
  isUnauthorizedError,
  meQueryOptions,
  summarizeHealth,
  type HealthSummary,
} from "../queries";
import { applyTheme, resolveInitialTheme, type Theme } from "../theme";
import { isEditableElement, isMacPlatform, cx } from "../utils";
import { AuthGate } from "./AuthGate";
import { BrandLockup } from "./Brand";
import { ConnectDialog } from "./ConnectDialog";

type NavPath =
  | "/search"
  | "/extract"
  | "/research"
  | "/map"
  | "/route"
  | "/providers"
  | "/tokens"
  | "/stats"
  | "/errors";

type NavItem = {
  to: NavPath;
  label: string;
  icon: typeof Search;
  section: "workspace" | "system";
};

const NAV_ITEMS: NavItem[] = [
  { to: "/search", label: "Search", icon: Search, section: "workspace" },
  { to: "/extract", label: "Extract", icon: FileText, section: "workspace" },
  { to: "/research", label: "Research", icon: BookOpenText, section: "workspace" },
  { to: "/map", label: "Map", icon: Waypoints, section: "workspace" },
  { to: "/route", label: "Route", icon: RouteIcon, section: "workspace" },
  { to: "/providers", label: "Providers", icon: Activity, section: "system" },
  { to: "/tokens", label: "API tokens", icon: ShieldCheck, section: "system" },
  { to: "/stats", label: "Stats", icon: BarChart3, section: "system" },
  { to: "/errors", label: "Errors", icon: CircleAlert, section: "system" },
];

const TITLES: Record<string, string> = {
  "/search": "Search",
  "/extract": "Extract",
  "/research": "Research",
  "/map": "Map",
  "/route": "Route",
  "/providers": "Providers",
  "/tokens": "API tokens",
  "/stats": "Request stats",
  "/errors": "Error log",
};

const AUTH_FLAG_KEY = "trellis.auth-required";

function readAuthFlag(): boolean {
  try {
    return window.localStorage.getItem(AUTH_FLAG_KEY) === "1";
  } catch {
    return false;
  }
}

function writeAuthFlag(required: boolean): void {
  try {
    if (required) window.localStorage.setItem(AUTH_FLAG_KEY, "1");
    else window.localStorage.removeItem(AUTH_FLAG_KEY);
  } catch {
    // Non-fatal; the gate still reacts to live 401 responses.
  }
}

export function AppShell() {
  const queryClient = useQueryClient();
  const pathname = useRouterState({ select: (state) => state.location.pathname });
  const [token, setToken] = useState(getStoredToken);
  const [authEpoch, setAuthEpoch] = useState(0);
  const [forcedAuth, setForcedAuth] = useState(false);
  const [authRequired, setAuthRequired] = useState(readAuthFlag);
  const [connectOpen, setConnectOpen] = useState(false);
  const [mobileNavOpen, setMobileNavOpen] = useState(false);
  const [theme, setTheme] = useState<Theme>(() => {
    const attr = document.documentElement.dataset.theme;
    return attr === "light" || attr === "dark" ? attr : resolveInitialTheme();
  });
  const mobileNavRef = useRef<HTMLDialogElement>(null);

  const healthQuery = useQuery(healthQueryOptions(authEpoch));
  const meQuery = useQuery(meQueryOptions(authEpoch));
  const summary = summarizeHealth(healthQuery.data);
  const meCapabilityLost = isCapabilityError(meQuery.error);
  const meRole = meCapabilityLost ? "" : (meQuery.data?.role ?? "");
  const unauthorized =
    forcedAuth ||
    isUnauthorizedError(healthQuery.error) ||
    (authRequired && Boolean(token) && isUnauthorizedError(meQuery.error));
  const meAuthRequired = meCapabilityLost ? undefined : meQuery.data?.auth_required;

  useEffect(() => {
    const onUnauthorized = () => {
      setAuthRequired(true);
      writeAuthFlag(true);
      setForcedAuth(true);
    };
    window.addEventListener(UNAUTHORIZED_EVENT, onUnauthorized);
    return () => window.removeEventListener(UNAUTHORIZED_EVENT, onUnauthorized);
  }, []);

  useEffect(() => {
    if (unauthorized) {
      setAuthRequired(true);
      writeAuthFlag(true);
    }
  }, [unauthorized]);

  useEffect(() => {
    if (meQuery.isSuccess && meAuthRequired !== undefined) {
      setAuthRequired(meAuthRequired);
      writeAuthFlag(meAuthRequired);
    }
  }, [meQuery.isSuccess, meAuthRequired]);

  useEffect(() => {
    if (token && !authRequired && isUnauthorizedError(meQuery.error)) {
      storeToken("");
      setToken("");
      setAuthEpoch((epoch) => epoch + 1);
      queryClient.removeQueries();
    }
  }, [token, authRequired, meQuery.error, queryClient]);

  useEffect(() => {
    if (healthQuery.isSuccess && !token) {
      setAuthRequired(false);
      writeAuthFlag(false);
    }
  }, [healthQuery.isSuccess, token]);

  useEffect(() => {
    document.title = `${TITLES[pathname] ?? "Console"} · Trellis`;
    window.scrollTo(0, 0);
    setMobileNavOpen(false);
  }, [pathname]);

  useEffect(() => {
    const dialog = mobileNavRef.current;
    if (!dialog) return;
    if (mobileNavOpen && !dialog.open) {
      if (typeof dialog.showModal === "function") dialog.showModal();
      else dialog.setAttribute("open", "");
    } else if (!mobileNavOpen && dialog.open) {
      dialog.close();
    }
  }, [mobileNavOpen]);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      const target = event.target instanceof Element ? event.target : null;
      const mod = event.metaKey || event.ctrlKey;
      if (mod && event.key.toLowerCase() === "k") {
        event.preventDefault();
        const input = document.querySelector<HTMLElement>("[data-primary-input]");
        input?.focus();
        if (input instanceof HTMLInputElement || input instanceof HTMLTextAreaElement)
          input.select();
        return;
      }
      if (!mod && event.key === "/" && !isEditableElement(target)) {
        const input = document.querySelector<HTMLElement>("[data-primary-input]");
        if (input) {
          event.preventDefault();
          input.focus();
        }
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, []);

  const toggleTheme = useCallback(() => {
    setTheme((current) => {
      const next: Theme = current === "dark" ? "light" : "dark";
      applyTheme(next);
      return next;
    });
  }, []);

  const handleUnlock = useCallback(
    (nextToken: string) => {
      storeToken(nextToken);
      setToken(nextToken);
      setForcedAuth(false);
      setAuthRequired(true);
      writeAuthFlag(true);
      setAuthEpoch((epoch) => epoch + 1);
      void queryClient.invalidateQueries();
      queryClient.removeQueries();
    },
    [queryClient],
  );

  const handleReplaceToken = useCallback(
    (nextToken: string) => {
      storeToken(nextToken);
      setToken(nextToken);
      setForcedAuth(false);
      setAuthEpoch((epoch) => epoch + 1);
      queryClient.removeQueries();
    },
    [queryClient],
  );

  const handleForgetToken = useCallback(() => {
    storeToken("");
    setToken("");
    setForcedAuth(false);
    setConnectOpen(false);
    setAuthEpoch((epoch) => epoch + 1);
    queryClient.removeQueries();
    if (authRequired) writeAuthFlag(true);
  }, [authRequired, queryClient]);

  const handleSkip = (event: MouseEvent<HTMLAnchorElement>) => {
    event.preventDefault();
    const main = document.getElementById("main-content");
    main?.focus();
    main?.scrollIntoView({ block: "start" });
  };

  if (unauthorized) {
    return <AuthGate theme={theme} onToggleTheme={toggleTheme} onUnlock={handleUnlock} />;
  }

  if (healthQuery.isPending) {
    return (
      <div className="boot-screen">
        <div className="boot-card">
          <BrandLockup suffix={false} />
          <span className="boot-spinner" aria-hidden="true" />
          <span role="status">Starting console…</span>
        </div>
      </div>
    );
  }

  const healthError = healthQuery.error instanceof Error ? healthQuery.error.message : "";
  const sidebarStatus = statusCopy(summary, healthQuery.isError, healthError);

  const tokenLabel =
    meRole === "admin"
      ? "Admin token"
      : token
        ? "Token set"
        : authRequired
          ? "Token needed"
          : "Open access";
  const tokenTitle =
    meRole === "admin" ? "Token and connection settings · admin" : "Token and connection settings";

  const authValue = {
    token,
    authRequired,
    authEpoch,
    setToken: handleUnlock,
    replaceToken: handleReplaceToken,
    forgetToken: handleForgetToken,
  };

  return (
    <AuthProvider value={authValue}>
      <a className="skip-link" href="#main-content" onClick={handleSkip}>
        Skip to content
      </a>
      <div className="app-shell">
        <aside className="sidebar" aria-label="Sidebar">
          <a href="#/search" className="brand" aria-label="Trellis Console home">
            <BrandLockup />
          </a>
          <NavLinks pathname={pathname} />
          <div className="sidebar-spacer" />
          <ProviderStatusButton
            pathname={pathname}
            summary={summary}
            hasError={healthQuery.isError}
            errorMessage={healthError}
          />
          <button type="button" className="sidebar-connect" onClick={() => setConnectOpen(true)}>
            <Plug aria-hidden="true" />
            Connect
          </button>
          <div className="sidebar-utils">
            <button
              type="button"
              className="sidebar-icon-btn"
              onClick={toggleTheme}
              aria-label={theme === "dark" ? "Switch to light theme" : "Switch to dark theme"}
              title={theme === "dark" ? "Switch to light theme" : "Switch to dark theme"}
            >
              {theme === "dark" ? <Sun aria-hidden="true" /> : <Moon aria-hidden="true" />}
            </button>
            <span className="sidebar-utils__spacer" aria-hidden="true" />
            <button
              type="button"
              className="sidebar-utils__token"
              onClick={() => setConnectOpen(true)}
              title={tokenTitle}
              aria-label={tokenTitle}
            >
              <KeyRound aria-hidden="true" />
              <span>{tokenLabel}</span>
            </button>
          </div>
        </aside>

        <header className="mobile-topbar">
          <a href="#/search" className="brand" aria-label="Trellis Console home">
            <BrandLockup />
          </a>
          <button
            type="button"
            className="mobile-menu-btn"
            onClick={() => setMobileNavOpen(true)}
            aria-label="Open navigation menu"
            aria-haspopup="dialog"
            aria-expanded={mobileNavOpen}
          >
            <Menu aria-hidden="true" />
          </button>
        </header>

        <dialog
          ref={mobileNavRef}
          className="mobile-nav"
          aria-label="Navigation menu"
          onClose={() => setMobileNavOpen(false)}
          onClick={(event) => {
            if (event.target === event.currentTarget) setMobileNavOpen(false);
          }}
        >
          <div className="mobile-nav__head">
            <a
              href="#/search"
              className="brand"
              aria-label="Trellis Console home"
              onClick={() => setMobileNavOpen(false)}
            >
              <BrandLockup />
            </a>
            <button
              type="button"
              className="mobile-nav__close"
              onClick={() => setMobileNavOpen(false)}
              aria-label="Close navigation menu"
            >
              <X aria-hidden="true" />
            </button>
          </div>
          <NavLinks pathname={pathname} onNavigate={() => setMobileNavOpen(false)} />
          <div className="sidebar-spacer" />
          <div className="mobile-nav__foot">
            <ProviderStatusButton
              pathname={pathname}
              summary={summary}
              hasError={healthQuery.isError}
              errorMessage={healthError}
              onNavigate={() => setMobileNavOpen(false)}
            />
            <button
              type="button"
              className="sidebar-connect"
              onClick={() => {
                setMobileNavOpen(false);
                setConnectOpen(true);
              }}
            >
              <Plug aria-hidden="true" />
              Connect
            </button>
            <div className="sidebar-utils">
              <button
                type="button"
                className="sidebar-icon-btn"
                onClick={toggleTheme}
                aria-label={theme === "dark" ? "Switch to light theme" : "Switch to dark theme"}
              >
                {theme === "dark" ? <Sun aria-hidden="true" /> : <Moon aria-hidden="true" />}
              </button>
              <button
                type="button"
                className="sidebar-utils__token"
                onClick={() => {
                  setMobileNavOpen(false);
                  setConnectOpen(true);
                }}
                title={tokenTitle}
                aria-label={tokenTitle}
              >
                <KeyRound aria-hidden="true" />
                <span>{tokenLabel}</span>
              </button>
            </div>
          </div>
        </dialog>

        <div className="main-shell">
          <main id="main-content" className="main-content" tabIndex={-1}>
            <Suspense
              fallback={
                <div className="view-loading" role="status">
                  <span className="boot-spinner" aria-hidden="true" />
                  <span>Loading view…</span>
                </div>
              }
            >
              <Outlet />
            </Suspense>
          </main>
          <footer className="app-footer">
            <span>
              <kbd className="kbd">{isMacPlatform() ? "⌘K" : "Ctrl K"}</kbd> Focus query
              <span aria-hidden="true"> · </span>
              <kbd className="kbd">{isMacPlatform() ? "⌘↵" : "Ctrl ↵"}</kbd> Run active tool
            </span>
            <span>{sidebarStatus.meta}</span>
          </footer>
        </div>
      </div>

      <ConnectDialog
        open={connectOpen}
        onClose={() => setConnectOpen(false)}
        authRequired={authRequired}
        hasToken={Boolean(token)}
        role={meRole}
        onForgetToken={handleForgetToken}
      />
    </AuthProvider>
  );
}

function NavLinks({ pathname, onNavigate }: { pathname: string; onNavigate?: () => void }) {
  const workspace = NAV_ITEMS.filter((item) => item.section === "workspace");
  const system = NAV_ITEMS.filter((item) => item.section === "system");
  return (
    <nav aria-label="Primary navigation">
      <p className="nav-section-label">Workspace</p>
      <ul className="nav-list">
        {workspace.map((item) => (
          <li key={item.to}>
            <NavLink item={item} active={pathname === item.to} onNavigate={onNavigate} />
          </li>
        ))}
      </ul>
      <p className="nav-section-label">System</p>
      <ul className="nav-list">
        {system.map((item) => (
          <li key={item.to}>
            <NavLink item={item} active={pathname === item.to} onNavigate={onNavigate} />
          </li>
        ))}
      </ul>
    </nav>
  );
}

function NavLink({
  item,
  active,
  onNavigate,
}: {
  item: NavItem;
  active: boolean;
  onNavigate?: () => void;
}) {
  const router = useRouter();
  const Icon = item.icon;
  const preload = () => {
    void router.preloadRoute({ to: item.to });
  };
  return (
    <a
      href={`#${item.to}`}
      className="nav-link"
      aria-current={active ? "page" : undefined}
      onClick={onNavigate}
      onMouseEnter={preload}
      onFocus={preload}
    >
      <Icon aria-hidden="true" />
      {item.label}
    </a>
  );
}

function ProviderStatusButton({
  pathname,
  summary,
  hasError,
  errorMessage,
  onNavigate,
}: {
  pathname: string;
  summary: HealthSummary;
  hasError: boolean;
  errorMessage: string;
  onNavigate?: () => void;
}) {
  const copy = statusCopy(summary, hasError, errorMessage);
  return (
    <a
      href="#/providers"
      className={cx("sidebar-status")}
      aria-label={`${copy.title}. ${copy.meta}. View provider health`}
      aria-current={pathname === "/providers" ? "page" : undefined}
      onClick={onNavigate}
    >
      <span className={cx("status-dot", `status-dot--${copy.tone}`)} aria-hidden="true" />
      <span>
        <span className="sidebar-status__title">{copy.title}</span>
        <span className="sidebar-status__meta">{copy.meta}</span>
      </span>
    </a>
  );
}

function statusCopy(
  summary: HealthSummary,
  hasError: boolean,
  errorMessage: string,
): { title: string; meta: string; tone: "ok" | "warn" | "bad" | "idle" } {
  if (hasError) {
    return {
      title: "Server unreachable",
      meta: errorMessage || "Check that Trellis is running",
      tone: "bad",
    };
  }
  if (summary.attentionCount > 0) {
    return {
      title: `${summary.attentionCount} ${summary.attentionCount === 1 ? "provider needs" : "providers need"} attention`,
      meta: `${summary.readyCount} ready · ${summary.configuredCount} configured`,
      tone: "warn",
    };
  }
  if (summary.readyCount === 0) {
    return {
      title: "No providers ready",
      meta: "Add a provider key in Providers",
      tone: "warn",
    };
  }
  return {
    title: "Providers healthy",
    meta: `${summary.readyCount} ready · ${summary.configuredCount} configured`,
    tone: "ok",
  };
}
