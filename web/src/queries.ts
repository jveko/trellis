import { queryOptions, useQuery } from "@tanstack/react-query";
import { api, asApiError, type ApiError } from "./api";
import { useAuth } from "./auth";
import type { HealthResponse, HealthStatus } from "./types";

export function healthQueryOptions(token: string) {
  return queryOptions({
    queryKey: ["health", token] as const,
    queryFn: () => api.health(),
    staleTime: 15_000,
    retry: false,
    refetchOnWindowFocus: false,
  });
}

export type HealthSummary = {
  providers: HealthStatus[];
  configuredProviders: HealthStatus[];
  readyProviders: HealthStatus[];
  attentionProviders: HealthStatus[];
  searchProviders: string[];
  extractProviders: string[];
  mapProviders: string[];
  configuredCount: number;
  readyCount: number;
  attentionCount: number;
  healthy: boolean;
};

export function summarizeHealth(data: HealthResponse | undefined): HealthSummary {
  const providers = data?.providers ?? [];
  const configuredProviders = providers.filter((provider) => provider.configured);
  const readyProviders = providers.filter((provider) => provider.status === "ok");
  const attentionProviders = configuredProviders.filter(
    (provider) => provider.status !== "ok" || provider.circuit_state === "open",
  );
  const searchProviders = providers
    .filter((provider) => provider.configured && provider.search && provider.status === "ok")
    .map((provider) => provider.name);
  const extractProviders = providers
    .filter(
      (provider) =>
        (provider.configured || provider.name === "native") &&
        provider.extract &&
        provider.status === "ok",
    )
    .map((provider) => provider.name);
  const mapCandidates = ["firecrawl", "tavily"];
  const mapProviders = providers
    .filter(
      (provider) =>
        provider.configured && provider.status === "ok" && mapCandidates.includes(provider.name),
    )
    .map((provider) => provider.name);

  return {
    providers,
    configuredProviders,
    readyProviders,
    attentionProviders,
    searchProviders,
    extractProviders,
    mapProviders,
    configuredCount: configuredProviders.length,
    readyCount: readyProviders.length,
    attentionCount: attentionProviders.length,
    healthy: data?.healthy ?? false,
  };
}

export function useHealthQuery() {
  const { token } = useAuth();
  return useQuery(healthQueryOptions(token));
}

export function useHealth(): {
  data: HealthResponse | undefined;
  summary: HealthSummary;
  error: ApiError | null;
  isLoading: boolean;
  isFetching: boolean;
  updatedAt: number;
  refetch: () => Promise<unknown>;
} {
  const query = useHealthQuery();
  return {
    data: query.data,
    summary: summarizeHealth(query.data),
    error: query.error ? asApiError(query.error) : null,
    isLoading: query.isPending,
    isFetching: query.isFetching,
    updatedAt: query.dataUpdatedAt,
    refetch: () => query.refetch(),
  };
}

export function isUnauthorizedError(error: unknown): boolean {
  return error instanceof Error && "status" in error && Number(error.status) === 401;
}
