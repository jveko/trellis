import { useRef, useState, type KeyboardEvent } from "react";
import { useForm } from "@tanstack/react-form";
import { useMutation } from "@tanstack/react-query";
import {
  AlertTriangle,
  ArrowUpRight,
  BookOpenText,
  CheckCircle2,
  ChevronRight,
  Clock,
  FileText,
  ListChecks,
  ShieldAlert,
} from "lucide-react";
import { api, asApiError, type ApiError } from "../api";
import { useAuth } from "../auth";
import { AnswerCard } from "../components/AnswerCard";
import { ProviderChip } from "../components/Badges";
import { CopyButton } from "../components/CopyButton";
import { ErrorNotice } from "../components/ErrorNotice";
import { SelectField } from "../components/fields";
import { Markdown } from "../components/Markdown";
import type { Citation, ResearchRequest, ResearchResponse, ScrapedPage } from "../types";
import {
  buildCurl,
  cx,
  formatInteger,
  formatMs,
  hostOf,
  monogram,
  pluralize,
  providerTone,
  safeHttpUrl,
  warningLabel,
} from "../utils";

type ResearchFormValues = {
  query: string;
  webResults: string;
  pagesToRead: string;
  pageSize: string;
  strategy: string;
};

const DEFAULT_VALUES: ResearchFormValues = {
  query: "",
  webResults: "5",
  pagesToRead: "3",
  pageSize: "5",
  strategy: "auto",
};

const WEB_RESULT_OPTIONS = [
  { value: "3", label: "3 results" },
  { value: "5", label: "5 results" },
  { value: "10", label: "10 results" },
  { value: "20", label: "20 results" },
];

const SCRAPE_OPTIONS = [
  { value: "1", label: "1 page" },
  { value: "2", label: "2 pages" },
  { value: "3", label: "3 pages" },
  { value: "5", label: "5 pages" },
  { value: "8", label: "8 pages" },
];

const PAGE_SIZE_OPTIONS = [
  { value: "3", label: "3 per page" },
  { value: "5", label: "5 per page" },
  { value: "10", label: "10 per page" },
];

const STRATEGY_OPTIONS = [
  { value: "auto", label: "Auto" },
  { value: "fast", label: "Fast" },
  { value: "balanced", label: "Balanced" },
  { value: "verify", label: "Verify" },
  { value: "deep", label: "Deep" },
];

const RESEARCH_PRESETS = [
  "How does Go profile-guided optimization work?",
  "What changed in the MCP Streamable HTTP transport?",
  "SQLite vs Postgres for analytics workloads",
];

function validateQuery({ value }: { value: string }): string | undefined {
  if (!value.trim()) return "Enter a research question.";
  if (value.trim().length > 2000) return "Keep the question under 2,000 characters.";
  return undefined;
}

function buildResearchRequest(values: ResearchFormValues): ResearchRequest {
  return {
    query: values.query.trim(),
    web_max_results: Number(values.webResults),
    scrape_top_n: Number(values.pagesToRead),
    page_size: Number(values.pageSize),
    strategy: values.strategy,
  };
}

