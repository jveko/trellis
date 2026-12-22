import type { SearchRequest } from "./types";
import { parseList } from "./utils";

export type SearchFormValues = {
  query: string;
  strategy: string;
  mode: string;
  provider: string;
  maxResults: string;
  includeAnswer: boolean;
  includeContent: boolean;
  exactMatch: boolean;
  forceFresh: boolean;
  timeRange: string;
  country: string;
  includeDomains: string;
  excludeDomains: string;
  fromDate: string;
  toDate: string;
  searchDepth: string;
};

export const defaultSearchValues: SearchFormValues = {
  query: "",
  strategy: "auto",
  mode: "auto",
  provider: "auto",
  maxResults: "8",
  includeAnswer: true,
  includeContent: false,
  exactMatch: false,
  forceFresh: false,
  timeRange: "",
  country: "",
  includeDomains: "",
  excludeDomains: "",
  fromDate: "",
  toDate: "",
  searchDepth: "",
};

export const STRATEGY_OPTIONS = [
  { value: "auto", label: "Auto", description: "Picks the strongest route for the query." },
  { value: "fast", label: "Fast", description: "One provider with a sequential fallback chain." },
  {
    value: "balanced",
    label: "Balanced",
    description: "Top two providers fused with RRF and fuzzy dedupe.",
  },
  {
    value: "verify",
    label: "Verify",
    description: "Up to three providers with corroboration counts.",
  },
  {
    value: "deep",
    label: "Deep",
    description: "Balanced blend plus extraction of the top three pages.",
  },
  {
    value: "max",
    label: "Max",
    description: "Every configured provider, corroboration, and content scrape.",
  },
] as const;

export function strategyDescription(strategy: string): string {
  return (
    STRATEGY_OPTIONS.find((item) => item.value === strategy)?.description ??
    STRATEGY_OPTIONS[0].description
  );
}

export const MODE_OPTIONS = [
  { value: "auto", label: "Auto" },
  { value: "web", label: "Web" },
  { value: "news", label: "News" },
  { value: "docs", label: "Docs" },
  { value: "research", label: "Research" },
  { value: "github", label: "GitHub" },
  { value: "pdf", label: "PDF" },
];

export const TIME_RANGE_OPTIONS = [
  { value: "", label: "Any time" },
  { value: "day", label: "Past day" },
  { value: "week", label: "Past week" },
  { value: "month", label: "Past month" },
  { value: "year", label: "Past year" },
];

export const SEARCH_DEPTH_OPTIONS = [
  { value: "", label: "Provider default" },
  { value: "basic", label: "Basic" },
  { value: "advanced", label: "Advanced" },
  { value: "fast", label: "Fast" },
  { value: "ultra-fast", label: "Ultra-fast" },
  { value: "auto", label: "Auto" },
  { value: "lite", label: "Lite" },
  { value: "deep", label: "Deep" },
  { value: "deep-lite", label: "Deep lite" },
  { value: "deep-reasoning", label: "Deep reasoning" },
  { value: "instant", label: "Instant" },
];

export const RESULT_COUNT_OPTIONS = [
  { value: "5", label: "5 results" },
  { value: "8", label: "8 results" },
  { value: "10", label: "10 results" },
  { value: "15", label: "15 results" },
  { value: "20", label: "20 results" },
];

export const QUERY_PRESETS = [
  { label: "Go profile-guided optimization", query: "Go profile-guided optimization" },
  { label: "SQLite vs Postgres for analytics", query: "SQLite vs Postgres for analytics" },
  { label: "MCP Streamable HTTP specification", query: "MCP Streamable HTTP specification" },
];

export const STRATEGY_VALUES = STRATEGY_OPTIONS.map((item) => item.value);

export function parseStrategy(value: string | undefined): string {
  if (value && (STRATEGY_VALUES as readonly string[]).includes(value)) return value;
  return "auto";
}

export function normalizeMaxResults(raw: string): number {
  const parsed = Number.parseInt(raw, 10);
  if (!Number.isFinite(parsed)) return 5;
  return Math.min(20, Math.max(1, parsed));
}

export function buildSearchRequest(values: SearchFormValues): SearchRequest {
  const request: SearchRequest = {
    query: values.query.trim(),
    strategy: values.strategy || "auto",
    mode: values.mode || "auto",
    provider: values.provider || "auto",
    max_results: normalizeMaxResults(values.maxResults),
    include_answer: values.includeAnswer,
  };

  if (values.includeContent) request.include_content = true;
  if (values.exactMatch) request.exact_match = true;
  if (values.forceFresh) request.force_fresh = true;
  if (values.timeRange) request.time_range = values.timeRange;
  if (values.country.trim()) request.country = values.country.trim();
  if (values.searchDepth) request.search_depth = values.searchDepth;
  if (values.fromDate) request.from_date = values.fromDate;
  if (values.toDate) request.to_date = values.toDate;

  const includeDomains = parseList(values.includeDomains);
  if (includeDomains.length > 0) request.include_domains = includeDomains;
  const excludeDomains = parseList(values.excludeDomains);
  if (excludeDomains.length > 0) request.exclude_domains = excludeDomains;

  return request;
}

export function activeFilterCount(values: SearchFormValues): number {
  let count = 0;
  if (values.mode !== "auto") count += 1;
  if (values.provider !== "auto") count += 1;
  if (values.maxResults !== defaultSearchValues.maxResults) count += 1;
  if (!values.includeAnswer) count += 1;
  if (values.includeContent) count += 1;
  if (values.exactMatch) count += 1;
  if (values.forceFresh) count += 1;
  if (values.timeRange) count += 1;
  if (values.country.trim()) count += 1;
  if (values.searchDepth) count += 1;
  if (values.fromDate) count += 1;
  if (values.toDate) count += 1;
  if (parseList(values.includeDomains).length > 0) count += 1;
  if (parseList(values.excludeDomains).length > 0) count += 1;
  return count;
}

export function validateQuery({ value }: { value: string }): string | undefined {
  if (!value.trim()) return "Enter a query to run.";
  if (value.trim().length > 2000) return "Keep the query under 2,000 characters.";
  return undefined;
}

export function validateMaxResults({ value }: { value: string }): string | undefined {
  if (!value.trim()) return undefined;
  const parsed = Number(value);
  if (!Number.isInteger(parsed) || parsed < 1 || parsed > 20)
    return "Enter a whole number from 1 to 20.";
  return undefined;
}

export function providerSelectOptions(
  providerNames: string[],
): Array<{ value: string; label: string }> {
  return [
    { value: "auto", label: "Auto route" },
    ...providerNames.map((name) => ({ value: name, label: name })),
  ];
}
