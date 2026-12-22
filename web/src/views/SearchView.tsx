import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { useForm } from "@tanstack/react-form";
import { useMutation } from "@tanstack/react-query";
import { useNavigate, useSearch } from "@tanstack/react-router";
import {
  ArrowUpRight,
  ChevronRight,
  FileText,
  Layers,
  Search,
  SlidersHorizontal,
  Waypoints,
} from "lucide-react";
import { api, asApiError } from "../api";
import { useAuth } from "../auth";
import { AnswerCard } from "../components/AnswerCard";
import { ProviderChip } from "../components/Badges";
import { CopyButton } from "../components/CopyButton";
import { ErrorNotice } from "../components/ErrorNotice";
import {
  SelectField,
  SegmentedControl,
  TextField,
  ToggleField,
  type SegmentedOption,
} from "../components/fields";
import { Markdown } from "../components/Markdown";
import { useHealth } from "../queries";
import {
  defaultSearchValues,
  QUERY_PRESETS,
  RESULT_COUNT_OPTIONS,
  SEARCH_DEPTH_OPTIONS,
  STRATEGY_OPTIONS,
  TIME_RANGE_OPTIONS,
  MODE_OPTIONS,
  activeFilterCount,
  buildSearchRequest,
  parseStrategy,
  providerSelectOptions,
  strategyDescription,
  validateMaxResults,
  validateQuery,
  type SearchFormValues,
} from "../searchForm";
import type { SearchRequest, SearchResponse } from "../types";
import {
  buildCurl,
  cx,
  formatMs,
  formatScore,
  hostOf,
  monogram,
  providerTone,
  safeHttpUrl,
  uniqueProviders,
} from "../utils";

const STRATEGY_SEGMENTS: SegmentedOption[] = STRATEGY_OPTIONS.map((item) => ({
  value: item.value,
  label: item.label,
  title: item.description,
}));

