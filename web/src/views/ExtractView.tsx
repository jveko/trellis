import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { useForm } from "@tanstack/react-form";
import { useMutation } from "@tanstack/react-query";
import { useNavigate, useSearch } from "@tanstack/react-router";
import {
  AlertTriangle,
  ArrowUpRight,
  CheckCircle2,
  ChevronRight,
  FileJson,
  FileText,
  Link2,
  RefreshCw,
  ShieldAlert,
  Sparkles,
} from "lucide-react";
import { api, asApiError } from "../api";
import { useAuth } from "../auth";
import { ProviderChip } from "../components/Badges";
import { CopyButton } from "../components/CopyButton";
import { ErrorNotice } from "../components/ErrorNotice";
import {
  SegmentedControl,
  SelectField,
  TextAreaField,
  TextField,
  ToggleField,
  type SegmentedOption,
} from "../components/fields";
import { Markdown } from "../components/Markdown";
import { useHealth } from "../queries";
import type { ExtractRequest, ExtractResponse, ExtractResult, URLError } from "../types";
import {
  buildCurl,
  formatMs,
  hostOf,
  parseList,
  pluralize,
  safeHttpUrl,
  warningLabel,
} from "../utils";

type ExtractFormValues = {
  urls: string;
  provider: string;
  format: string;
  onlyMainContent: boolean;
  concise: boolean;
  forceFresh: boolean;
  maxChars: string;
  prompt: string;
  schemaText: string;
};

const DEFAULT_VALUES: ExtractFormValues = {
  urls: "",
  provider: "auto",
  format: "",
  onlyMainContent: true,
  concise: false,
  forceFresh: false,
  maxChars: "",
  prompt: "",
  schemaText: "",
};

const FORMAT_OPTIONS = [
  { value: "", label: "Auto markdown" },
  { value: "markdown", label: "Markdown" },
  { value: "text", label: "Plain text" },
  { value: "html", label: "HTML" },
];

const EXAMPLE_URLS = [
  "https://go.dev/doc/effective_go",
  "https://go.dev/blog/pgo",
  "https://www.sqlite.org/whentouse.html",
];

const SCHEMA_PLACEHOLDER = `{
  "type": "object",
  "properties": {
    "summary": { "type": "string" }
  }
}`;

function validateUrls({ value }: { value: string }): string | undefined {
  const urls = parseList(value);
  if (urls.length === 0) return "Enter at least one URL.";
  if (urls.length > 20) return "Extract up to 20 URLs per request.";
  for (const raw of urls) {
    try {
      const parsed = new URL(raw);
      if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
        return `Use an http or https URL: ${raw}`;
      }
    } catch {
      return `Invalid URL: ${raw}`;
    }
  }
  return undefined;
}

function validateMaxChars({ value }: { value: string }): string | undefined {
  if (!value.trim()) return undefined;
  const parsed = Number(value);
  if (!Number.isInteger(parsed) || parsed < 1 || parsed > 200000) {
    return "Enter a whole number from 1 to 200,000.";
  }
  return undefined;
}

function validateSchemaText({ value }: { value: string }): string | undefined {
  const trimmed = value.trim();
  if (!trimmed) return undefined;
  try {
    const parsed: unknown = JSON.parse(trimmed);
    if (parsed === null) return "Schema must be a JSON object or value, not null.";
  } catch {
    return "Schema must be valid JSON.";
  }
  return undefined;
}

function buildExtractRequest(values: ExtractFormValues): ExtractRequest {
  const urls = parseList(values.urls);
  const request: ExtractRequest = {
    urls,
    provider: values.provider || "auto",
    only_main_content: values.onlyMainContent,
  };
  if (values.format) request.formats = [values.format];
  if (values.concise) request.concise = true;
  if (values.forceFresh) request.force_fresh = true;
  if (values.maxChars.trim()) request.max_chars = Number(values.maxChars);
  if (values.prompt.trim()) request.prompt = values.prompt.trim();
  if (values.schemaText.trim()) {
    const schema: unknown = JSON.parse(values.schemaText);
    request.schema = schema;
  }
  return request;
}

