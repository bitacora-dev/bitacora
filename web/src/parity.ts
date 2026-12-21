import type { InventoryItem, Job } from "./api";
import { hasInstant } from "./api";

// Pure derivation of what the disks panel may say about parity. Nothing here
// invents a verdict: a line exists only when the host reports something
// parity-related, and "valid" is claimed only when the evidence is in the job.

export type MDKind = "parity" | "mirror";

// Parity levels protect with parity blocks; mirror levels with copies. raid0
// and linear have no redundancy to check, so they yield no line at all.
const PARITY_LEVELS = new Set(["raid4", "raid5", "raid6"]);
const MIRROR_LEVELS = new Set(["raid1", "raid10"]);

export function mdKind(level: string | undefined): MDKind | null {
  const normalized = (level ?? "").toLowerCase();
  if (PARITY_LEVELS.has(normalized)) return "parity";
  if (MIRROR_LEVELS.has(normalized)) return "mirror";
  return null;
}

export const MD_ACTIONS = ["resync", "recover", "check", "repair", "reshape", "idle", "frozen"] as const;
export type MDAction = (typeof MD_ACTIONS)[number];

function mdAction(raw: string | undefined): MDAction | null {
  const value = (raw ?? "").trim().toLowerCase();
  return (MD_ACTIONS as readonly string[]).includes(value) ? (value as MDAction) : null;
}

// Kernel `sync_completed` is "<done> / <total>" in sectors while an action
// runs and "none" otherwise. Only a well-formed pair becomes a percentage.
export function mdProgressPercent(raw: string | undefined): number | null {
  const match = /^\s*(\d+)\s*\/\s*(\d+)\s*$/.exec(raw ?? "");
  if (!match) return null;
  const done = Number(match[1]);
  const total = Number(match[2]);
  if (!Number.isFinite(done) || !Number.isFinite(total) || total <= 0 || done > total) return null;
  return Math.floor((done / total) * 100);
}

// What the md mismatch count can honestly be said to mean. Sources: the
// kernel's Documentation/admin-guide/md.rst (mismatch_cnt) and mdadm's md(4)
// "SCRUBBING AND MISMATCHES".
//
// - The count is in sectors, reset when a check/repair starts, and only says
//   something once one has run; after anything else it is not read.
// - On RAID4/5/6 any mismatch is a real inconsistency.
// - On RAID1/10 software can leave copies different without corrupting data
//   (typically swap pages changed in flight), so only growth between checks
//   is worth a warning. Without a previous value the trend is unknown, never
//   guessed.
export type MDMismatchReading =
  | { kind: "none" }
  | { kind: "unverified" }
  | { kind: "parity"; severity: "warning" }
  | { kind: "mirror"; trend: "unknown" | "stable" | "grown"; severity: "info" | "warning" };

export function mdMismatchReading(kind: MDKind, count: number | null, lastAction: MDAction | null, previous: number | null): MDMismatchReading {
  if (count === null || count <= 0) return { kind: "none" };
  if (lastAction !== "check" && lastAction !== "repair") return { kind: "unverified" };
  if (kind === "parity") return { kind: "parity", severity: "warning" };
  if (previous === null) return { kind: "mirror", trend: "unknown", severity: "info" };
  return count > previous ? { kind: "mirror", trend: "grown", severity: "warning" } : { kind: "mirror", trend: "stable", severity: "info" };
}

export interface MDParityLine {
  device: string;
  kind: MDKind;
  // null when the kernel reported an action this build does not know.
  action: MDAction | null;
  running: boolean;
  percent: number | null;
  lastAction: MDAction | null;
  mismatches: number | null;
}

// One line per md array that exposes kernel state, running ones first. An
// array mounted several times appears once.
export function mdParityLines(items: InventoryItem[]): MDParityLine[] {
  const seen = new Set<string>();
  const lines: MDParityLine[] = [];
  for (const item of items) {
    const attrs = item.attrs ?? {};
    if (attrs.array_type !== "storage.mdraid" || !attrs.parity_action) continue;
    const kind = mdKind(attrs.array_level);
    if (kind === null) continue;
    const device = attrs.device || item.name;
    if (seen.has(device)) continue;
    seen.add(device);

    const action = mdAction(attrs.parity_action);
    const mismatches = Number(attrs.parity_mismatch_count);
    lines.push({
      device,
      kind,
      action,
      running: action !== "idle" && action !== "frozen" && attrs.parity_action.trim().toLowerCase() !== "none",
      percent: mdProgressPercent(attrs.parity_progress),
      lastAction: mdAction(attrs.parity_last_action),
      mismatches: attrs.parity_mismatch_count !== undefined && attrs.parity_mismatch_count !== "" && Number.isFinite(mismatches) ? mismatches : null,
    });
  }
  return lines.sort((a, b) => Number(b.running) - Number(a.running) || a.device.localeCompare(b.device));
}

export type SnapraidKind = "sync" | "scrub";

// Only a sync or scrub run says anything about parity; status, diff, smart,
// touch and friends do not. A Job carries no command line: job_name is the
// label the operator passed to `bitacora-run --job`, so the kind is read from
// that label ("snapraid-sync", "snapraid scrub", "nightly_snapraid_sync"). A
// label that does not name both the tool and the action identifies nothing.
export function snapraidKind(jobName: string): SnapraidKind | null {
  const match = /(?:^|[^a-z0-9])snapraid[\s_.:-]*(sync|scrub)(?![a-z0-9])/i.exec(jobName.trim());
  return match ? (match[1].toLowerCase() as SnapraidKind) : null;
}

export interface SnapraidParity {
  kind: SnapraidKind;
  status: Job["status"];
  // The instant to show: finish time for a finished run, start for a running one.
  at: string | null;
  percent: number | null;
  errors: number | null;
  // True only for a successful run whose stats show zero errors and some
  // checked files. Anything else must not be worded as validity.
  verified: boolean;
}

function finiteNumber(value: unknown): number | null {
  if (typeof value === "boolean" || value === null || value === "" || value === undefined) return null;
  const n = Number(value);
  return Number.isFinite(n) ? n : null;
}

export function latestSnapraidParity(jobs: Job[]): SnapraidParity | null {
  let latest: { job: Job; kind: SnapraidKind } | null = null;
  for (const job of jobs) {
    const kind = snapraidKind(job.job_name);
    if (kind === null) continue;
    if (latest === null || job.started_at > latest.job.started_at) latest = { job, kind };
  }
  if (latest === null) return null;

  const { job, kind } = latest;
  const errors = finiteNumber(job.stats?.errors);
  const checked = finiteNumber(job.stats?.files_checked);
  const total = finiteNumber(job.stats?.files_total);
  const running = job.status === "running";
  const at = running ? job.started_at : hasInstant(job.finished_at) ? job.finished_at : null;
  return {
    kind,
    status: job.status,
    at: hasInstant(at) ? at : null,
    percent: running && checked !== null && total !== null && total > 0 ? Math.min(100, Math.round((checked / total) * 100)) : null,
    errors,
    verified: job.status === "success" && errors === 0 && checked !== null && checked > 0,
  };
}

// Whether the panel has anything parity-related to talk about.
export function hasSnapraidInventory(items: InventoryItem[]): boolean {
  return items.some((item) => item.attrs?.array_type === "storage.snapraid");
}