export function SearchView() {
  const navigate = useNavigate();
  const search = useSearch({ from: "/search" });
  const { authRequired } = useAuth();
  const health = useHealth();
  const [optionsOpen, setOptionsOpen] = useState(false);
  const [elapsedMs, setElapsedMs] = useState<number | null>(null);
  const [lastRequest, setLastRequest] = useState<SearchRequest | null>(null);
  const startedAt = useRef(0);
  const seedKey = useRef("");

  const searchMutation = useMutation({
    mutationFn: (request: SearchRequest) => api.search(request),
  });

  async function execute(request: SearchRequest) {
    setLastRequest(request);
    setElapsedMs(null);
    startedAt.current = performance.now();
    try {
      await searchMutation.mutateAsync(request);
    } catch {
      // The mutation error is rendered from searchMutation.error.
    } finally {
      setElapsedMs(performance.now() - startedAt.current);
    }
  }

  const form = useForm({
    defaultValues: { ...defaultSearchValues },
    onSubmit: async ({ value }) => {
      await execute(buildSearchRequest(value));
    },
  });

  function applySearchValues(values: SearchFormValues) {
    form.setFieldValue("query", values.query);
    form.setFieldValue("strategy", values.strategy);
    form.setFieldValue("mode", values.mode);
    form.setFieldValue("provider", values.provider);
    form.setFieldValue("maxResults", values.maxResults);
    form.setFieldValue("includeAnswer", values.includeAnswer);
    form.setFieldValue("includeContent", values.includeContent);
    form.setFieldValue("exactMatch", values.exactMatch);
    form.setFieldValue("forceFresh", values.forceFresh);
    form.setFieldValue("timeRange", values.timeRange);
    form.setFieldValue("country", values.country);
    form.setFieldValue("includeDomains", values.includeDomains);
    form.setFieldValue("excludeDomains", values.excludeDomains);
    form.setFieldValue("fromDate", values.fromDate);
    form.setFieldValue("toDate", values.toDate);
    form.setFieldValue("searchDepth", values.searchDepth);
  }

  useEffect(() => {
    if (!search.q || !search.run) {
      seedKey.current = "";
      return;
    }
    const key = [
      search.q,
      search.strategy,
      search.mode,
      search.provider,
      search.include_content,
    ].join("|");
    if (seedKey.current === key) return;
    seedKey.current = key;
    const next = {
      ...defaultSearchValues,
      query: search.q,
      strategy: parseStrategy(search.strategy),
      mode: search.mode || "auto",
      provider: search.provider || "auto",
      includeContent: Boolean(search.include_content),
    };
    applySearchValues(next);
    void execute(buildSearchRequest(next));
    void navigate({ to: "/search", search: {}, replace: true });
  }, [
    search.q,
    search.run,
    search.strategy,
    search.mode,
    search.provider,
    search.include_content,
    form,
    navigate,
  ]);

  const response = searchMutation.data;
  const error = searchMutation.error ? asApiError(searchMutation.error) : null;
  const isPending = searchMutation.isPending;
  const hasRun = Boolean(response || error || isPending);
  const providerOptions = providerSelectOptions(health.summary.searchProviders);

  function runPreset(query: string) {
    const values = form.state.values;
    form.setFieldValue("query", query);
    void execute(buildSearchRequest({ ...values, query }));
  }

  function clearFilters() {
    const query = form.getFieldValue("query");
    const strategy = form.getFieldValue("strategy");
    applySearchValues({ ...defaultSearchValues, query, strategy });
  }

  function explainRoute(request: SearchRequest) {
    const values = form.state.values;
    void navigate({
      to: "/route",
      search: {
        q: request.query,
        strategy: values.strategy,
        mode: values.mode,
        provider: values.provider,
        include_content: Boolean(values.includeContent),
        run: true,
      },
    });
  }

  function extractUrl(url: string) {
    void navigate({ to: "/extract", search: { url, run: true } });
  }

  async function handleKeyDown(event: KeyboardEvent<HTMLFormElement>) {
    if ((event.metaKey || event.ctrlKey) && event.key === "Enter") {
      event.preventDefault();
      await form.handleSubmit();
    }
  }

  return (
    <div className="view search-view">
      <header className={hasRun ? "page-head" : "page-head page-head--feature"}>
        <div>
          <h1>{hasRun ? "Search" : "Search across every provider."}</h1>
          <p className="page-lead">
            {hasRun
              ? "Query your configured providers, then inspect how the route, ranking, and corroboration came together."
              : "One query fans out to your healthiest search providers. Trellis merges duplicates, counts corroboration, and shows the route it chose."}
          </p>
        </div>
      </header>

      <form
        className="composer panel"
        onSubmit={(event) => {
          event.preventDefault();
          event.stopPropagation();
          void form.handleSubmit();
        }}
        onKeyDown={handleKeyDown}
        noValidate
      >
        <form.Field name="query" validators={{ onChange: validateQuery, onSubmit: validateQuery }}>
          {(field) => {
            const errorText = field.state.meta.errors[0];
            const errorMessage = typeof errorText === "string" ? errorText : "";
            return (
              <div className="composer__input-wrap">
                <Search className="composer__search-icon" aria-hidden="true" />
                <label className="sr-only" htmlFor="search-query">
                  Search query
                </label>
                <input
                  id="search-query"
                  data-primary-input
                  name={field.name}
                  className="composer__input"
                  value={field.state.value}
                  onChange={(event) => field.handleChange(event.target.value)}
                  onBlur={field.handleBlur}
                  placeholder="Ask across the web…"
                  autoComplete="off"
                  spellCheck={false}
                  aria-invalid={errorMessage ? true : undefined}
                  aria-describedby={errorMessage ? "search-query-error" : undefined}
                />
                <span className="composer__shortcut" aria-hidden="true">
                  <kbd className="kbd">⌘K</kbd>
                </span>
                {errorMessage ? (
                  <p className="composer__error field-error" id="search-query-error" role="alert">
                    {errorMessage}
                  </p>
                ) : null}
              </div>
            );
          }}
        </form.Field>

        <div className="composer__bar">
          <form.Field name="strategy">
            {(field) => (
              <SegmentedControl
                options={STRATEGY_SEGMENTS}
                value={field.state.value}
                onChange={(value) => field.handleChange(value)}
                ariaLabel="Search strategy"
              />
            )}
          </form.Field>

          <div className="composer__actions">
            <button
              type="button"
              className="btn btn--ghost"
              aria-expanded={optionsOpen}
              aria-controls="search-options"
              onClick={() => setOptionsOpen((open) => !open)}
            >
              <SlidersHorizontal aria-hidden="true" />
              Options
              <form.Subscribe selector={(state) => activeFilterCount(state.values)}>
                {(count) => (count > 0 ? <span className="count-badge">{count}</span> : null)}
              </form.Subscribe>
            </button>
            <button type="submit" className="btn btn--primary" disabled={isPending}>
              {isPending ? (
                <span className="btn__spinner" aria-hidden="true" />
              ) : (
                <Search aria-hidden="true" />
              )}
              {isPending ? "Searching…" : "Search"}
            </button>
          </div>
        </div>

        <form.Subscribe selector={(state) => state.values.strategy}>
          {(strategy) => (
            <p className="composer__strategy-note">
              <span className="composer__strategy-name">
                {strategy === "auto" ? "Auto" : strategy}
              </span>
              {strategyDescription(strategy)}
            </p>
          )}
        </form.Subscribe>

        {optionsOpen ? (
          <div className="composer__options" id="search-options">
            <div className="form-grid form-grid--3">
              <form.Field name="mode">
                {(field) => <SelectField field={field} label="Mode" options={MODE_OPTIONS} />}
              </form.Field>
              <form.Field name="provider">
                {(field) => (
                  <SelectField
                    field={field}
                    label="Provider"
                    options={providerOptions}
                    hint={
                      health.summary.searchProviders.length === 0
                        ? "No search keys are ready; auto still tries."
                        : undefined
                    }
                  />
                )}
              </form.Field>
              <form.Field
                name="maxResults"
                validators={{ onChange: validateMaxResults, onSubmit: validateMaxResults }}
              >
                {(field) => (
                  <SelectField field={field} label="Results" options={RESULT_COUNT_OPTIONS} />
                )}
              </form.Field>
              <form.Field name="timeRange">
                {(field) => (
                  <SelectField field={field} label="Time range" options={TIME_RANGE_OPTIONS} />
                )}
              </form.Field>
              <form.Field name="country">
                {(field) => (
                  <TextField
                    field={field}
                    label="Country"
                    placeholder="us, de, in…"
                    autoComplete="off"
                  />
                )}
              </form.Field>
              <form.Field name="searchDepth">
                {(field) => (
                  <SelectField field={field} label="Search depth" options={SEARCH_DEPTH_OPTIONS} />
                )}
              </form.Field>
            </div>

            <div className="toggle-grid composer__toggles">
              <form.Field name="includeAnswer">
                {(field) => (
                  <ToggleField
                    field={field}
                    label="Include answer"
                    hint="Ask answer-capable providers for a synthesized answer."
                  />
                )}
              </form.Field>
              <form.Field name="includeContent">
                {(field) => (
                  <ToggleField
                    field={field}
                    label="Include content"
                    hint="Request extracted page text from content-capable providers."
                  />
                )}
              </form.Field>
              <form.Field name="exactMatch">
                {(field) => (
                  <ToggleField
                    field={field}
                    label="Exact phrase"
                    hint="Prefer exact wording matches where supported."
                  />
                )}
              </form.Field>
              <form.Field name="forceFresh">
                {(field) => (
                  <ToggleField
                    field={field}
                    label="Fresh results"
                    hint="Bypass provider and service caches."
                  />
                )}
              </form.Field>
            </div>

            <div className="form-grid composer__filters">
              <form.Field name="includeDomains">
                {(field) => (
                  <TextField
                    field={field}
                    label="Include domains"
                    placeholder="example.com, docs.example.org"
                    hint="Comma or newline separated."
                    autoComplete="off"
                  />
                )}
              </form.Field>
              <form.Field name="excludeDomains">
                {(field) => (
                  <TextField
                    field={field}
                    label="Exclude domains"
                    placeholder="pinterest.com, quora.com"
                    hint="Comma or newline separated."
                    autoComplete="off"
                  />
                )}
              </form.Field>
              <form.Field name="fromDate">
                {(field) => <TextField field={field} label="From date" type="date" />}
              </form.Field>
              <form.Field name="toDate">
                {(field) => <TextField field={field} label="To date" type="date" />}
              </form.Field>
            </div>

            <div className="composer__options-foot">
              <p className="field-hint">
                Strategy and provider routing stay explicit. Request fields are sent as JSON to{" "}
                <code>POST /v1/search</code>.
              </p>
              <button type="button" className="btn btn--quiet btn--sm" onClick={clearFilters}>
                Reset options
              </button>
            </div>
          </div>
        ) : null}
      </form>

      {!hasRun ? (
        <div className="search-onboarding">
          <div className="example-row">
            <span className="example-row__label">Try a query</span>
            {QUERY_PRESETS.map((preset) => (
              <button
                key={preset.query}
                type="button"
                className="example-btn"
                onClick={() => runPreset(preset.query)}
              >
                <Search aria-hidden="true" />
                {preset.label}
              </button>
            ))}
          </div>

          <section className="explain-panel panel" aria-labelledby="search-how-title">
            <div className="explain-panel__head">
              <h2 id="search-how-title">How a search becomes one ranked list</h2>
              <p>
                Routing runs first, then provider ranks are fused with reciprocal rank fusion and
                fuzzy dedupe.
              </p>
            </div>
            <ol className="explain-steps">
              <li>
                <span className="explain-steps__num mono">01</span>
                <div>
                  <h3>Route</h3>
                  <p>Intent, strategy, and live health pick a provider or a blend of providers.</p>
                </div>
              </li>
              <li>
                <span className="explain-steps__num mono">02</span>
                <div>
                  <h3>Fuse</h3>
                  <p>Weighted RRF combines result lists; MinHash removes near-duplicate pages.</p>
                </div>
              </li>
              <li>
                <span className="explain-steps__num mono">03</span>
                <div>
                  <h3>Verify</h3>
                  <p>
                    Corroboration shows how many providers returned the same source, and who they
                    were.
                  </p>
                </div>
              </li>
            </ol>
            <div className="explain-providers">
              <span className="explain-providers__label">Ready search providers</span>
              {health.error ? (
                <span className="muted">Provider health unavailable: {health.error.message}</span>
              ) : health.summary.searchProviders.length > 0 ? (
                <div className="explain-providers__list">
                  {health.summary.searchProviders.map((name) => (
                    <ProviderChip key={name} name={name} />
                  ))}
                </div>
              ) : (
                <span className="muted">
                  None yet. Add a provider key in <a href="#/providers">Providers</a>.
                </span>
              )}
            </div>
          </section>
        </div>
      ) : null}

      {isPending ? <SearchSkeleton /> : null}

      {!isPending && error ? (
        <ErrorNotice
          error={error}
          title="Search could not be completed"
          onRetry={lastRequest ? () => void execute(lastRequest) : undefined}
          retryLabel="Retry search"
        />
      ) : null}

      {!isPending && !error && response ? (
        <SearchResults
          response={response}
          elapsedMs={elapsedMs}
          lastRequest={lastRequest}
          authRequired={authRequired}
          onExplainRoute={explainRoute}
          onExtract={extractUrl}
        />
      ) : null}
    </div>
  );
}

