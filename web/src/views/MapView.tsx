import { useRef, useState, type KeyboardEvent } from "react";
import { useForm } from "@tanstack/react-form";
import { useMutation } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowUpRight, FileText, Filter, Globe, RefreshCw, Search, Waypoints } from "lucide-react";
import { api, asApiError } from "../api";
import { useAuth } from "../auth";
import { ProviderChip } from "../components/Badges";
import { CopyButton } from "../components/CopyButton";
import { ErrorNotice } from "../components/ErrorNotice";
import { SelectField, TextField, ToggleField } from "../components/fields";
import { useHealth } from "../queries";
import type { MapRequest, MapResponse, MapResult } from "../types";
import { buildCurl, formatMs, hostOf, pathOf, pluralize, safeHttpUrl } from "../utils";

type MapFormValues = {
  url: string;
  query: string;
  provider: string;
  maxResults: string;
  includeSubdomains: boolean;
  forceFresh: boolean;
};

const DEFAULT_VALUES: MapFormValues = {
  url: "",
  query: "",
  provider: "auto",
  maxResults: "25",
  includeSubdomains: false,
  forceFresh: false,
};

const MAX_RESULT_OPTIONS = [
  { value: "10", label: "10 URLs" },
  { value: "25", label: "25 URLs" },
  { value: "50", label: "50 URLs" },
  { value: "100", label: "100 URLs" },
];

const MAP_EXAMPLES = [
  "https://go.dev",
  "https://modelcontextprotocol.io",
  "https://www.sqlite.org",
];

function validateMapUrl({ value }: { value: string }): string | undefined {
  const trimmed = value.trim();
  if (!trimmed) return "Enter a site URL to map.";
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== "http:" && parsed.protocol !== "https:")
      return "Use an http or https URL.";
  } catch {
    return "Enter a valid URL including https://.";
  }
  return undefined;
}

function buildMapRequest(values: MapFormValues): MapRequest {
  const request: MapRequest = {
    url: values.url.trim(),
    provider: values.provider || "auto",
    max_results: Number(values.maxResults),
  };
  if (values.query.trim()) request.query = values.query.trim();
  if (values.includeSubdomains) request.include_subdomains = true;
  if (values.forceFresh) request.force_fresh = true;
  return request;
}

