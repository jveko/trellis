export type ProviderError = {
  provider: string;
  message?: string;
  error?: string;
  code?: string;
  hint?: string;
  detail?: string;
  retryable?: boolean;
  retry_after_seconds?: number;
  status_code?: number;
  upstream_code?: string;
  request_id?: string;
  param?: string;
  docs_url?: string;
};

export type Attempt = {
  provider?: string;
  message: string;
  error?: string;
  code?: string;
  hint?: string;
  detail?: string;
  retryable?: boolean;
  retry_after_seconds?: number;
  status_code?: number;
  upstream_code?: string;
  request_id?: string;
  param?: string;
  docs_url?: string;
};

export type ErrorPayload = {
  error?: string;
  code?: string;
  message?: string;
  status?: number;
  retryable?: boolean;
  retry_after_seconds?: number;
  hint?: string;
  request_id?: string;
  param?: string;
  docs_url?: string;
  upstream_code?: string;
  provider_errors?: ProviderError[];
  attempts?: Attempt[];
  results?: ExtractResult[];
  errors?: URLError[];
};

export type HealthStatus = {
  name: string;
  configured: boolean;
  available_keys: number;
  status: string;
  health_score?: number;
  circuit_state?: string;
  search?: boolean;
  extract?: boolean;
  last_error?: string;
  last_error_code?: string;
  last_error_at?: string;
  rate_limited_at?: string;
  quota_exhausted_at?: string;
  last_status_code?: number;
  total_requests?: number;
  error_count?: number;
  rate_limit_count?: number;
};

export type HealthResponse = {
  healthy: boolean;
  providers: HealthStatus[];
};

export type SearchResult = {
  title: string;
  url: string;
  snippet?: string;
  content?: string;
  published?: string;
  author?: string;
  score?: number;
  source?: string;
  provider?: string;
  corroboration?: number;
  corroborated_by?: string[];
};

export type Citation = {
  title: string;
  url: string;
  snippet?: string;
  content?: string;
  score?: number;
};

export type RouteDebug = {
  intent: string;
  strategy: string;
  reason: string;
  fallback?: boolean;
};

export type SearchRequest = {
  query: string;
  mode?: string;
  intent?: string;
  strategy?: string;
  provider?: string;
  providers?: string[];
  max_results?: number;
  include_domains?: string[];
  exclude_domains?: string[];
  from_date?: string;
  to_date?: string;
  time_range?: string;
  country?: string;
  exact_match?: boolean;
  search_depth?: string;
  force_fresh?: boolean;
  include_content?: boolean;
  include_answer?: boolean;
  response_format?: string;
};

export type SearchResponse = {
  query: string;
  provider_used: string;
  results: SearchResult[];
  answer?: string;
  citations?: Citation[];
  route_debug?: RouteDebug;
  provider_errors?: ProviderError[];
};

export type ExtractRequest = {
  urls: string[];
  provider?: string;
  providers?: string[];
  max_chars?: number;
  max_total_chars?: number;
  concise?: boolean;
  formats?: string[];
  only_main_content?: boolean;
  force_fresh?: boolean;
  schema?: unknown;
  prompt?: string;
  extraction_depth?: string;
};

export type ExtractResult = {
  url: string;
  title?: string;
  description?: string;
  language?: string;
  content: string;
  json?: unknown;
  truncated?: boolean;
  provider: string;
  warnings?: string[];
};

export type URLError = {
  url: string;
  message: string;
  error: string;
  provider?: string;
  code?: string;
  hint?: string;
  retryable?: boolean;
  retry_after_seconds?: number;
  status_code?: number;
  upstream_code?: string;
  request_id?: string;
  param?: string;
  docs_url?: string;
  attempts?: Attempt[];
};

export type ExtractResponse = {
  results: ExtractResult[];
  errors?: URLError[];
};

export type MapRequest = {
  url: string;
  query?: string;
  provider?: string;
  providers?: string[];
  max_results?: number;
  include_subdomains?: boolean;
  force_fresh?: boolean;
};

export type MapResult = {
  url: string;
  title?: string;
  description?: string;
};

export type MapResponse = {
  url: string;
  provider: string;
  results: MapResult[];
};

