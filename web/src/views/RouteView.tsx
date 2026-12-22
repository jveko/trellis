import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { useForm } from "@tanstack/react-form";
import { useMutation } from "@tanstack/react-query";
import { useNavigate, useSearch } from "@tanstack/react-router";
import { ArrowRight, ChevronRight, CircleCheck, CircleX, Search, Waypoints } from "lucide-react";
import { api, asApiError } from "../api";
import { useAuth } from "../auth";
import { ProviderChip, StatusPill } from "../components/Badges";
import { CopyButton } from "../components/CopyButton";
import { ErrorNotice } from "../components/ErrorNotice";
import {
  SegmentedControl,
  SelectField,
  ToggleField,
  type SegmentedOption,
} from "../components/fields";
import { useHealth } from "../queries";
import {
  MODE_OPTIONS,
  parseStrategy,
  strategyDescription,
  STRATEGY_OPTIONS,
  validateQuery,
} from "../searchForm";
import type { ProviderExplanation, RouteExplanation, SearchRequest } from "../types";
import { buildCurl, formatCost, formatMs, truncate } from "../utils";

type RouteFormValues = {
  query: string;
  strategy: string;
  mode: string;
  provider: string;
  includeContent: boolean;
};

const DEFAULT_VALUES: RouteFormValues = {
  query: "",
  strategy: "auto",
  mode: "auto",
  provider: "auto",
  includeContent: false,
};

const ROUTE_PRESETS = [
  "compare sqlite vs postgres",
  "Go profile-guided optimization tutorial",
  "latest MCP specification changes",
];

const STRATEGY_SEGMENTS: SegmentedOption[] = STRATEGY_OPTIONS.map((item) => ({
  value: item.value,
  label: item.label,
  title: item.description,
}));

function buildRouteRequest(values: RouteFormValues): SearchRequest {
  const request: SearchRequest = {
    query: values.query.trim(),
    strategy: values.strategy || "auto",
    mode: values.mode || "auto",
    provider: values.provider || "auto",
  };
  if (values.includeContent) request.include_content = true;
  return request;
}