function SearchResults({
  response,
  elapsedMs,
  lastRequest,
  authRequired,
  onExplainRoute,
  onExtract,
}: {
  response: SearchResponse;
  elapsedMs: number | null;
  lastRequest: SearchRequest | null;
  authRequired: boolean;
  onExplainRoute: (request: SearchRequest) => void;
  onExtract: (url: string) => void;
}) {
  const results = response.results ?? [];
  const coverage = uniqueProviders(results);
  const maxCoverage = coverage[0]?.count ?? 1;
  const hasAnswer = Boolean(response.answer?.trim());
  const citations = response.citations ?? [];
  const debug = response.route_debug;
  const errors = response.provider_errors ?? [];
  const showAnswerCard = hasAnswer || citations.length > 0;
  const providerUsed = response.provider_used;
  const curl = lastRequest
    ? buildCurl(window.location.origin, "/v1/search", lastRequest, authRequired)
    : "";

  return (
    <div className="result-layout">
      <div className="result-main">
        {showAnswerCard ? (
          <AnswerCard
            title={hasAnswer ? "Answer" : "Provider citations"}
            answer={response.answer}
            citations={citations}
            providerUsed={hasAnswer ? providerUsed : undefined}
            showCitations
          />
        ) : null}

        <section aria-labelledby="search-results-title">
          <div className="section-head">
            <h2 id="search-results-title">Results</h2>
            <div className="section-head__meta">
              <span>
                {results.length} {results.length === 1 ? "result" : "results"}
              </span>
              {elapsedMs !== null ? <span className="mono">{formatMs(elapsedMs)}</span> : null}
            </div>
          </div>

          {results.length === 0 ? (
            <div className="callout callout--info">
              <div className="callout__body">
                <span className="callout__title">No results were returned</span>
                <span className="callout__detail">
                  Try a broader query, switch strategy to fast, or add a provider key in{" "}
                  <a href="#/providers">Providers</a>.
                </span>
              </div>
            </div>
          ) : (
            <ol className="result-list panel">
              {results.map((result, index) => {
                const href = safeHttpUrl(result.url);
                const host = hostOf(result.url);
                const corroboration = result.corroboration ?? 0;
                const corroboratedBy = result.corroborated_by ?? [];
                const title = result.title || result.url;
                return (
                  <li className="result-item" key={`${result.url}-${index}`}>
                    <div className="result-item__meta">
                      <span className="result-rank mono">{String(index + 1).padStart(2, "0")}</span>
                      <span className={cx("site-mark", providerTone(host))} aria-hidden="true">
                        {monogram(result.url)}
                      </span>
                      <span className="result-domain truncate">{host}</span>
                      {result.published ? (
                        <span className="result-meta-item">{result.published}</span>
                      ) : null}
                      {result.author ? (
                        <span className="result-meta-item truncate">{result.author}</span>
                      ) : null}
                      {result.score ? (
                        <span className="result-score mono" title="Fused rank score">
                          {formatScore(result.score)}
                        </span>
                      ) : null}
                    </div>

                    <h3 className="result-title">
                      {href ? (
                        <a href={href} target="_blank" rel="noopener noreferrer nofollow">
                          <span>{title}</span>
                          <ArrowUpRight className="result-title__arrow" aria-hidden="true" />
                        </a>
                      ) : (
                        <span>{title}</span>
                      )}
                    </h3>

                    {result.snippet ? <p className="result-snippet">{result.snippet}</p> : null}

                    {result.content ? (
                      <details className="result-content">
                        <summary>
                          <ChevronRight aria-hidden="true" />
                          Extracted content
                          <span className="result-content__meta mono">
                            {result.content.length.toLocaleString()} chars
                          </span>
                        </summary>
                        <div className="result-content__body">
                          <Markdown baseUrl={result.url} headingBase={4}>
                            {result.content}
                          </Markdown>
                        </div>
                      </details>
                    ) : null}

                    <div className="result-item__foot">
                      <div className="result-item__signals">
                        {result.provider ? <ProviderChip name={result.provider} /> : null}
                        {corroboration >= 2 ? (
                          <span
                            className="corroboration"
                            title={
                              corroboratedBy.length > 0
                                ? `Also returned by ${corroboratedBy.join(", ")}`
                                : undefined
                            }
                          >
                            <Layers aria-hidden="true" />
                            {corroboration} providers agree
                          </span>
                        ) : null}
                        {result.source && result.source !== "web" ? (
                          <span className="chip chip--outline">{result.source}</span>
                        ) : null}
                      </div>
                      <div className="result-item__actions">
                        <CopyButton value={result.url} label="Copy result link" />
                        <button
                          type="button"
                          className="btn btn--quiet btn--sm"
                          onClick={() => onExtract(result.url)}
                        >
                          <FileText aria-hidden="true" />
                          Extract
                        </button>
                      </div>
                    </div>
                  </li>
                );
              })}
            </ol>
          )}
        </section>
      </div>

      <aside className="run-sidebar" aria-label="Search run details">
        <section className="run-card panel">
          <div className="run-card__head">
            <h2>Run details</h2>
            <span className="status-pill status-pill--ok">Complete</span>
          </div>

          <dl className="run-facts">
            <div>
              <dt>Provider route</dt>
              <dd>
                <code className="run-provider">{providerUsed}</code>
              </dd>
            </div>
            <div>
              <dt>Results</dt>
              <dd className="mono">{results.length}</dd>
            </div>
            <div>
              <dt>Elapsed</dt>
              <dd className="mono">{elapsedMs !== null ? formatMs(elapsedMs) : "—"}</dd>
            </div>
            <div>
              <dt>Provider errors</dt>
              <dd className="mono">{errors.length}</dd>
            </div>
            {debug ? (
              <>
                <div>
                  <dt>Intent</dt>
                  <dd>
                    <span className="chip">{debug.intent}</span>
                  </dd>
                </div>
                <div>
                  <dt>Resolved strategy</dt>
                  <dd>
                    <span className="chip">{debug.strategy}</span>
                  </dd>
                </div>
              </>
            ) : null}
          </dl>

          {debug ? (
            <div className="run-decision">
              <span className="run-card__label">Why this route</span>
              <p>{debug.reason}</p>
              {debug.fallback ? <span className="chip chip--warn">Fallback applied</span> : null}
            </div>
          ) : null}

          {coverage.length > 0 ? (
            <div className="run-section">
              <span className="run-card__label">Result coverage</span>
              <ul className="coverage-list">
                {coverage.map((entry) => (
                  <li key={entry.name}>
                    <ProviderChip name={entry.name} />
                    <span className="coverage-bar" aria-hidden="true">
                      <span
                        className="coverage-bar__fill"
                        style={{ width: `${Math.round((entry.count / maxCoverage) * 100)}%` }}
                      />
                    </span>
                    <span className="mono coverage-count">{entry.count}</span>
                  </li>
                ))}
              </ul>
            </div>
          ) : null}

          {errors.length > 0 ? (
            <div className="callout callout--warn run-section">
              <div className="callout__body">
                <span className="callout__title">Partial provider failures</span>
                <div className="provider-error-list">
                  {errors.map((providerError, index) => (
                    <div className="provider-error-row" key={`${providerError.provider}-${index}`}>
                      <strong>{providerError.provider}</strong>
                      <span>
                        {providerError.hint || providerError.message || providerError.error}
                      </span>
                    </div>
                  ))}
                </div>
              </div>
            </div>
          ) : null}

          <div className="run-actions">
            {lastRequest ? (
              <button
                type="button"
                className="btn btn--secondary btn--sm btn--block"
                onClick={() => onExplainRoute(lastRequest)}
              >
                <Waypoints aria-hidden="true" />
                Explain this route
              </button>
            ) : null}
            {curl ? (
              <CopyButton value={curl} label="Copy as cURL" showLabel className="btn--block" />
            ) : null}
          </div>
        </section>
      </aside>
    </div>
  );
}