export function ResearchView() {
  const { authRequired } = useAuth();
  const [elapsedMs, setElapsedMs] = useState<number | null>(null);
  const [brief, setBrief] = useState<ResearchResponse | null>(null);
  const [baseRequest, setBaseRequest] = useState<ResearchRequest | null>(null);
  const [moreError, setMoreError] = useState<ApiError | null>(null);
  const startedAt = useRef(0);

  const researchMutation = useMutation({
    mutationFn: (request: ResearchRequest) => api.research(request),
  });
  const moreMutation = useMutation({
    mutationFn: (request: ResearchRequest) => api.research(request),
  });

  async function execute(request: ResearchRequest) {
    setBrief(null);
    setBaseRequest(request);
    setMoreError(null);
    setElapsedMs(null);
    startedAt.current = performance.now();
    try {
      const response = await researchMutation.mutateAsync(request);
      setBrief(response);
      setElapsedMs(performance.now() - startedAt.current);
    } catch {
      setElapsedMs(performance.now() - startedAt.current);
    }
  }

  const form = useForm({
    defaultValues: { ...DEFAULT_VALUES },
    onSubmit: async ({ value }) => {
      await execute(buildResearchRequest(value));
    },
  });

  const error = researchMutation.error ? asApiError(researchMutation.error) : null;
  const isPending = researchMutation.isPending;
  const isContinuing = moreMutation.isPending;
  const hasRun = Boolean(brief || error || isPending);
  const curl = baseRequest
    ? buildCurl(window.location.origin, "/v1/research", baseRequest, authRequired)
    : "";

  async function runPreset(query: string) {
    const values = form.state.values;
    form.setFieldValue("query", query);
    await execute(buildResearchRequest({ ...values, query }));
  }

  async function handleKeyDown(event: KeyboardEvent<HTMLFormElement>) {
    if ((event.metaKey || event.ctrlKey) && event.key === "Enter") {
      event.preventDefault();
      await form.handleSubmit();
    }
  }

  async function loadMore() {
    const cursor = brief?.pagination?.cursor;
    if (!cursor || !baseRequest) return;
    setMoreError(null);
    try {
      const next = await moreMutation.mutateAsync({ query: baseRequest.query, cursor });
      setBrief((current) => {
        if (!current) return next;
        return {
          ...current,
          scraped_pages: [...(current.scraped_pages ?? []), ...(next.scraped_pages ?? [])],
          citations: current.citations ?? next.citations,
          provider_errors: current.provider_errors ?? next.provider_errors,
          evidence: next.evidence ?? current.evidence,
          pagination: next.pagination ?? current.pagination,
        };
      });
    } catch (caught) {
      setMoreError(asApiError(caught));
    }
  }

  return (
    <div className="view research-view">
      <header className={hasRun ? "page-head" : "page-head page-head--feature"}>
        <div>
          <h1>{hasRun ? "Research" : "Research with cited pages."}</h1>
          <p className="page-lead">
            {hasRun
              ? "Review the answer, citations, and extracted source pages. Continue through signed pages without calling providers again."
              : "Ask one question. Trellis searches your providers, reads the top pages, and returns a paginated brief with citations and evidence."}
          </p>
        </div>
      </header>

      <form
        className="composer composer--research panel"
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
                <BookOpenText className="composer__search-icon" aria-hidden="true" />
                <label className="sr-only" htmlFor="research-query">
                  Research question
                </label>
                <input
                  id="research-query"
                  data-primary-input
                  name={field.name}
                  className="composer__input"
                  value={field.state.value}
                  onChange={(event) => field.handleChange(event.target.value)}
                  onBlur={field.handleBlur}
                  placeholder="What do you want to understand?"
                  autoComplete="off"
                  spellCheck={false}
                  aria-invalid={errorMessage ? true : undefined}
                  aria-describedby={errorMessage ? "research-query-error" : "research-query-hint"}
                />
                <span className="composer__shortcut" aria-hidden="true">
                  <kbd className="kbd">⌘K</kbd>
                </span>
                {errorMessage ? (
                  <p className="composer__error field-error" id="research-query-error" role="alert">
                    {errorMessage}
                  </p>
                ) : (
                  <span className="sr-only" id="research-query-hint">
                    Research runs up to 60 seconds.
                  </span>
                )}
              </div>
            );
          }}
        </form.Field>

        <div className="research-options">
          <form.Field name="webResults">
            {(field) => (
              <SelectField field={field} label="Web results" options={WEB_RESULT_OPTIONS} small />
            )}
          </form.Field>
          <form.Field name="pagesToRead">
            {(field) => (
              <SelectField field={field} label="Pages to read" options={SCRAPE_OPTIONS} small />
            )}
          </form.Field>
          <form.Field name="pageSize">
            {(field) => (
              <SelectField field={field} label="Page size" options={PAGE_SIZE_OPTIONS} small />
            )}
          </form.Field>
          <form.Field name="strategy">
            {(field) => (
              <SelectField field={field} label="Strategy" options={STRATEGY_OPTIONS} small />
            )}
          </form.Field>
        </div>

        <div className="composer__bar">
          <p className="composer__strategy-note">
            <Clock aria-hidden="true" width={14} height={14} />
            Research runs up to 60 seconds. Synthesis is not configured; answers and citations come
            from the search provider.
          </p>
          <button type="submit" className="btn btn--primary" disabled={isPending}>
            {isPending ? (
              <span className="btn__spinner" aria-hidden="true" />
            ) : (
              <BookOpenText aria-hidden="true" />
            )}
            {isPending ? "Researching…" : "Start research"}
          </button>
        </div>
      </form>

      {!hasRun ? (
        <div className="search-onboarding">
          <div className="example-row">
            <span className="example-row__label">Try a question</span>
            {RESEARCH_PRESETS.map((query) => (
              <button
                key={query}
                type="button"
                className="example-btn"
                onClick={() => void runPreset(query)}
              >
                <BookOpenText aria-hidden="true" />
                {query}
              </button>
            ))}
          </div>

          <section className="explain-panel panel" aria-labelledby="research-how-title">
            <div className="explain-panel__head">
              <h2 id="research-how-title">What a research run does</h2>
              <p>
                Each brief is built from live provider results and quality-gated page extractions.
              </p>
            </div>
            <ol className="explain-steps">
              <li>
                <span className="explain-steps__num mono">01</span>
                <div>
                  <h3>Search</h3>
                  <p>
                    A provider search runs with answers and citations enabled, using a research-safe
                    strategy.
                  </p>
                </div>
              </li>
              <li>
                <span className="explain-steps__num mono">02</span>
                <div>
                  <h3>Read</h3>
                  <p>
                    The top pages are extracted concurrently and checked for quality and
                    prompt-injection markers.
                  </p>
                </div>
              </li>
              <li>
                <span className="explain-steps__num mono">03</span>
                <div>
                  <h3>Cite and page</h3>
                  <p>
                    Citations, provider errors, and evidence stay attached while pages continue from
                    a signed cursor.
                  </p>
                </div>
              </li>
            </ol>
          </section>
        </div>
      ) : null}

      {isPending ? <ResearchSkeleton /> : null}

      {!isPending && error ? (
        <ErrorNotice
          error={error}
          title="Research could not be completed"
          onRetry={baseRequest ? () => void execute(baseRequest) : undefined}
          retryLabel="Retry research"
        />
      ) : null}

      {!isPending && brief ? (
        <ResearchBrief
          brief={brief}
          elapsedMs={elapsedMs}
          curl={curl}
          morePending={isContinuing}
          moreError={moreError}
          onLoadMore={() => void loadMore()}
        />
      ) : null}
    </div>
  );
}

