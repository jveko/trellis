import type {
  AddKeyRequest,
  CreateTokenRequest,
  CreateTokenResponse,
  ErrorPayload,
  ErrorsResponse,
  ExtractRequest,
  ExtractResponse,
  HealthResponse,
  KeyView,
  KeysResponse,
  MapRequest,
  MapResponse,
  MeResponse,
  ResearchRequest,
  ResearchResponse,
  RouteExplanation,
  SearchRequest,
  SearchResponse,
  StatsResponse,
  TokenView,
  TokensResponse,
} from "./types";

export const TOKEN_STORAGE_KEY = "trellis.token";
export const UNAUTHORIZED_EVENT = "trellis:unauthorized";

export function getStoredToken(): string {
  try {
    return window.localStorage.getItem(TOKEN_STORAGE_KEY) ?? "";
  } catch {
    return "";
  }
}

export function storeToken(token: string): void {
  try {
    if (token) {
      window.localStorage.setItem(TOKEN_STORAGE_KEY, token);
    } else {
      window.localStorage.removeItem(TOKEN_STORAGE_KEY);
    }
  } catch {
    // Storage may be unavailable in private or hardened browser modes.
  }
}

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly payload: ErrorPayload;
  readonly retryable: boolean;
  readonly retryAfterSeconds: number;
  readonly hint: string;
  readonly requestId: string;
  readonly providerErrors: ErrorPayload["provider_errors"];
  readonly attempts: ErrorPayload["attempts"];

  constructor(status: number, payload: ErrorPayload, fallbackMessage: string) {
    const message = payload.message?.trim() || fallbackMessage;
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = payload.code || payload.error || "request_failed";
    this.payload = payload;
    this.retryable = Boolean(payload.retryable);
    this.retryAfterSeconds = payload.retry_after_seconds ?? 0;
    this.hint = payload.hint ?? "";
    this.requestId = payload.request_id ?? "";
    this.providerErrors = payload.provider_errors;
    this.attempts = payload.attempts;
  }
}

export function asApiError(error: unknown): ApiError {
  if (error instanceof ApiError) return error;
  if (error instanceof DOMException && error.name === "AbortError") {
    return new ApiError(0, { code: "canceled", message: "Request canceled." }, "Request canceled.");
  }
  const message = error instanceof Error ? error.message : "Request failed.";
  return new ApiError(0, { code: "network_error", message }, message);
}

type RequestOptions = {
  method?: "GET" | "POST" | "PATCH" | "DELETE";
  body?: unknown;
  signal?: AbortSignal;
  tokenOverride?: string;
  silentUnauthorized?: boolean;
  headers?: Record<string, string>;
};

async function request<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const { method = "GET", body, signal, tokenOverride, silentUnauthorized, headers } = options;
  const token = tokenOverride !== undefined ? tokenOverride : getStoredToken();
  const requestHeaders: Record<string, string> = {
    Accept: "application/json",
    ...headers,
  };
  if (body !== undefined) {
    requestHeaders["Content-Type"] = "application/json";
  }
  if (token) {
    requestHeaders.Authorization = `Bearer ${token}`;
  }

  let response: Response;
  try {
    response = await fetch(path, {
      method,
      headers: requestHeaders,
      body: body !== undefined ? JSON.stringify(body) : undefined,
      signal,
    });
  } catch (error) {
    if (error instanceof DOMException && error.name === "AbortError") throw error;
    throw new ApiError(
      0,
      { code: "network_error", message: "Could not reach the Trellis server." },
      "Could not reach the Trellis server.",
    );
  }

  const text = await response.text();
  let payload: unknown = undefined;
  if (text) {
    try {
      payload = JSON.parse(text);
    } catch {
      payload = { message: text.slice(0, 500) };
    }
  }

  if (!response.ok) {
    const errorPayload = (payload && typeof payload === "object" ? payload : {}) as ErrorPayload;
    const fallback = response.statusText || `Request failed with status ${response.status}`;
    if (response.status === 401 && !silentUnauthorized) {
      window.dispatchEvent(new CustomEvent(UNAUTHORIZED_EVENT));
    }
    throw new ApiError(response.status, errorPayload, fallback);
  }

  if (response.status === 204 || text === "") return undefined as T;

  return payload as T;
}

