import { hasInstant, type Host } from "./api";

export function selectAccessibleHost(requested: string, hosts: Host[]): string {
  if (requested) return hosts.some((host) => host.id === requested) ? requested : "";
  return hosts.length === 1 ? hosts[0].id : "";
}

export function hostReporting(lastSeen: string | undefined, now = Date.now()): "reporting" | "stale" | "unknown" {
  if (!hasInstant(lastSeen) || !Number.isFinite(Date.parse(lastSeen))) return "unknown";
  return now - Date.parse(lastSeen) <= 5 * 60_000 ? "reporting" : "stale";
}