function ResearchBrief({
  brief,
  elapsedMs,
  curl,
  morePending,
  moreError,
  onLoadMore,
}: {
  brief: ResearchResponse;
  elapsedMs: number | null;
  curl: string;
  morePending: boolean;
  moreError: ApiError | null;
  onLoadMore: () => void;
}) {
  const pages = brief.scraped_pages ?? [];
  const webResults = brief.web_results ?? [];
  const citations = brief.citations ?? [];
  const providerErrors = brief.provider_errors ?? [];
  const evidence = brief.evidence;
  const pagination = brief.pagination;
  const total = pagination?.total ?? pages.length;
  const totalPages =
    pagination && pagination.total
      ? Math.max(1, Math.ceil(pagination.total / pagination.page_size))
      : null;
  const sources: Citation[] =
    citations.length > 0
      ? citations
      : webResults.map((item) => ({ title: item.title, url: item.url, snippet: item.snippet }));
  const canLoadMore = Boolean(pagination?.has_more && pagination.cursor);

  return (
    <div className="result-layout">
      <div className="result-main">
        {brief.answer ? <AnswerCard answer={brief.answer} title="Provider answer" /> : null}

        {evidence?.summary ? (
          <div className="callout callout--info">
            <ListChecks aria-hidden="true" />
            <div className="callout__body">
              <span className="callout__title">Evidence summary</span>
              <span className="callout__detail">{evidence.summary}</span>
            </div>
          </div>
        ) : null}

        <section aria-labelledby="research-pages-title">
          <div className="section-head">
            <h2 id="research-pages-title">Scraped pages</h2>
            <div className="section-head__meta">
              <span>
                {pages.length} of {formatInteger(total)} {total === 1 ? "page" : "pages"}
              </span>
              {elapsedMs !== null ? <span className="mono">{formatMs(elapsedMs)}</span> : null}
            </div>
          </div>

          {pages.length === 0 ? (
            <div className="callout callout--info">
              <div className="callout__body">
                <span className="callout__title">No pages were scraped</span>
                <span className="callout__detail">
                  The search returned sources, but extraction did not produce readable pages. Check
                  provider errors and try again.
                </span>
              </div>
            </div>
          ) : (
            <div className="page-list">
              {pages.map((page, index) => (
                <ScrapedPageCard page={page} index={index} key={`${page.url}-${index}`} />
              ))}
            </div>
          )}

          {pagination ? (
            <div className="pagination-bar panel">
              <div className="pagination-bar__info">
                <span className="pagination-bar__page mono">
                  Page {pagination.page}
                  {totalPages ? ` of ${totalPages}` : ""}
                </span>
                <span className="muted">
                  Showing {pages.length} of {formatInteger(total)} pages
                </span>
              </div>
              {canLoadMore ? (
                <button
                  type="button"
                  className="btn btn--primary btn--sm"
                  onClick={onLoadMore}
                  disabled={morePending}
                >
                  {morePending ? <span className="btn__spinner" aria-hidden="true" /> : null}
                  {morePending ? "Reading next pages…" : "Load next pages"}
                  {!morePending ? <ChevronRight aria-hidden="true" /> : null}
                </button>
              ) : (
                <span className="chip chip--ok">
                  <CheckCircle2 aria-hidden="true" />
                  All pages loaded
                </span>
              )}
            </div>
          ) : null}

          {moreError ? (
            <ErrorNotice
              error={moreError}
              title={
                moreError.status === 410
                  ? "This page link has expired"
                  : "Could not load the next pages"
              }
              compact
              onRetry={canLoadMore ? onLoadMore : undefined}
              retryLabel="Retry page load"
            />
          ) : null}
          {pagination && canLoadMore ? (
            <p className="field-hint pagination-hint">
              Page links stay valid for two minutes after a run and make no new provider calls.
            </p>
          ) : null}
        </section>

        {webResults.length > 0 ? (
          <section aria-labelledby="research-web-title">
            <div className="section-head">
              <h2 id="research-web-title">Search results</h2>
              <div className="section-head__meta">
                <span>{pluralize(webResults.length, "result")}</span>
              </div>
            </div>
            <ol className="web-result-list panel">
              {webResults.map((result, index) => {
                const href = safeHttpUrl(result.url);
                const title = result.title || result.url;
                return (
                  <li className="web-result" key={`${result.url}-${index}`}>
                    <span className="result-rank mono">{String(index + 1).padStart(2, "0")}</span>
                    <div className="web-result__body">
                      <h3 className="web-result__title">
                        {href ? (
                          <a href={href} target="_blank" rel="noopener noreferrer nofollow">
                            {title}
                            <ArrowUpRight aria-hidden="true" />
                          </a>
                        ) : (
                          title
                        )}
                      </h3>
                      <div className="web-result__meta">
                        <span className="truncate">{hostOf(result.url)}</span>
                        {result.provider ? <ProviderChip name={result.provider} /> : null}
                        {result.published ? <span>{result.published}</span> : null}
                      </div>
                      {result.snippet ? (
                        <p className="web-result__snippet">{result.snippet}</p>
                      ) : null}
                    </div>
                  </li>
                );
              })}
            </ol>
          </section>
        ) : null}
      </div>

      <aside className="run-sidebar" aria-label="Research run details">
        <section className="run-card panel">
          <div className="run-card__head">
            <h2>Research run</h2>
            {evidence?.partial ? (
              <span className="chip chip--warn">Partial</span>
            ) : (
              <span className="status-pill status-pill--ok">Complete</span>
            )}
          </div>

          <dl className="run-facts">
            <div>
              <dt>Pages shown</dt>
              <dd className="mono">
                {pages.length} / {formatInteger(total)}
              </dd>
            </div>
            <div>
              <dt>Elapsed</dt>
              <dd className="mono">{elapsedMs !== null ? formatMs(elapsedMs) : "—"}</dd>
            </div>
            <div>
              <dt>Sources</dt>
              <dd className="mono">{sources.length}</dd>
            </div>
            <div>
              <dt>Provider errors</dt>
              <dd className="mono">{providerErrors.length}</dd>
            </div>
          </dl>

          {evidence?.providers_consulted && evidence.providers_consulted.length > 0 ? (
            <div className="run-section">
              <span className="run-card__label">Providers consulted</span>
              <div className="provider-stack">
                {evidence.providers_consulted.map((name) => (
                  <ProviderChip key={name} name={name} />
                ))}
              </div>
            </div>
          ) : null}

          {sources.length > 0 ? (
            <div className="run-section">
              <span className="run-card__label">Citations</span>
              <ol className="source-list">
                {sources.map((source, index) => {
                  const href = safeHttpUrl(source.url);
                  const title = source.title || hostOf(source.url);
                  return (
                    <li key={`${source.url}-${index}`}>
                      <span className="source-list__index mono">{index + 1}</span>
                      <div className="source-list__body">
                        {href ? (
                          <a href={href} target="_blank" rel="noopener noreferrer nofollow">
                            {title}
                          </a>
                        ) : (
                          <span>{title}</span>
                        )}
                        <span className="source-list__host">{hostOf(source.url)}</span>
                      </div>
                    </li>
                  );
                })}
              </ol>
            </div>
          ) : null}

          {providerErrors.length > 0 ? (
            <div className="callout callout--warn run-section">
              <div className="callout__body">
                <span className="callout__title">Partial provider failures</span>
                <div className="provider-error-list">
                  {providerErrors.map((providerError, index) => (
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
            {sources.length > 0 ? (
              <CopyButton
                value={() =>
                  sources
                    .map(
                      (source, index) =>
                        `${index + 1}. ${source.title || hostOf(source.url)} — ${source.url}`,
                    )
                    .join("\n")
                }
                label="Copy citations"
                showLabel
                className="btn--block"
              />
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

function ScrapedPageCard({ page, index }: { page: ScrapedPage; index: number }) {
  const href = safeHttpUrl(page.url);
  const title = page.title || hostOf(page.url);
  const content = page.content ?? "";
  const hasError = Boolean(page.error);
  const warnings = page.warnings ?? [];
  const [open, setOpen] = useState(index === 0);

  return (
    <article className="page-card panel">
      <div className="page-card__head">
        <span
          className={cx("site-mark", providerTone(page.provider ?? hostOf(page.url)))}
          aria-hidden="true"
        >
          {monogram(page.url)}
        </span>
        <div className="page-card__identity">
          <h3 className="page-card__title">
            {href ? (
              <a href={href} target="_blank" rel="noopener noreferrer nofollow">
                {title}
                <ArrowUpRight aria-hidden="true" />
              </a>
            ) : (
              title
            )}
          </h3>
          <span className="page-card__url truncate">{page.url}</span>
          <div className="page-card__meta">
            {page.provider ? <ProviderChip name={page.provider} /> : null}
            {page.truncated ? <span className="chip chip--warn">Truncated</span> : null}
            {content.length > 0 ? (
              <span className="chip chip--outline mono">
                {content.length.toLocaleString()} chars
              </span>
            ) : null}
            {hasError ? (
              <span className="chip chip--danger">{page.error_code || "Extract failed"}</span>
            ) : null}
            {warnings.length > 0 ? (
              <span className="chip chip--warn">
                <ShieldAlert aria-hidden="true" />
                {warnings.length} {warnings.length === 1 ? "warning" : "warnings"}
              </span>
            ) : null}
          </div>
        </div>
      </div>

      {hasError ? (
        <div className="callout callout--error page-card__error">
          <AlertTriangle aria-hidden="true" />
          <div className="callout__body">
            <span className="callout__title">Page extraction failed</span>
            <span className="callout__detail">{page.error_hint || page.error}</span>
            {page.retryable ? (
              <div className="callout__meta">
                <span>Retryable</span>
                {page.retry_after_seconds ? (
                  <span>Retry in {page.retry_after_seconds}s</span>
                ) : null}
              </div>
            ) : null}
          </div>
        </div>
      ) : null}

      {warnings.length > 0 ? (
        <div className="callout callout--warn page-card__warning">
          <ShieldAlert aria-hidden="true" />
          <div className="callout__body">
            <span className="callout__title">Untrusted content warning</span>
            <span className="callout__detail">
              Possible prompt-injection indicators: {warnings.map(warningLabel).join(", ")}.
            </span>
          </div>
        </div>
      ) : null}

      {content ? (
        <details
          className="page-card__content"
          open={open}
          onToggle={(event) => setOpen(event.currentTarget.open)}
        >
          <summary>
            <ChevronRight aria-hidden="true" />
            <span>{open ? "Hide page content" : "Read page content"}</span>
            <span className="page-card__summary-meta mono">
              {content.length.toLocaleString()} chars
            </span>
          </summary>
          <div className="page-card__prose">
            <Markdown baseUrl={page.url} headingBase={4}>
              {content}
            </Markdown>
          </div>
        </details>
      ) : null}

      {!content && !hasError && page.excerpt ? (
        <p className="page-card__excerpt">{page.excerpt}</p>
      ) : null}

      <div className="page-card__actions">
        <CopyButton value={page.url} label="Copy page URL" />
        {content ? <CopyButton value={content} label="Copy page content" showLabel /> : null}
        {href ? (
          <a
            className="btn btn--quiet btn--sm"
            href={href}
            target="_blank"
            rel="noopener noreferrer nofollow"
          >
            <FileText aria-hidden="true" />
            Open page
          </a>
        ) : null}
      </div>
    </article>
  );
}

function ResearchSkeleton() {
  return (
    <div className="result-layout" aria-busy="true" aria-live="polite">
      <span className="sr-only">Searching and reading top pages…</span>
      <div className="result-main">
        <div className="panel skeleton-card">
          <div className="skeleton" style={{ width: 110, height: 18 }} />
          <div className="skeleton" style={{ width: "90%", height: 15 }} />
          <div className="skeleton" style={{ width: "84%", height: 15 }} />
          <div className="skeleton" style={{ width: "62%", height: 15 }} />
        </div>
        {[0, 1].map((item) => (
          <div className="panel skeleton-card" key={item}>
            <div className="skeleton" style={{ width: 40, height: 40, borderRadius: 12 }} />
            <div className="skeleton" style={{ width: "60%", height: 18 }} />
            <div className="skeleton" style={{ width: "35%", height: 14 }} />
            <div className="skeleton" style={{ width: "94%", height: 14 }} />
          </div>
        ))}
      </div>
      <aside className="run-sidebar">
        <div className="panel skeleton-card">
          <div className="skeleton" style={{ width: 100, height: 18 }} />
          <div className="skeleton" style={{ width: "100%", height: 14 }} />
          <div className="skeleton" style={{ width: "78%", height: 14 }} />
        </div>
      </aside>
    </div>
  );
}
