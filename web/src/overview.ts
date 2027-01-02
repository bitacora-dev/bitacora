import { isManualAbortFromDiscovery, type BitacoraEvent, type Inventory, type InventoryItem, type Job, type ScheduledJobEvaluation, type SeriesPoint, type Summary } from "./api";
import { groupDisks, sumUsage, type DiskUsage, type SmartStatus } from "./disks";

// Pure derivation of the dense overview's readouts. The constants band and
// the host bar both need the same answers ("how much RAM is in use", "how
// full is the storage", "how many updates are pending"), so they are derived
// once here, free of React, and tested on their own.
//
// Every reading is `number | null`, never a number that may be zero. A host
// that has not reported a signal and a host reporting zero are different
// answers, and the band says the first one in words.

// newestSampleAt is the instant of the most recent *observation* in a
// summary, which is the only honest basis for a liveness indicator.
//
// `summary.generated_at` is not that instant. The hub stamps it with its own
// clock as it builds the response (internal/hubapi/summary.go), so it reads
// "now" on every poll whether or not the agent is still ingesting anything.
// Ageing it made the host bar say "sample 3 s ago" beside a beating dot for
// a host that had been dead for an hour: the one signal the dashboard exists
// for, asserting something the page had never observed.
//
// Every polled series is considered, not only CPU, because which of them is
// present depends on the collectors enabled on that host. No valid point at
// all returns null, which the bar renders as "no samples yet" rather than as
// an age.
export function newestSampleAt(summary: Summary | null): string | null {
  if (!summary) return null;
  const series = [
    summary.cpu,
    summary.memory,
    summary.memory_used_bytes,
    summary.network_rx_bytes_per_second,
    summary.network_tx_bytes_per_second,
    ...summary.cpu_cores.map((entry) => entry.points),
    ...summary.temperatures.map((entry) => entry.points),
    ...summary.containers.flatMap((entry) => [entry.cpu_cores_used, entry.memory_bytes]),
  ];
  const timestamps = series
    .flatMap((points) => points.map((point) => point.ts))
    .filter((timestamp) => Number.isFinite(new Date(timestamp).getTime()));
  return timestamps.reduce<string | null>((newest, timestamp) => !newest || timestamp > newest ? timestamp : newest, null);
}

export function latestPoint(points: SeriesPoint[]): SeriesPoint | null {
  let newest: SeriesPoint | null = null;
  for (const point of points) {
    if (!Number.isFinite(point.value) || !Number.isFinite(new Date(point.ts).getTime())) continue;
    if (newest === null || new Date(point.ts).getTime() > new Date(newest.ts).getTime()) newest = point;
  }
  return newest;
}

export function latestValue(points: SeriesPoint[]): number | null {
  return latestPoint(points)?.value ?? null;
}

export interface MemorySnapshot {
  usedBytes: number | null;
  totalBytes: number | null;
  availableBytes: number | null;
  // Share of RAM in use. The hub already computes it, so it is read rather
  // than divided again; the division is only a fallback for a host that
  // reports bytes but no ratio.
  usedRatio: number | null;
  swapTotalBytes: number | null;
  swapUsedBytes: number | null;
}

export function memorySnapshot(summary: Summary): MemorySnapshot {
  const usedBytes = latestValue(summary.memory_used_bytes);
  const totalBytes = latestValue(summary.memory_total_bytes);
  const ratio = latestValue(summary.memory);
  const swapTotalBytes = latestValue(summary.memory_swap_total_bytes);
  const swapFreeBytes = latestValue(summary.memory_swap_free_bytes);
  return {
    usedBytes,
    totalBytes,
    availableBytes: latestValue(summary.memory_available_bytes),
    usedRatio: ratio ?? (usedBytes !== null && totalBytes !== null && totalBytes > 0 ? usedBytes / totalBytes : null),
    swapTotalBytes,
    // Swap in use is only derivable when both halves arrived. One of the two
    // alone proves nothing, and `total - null` would read as "swap is full".
    swapUsedBytes: swapTotalBytes !== null && swapFreeBytes !== null ? Math.max(0, swapTotalBytes - swapFreeBytes) : null,
  };
}