function SearchSkeleton() {
  return (
    <div className="result-layout" aria-busy="true" aria-live="polite">
      <span className="sr-only">Searching providers and fusing results…</span>
      <div className="result-main">
        <div className="panel skeleton-card">
          <div className="skeleton" style={{ width: 96, height: 18 }} />
          <div className="skeleton" style={{ width: "86%", height: 15 }} />
          <div className="skeleton" style={{ width: "94%", height: 15 }} />
          <div className="skeleton" style={{ width: "68%", height: 15 }} />
        </div>
        <div className="section-head">
          <div className="skeleton" style={{ width: 82, height: 18 }} />
          <div className="skeleton" style={{ width: 110, height: 14 }} />
        </div>
        <div className="panel">
          {[0, 1, 2].map((item) => (
            <div className="result-skeleton" key={item}>
              <div className="skeleton" style={{ width: 180, height: 14 }} />
              <div className="skeleton" style={{ width: "72%", height: 20 }} />
              <div className="skeleton" style={{ width: "95%", height: 14 }} />
              <div className="skeleton" style={{ width: "60%", height: 14 }} />
            </div>
          ))}
        </div>
      </div>
      <aside className="run-sidebar">
        <div className="panel skeleton-card">
          <div className="skeleton" style={{ width: 110, height: 18 }} />
          <div className="skeleton" style={{ width: "100%", height: 42 }} />
          <div className="skeleton" style={{ width: "80%", height: 14 }} />
          <div className="skeleton" style={{ width: "90%", height: 14 }} />
        </div>
      </aside>
    </div>
  );
}