export const api = {
  health: (
    opts: { signal?: AbortSignal; tokenOverride?: string; silentUnauthorized?: boolean } = {},
  ) => request<HealthResponse>("/v1/health", { ...opts }),

  me: (opts: { signal?: AbortSignal; tokenOverride?: string; silentUnauthorized?: boolean } = {}) =>
    request<MeResponse>("/v1/me", {
      ...opts,
      silentUnauthorized: opts.silentUnauthorized ?? true,
    }),

  keys: {
    list: (signal?: AbortSignal) =>
      request<KeysResponse>("/v1/keys", { silentUnauthorized: true, signal }),

    add: (req: AddKeyRequest) =>
      request<{ key: KeyView }>("/v1/keys", {
        method: "POST",
        body: req,
        silentUnauthorized: true,
      }),

    setActive: (id: number, active: boolean) =>
      request<{ key: KeyView }>(`/v1/keys/${id}`, {
        method: "PATCH",
        body: { active },
        silentUnauthorized: true,
      }),

    remove: (id: number) =>
      request<void>(`/v1/keys/${id}`, { method: "DELETE", silentUnauthorized: true }),
  },

  tokens: {
    list: (signal?: AbortSignal) =>
      request<TokensResponse>("/v1/tokens", { silentUnauthorized: true, signal }),

    create: (req: CreateTokenRequest) =>
      request<CreateTokenResponse>("/v1/tokens", {
        method: "POST",
        body: req,
        silentUnauthorized: true,
      }),

    setActive: (id: number, active: boolean) =>
      request<{ token: TokenView }>(`/v1/tokens/${id}`, {
        method: "PATCH",
        body: { active },
        silentUnauthorized: true,
      }),

    remove: (id: number, opts: { tokenOverride?: string } = {}) =>
      request<void>(`/v1/tokens/${id}`, {
        method: "DELETE",
        silentUnauthorized: true,
        tokenOverride: opts.tokenOverride,
      }),
  },

  stats: (opts: { since?: string; signal?: AbortSignal } = {}) => {
    const params = new URLSearchParams();
    if (opts.since) params.set("since", opts.since);
    const query = params.toString();
    return request<StatsResponse>(`/v1/stats${query ? `?${query}` : ""}`, {
      silentUnauthorized: true,
      signal: opts.signal,
    });
  },

  errors: (
    filters: {
      since?: string;
      limit?: number;
      status?: string;
      code?: string;
      path?: string;
      tool?: string;
      provider?: string;
      signal?: AbortSignal;
    } = {},
  ) => {
    const params = new URLSearchParams();
    if (filters.since) params.set("since", filters.since);
    if (filters.limit !== undefined) params.set("limit", String(filters.limit));
    if (filters.status) params.set("status", filters.status);
    if (filters.code) params.set("code", filters.code);
    if (filters.path) params.set("path", filters.path);
    if (filters.tool) params.set("tool", filters.tool);
    if (filters.provider) params.set("provider", filters.provider);
    const query = params.toString();
    return request<ErrorsResponse>(`/v1/errors${query ? `?${query}` : ""}`, {
      silentUnauthorized: true,
      signal: filters.signal,
    });
  },

  search: (req: SearchRequest, signal?: AbortSignal) =>
    request<SearchResponse>("/v1/search", { method: "POST", body: req, signal }),

  extract: (req: ExtractRequest, signal?: AbortSignal) =>
    request<ExtractResponse>("/v1/extract", { method: "POST", body: req, signal }),

  research: (req: ResearchRequest, signal?: AbortSignal) =>
    request<ResearchResponse>("/v1/research", { method: "POST", body: req, signal }),

  map: (req: MapRequest, signal?: AbortSignal) =>
    request<MapResponse>("/v1/map", { method: "POST", body: req, signal }),

  route: (req: SearchRequest, signal?: AbortSignal) =>
    request<RouteExplanation>("/v1/route", { method: "POST", body: req, signal }),
};