export interface StorageSnapshot {
  usage: DiskUsage | null;
  deviceCount: number;
  smart: Record<SmartStatus, number>;
  // Devices no collector reported a SMART verdict for. Counted separately
  // because "no verdict" is not "passed": a host without bitacora-smart
  // would otherwise look fully audited.
  smartUnreported: number;
  degradedArrays: number;
}

export function storageSnapshot(inventory: Inventory | null): StorageSnapshot {
  const groups = inventory ? groupDisks(inventory.items) : [];
  const devices = groups.flatMap((group) => group.disks);
  const smart: Record<SmartStatus, number> = { passed: 0, failed: 0 };
  let smartUnreported = 0;
  for (const device of devices) {
    if (device.smartStatus === null) smartUnreported += 1;
    else smart[device.smartStatus] += 1;
  }
  return {
    usage: sumUsage(devices),
    deviceCount: devices.length,
    smart,
    smartUnreported,
    degradedArrays: groups.filter((group) => group.arrayHealth === "degraded").length,
  };
}

// The package inventory carries one synthetic item describing which actions
// the host enabled, and candidates from NotAutomatic suites that `apt
// upgrade` never installs. Neither is a pending update, so neither is
// counted in the host bar.
export function pendingUpdateItems(inventory: Inventory | null): InventoryItem[] {
  return (inventory?.items ?? []).filter((item) => item.id !== "package-actions" && item.attrs.candidate_automatic !== "false");
}

// A package row's two versions. Both are optional strings on the wire, so an
// unreported one stays null instead of becoming an empty cell that reads as
// "no version".
export interface PackageVersions {
  installed: string | null;
  candidate: string | null;
  source: string | null;
}

export function packageVersions(item: InventoryItem): PackageVersions {
  const read = (key: string) => {
    const value = item.attrs[key];
    return typeof value === "string" && value.trim() !== "" ? value.trim() : null;
  };
  return { installed: read("installed_version"), candidate: read("candidate_version"), source: read("source") };
}

// A running job's completion ratio, when the extractor reported both halves
// of it. ADR-0010 lets `stats` carry free-form keys beside the canonical
// ones, so a tool that reports a total is honoured; a tool that does not
// gets no bar rather than a bar derived from a number that is not a total.
// `files_checked` is deliberately not read as a total: it counts work
// already done, not work still to do.
const PROGRESS_PAIRS: ReadonlyArray<readonly [string, string]> = [
  ["bytes_transferred", "bytes_total"],
  ["files_transferred", "files_total"],
];

function statNumber(stats: Record<string, unknown> | undefined, key: string): number | null {
  const value = stats?.[key];
  if (value === null || value === undefined || value === "") return null;
  const parsed = typeof value === "number" ? value : Number(value);
  return Number.isFinite(parsed) && parsed >= 0 ? parsed : null;
}

export function jobProgressRatio(job: Job): number | null {
  for (const [doneKey, totalKey] of PROGRESS_PAIRS) {
    const done = statNumber(job.stats, doneKey);
    const total = statNumber(job.stats, totalKey);
    if (done === null || total === null || total <= 0) continue;
    return Math.max(0, Math.min(1, done / total));
  }
  return null;
}

export function isRunning(job: Job): boolean {
  return job.status === "running";
}

// Running runs first, then the rest newest-first. The hub already orders
// jobs by when they last moved, but a run that started an hour ago and is
// still going would sink below three fast ones that finished since.
export function splitJobs(jobs: Job[]): { running: Job[]; finished: Job[] } {
  return { running: jobs.filter(isRunning), finished: jobs.filter((job) => !isRunning(job)) };
}

