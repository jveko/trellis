export type ExtractRouteSearch = {
  url?: string;
  run?: boolean;
};

export type SearchRouteSearch = {
  q?: string;
  strategy?: string;
  mode?: string;
  provider?: string;
  include_content?: boolean;
  run?: boolean;
};

export type RouteRouteSearch = {
  q?: string;
  strategy?: string;
  mode?: string;
  provider?: string;
  include_content?: boolean;
  run?: boolean;
};

function asString(value: unknown): string | undefined {
  return typeof value === "string" && value.trim() ? value : undefined;
}

function asBoolean(value: unknown): boolean | undefined {
  if (value === true || value === "true" || value === 1 || value === "1") return true;
  if (value === false || value === "false" || value === 0 || value === "0") return false;
  return undefined;
}

export function validateExtractSearch(search: Record<string, unknown>): ExtractRouteSearch {
  return {
    url: asString(search.url),
    run: asBoolean(search.run),
  };
}

export function validateSearchRouteSearch(search: Record<string, unknown>): SearchRouteSearch {
  return {
    q: asString(search.q),
    strategy: asString(search.strategy),
    mode: asString(search.mode),
    provider: asString(search.provider),
    include_content: asBoolean(search.include_content),
    run: asBoolean(search.run),
  };
}

export function validateRouteSearch(search: Record<string, unknown>): RouteRouteSearch {
  return {
    q: asString(search.q),
    strategy: asString(search.strategy),
    mode: asString(search.mode),
    provider: asString(search.provider),
    include_content: asBoolean(search.include_content),
    run: asBoolean(search.run),
  };
}