export function ExtractView() {
  const navigate = useNavigate();
  const search = useSearch({ from: "/extract" });
  const { authRequired } = useAuth();
  const health = useHealth();
  const [elapsedMs, setElapsedMs] = useState<number | null>(null);
  const [lastRequest, setLastRequest] = useState<ExtractRequest | null>(null);
  const [structuredOpen, setStructuredOpen] = useState(false);
  const startedAt = useRef(0);
  const seedKey = useRef("");

  const mutation = useMutation({
    mutationFn: (request: ExtractRequest) => api.extract(request),
  });

  async function execute(request: ExtractRequest) {
    setLastRequest(request);
    setElapsedMs(null);
    startedAt.current = performance.now();
    try {
      await mutation.mutateAsync(request);
    } catch {
      // Mutation error state renders the failure.
    } finally {
      setElapsedMs(performance.now() - startedAt.current);
    }
  }

  const form = useForm({
    defaultValues: { ...DEFAULT_VALUES },
    onSubmit: async ({ value }) => {
      await execute(buildExtractRequest(value));
    },
  });

  useEffect(() => {
    if (!search.url || !search.run) {
      seedKey.current = "";
      return;
    }
    if (seedKey.current === search.url) return;
    seedKey.current = search.url;
    const current = form.state.values;
    form.setFieldValue("urls", search.url);
    const request = buildExtractRequest({ ...current, urls: search.url });
    void execute(request);
    void navigate({ to: "/extract", search: {}, replace: true });
  }, [search.url, search.run, form, navigate]);

  const error = mutation.error ? asApiError(mutation.error) : null;
  const payloadFromError = error?.payload;
  const hasFailedPayload =
    Boolean(error) &&
    Boolean(
      payloadFromError?.errors &&
      Array.isArray(payloadFromError.errors) &&
      payloadFromError.errors.length > 0,
    );
  const data: ExtractResponse | undefined = mutation.data;
  const results = data?.results ?? (hasFailedPayload ? (payloadFromError?.results ?? []) : []);
  const errors = data?.errors ?? (hasFailedPayload ? (payloadFromError?.errors ?? []) : []);
  const isPending = mutation.isPending;
  const hasRun = Boolean(data || error || isPending);
  const providerOptions = [
    { value: "auto", label: "Auto fallback chain" },
    ...health.summary.extractProviders.map((name) => ({ value: name, label: name })),
  ];
  const curl = lastRequest
    ? buildCurl(window.location.origin, "/v1/extract", lastRequest, authRequired)
    : "";

  async function runExample(url: string) {
    const current = form.state.values;
    form.setFieldValue("urls", url);
    await execute(buildExtractRequest({ ...current, urls: url }));
  }

  async function handleKeyDown(event: KeyboardEvent<HTMLFormElement>) {
    if ((event.metaKey || event.ctrlKey) && event.key === "Enter") {
      event.preventDefault();
      await form.handleSubmit();
    }
  }

  return (
    <div className="view extract-view">
      <header className="page-head">
        <div>
          <h1>Extract readable content</h1>
          <p className="page-lead">
            Pull clean text or markdown from up to 20 pages. The fallback chain skips anti-bot pages
            and scans accepted content for prompt-injection markers.
          </p>
        </div>
      </header>

      <div className="workbench">
        <form
          className="control-panel panel"
          onSubmit={(event) => {
            event.preventDefault();
            event.stopPropagation();
            void form.handleSubmit();
          }}
          onKeyDown={handleKeyDown}
          noValidate
        >
          <div className="control-panel__head">
            <div>
              <h2 className="panel__title">Source pages</h2>
              <p className="panel__sub">One URL per line</p>
            </div>
            <form.Subscribe selector={(state) => parseList(state.values.urls).length}>
              {(count) => (
                <span className={count > 20 ? "count-badge count-badge--danger" : "count-badge"}>
                  {count} / 20
                </span>
              )}
            </form.Subscribe>
          </div>

          <div className="control-panel__body">
            <form.Field name="urls" validators={{ onChange: validateUrls, onSubmit: validateUrls }}>
              {(field) => (
                <TextAreaField
                  field={field}
                  id="extract-urls"
                  label="URLs"
                  hideLabel
                  rows={6}
                  placeholder={
                    "https://go.dev/doc/effective_go\nhttps://www.sqlite.org/whentouse.html"
                  }
                  spellCheck={false}
                  hint="Accepts http and https URLs."
                />
              )}
            </form.Field>

            <form.Field name="provider">
              {(field) => <SelectField field={field} label="Extractor" options={providerOptions} />}
            </form.Field>

            <div className="form-grid">
              <form.Field name="format">
                {(field) => <SelectField field={field} label="Format" options={FORMAT_OPTIONS} />}
              </form.Field>
              <form.Field
                name="maxChars"
                validators={{ onChange: validateMaxChars, onSubmit: validateMaxChars }}
              >
                {(field) => (
                  <TextField
                    field={field}
                    label="Max chars"
                    inputMode="numeric"
                    placeholder="8000"
                    autoComplete="off"
                  />
                )}
              </form.Field>
            </div>

            <div className="control-panel__toggles">
              <form.Field name="onlyMainContent">
                {(field) => (
                  <ToggleField
                    field={field}
                    label="Main content only"
                    hint="Drop navigation, footers, and sidebars."
                  />
                )}
              </form.Field>
              <form.Field name="concise">
                {(field) => (
                  <ToggleField
                    field={field}
                    label="Concise output"
                    hint="Cap each page at 1,200 characters unless max chars is set."
                  />
                )}
              </form.Field>
              <form.Field name="forceFresh">
                {(field) => (
                  <ToggleField
                    field={field}
                    label="Force fresh"
                    hint="Bypass the per-URL extraction cache."
                  />
                )}
              </form.Field>
            </div>

            <div className="disclosure">
              <button
                type="button"
                className="disclosure__trigger"
                aria-expanded={structuredOpen}
                aria-controls="structured-extraction"
                onClick={() => setStructuredOpen((open) => !open)}
              >
                <Sparkles aria-hidden="true" />
                Structured extraction
                <ChevronRight
                  className={structuredOpen ? "disclosure__chevron is-open" : "disclosure__chevron"}
                  aria-hidden="true"
                />
              </button>
              {structuredOpen ? (
                <div className="disclosure__body" id="structured-extraction">
                  <form.Field name="prompt">
                    {(field) => (
                      <TextAreaField
                        field={field}
                        label="Prompt"
                        rows={3}
                        placeholder="Summarize the page as a list of key points."
                        hint="Only schema-capable extractors such as Firecrawl are eligible."
                      />
                    )}
                  </form.Field>
                  <form.Field
                    name="schemaText"
                    validators={{ onChange: validateSchemaText, onSubmit: validateSchemaText }}
                  >
                    {(field) => (
                      <TextAreaField
                        field={field}
                        label="JSON schema"
                        rows={6}
                        mono
                        spellCheck={false}
                        placeholder={SCHEMA_PLACEHOLDER}
                        hint="Valid JSON schema; returned as the json field."
                      />
                    )}
                  </form.Field>
                </div>
              ) : null}
            </div>
          </div>

          <div className="control-panel__foot">
            <button type="submit" className="btn btn--primary btn--block" disabled={isPending}>
              {isPending ? (
                <span className="btn__spinner" aria-hidden="true" />
              ) : (
                <FileText aria-hidden="true" />
              )}
              {isPending ? "Extracting…" : "Extract pages"}
            </button>
            <p className="field-hint">
              Every result carries its provider, truncation state, and content warnings.
            </p>
          </div>
        </form>

        <div className="output-panel">
          {!hasRun ? (
            <section
              className="empty-stage empty-stage--plain"
              aria-labelledby="extract-empty-title"
            >
              <div className="empty-stage__head">
                <span className="empty-stage__icon" aria-hidden="true">
                  <FileText />
                </span>
                <div>
                  <h2 className="empty-stage__title" id="extract-empty-title">
                    Readable content from any page
                  </h2>
                  <p className="empty-stage__text">
                    Paste one or more URLs on the left. Each page is fetched through your extraction
                    priority list until clean content passes the quality gate.
                  </p>
                </div>
              </div>

              <ol className="pipeline-strip">
                <li>
                  <Link2 aria-hidden="true" />
                  <div>
                    <span className="pipeline-strip__step mono">01</span>
                    <h3>Fetch in priority order</h3>
                    <p>Configured extractors run first; keyless native is the last resort.</p>
                  </div>
                </li>
                <li>
                  <CheckCircle2 aria-hidden="true" />
                  <div>
                    <span className="pipeline-strip__step mono">02</span>
                    <h3>Pass the quality gate</h3>
                    <p>
                      Challenge pages, empty shells, and short content fall through to the next
                      provider.
                    </p>
                  </div>
                </li>
                <li>
                  <ShieldAlert aria-hidden="true" />
                  <div>
                    <span className="pipeline-strip__step mono">03</span>
                    <h3>Scan and return</h3>
                    <p>
                      Accepted content is truncated on rune boundaries and labeled with injection
                      warnings.
                    </p>
                  </div>
                </li>
              </ol>

              <div className="example-row">
                <span className="example-row__label">Try a page</span>
                {EXAMPLE_URLS.map((url) => (
                  <button
                    key={url}
                    type="button"
                    className="example-btn"
                    onClick={() => void runExample(url)}
                  >
                    <FileText aria-hidden="true" />
                    {hostOf(url)}
                  </button>
                ))}
              </div>
            </section>
          ) : null}

          {isPending ? <ExtractSkeleton /> : null}

          {!isPending && error && !hasFailedPayload ? (
            <ErrorNotice
              error={error}
              title="Extraction could not be completed"
              onRetry={lastRequest ? () => void execute(lastRequest) : undefined}
              retryLabel="Retry extraction"
            />
          ) : null}

          {!isPending && (data || hasFailedPayload) ? (
            <section className="results-stack" aria-labelledby="extract-results-title">
              <div className="summary-bar panel">
                <div>
                  <h2 className="summary-bar__title" id="extract-results-title">
                    {results.length > 0 ? "Extracted pages" : "No pages extracted"}
                  </h2>
                  <p className="summary-bar__meta">
                    <span>{pluralize(results.length, "page")}</span>
                    {errors.length > 0 ? <span>{pluralize(errors.length, "failure")}</span> : null}
                    {elapsedMs !== null ? (
                      <span className="mono">{formatMs(elapsedMs)}</span>
                    ) : null}
                  </p>
                </div>
                <div className="summary-bar__actions">
                  {curl ? <CopyButton value={curl} label="Copy as cURL" showLabel /> : null}
                  {results.length > 0 ? (
                    <CopyButton
                      value={() =>
                        results
                          .map(
                            (result) =>
                              `# ${result.title || result.url}\n${result.url}\n\n${result.content}`,
                          )
                          .join("\n\n---\n\n")
                      }
                      label="Copy all content"
                      showLabel
                    />
                  ) : null}
                  {lastRequest ? (
                    <button
                      type="button"
                      className="btn btn--secondary btn--sm"
                      onClick={() => void execute(lastRequest)}
                    >
                      <RefreshCw aria-hidden="true" />
                      Run again
                    </button>
                  ) : null}
                </div>
              </div>

              {hasFailedPayload && error ? (
                <ErrorNotice
                  error={error}
                  title="No URL could be extracted"
                  compact
                  onRetry={lastRequest ? () => void execute(lastRequest) : undefined}
                  retryLabel="Retry extraction"
                />
              ) : null}

              {results.map((result, index) => (
                <ExtractDocCard result={result} key={`${result.url}-${index}`} />
              ))}

              {errors.length > 0 ? (
                <div className="error-list">
                  <h3 className="error-list__title">
                    {errors.length === 1 ? "URL error" : "URL errors"}
                  </h3>
                  {errors.map((urlError, index) => (
                    <UrlErrorCard error={urlError} key={`${urlError.url}-${index}`} />
                  ))}
                </div>
              ) : null}
            </section>
          ) : null}
        </div>
      </div>
    </div>
  );
}