// The names of the host's discovered Unraid User Scripts: the scripts the hub
// evaluates from the current snapshot (source unraid_user_scripts). Runs of a
// deleted script come back "undeclared" and are left out, like any job the
// snapshot does not back.
export function discoveredScriptNames(evaluations: ScheduledJobEvaluation[] | undefined): Set<string> {
  return new Set((evaluations ?? []).filter((e) => e.source === "unraid_user_scripts" && e.state !== "undeclared").map((e) => e.job));
}

// How the finished runs behind a folded history ended. `problems` is every
// status that is not a clean success and not still going (warning, failed,
// timeout, killed), except a run aborted by hand from the Unraid plugin
// (ADR-0034, owner answer 8); `successes` is success only. "unknown" and any
// status outside the known set count as neither, so they can never make a
// fold read better than it is.
//
// The abort exception is bound to the discovery source, as on the hub: the
// run's job must be one of the host's discovered scripts
// (`discoveredScripts`, the names the hub evaluates with source
// unraid_user_scripts). The trigger alone is set by the agent and never hides
// another job's killed run; without the set nothing is spared.
export function summariseFinishedJobs(jobs: Job[], discoveredScripts?: ReadonlySet<string>): { count: number; problems: number; successes: number } {
  const problemStatuses: Job["status"][] = ["warning", "failed", "timeout", "killed"];
  const spared = (job: Job) => isManualAbortFromDiscovery(job) && (discoveredScripts?.has(job.job_name) ?? false);
  return {
    count: jobs.length,
    problems: jobs.filter((job) => problemStatuses.includes(job.status) && !spared(job)).length,
    successes: jobs.filter((job) => job.status === "success").length,
  };
}

// The error- and warning-level events among the newest `maxRows` (the ones the
// overview actually lists), so a folded list states the worst thing it hides
// rather than only the severity of the newest row.
export function summariseEventSeverities(events: BitacoraEvent[], maxRows?: number): { count: number; errors: number; warnings: number } {
  const sorted = [...events].sort((a, b) => b.ts.localeCompare(a.ts));
  const shown = maxRows === undefined ? sorted : sorted.slice(0, maxRows);
  return {
    count: shown.length,
    errors: shown.filter((event) => event.severity === "error" || event.severity === "critical").length,
    warnings: shown.filter((event) => event.severity === "warn").length,
  };
}

// Disk throughput. Every field is null when the host reported nothing for
// that direction: an idle disk is a 0 reading, an unreported one is null, and
// the band says the second in words.
export interface DiskIOSnapshot {
  readBytesPerSecond: number | null;
  writtenBytesPerSecond: number | null;
  // Read + write, only when both directions were reported. One direction
  // alone does not make a total.
  totalBytesPerSecond: number | null;
  // The device moving the most bytes right now, only worth naming when there
  // are several to choose from.
  busiest: { device: string; bytesPerSecond: number } | null;
  deviceCount: number;
}

export function diskIOSnapshot(summary: Summary): DiskIOSnapshot {
  const readBytesPerSecond = latestValue(summary.disk_read_bytes_per_second);
  const writtenBytesPerSecond = latestValue(summary.disk_written_bytes_per_second);

  let busiest: DiskIOSnapshot["busiest"] = null;
  for (const entry of summary.disk_io) {
    const read = latestValue(entry.read_bytes_per_second);
    const written = latestValue(entry.written_bytes_per_second);
    if (read === null && written === null) continue;
    const bytesPerSecond = (read ?? 0) + (written ?? 0);
    if (busiest === null || bytesPerSecond > busiest.bytesPerSecond) busiest = { device: entry.device, bytesPerSecond };
  }

  return {
    readBytesPerSecond,
    writtenBytesPerSecond,
    totalBytesPerSecond: readBytesPerSecond !== null && writtenBytesPerSecond !== null ? readBytesPerSecond + writtenBytesPerSecond : null,
    busiest,
    deviceCount: summary.disk_io.length,
  };
}