export function RouteView() {
  const navigate = useNavigate();
  const search = useSearch({ from: "/route" });
  const { authRequired } = useAuth();
  const health = useHealth();
  const [elapsedMs, setElapsedMs] = useState<number | null>(null);
  const [lastRequest, setLastRequest] = useState<SearchRequest | null>(null);
  const startedAt = useRef(0);
  const seedKey = useRef("");

  const mutation = useMutation({
    mutationFn: (request: SearchRequest) => api.route(request),
  });

  async function execute(request: SearchRequest) {
    setLastRequest(request);
    setElapsedMs(null);
    startedAt.current = performance.now();
    try {
      await mutation.mutateAsync(request);
    } catch {
      // Rendered from mutation.error.
    } finally {
      setElapsedMs(performance.now() - startedAt.current);
    }
  }

  const form = useForm({
    defaultValues: { ...DEFAULT_VALUES },
    onSubmit: async ({ value }) => {
      await execute(buildRouteRequest(value));
    },
  });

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
    const next: RouteFormValues = {
      query: search.q,
      strategy: parseStrategy(search.strategy),
      mode: search.mode || "auto",
      provider: search.provider || "auto",
      includeContent: Boolean(search.include_content),
    };
    form.setFieldValue("query", next.query);
    form.setFieldValue("strategy", next.strategy);
    form.setFieldValue("mode", next.mode);
    form.setFieldValue("provider", next.provider);
    form.setFieldValue("includeContent", next.includeContent);
    void execute(buildRouteRequest(next));
    void navigate({ to: "/route", search: {}, replace: true });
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

  const providerOptions = [
    { value: "auto", label: "Auto route" },
    ...health.summary.searchProviders.map((name) => ({ value: name, label: name })),
  ];
  const data = mutation.data;
  const error = mutation.error ? asApiError(mutation.error) : null;
  const isPending = mutation.isPending;
  const hasRun = Boolean(data || error || isPending);
  const curl = lastRequest
    ? buildCurl(window.location.origin, "/v1/route", lastRequest, authRequired)
    : "";

  async function runPreset(query: string) {
    const values = form.state.values;
    form.setFieldValue("query", query);
    await execute(buildRouteRequest({ ...values, query }));
  }

  async function handleKeyDown(event: KeyboardEvent<HTMLFormElement>) {
    if ((event.metaKey || event.ctrlKey) && event.key === "Enter") {
      event.preventDefault();
      await form.handleSubmit();
    }
  }

  function runSearch(explanation: RouteExplanation) {
    const values = form.state.values;
    void navigate({
      to: "/search",
      search: {
        q: explanation.query,
        strategy: parseStrategy(explanation.strategy),
        mode: values.mode,
        provider: values.provider,
        include_content: explanation.include_content,
        run: true,
      },
    });
  }

  return (
    <div className="view route-view">
      <header className={hasRun ? "page-head" : "page-head page-head--feature"}>
        <div>
          <h1>{hasRun ? "Route" : "See how a query will route."}</h1>
          <p className="page-lead">
            {hasRun
              ? "Inspect the resolved provider, eligibility, health, circuit state, weight, and cost for this request."
              : "Explain Trellis routing before spending a provider call. The explanation resolves intent, strategy, and provider eligibility without touching providers or caches."}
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
                <Waypoints className="composer__search-icon" aria-hidden="true" />
                <label className="sr-only" htmlFor="route-query">
                  Query to route
                </label>
                <input
                  id="route-query"
                  data-primary-input
                  name={field.name}
                  className="composer__input"
                  value={field.state.value}
                  onChange={(event) => field.handleChange(event.target.value)}
                  onBlur={field.handleBlur}
                  placeholder="Enter a query to explain its route…"
                  autoComplete="off"
                  spellCheck={false}
                  aria-invalid={errorMessage ? true : undefined}
                  aria-describedby={errorMessage ? "route-query-error" : undefined}
                />
                <span className="composer__shortcut" aria-hidden="true">
                  <kbd className="kbd">⌘K</kbd>
                </span>
                {errorMessage ? (
                  <p className="composer__error field-error" id="route-query-error" role="alert">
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
            <button type="submit" className="btn btn--primary" disabled={isPending}>
              {isPending ? (
                <span className="btn__spinner" aria-hidden="true" />
              ) : (
                <Waypoints aria-hidden="true" />
              )}
              {isPending ? "Resolving…" : "Explain route"}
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

        <div className="form-grid form-grid--3 route-options">
          <form.Field name="mode">
            {(field) => <SelectField field={field} label="Mode" options={MODE_OPTIONS} />}
          </form.Field>
          <form.Field name="provider">
            {(field) => <SelectField field={field} label="Provider" options={providerOptions} />}
          </form.Field>
          <form.Field name="includeContent">
            {(field) => (
              <ToggleField
                field={field}
                label="Include content"
                hint="Route through a content-capable provider where possible."
              />
            )}
          </form.Field>
        </div>
      </form>

      {!hasRun ? (
        <div className="search-onboarding">
          <div className="example-row">
            <span className="example-row__label">Try a query</span>
            {ROUTE_PRESETS.map((query) => (
              <button
                key={query}
                type="button"
                className="example-btn"
                onClick={() => void runPreset(query)}
              >
                <Waypoints aria-hidden="true" />
                {query}
              </button>
            ))}
          </div>

          <section className="explain-panel panel" aria-labelledby="route-how-title">
            <div className="explain-panel__head">
              <h2 id="route-how-title">How routing resolves</h2>
              <p>No provider keys are consumed and no cache entries are read or written.</p>
            </div>
            <ol className="explain-steps">
              <li>
                <span className="explain-steps__num mono">01</span>
                <div>
                  <h3>Resolve intent and strategy</h3>
                  <p>
                    Mode overrides and query patterns pick an intent; explicit strategy always wins.
                  </p>
                </div>
              </li>
              <li>
                <span className="explain-steps__num mono">02</span>
                <div>
                  <h3>Apply precedence</h3>
                  <p>
                    Max, explicit provider, explicit fan-out, content gates, then first healthy
                    provider in priority order.
                  </p>
                </div>
              </li>
              <li>
                <span className="explain-steps__num mono">03</span>
                <div>
                  <h3>Inspect every candidate</h3>
                  <p>
                    See eligibility, capabilities, health score, circuit state, fusion weight, and
                    informational cost.
                  </p>
                </div>
              </li>
            </ol>
          </section>
        </div>
      ) : null}

      {isPending ? <RouteSkeleton /> : null}

      {!isPending && error ? (
        <ErrorNotice
          error={error}
          title="Route could not be explained"
          onRetry={lastRequest ? () => void execute(lastRequest) : undefined}
          retryLabel="Retry route"
        />
      ) : null}

      {!isPending && data ? (
        <RouteResult explanation={data} elapsedMs={elapsedMs} curl={curl} onRunSearch={runSearch} />
      ) : null}
    </div>
  );
}

function RouteResult({
  explanation,
  elapsedMs,
  curl,
  onRunSearch,
}: {
  explanation: RouteExplanation;
  elapsedMs: number | null;
  curl: string;
  onRunSearch: (explanation: RouteExplanation) => void;
}) {
  const providers = explanation.providers ?? [];
  const eligibleCount = providers.filter((provider) => provider.eligible).length;
  return (
    <div className="results-stack">
      <section className="route-summary panel" aria-labelledby="route-resolved-title">
        <div className="route-summary__head">
          <div>
            <span className="run-card__label">Resolved route</span>
            <h2 className="route-summary__provider" id="route-resolved-title">
              {explanation.provider}
            </h2>
            <p className="route-summary__reason">{explanation.reason}</p>
          </div>
          <div className="route-summary__actions">
            <CopyButton
              value={() => JSON.stringify(explanation, null, 2)}
              label="Copy JSON"
              showLabel
            />
            {curl ? <CopyButton value={curl} label="Copy as cURL" showLabel /> : null}
            <button
              type="button"
              className="btn btn--primary btn--sm"
              onClick={() => onRunSearch(explanation)}
            >
              <Search aria-hidden="true" />
              Search with this route
            </button>
          </div>
        </div>

        <ol className="route-trail" aria-label="Route resolution steps">
          <li className="route-trail__item">
            <span className="route-trail__label">Query</span>
            <span className="route-trail__value truncate" title={explanation.query}>
              {truncate(explanation.query, 46)}
            </span>
          </li>
          <li className="route-trail__sep" aria-hidden="true">
            <ArrowRight />
          </li>
          <li className="route-trail__item">
            <span className="route-trail__label">Intent</span>
            <span className="route-trail__value">
              <span className="chip">{explanation.intent}</span>
            </span>
          </li>
          <li className="route-trail__sep" aria-hidden="true">
            <ArrowRight />
          </li>
          <li className="route-trail__item">
            <span className="route-trail__label">Strategy</span>
            <span className="route-trail__value">
              <span className="chip">{explanation.strategy}</span>
            </span>
          </li>
          <li className="route-trail__sep" aria-hidden="true">
            <ArrowRight />
          </li>
          <li className="route-trail__item">
            <span className="route-trail__label">Route</span>
            <span className="route-trail__value">
              <code className="route-trail__provider">{explanation.provider}</code>
            </span>
          </li>
        </ol>

        <div className="route-summary__meta">
          <span
            className={explanation.include_content ? "chip chip--accent" : "chip chip--outline"}
          >
            {explanation.include_content ? "Content enabled" : "Content not requested"}
          </span>
          {elapsedMs !== null ? (
            <span className="chip chip--outline mono">{formatMs(elapsedMs)}</span>
          ) : null}
          {explanation.blend_providers && explanation.blend_providers.length > 0 ? (
            <span className="route-legs">
              <span className="route-legs__label">Blend legs</span>
              {explanation.blend_providers.map((name) => (
                <ProviderChip key={name} name={name} />
              ))}
            </span>
          ) : null}
          {explanation.fallback_chain && explanation.fallback_chain.length > 0 ? (
            <span className="route-legs">
              <span className="route-legs__label">Fallback chain</span>
              {explanation.fallback_chain.map((name, index) => (
                <span className="fallback-step" key={`${name}-${index}`}>
                  {index > 0 ? <ChevronRight aria-hidden="true" /> : null}
                  <span className="chip">{name}</span>
                </span>
              ))}
            </span>
          ) : null}
        </div>
      </section>

      <section className="panel route-candidates" aria-labelledby="route-providers-title">
        <div className="panel__header">
          <div>
            <h2 className="panel__title" id="route-providers-title">
              Provider eligibility
            </h2>
            <p className="panel__sub">
              {eligibleCount} of {providers.length} configured search providers eligible for this
              route. Cost is informational only.
            </p>
          </div>
        </div>
        <div className="table-scroll">
          <table className="route-table">
            <thead>
              <tr>
                <th scope="col">Provider</th>
                <th scope="col">Role</th>
                <th scope="col">Capabilities</th>
                <th scope="col">Health</th>
                <th scope="col">Circuit</th>
                <th scope="col" className="num">
                  Weight
                </th>
                <th scope="col" className="num">
                  Cost / call
                </th>
              </tr>
            </thead>
            <tbody>
              {providers.map((provider) => (
                <RouteProviderRow provider={provider} key={provider.name} />
              ))}
            </tbody>
          </table>
        </div>
        {providers.length === 0 ? (
          <p className="panel__body muted">No configured search providers were returned.</p>
        ) : null}
      </section>
    </div>
  );
}

function RouteProviderRow({ provider }: { provider: ProviderExplanation }) {
  const score = Math.max(0, Math.min(1, provider.health_score));
  const circuit = provider.circuit_state || "closed";
  const circuitTone = circuit === "open" ? "danger" : circuit === "closed" ? "ok" : "warn";
  return (
    <tr className={provider.eligible ? undefined : "is-ineligible"}>
      <td data-label="Provider">
        <span className="route-provider-name">
          <strong>{provider.name}</strong>
          {provider.eligible ? (
            <CircleCheck
              className="route-provider-status route-provider-status--ok"
              aria-label="Eligible"
            />
          ) : (
            <CircleX
              className="route-provider-status route-provider-status--off"
              aria-label="Not eligible"
            />
          )}
        </span>
      </td>
      <td data-label="Role">
        {provider.eligible ? (
          <span className="chip chip--ok">Eligible</span>
        ) : (
          <span className="chip chip--outline">Skipped</span>
        )}
      </td>
      <td data-label="Capabilities">
        <span className="capability-list">
          {provider.search ? <span className="chip">Search</span> : null}
          {provider.extract ? <span className="chip">Extract</span> : null}
          {!provider.search && !provider.extract ? <span className="muted">—</span> : null}
        </span>
      </td>
      <td data-label="Health">
        <div className="health-cell">
          <span className="health-meter" aria-hidden="true">
            <span className="health-meter__fill" style={{ width: `${Math.round(score * 100)}%` }} />
          </span>
          <span className="mono health-cell__value">{score.toFixed(2)}</span>
          {!provider.healthy ? <span className="chip chip--warn">Unhealthy</span> : null}
        </div>
      </td>
      <td data-label="Circuit">
        <StatusPill tone={circuitTone}>{circuit}</StatusPill>
      </td>
      <td data-label="Weight" className="mono num">
        {provider.weight.toFixed(2)}
      </td>
      <td data-label="Cost / call" className="mono num">
        {formatCost(provider.cost_per_call)}
      </td>
    </tr>
  );
}

function RouteSkeleton() {
  return (
    <div className="results-stack" aria-busy="true" aria-live="polite">
      <span className="sr-only">Resolving the route across configured providers…</span>
      <div className="panel skeleton-card">
        <div className="skeleton" style={{ width: 110, height: 14 }} />
        <div className="skeleton" style={{ width: 260, height: 26 }} />
        <div className="skeleton" style={{ width: "62%", height: 15 }} />
        <div className="skeleton" style={{ width: "100%", height: 64, borderRadius: 12 }} />
      </div>
      <div className="panel skeleton-card">
        <div className="skeleton" style={{ width: 180, height: 18 }} />
        {[0, 1, 2, 3].map((item) => (
          <div className="skeleton" style={{ width: "100%", height: 32 }} key={item} />
        ))}
      </div>
    </div>
  );
}
