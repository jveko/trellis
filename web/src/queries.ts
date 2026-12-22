import { useEffect } from "react";
import { queryOptions, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, asApiError, type ApiError } from "./api";
import { useAuth } from "./auth";
import type { HealthResponse, HealthStatus, MeResponse } from "./types";

export function healthQueryOptions(epoch: number) {
  return queryOptions({
    queryKey: ["health", epoch] as const,
    queryFn: () => api.health(),
    staleTime: 15_000,
    retry: false,
    refetchOnWindowFocus: false,
  });
}

export function meQueryOptions(epoch: number) {
  return queryOptions({
    queryKey: ["me", epoch] as const,
    queryFn: () => api.me(),
    staleTime: 15_000,
    retry: false,
    refetchOnWindowFocus: false,
  });
}

export function keysQueryOptions(epoch: number) {
  return queryOptions({
    queryKey: ["keys", epoch] as const,
    queryFn: () => api.keys.list(),
    staleTime: 10_000,
    retry: false,
    refetchOnWindowFocus: false,
  });
}

export function tokensQueryOptions(epoch: number) {
  return queryOptions({
    queryKey: ["tokens", epoch] as const,
    queryFn: () => api.tokens.list(),
    staleTime: 10_000,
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
  const { authEpoch } = useAuth();
  return useQuery(healthQueryOptions(authEpoch));
}

export function useMe(): {
  data: MeResponse | undefined;
  error: ApiError | null;
  isLoading: boolean;
  isFetching: boolean;
  refetch: () => Promise<unknown>;
} {
  const { authEpoch } = useAuth();
  const query = useQuery(meQueryOptions(authEpoch));
  const error = query.error ? asApiError(query.error) : null;
  return {
    data: error && isCapabilityError(error) ? undefined : query.data,
    error,
    isLoading: query.isPending,
    isFetching: query.isFetching,
    refetch: () => query.refetch(),
  };
}

export function useKeysQuery(enabled: boolean) {
  const { authEpoch } = useAuth();
  return useQuery({ ...keysQueryOptions(authEpoch), enabled });
}

export function useTokensQuery(enabled: boolean) {
  const { authEpoch } = useAuth();
  return useQuery({ ...tokensQueryOptions(authEpoch), enabled });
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

export function isForbiddenError(error: unknown): boolean {
  if (!error || typeof error !== "object") return false;
  const candidate = error as { status?: unknown; code?: unknown };
  return Number(candidate.status) === 403 || candidate.code === "admin_required";
}

export function isCapabilityError(error: unknown): boolean {
  return isUnauthorizedError(error) || isForbiddenError(error);
}

export function useCapabilityRecovery(errors: unknown[]): boolean {
  const queryClient = useQueryClient();
  const recoveryNeeded = errors.some(isCapabilityError);
  useEffect(() => {
    if (recoveryNeeded) void queryClient.invalidateQueries({ queryKey: ["me"] });
  }, [recoveryNeeded, queryClient]);
  return recoveryNeeded;
}