// The read and write series added point by point, for the cell's trace. A
// timestamp present in only one series is skipped: half a sum would draw a dip
// the disks never made.
export function sumSeries(a: SeriesPoint[], b: SeriesPoint[]): SeriesPoint[] {
  const byTS = new Map(b.map((point) => [point.ts, point.value]));
  const out: SeriesPoint[] = [];
  for (const point of a) {
    const other = byTS.get(point.ts);
    if (other !== undefined) out.push({ ts: point.ts, value: point.value + other });
  }
  return out;
}

// A host's uptime split for display. Null when the agent reported none, which
// is not "just booted".
export interface UptimeParts {
  days: number;
  hours: number;
  minutes: number;
}

export function uptimeParts(summary: Summary): UptimeParts | null {
  const seconds = latestValue(summary.uptime_seconds);
  if (seconds === null || seconds < 0) return null;
  const totalMinutes = Math.floor(seconds / 60);
  return { days: Math.floor(totalMinutes / 1440), hours: Math.floor((totalMinutes % 1440) / 60), minutes: totalMinutes % 60 };
}

export interface LoadAverage {
  one: number;
  five: number;
  fifteen: number;
}

// All three windows or none: a load triple with a hole in it reads as a
// shorter-lived spike than the host actually had.
export function loadAverage(summary: Summary): LoadAverage | null {
  const one = latestValue(summary.load_average_1m);
  const five = latestValue(summary.load_average_5m);
  const fifteen = latestValue(summary.load_average_15m);
  return one === null || five === null || fifteen === null ? null : { one, five, fifteen };
}

// What the hardware_identity inventory says about the operating system. The
// attributes are optional on the wire (os-release can be missing), so each is
// null rather than an empty string.
export interface SystemIdentity {
  os: string | null;
  kernel: string | null;
}

export function systemIdentity(identity: Inventory | null): SystemIdentity {
  const attrs = identity?.items.find((item) => item.id === "system")?.attrs ?? {};
  const read = (key: string) => {
    const value = attrs[key];
    return typeof value === "string" && value.trim() !== "" ? value.trim() : null;
  };
  const pretty = read("os_pretty_name");
  const name = read("os_name");
  const version = read("os_version");
  const named = name === null ? null : version === null ? name : `${name} ${version}`;
  return { os: pretty ?? named, kernel: read("kernel_release") };
}

// Memory split into the segments of one bar. They always add up to the
// reported total: in use, ZFS ARC (only when the host reports one), cache
// and free.
//
// Linux's "available" already counts reclaimable cache, so cache is carved
// out of it: free = available - cache. The ZFS ARC is the opposite case: the
// kernel counts it as used, so it is carved out of used. Each carve is
// clamped so a rounding disagreement between two meminfo reads can never
// produce a negative segment.
//
// When the host reports no cache figure the bar falls back to in use and
// available, and `cacheReported` is false so the panel says the split is
// missing instead of printing a cache of zero.
export interface MemoryBreakdown {
  totalBytes: number;
  usedBytes: number;
  zfsArcBytes: number | null;
  cacheBytes: number | null;
  freeBytes: number;
  cacheReported: boolean;
}

export function memoryBreakdown(summary: Summary): MemoryBreakdown | null {
  const total = latestValue(summary.memory_total_bytes);
  const available = latestValue(summary.memory_available_bytes);
  if (total === null || available === null || total <= 0) return null;

  const used = Math.max(0, total - available);
  const arcReported = latestValue(summary.memory_zfs_arc_bytes);
  const cacheReported = latestValue(summary.memory_cache_bytes);

  const zfsArcBytes = arcReported === null ? null : Math.min(Math.max(0, arcReported), used);
  const cacheBytes = cacheReported === null ? null : Math.min(Math.max(0, cacheReported), available);
  return {
    totalBytes: total,
    usedBytes: used - (zfsArcBytes ?? 0),
    zfsArcBytes,
    cacheBytes,
    freeBytes: available - (cacheBytes ?? 0),
    cacheReported: cacheBytes !== null,
  };
}