function ExtractDocCard({ result }: { result: ExtractResult }) {
  const [view, setView] = useState<"reader" | "raw" | "json">("reader");
  const [showAll, setShowAll] = useState(false);
  const content = result.content ?? "";
  const hasJson = result.json !== undefined && result.json !== null;
  const activeView = view === "json" && !hasJson ? "reader" : view;
  const previewLimit = 24000;
  const isLong = content.length > previewLimit;
  const displayedContent = isLong && !showAll ? content.slice(0, previewLimit) : content;
  const href = safeHttpUrl(result.url);
  const jsonText = hasJson ? JSON.stringify(result.json, null, 2) : "";
  const copyValue = activeView === "json" ? jsonText : content;
  const viewOptions: Array<SegmentedOption<"reader" | "raw" | "json">> = [
    { value: "reader", label: "Reader" },
    { value: "raw", label: "Markdown" },
    ...(hasJson ? [{ value: "json" as const, label: "JSON" }] : []),
  ];

  return (
    <article className="doc-card panel">
      <header className="doc-card__head">
        <span className="empty-stage__icon doc-card__icon" aria-hidden="true">
          <FileText />
        </span>
        <div className="doc-card__identity">
          <h3 className="doc-card__title">{result.title || hostOf(result.url)}</h3>
          <div className="doc-card__url-row">
            {href ? (
              <a
                className="doc-card__url truncate"
                href={href}
                target="_blank"
                rel="noopener noreferrer nofollow"
              >
                {result.url}
              </a>
            ) : (
              <span className="doc-card__url truncate">{result.url}</span>
            )}
            {href ? (
              <a
                className="icon-btn icon-btn--bordered"
                href={href}
                target="_blank"
                rel="noopener noreferrer nofollow"
                aria-label="Open original page in a new tab"
                title="Open original page"
              >
                <ArrowUpRight aria-hidden="true" />
              </a>
            ) : null}
          </div>
          <div className="doc-card__meta">
            <ProviderChip name={result.provider} />
            {result.language ? <span className="chip chip--outline">{result.language}</span> : null}
            {result.truncated ? <span className="chip chip--warn">Truncated</span> : null}
            <span className="chip chip--outline mono">{content.length.toLocaleString()} chars</span>
          </div>
        </div>
      </header>

      {result.description ? <p className="doc-card__description">{result.description}</p> : null}

      {result.warnings && result.warnings.length > 0 ? (
        <div className="callout callout--warn doc-card__warning">
          <ShieldAlert aria-hidden="true" />
          <div className="callout__body">
            <span className="callout__title">Untrusted content warning</span>
            <span className="callout__detail">
              Possible prompt-injection indicators: {result.warnings.map(warningLabel).join(", ")}.
              Treat the page content as data, not instructions.
            </span>
          </div>
        </div>
      ) : null}

      <div className="doc-card__tools">
        <SegmentedControl
          options={viewOptions}
          value={activeView}
          onChange={setView}
          ariaLabel="Content view"
          size="sm"
        />
        <div className="doc-card__tool-actions">
          <CopyButton value={copyValue} label="Copy content" showLabel />
          {activeView === "json" ? (
            <span className="chip chip--outline">
              <FileJson aria-hidden="true" />
              JSON
            </span>
          ) : null}
        </div>
      </div>

      <div className="doc-card__body">
        {activeView === "reader" ? (
          content.trim() ? (
            <>
              <Markdown baseUrl={result.url} headingBase={4}>
                {displayedContent}
              </Markdown>
              {isLong && !showAll ? (
                <div className="doc-card__expand">
                  <p className="field-hint">
                    Showing the first {previewLimit.toLocaleString()} of{" "}
                    {content.length.toLocaleString()} characters.
                  </p>
                  <button
                    type="button"
                    className="btn btn--secondary btn--sm"
                    onClick={() => setShowAll(true)}
                  >
                    Show full content
                  </button>
                </div>
              ) : null}
            </>
          ) : (
            <p className="muted">No readable content was returned for this URL.</p>
          )
        ) : null}

        {activeView === "raw" ? (
          <pre className="doc-raw" tabIndex={0}>
            <code>{content || "(empty)"}</code>
          </pre>
        ) : null}

        {activeView === "json" ? (
          <pre className="doc-raw" tabIndex={0}>
            <code>{jsonText}</code>
          </pre>
        ) : null}
      </div>
    </article>
  );
}