export type ResearchRequest = {
  query?: string;
  cursor?: string;
  page_size?: number;
  web_max_results?: number;
  scrape_top_n?: number;
  mode?: string;
  intent?: string;
  strategy?: string;
  include_domains?: string[];
  exclude_domains?: string[];
  from_date?: string;
  to_date?: string;
  synthesize?: boolean;
};

export type ScrapedPage = {
  url: string;
  title?: string;
  content?: string;
  excerpt?: string;
  provider?: string;
  truncated?: boolean;
  warnings?: string[];
  error?: string;
  error_code?: string;
  error_hint?: string;
  retryable?: boolean;
  retry_after_seconds?: number;
};

export type Evidence = {
  summary?: string;
  providers_consulted?: string[];
  partial?: boolean;
};

export type Pagination = {
  page: number;
  page_size: number;
  has_more: boolean;
  total?: number;
  cursor?: string;
};

export type ResearchResponse = {
  query: string;
  web_results: SearchResult[];
  scraped_pages?: ScrapedPage[];
  citations?: Citation[];
  provider_errors?: ProviderError[];
  evidence?: Evidence;
  pagination?: Pagination;
  answer?: string;
};

export type ProviderExplanation = {
  name: string;
  search: boolean;
  extract: boolean;
  healthy: boolean;
  health_score: number;
  circuit_state?: string;
  cost_per_call: number;
  weight: number;
  eligible: boolean;
};

export type RouteExplanation = {
  query: string;
  intent: string;
  strategy: string;
  provider: string;
  reason: string;
  include_content: boolean;
  blend_providers?: string[];
  fallback_chain?: string[];
  providers: ProviderExplanation[];
};

export type UserRole = "" | "admin" | "standard";
export type MeResponse = {
  authenticated: boolean;
  role: UserRole;
  can_manage: boolean;
  auth_required: boolean;
};
export type KeySource = "env" | "managed";
export type KeyView = {
  id: number;
  provider: string;
  label: string;
  masked: string;
  active: boolean;
  available: boolean;
  source: KeySource;
  failure_count: number;
  cooldown_until: string | null;
  created_at: string;
  updated_at: string;
};
export type KeyedProvider = { name: string; env_vars: string[] };
export type KeysResponse = { keys: KeyView[]; providers: KeyedProvider[] };
export type AddKeyRequest = { provider: string; key: string; label?: string };
export type TokenRole = "standard" | "admin";
export type TokenView = {
  id: number;
  name: string;
  role: TokenRole;
  active: boolean;
  source?: KeySource;
  rpm_limit: number;
  daily_limit: number;
  effective_rpm_limit: number;
  effective_daily_limit: number;
  created_at: string;
  updated_at: string;
  last_used_at: string | null;
  is_current: boolean;
};
export type TokenDefaults = { rpm_limit: number; daily_limit: number };
export type TokensResponse = { tokens: TokenView[]; defaults: TokenDefaults };
export type CreateTokenRequest = {
  name: string;
  role?: TokenRole;
  rpm_limit?: number;
  daily_limit?: number;
};
export type CreateTokenResponse = { token: string; token_meta: TokenView };

export type RequestStat = {
  dimension: string;
  name: string;
  requests: number;
  errors: number;
  avg_latency_ms: number;
  p95_latency_ms: number;
  total_cost_usd: number;
  total_bytes: number;
};

export type StatsBreakdown = {
  error_codes: Record<string, number>;
  rate_limited_requests: number;
  provider_errors: number;
};

export type StatsResponse = {
  since: string;
  stats: RequestStat[];
  breakdown: StatsBreakdown;
};

export type RequestLogEntry = {
  id: number;
  timestamp: string;
  request_id: string;
  token_id: number;
  method: string;
  path: string;
  tool: string;
  provider_used: string;
  status: number;
  latency_ms: number;
  bytes_out: number;
  cost_usd: number;
  error: string;
  error_code: string;
  rate_limited: boolean;
  retry_after_seconds: number;
  provider_errors: number;
  provider_error_details: string;
};

export type ErrorsResponse = {
  since: string;
  limit: number;
  entries: RequestLogEntry[];
};