export function MapView() {
  const navigate = useNavigate();
  const { authRequired } = useAuth();
  const health = useHealth();
  const [elapsedMs, setElapsedMs] = useState<number | null>(null);
  const [lastRequest, setLastRequest] = useState<MapRequest | null>(null);
  const [runSeq, setRunSeq] = useState(0);
  const startedAt = useRef(0);

  const mapMutation = useMutation({
    mutationFn: (request: MapRequest) => api.map(request),
  });

  async function execute(request: MapRequest) {
    setLastRequest(request);
    setElapsedMs(null);
    setRunSeq((value) => value + 1);
    startedAt.current = performance.now();
    try {
      await mapMutation.mutateAsync(request);
    } catch {
      // The mutation error is rendered below.
    } finally {
      setElapsedMs(performance.now() - startedAt.current);
    }
  }

  const form = useForm({
    defaultValues: { ...DEFAULT_VALUES },
    onSubmit: async ({ value }) => {
      await execute(buildMapRequest(value));
    },
  });

  const providerOptions = [
    { value: "auto", label: "Auto map provider" },
    ...health.summary.mapProviders.map((name) => ({ value: name, label: name })),
  ];
  const data = mapMutation.data;
  const error = mapMutation.error ? asApiError(mapMutation.error) : null;
  const isPending = mapMutation.isPending;
  const hasRun = Boolean(data || error || isPending);
  const curl = lastRequest
    ? buildCurl(window.location.origin, "/v1/map", lastRequest, authRequired)
    : "";

  async function runExample(url: string) {
    const values = form.state.values;
    form.setFieldValue("url", url);
    await execute(buildMapRequest({ ...values, url }));
  }

  async function handleKeyDown(event: KeyboardEvent<HTMLFormElement>) {
    if ((event.metaKey || event.ctrlKey) && event.key === "Enter") {
      event.preventDefault();
      await form.handleSubmit();
    }
  }

  function extractUrl(url: string) {
    void navigate({ to: "/extract", search: { url, run: true } });
  }

  return (
    <div className="view map-view">
      <header className={hasRun ? "page-head" : "page-head page-head--feature"}>
        <div>
          <h1>{hasRun ? "Map" : "Map every page on a site."}</h1>
          <p className="page-lead">
            {hasRun
              ? "Filter discovered URLs, copy them in bulk, or send any page straight to Extract."
              : "Discover URLs from a domain through Firecrawl or Tavily. Add a query filter, allow subdomains, and cap the list at 100 results."}
          </p>
        </div>
      </header>

      <form
        className="composer composer--map panel"
        onSubmit={(event) => {
          event.preventDefault();
          event.stopPropagation();
          void form.handleSubmit();
        }}
        onKeyDown={handleKeyDown}
        noValidate
      >
        <form.Field name="url" validators={{ onChange: validateMapUrl, onSubmit: validateMapUrl }}>
          {(field) => {
            const errorText = field.state.meta.errors[0];
            const errorMessage = typeof errorText === "string" ? errorText : "";
            return (
              <div className="map-url-row">
                <div className="composer__input-wrap">
                  <Globe className="composer__search-icon" aria-hidden="true" />
                  <label className="sr-only" htmlFor="map-url">
                    Site URL
                  </label>
                  <input
                    id="map-url"
                    data-primary-input
                    name={field.name}
                    className="composer__input"
                    value={field.state.value}
                    onChange={(event) => field.handleChange(event.target.value)}
                    onBlur={field.handleBlur}
                    placeholder="https://example.com"
                    autoComplete="url"
                    inputMode="url"
                    spellCheck={false}
                    aria-invalid={errorMessage ? true : undefined}
                    aria-describedby={errorMessage ? "map-url-error" : undefined}
                  />
                  {errorMessage ? (
                    <p className="composer__error field-error" id="map-url-error" role="alert">
                      {errorMessage}
                    </p>
                  ) : null}
                </div>
                <button
                  type="submit"
                  className="btn btn--primary btn--lg map-submit"
                  disabled={isPending}
                >
                  {isPending ? (
                    <span className="btn__spinner" aria-hidden="true" />
                  ) : (
                    <Waypoints aria-hidden="true" />
                  )}
                  {isPending ? "Mapping…" : "Map site"}
                </button>
              </div>
            );
          }}
        </form.Field>

        <div className="form-grid form-grid--3 map-options">
          <form.Field name="query">
            {(field) => (
              <TextField
                field={field}
                label="Filter query"
                placeholder="docs, pricing, changelog…"
                hint="Optional hint for map providers that support filtering."
                autoComplete="off"
              />
            )}
          </form.Field>
          <form.Field name="provider">
            {(field) => (
              <SelectField
                field={field}
                label="Map provider"
                options={providerOptions}
                hint={
                  health.summary.mapProviders.length === 0
                    ? "Configure Firecrawl or Tavily to map sites."
                    : undefined
                }
              />
            )}
          </form.Field>
          <form.Field name="maxResults">
            {(field) => (
              <SelectField field={field} label="Max results" options={MAX_RESULT_OPTIONS} />
            )}
          </form.Field>
        </div>

        <div className="composer__bar map-options-foot">
          <div className="toggle-grid map-toggles">
            <form.Field name="includeSubdomains">
              {(field) => (
                <ToggleField
                  field={field}
                  label="Include subdomains"
                  hint="Allow URLs outside the root host."
                />
              )}
            </form.Field>
            <form.Field name="forceFresh">
              {(field) => (
                <ToggleField
                  field={field}
                  label="Force fresh"
                  hint="Skip any provider-side map cache."
                />
              )}
            </form.Field>
          </div>
          <p className="field-hint map-foot-hint">
            Uses POST /v1/map and returns discovered URLs with optional titles and descriptions.
          </p>
        </div>
      </form>

      {!hasRun ? (
        <div className="search-onboarding">
          <div className="example-row">
            <span className="example-row__label">Try a site</span>
            {MAP_EXAMPLES.map((url) => (
              <button
                key={url}
                type="button"
                className="example-btn"
                onClick={() => void runExample(url)}
              >
                <Globe aria-hidden="true" />
                {hostOf(url)}
              </button>
            ))}
          </div>

          <section className="explain-panel panel" aria-labelledby="map-how-title">
            <div className="explain-panel__head">
              <h2 id="map-how-title">From domain to URL inventory</h2>
              <p>
                Map runs independently of the extract allowlist and tries every configured map
                provider.
              </p>
            </div>
            <ol className="explain-steps">
              <li>
                <span className="explain-steps__num mono">01</span>
                <div>
                  <h3>Scope</h3>
                  <p>Set the root URL, optional query, subdomain behavior, and result cap.</p>
                </div>
              </li>
              <li>
                <span className="explain-steps__num mono">02</span>
                <div>
                  <h3>Discover</h3>
                  <p>Firecrawl or Tavily walks the site and returns matching URLs with titles.</p>
                </div>
              </li>
              <li>
                <span className="explain-steps__num mono">03</span>
                <div>
                  <h3>Reuse</h3>
                  <p>Filter the list in the browser, copy URLs, or hand any page to Extract.</p>
                </div>
              </li>
            </ol>
          </section>
        </div>
      ) : null}

      {isPending ? <MapSkeleton /> : null}

      {!isPending && error ? (
        <ErrorNotice
          error={error}
          title="Site map could not be built"
          onRetry={lastRequest ? () => void execute(lastRequest) : undefined}
          retryLabel="Retry map"
        />
      ) : null}

      {!isPending && data ? (
        <MapResults
          key={runSeq}
          data={data}
          elapsedMs={elapsedMs}
          curl={curl}
          lastRequest={lastRequest}
          onRetry={lastRequest ? () => void execute(lastRequest) : undefined}
          onExtract={extractUrl}
        />
      ) : null}
    </div>
  );
}