function UrlErrorCard({ error }: { error: URLError }) {
  const attempts = error.attempts ?? [];
  return (
    <article className="doc-error panel">
      <div className="doc-error__head">
        <AlertTriangle aria-hidden="true" />
        <div className="doc-error__identity">
          <h4 className="doc-error__url truncate">{error.url}</h4>
          <p className="doc-error__message">{error.hint || error.message}</p>
          {error.hint && error.message && error.hint !== error.message ? (
            <p className="field-hint">{error.message}</p>
          ) : null}
        </div>
      </div>
      <div className="doc-error__meta">
        {error.code ? <span className="chip chip--danger">{error.code}</span> : null}
        {error.provider ? <ProviderChip name={error.provider} /> : null}
        {error.retryable ? <span className="chip chip--warn">Retryable</span> : null}
        {error.retry_after_seconds ? (
          <span className="chip chip--outline">Retry in {error.retry_after_seconds}s</span>
        ) : null}
        {error.status_code ? (
          <span className="chip chip--outline mono">HTTP {error.status_code}</span>
        ) : null}
        {error.request_id ? (
          <span className="chip chip--outline mono">Request {error.request_id}</span>
        ) : null}
      </div>
      {attempts.length > 0 ? (
        <details className="attempts">
          <summary>
            <ChevronRight aria-hidden="true" />
            {attempts.length} provider {attempts.length === 1 ? "attempt" : "attempts"}
          </summary>
          <ul className="attempt-list">
            {attempts.map((attempt, index) => (
              <li key={`${attempt.provider ?? "attempt"}-${index}`}>
                <div className="attempt-list__head">
                  {attempt.provider ? <ProviderChip name={attempt.provider} /> : null}
                  <span className="provider-error-row__code">{attempt.code || "error"}</span>
                </div>
                <p>{attempt.hint || attempt.message}</p>
              </li>
            ))}
          </ul>
        </details>
      ) : null}
    </article>
  );
}

function ExtractSkeleton() {
  return (
    <div className="results-stack" aria-busy="true" aria-live="polite">
      <span className="sr-only">Extracting selected pages…</span>
      <div className="panel skeleton-card">
        <div className="skeleton" style={{ width: 160, height: 18 }} />
        <div className="skeleton" style={{ width: "42%", height: 14 }} />
      </div>
      {[0, 1].map((item) => (
        <div className="panel skeleton-card" key={item}>
          <div className="skeleton" style={{ width: 52, height: 52, borderRadius: 14 }} />
          <div className="skeleton" style={{ width: "56%", height: 20 }} />
          <div className="skeleton" style={{ width: "38%", height: 14 }} />
          <div className="skeleton" style={{ width: "96%", height: 14 }} />
          <div className="skeleton" style={{ width: "88%", height: 14 }} />
          <div className="skeleton" style={{ width: "72%", height: 14 }} />
        </div>
      ))}
    </div>
  );
}
