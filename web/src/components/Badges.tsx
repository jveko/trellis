import type { ReactNode } from "react";
import { cx, providerTone } from "../utils";

export function ProviderChip({ name, className }: { name: string; className?: string }) {
  return <span className={cx("provider-chip", providerTone(name), className)}>{name}</span>;
}

type StatusPillTone = "ok" | "warn" | "danger" | "info" | "neutral";

export function StatusPill({
  tone = "neutral",
  children,
  className,
}: {
  tone?: StatusPillTone;
  children: ReactNode;
  className?: string;
}) {
  return (
    <span className={cx("status-pill", tone !== "neutral" && `status-pill--${tone}`, className)}>
      {children}
    </span>
  );
}

export function healthStatusTone(status: string | undefined, circuit?: string): StatusPillTone {
  if (circuit === "open") return "danger";
  if (status === "ok") {
    if (circuit === "half-open" || circuit === "half_open") return "warn";
    return "ok";
  }
  if (status === "no_healthy_keys") return "danger";
  return "neutral";
}

export function healthStatusLabel(status: string | undefined): string {
  switch (status) {
    case "ok":
      return "Ready";
    case "no_healthy_keys":
      return "No healthy keys";
    case "not_configured":
      return "Not configured";
    default:
      return status ? status.replace(/_/g, " ") : "Unknown";
  }
}

export function capabilityLabel(kind: "search" | "extract" | "map"): string {
  return kind === "search" ? "Search" : kind === "extract" ? "Extract" : "Map";
}
