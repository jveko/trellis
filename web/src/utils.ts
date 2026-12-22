export function cx(...classes: Array<string | false | null | undefined>): string {
  return classes.filter(Boolean).join(" ");
}

export function safeHttpUrl(raw: string | undefined | null): string | null {
  if (!raw) return null;
  try {
    const url = new URL(raw);
    if (url.protocol === "http:" || url.protocol === "https:") return url.toString();
  } catch {
    // Fall through to null for malformed URLs.
  }
  return null;
}

export function hostOf(raw: string): string {
  try {
    const url = new URL(raw);
    return url.hostname.replace(/^www\./i, "");
  } catch {
    return (
      raw
        .replace(/^https?:\/\//i, "")
        .split("/")[0]
        ?.replace(/^www\./i, "") || "source"
    );
  }
}

export function pathOf(raw: string): string {
  try {
    const url = new URL(raw);
    const path = `${url.pathname}${url.search}`;
    return path === "/" ? "/" : path;
  } catch {
    return raw;
  }
}

export function monogram(raw: string): string {
  const host = hostOf(raw);
  const first = host.match(/[a-z0-9]/i)?.[0];
  return first ? first.toUpperCase() : "•";
}

export function formatMs(ms: number): string {
  if (!Number.isFinite(ms)) return "—";
  if (ms < 1000) return `${Math.max(0, Math.round(ms))} ms`;
  if (ms < 10000) return `${(ms / 1000).toFixed(2)} s`;
  return `${(ms / 1000).toFixed(1)} s`;
}

export function formatCompact(value: number | undefined): string {
  if (value === undefined || value === null) return "—";
  return new Intl.NumberFormat("en-US", { notation: "compact", maximumFractionDigits: 1 }).format(
    value,
  );
}

export function formatInteger(value: number | undefined): string {
  if (value === undefined || value === null) return "—";
  return new Intl.NumberFormat("en-US").format(value);
}

export function formatCost(value: number): string {
  if (!value || value <= 0) return "—";
  if (value < 0.01) return `$${Number(value.toFixed(5))}`;
  return `$${Number(value.toFixed(3))}`;
}

export function formatScore(value: number | undefined): string {
  if (value === undefined || value === null) return "";
  if (value >= 1) return value.toFixed(2);
  return value.toFixed(3);
}

export function relativeTime(iso: string | undefined): string {
  if (!iso) return "";
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return iso;
  const diffSeconds = Math.round((date.getTime() - Date.now()) / 1000);
  const abs = Math.abs(diffSeconds);
  const formatter = new Intl.RelativeTimeFormat("en", { numeric: "auto" });
  if (abs < 60) return formatter.format(diffSeconds, "second");
  if (abs < 3600) return formatter.format(Math.round(diffSeconds / 60), "minute");
  if (abs < 86400) return formatter.format(Math.round(diffSeconds / 3600), "hour");
  return formatter.format(Math.round(diffSeconds / 86400), "day");
}

export function formatTimestamp(iso: string | undefined): string {
  if (!iso) return "";
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return iso;
  return new Intl.DateTimeFormat("en", {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  }).format(date);
}

export function parseList(value: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const item of value.split(/[\n,]+/)) {
    const trimmed = item.trim();
    if (!trimmed) continue;
    if (seen.has(trimmed)) continue;
    seen.add(trimmed);
    out.push(trimmed);
  }
  return out;
}

export function uniqueProviders(
  results: Array<{ provider?: string }>,
): Array<{ name: string; count: number }> {
  const counts = new Map<string, number>();
  for (const result of results) {
    if (!result.provider) continue;
    counts.set(result.provider, (counts.get(result.provider) ?? 0) + 1);
  }
  return [...counts.entries()]
    .map(([name, count]) => ({ name, count }))
    .sort((a, b) => b.count - a.count);
}

const PROVIDER_TONES: Record<string, number> = {
  tavily: 1,
  exa: 2,
  firecrawl: 3,
  epochal: 4,
  parallel: 5,
  you: 6,
  arxiv: 2,
  jina: 4,
  native: 1,
};

export function providerTone(name: string | undefined): string {
  const key = (name ?? "").trim().toLowerCase();
  if (!key) return "tone-0";
  if (PROVIDER_TONES[key] !== undefined) return `tone-${PROVIDER_TONES[key]}`;
  let hash = 0;
  for (let i = 0; i < key.length; i += 1) hash = (hash * 31 + key.charCodeAt(i)) >>> 0;
  const tone = (hash % 6) + 1;
  return `tone-${tone}`;
}

const WARNING_LABELS: Record<string, string> = {
  instruction_override: "Instruction override",
  system_prompt_probe: "System prompt probe",
  role_hijack: "Role hijack",
  exfiltration: "Data exfiltration attempt",
  tool_abuse: "Tool abuse",
};

export function warningLabel(code: string): string {
  return WARNING_LABELS[code] ?? code.replace(/_/g, " ");
}

export async function copyText(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // Fall back to the legacy execCommand path.
  }
  try {
    const area = document.createElement("textarea");
    area.value = text;
    area.setAttribute("readonly", "");
    area.style.position = "fixed";
    area.style.opacity = "0";
    document.body.appendChild(area);
    area.select();
    const ok = document.execCommand("copy");
    document.body.removeChild(area);
    return ok;
  } catch {
    return false;
  }
}

export function shellQuote(value: string): string {
  return `'${value.replace(/'/g, `'\\''`)}'`;
}

export function buildCurl(origin: string, path: string, body?: unknown, auth = false): string {
  const lines = [`curl -sS -X POST ${shellQuote(`${origin}${path}`)}`];
  if (body !== undefined) lines.push(`  -H 'Content-Type: application/json'`);
  if (auth) lines.push(`  -H 'Authorization: Bearer <token>'`);
  if (body !== undefined) lines.push(`  -d ${shellQuote(JSON.stringify(body))}`);
  return lines.join(" \\\n");
}

export function truncate(value: string, max = 160): string {
  if (value.length <= max) return value;
  return `${value.slice(0, max - 1).trimEnd()}…`;
}

export function isMacPlatform(): boolean {
  if (typeof navigator === "undefined") return false;
  return /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent);
}

export function isEditableElement(el: Element | null): boolean {
  if (!el) return false;
  const tag = el.tagName.toLowerCase();
  return (
    tag === "input" ||
    tag === "textarea" ||
    tag === "select" ||
    (el as HTMLElement).isContentEditable
  );
}

export function pluralize(count: number, singular: string, plural = `${singular}s`): string {
  return `${count} ${count === 1 ? singular : plural}`;
}