function MapResults({
  data,
  elapsedMs,
  curl,
  lastRequest,
  onRetry,
  onExtract,
}: {
  data: MapResponse;
  elapsedMs: number | null;
  curl: string;
  lastRequest: MapRequest | null;
  onRetry?: () => void;
  onExtract: (url: string) => void;
}) {
  const [filter, setFilter] = useState("");
  const results = data.results ?? [];
  const needle = filter.trim().toLowerCase();
  const filtered = needle
    ? results.filter((item) =>
        `${item.url} ${item.title ?? ""} ${item.description ?? ""}`.toLowerCase().includes(needle),
      )
    : results;
  const allUrls = results.map((item) => item.url).join("\n");

  return (
    <section className="results-stack" aria-labelledby="map-results-title">
      <div className="summary-bar panel">
        <div>
          <h2 className="summary-bar__title" id="map-results-title">
            {hostOf(data.url)}
          </h2>
          <p className="summary-bar__meta">
            <span>{pluralize(results.length, "URL")}</span>
            <ProviderChip name={data.provider} />
            {elapsedMs !== null ? <span className="mono">{formatMs(elapsedMs)}</span> : null}
          </p>
        </div>
        <div className="summary-bar__actions">
          <CopyButton
            value={allUrls}
            label="Copy all URLs"
            showLabel
            disabled={results.length === 0}
          />
          {curl ? <CopyButton value={curl} label="Copy as cURL" showLabel /> : null}
          {lastRequest && onRetry ? (
            <button type="button" className="btn btn--secondary btn--sm" onClick={onRetry}>
              <RefreshCw aria-hidden="true" />
              Run again
            </button>
          ) : null}
        </div>
      </div>

      {results.length === 0 ? (
        <div className="callout callout--info">
          <div className="callout__body">
            <span className="callout__title">No URLs were discovered</span>
            <span className="callout__detail">
              Try a broader root URL, remove the filter query, or check that the site allows
              crawling.
            </span>
          </div>
        </div>
      ) : (
        <>
          <div className="filter-bar">
            <div className="input-affix filter-bar__input">
              <Search aria-hidden="true" />
              <label className="sr-only" htmlFor="map-filter">
                Filter URLs
              </label>
              <input
                id="map-filter"
                className="input input--sm"
                value={filter}
                onChange={(event) => setFilter(event.target.value)}
                placeholder="Filter by URL, title, or description"
                autoComplete="off"
                spellCheck={false}
              />
            </div>
            <span className="filter-bar__count">
              <Filter aria-hidden="true" />
              {filtered.length} of {results.length}
            </span>
          </div>

          {filtered.length === 0 ? (
            <div className="callout callout--info">
              <div className="callout__body">
                <span className="callout__title">No URLs match “{filter.trim()}”</span>
                <span className="callout__detail">
                  Clear the filter to see all {results.length} discovered URLs.
                </span>
              </div>
            </div>
          ) : (
            <ol className="map-list panel">
              {filtered.map((item, index) => (
                <MapRow item={item} key={`${item.url}-${index}`} onExtract={onExtract} />
              ))}
            </ol>
          )}
        </>
      )}
    </section>
  );
}

function MapRow({ item, onExtract }: { item: MapResult; onExtract: (url: string) => void }) {
  const href = safeHttpUrl(item.url);
  const host = hostOf(item.url);
  const path = pathOf(item.url);

  return (
    <li className="map-item">
      <div className="map-item__main">
        <div className="map-item__url-row">
          <span className="map-item__host">{host}</span>
          <span className="map-item__path truncate">{path}</span>
        </div>
        {item.title ? <h3 className="map-item__title">{item.title}</h3> : null}
        {item.description ? <p className="map-item__description">{item.description}</p> : null}
      </div>
      <div className="map-item__actions">
        <CopyButton value={item.url} label="Copy URL" />
        <button
          type="button"
          className="btn btn--quiet btn--sm"
          onClick={() => onExtract(item.url)}
        >
          <FileText aria-hidden="true" />
          Extract
        </button>
        {href ? (
          <a
            className="icon-btn"
            href={href}
            target="_blank"
            rel="noopener noreferrer nofollow"
            aria-label={`Open ${item.url} in a new tab`}
            title="Open page"
          >
            <ArrowUpRight aria-hidden="true" />
          </a>
        ) : null}
      </div>
    </li>
  );
}

function MapSkeleton() {
  return (
    <div className="results-stack" aria-busy="true" aria-live="polite">
      <span className="sr-only">Mapping the site and collecting URLs…</span>
      <div className="panel skeleton-card">
        <div className="skeleton" style={{ width: 160, height: 18 }} />
        <div className="skeleton" style={{ width: "32%", height: 14 }} />
      </div>
      <div className="panel">
        {[0, 1, 2, 3].map((item) => (
          <div className="result-skeleton" key={item}>
            <div className="skeleton" style={{ width: "48%", height: 16 }} />
            <div className="skeleton" style={{ width: "72%", height: 14 }} />
          </div>
        ))}
      </div>
    </div>
  );
}
