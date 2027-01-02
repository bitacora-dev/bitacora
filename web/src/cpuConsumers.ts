import type { CPUConsumer, CPUConsumersState, CPUConsumersSummary, Inventory } from "./api";
import { instantMillis } from "./relativeTime";

// Who is using the CPU (ADR-0033), reduced to what the panel draws.
//
// The hub decides the state — including current versus stale, which also
// covers a host whose clock is ahead — and this module never recomputes it.
// It only chooses the richest list that belongs to the same snapshot:
//
// - the summary extract is always there with a snapshot: at most three
//   consumers, plus other_cores and unattributed_cores;
// - the full inventory snapshot carries up to ten. It is used only when its
//   window_end is the summary's, so the rows never mix two measurements. An
//   inventory from another window, or one with a figure that does not parse,
//   falls back to the extract rather than guessing.
//
// In both shapes host_busy_cores = Σ consumers + other + unattributed, so
// the rows add up to the host total the header states.

// ADR-0033 fixes the full snapshot at ten consumers.
export const CPU_CONSUMERS_MAX_ROWS = 10;

// Below this many busy cores the host is idle: the panel says so in one
// line instead of ranking noise. The line still prints the measured figure,
// so "idle" is never a zero nobody measured.
export const CPU_CONSUMERS_IDLE_BUSY_CORES = 0.2;

// One consumer holding at least half of the busy CPU dominates. The load is
// spread when no consumer reaches a fifth of it and most of it sits outside
// the list, in "other": many small consumers. Eight runner units at four
// cores each are not "spread" — the list itself names where the CPU goes.
const DOMINANT_SHARE = 0.5;
const SPREAD_SHARE = 0.2;
const SPREAD_TAIL_SHARE = 0.5;

// Containers under this share of the busy CPU do not explain it, and the
// panel says so rather than leaving the reader to infer it.
export const CONTAINERS_MINOR_SHARE = 0.1;

export type ConsumerRowType = "consumer" | "other" | "unattributed";

export interface ConsumerRow {
  key: string;
  type: ConsumerRowType;
  // The consumer itself for a "consumer" row, null for the two remainders.
  consumer: CPUConsumer | null;
  cores: number;
}

export type ConsumerDistribution = "idle" | "dominant" | "spread" | "mixed";

export interface ConsumerView {
  state: CPUConsumersState;
  reason: string | null;
  intervalSeconds: number;
  windowStart: string | null;
  windowEnd: string | null;
  onlineCPUs: number | null;
  hostBusyCores: number | null;
  coverage: string | null;
  coverageReason: string | null;
  // Consumers first, ranked as the agent ranked them, then "other", then
  // "unattributed". Empty without a snapshot.
  rows: ConsumerRow[];
  source: "snapshot" | "extract" | null;
  distribution: ConsumerDistribution | null;
}

const hasSnapshot = (state: CPUConsumersState) => state === "current" || state === "stale";

function finiteCores(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : null;
}

// Inventory attrs are strings, and Number("") is 0: a blank figure is
// absent, not an idle consumer.
function parseCores(value: string | undefined): number | null {
  if (value === undefined || value.trim() === "") return null;
  return finiteCores(Number(value));
}

function nonEmpty(value: string | undefined): string | undefined {
  return value !== undefined && value.trim() !== "" ? value : undefined;
}

function sameInstant(left: string | undefined | null, right: string | undefined | null): boolean {
  const a = instantMillis(left);
  return a !== null && a === instantMillis(right);
}

interface RowSource {
  consumers: CPUConsumer[];
  other: number | null;
  unattributed: number | null;
  hostBusy: number | null;
}

function fromSnapshot(inventory: Inventory): RowSource | null {
  const consumers: CPUConsumer[] = [];
  // The contract caps the snapshot at ten rows; anything past that is folded
  // into "other" so the identity with the host total still holds.
  let beyond = 0;
  for (const item of inventory.items.slice(CPU_CONSUMERS_MAX_ROWS)) {
    const cores = parseCores(item.attrs?.cores);
    if (cores === null) return null;
    beyond += cores;
  }
  for (const item of inventory.items.slice(0, CPU_CONSUMERS_MAX_ROWS)) {
    const attrs = item.attrs ?? {};
    const cores = parseCores(attrs.cores);
    if (cores === null || typeof item.id !== "string") return null;
    consumers.push({
      id: item.id,
      kind: attrs.kind ?? "",
      residual: attrs.residual === "true" || undefined,
      uid: nonEmpty(attrs.uid),
      user_name: nonEmpty(attrs.user_name),
      container_id: nonEmpty(attrs.container_id),
      container_name: nonEmpty(attrs.container_name),
      cores,
      user_cores: parseCores(attrs.user_cores) ?? 0,
      system_cores: parseCores(attrs.system_cores) ?? 0,
    });
  }
  return {
    consumers,
    other: ((other) => (other === null ? null : other + beyond))(parseCores(inventory.attrs?.other_cores)),
    unattributed: parseCores(inventory.attrs?.unattributed_cores),
    hostBusy: parseCores(inventory.attrs?.host_busy_cores),
  };
}

// A remainder the hub did not send is absent; one it sent that is not a
// measurement makes the extract malformed.
function optionalCores(value: unknown): { ok: boolean; cores: number | null } {
  if (value === undefined || value === null) return { ok: true, cores: null };
  const cores = finiteCores(value);
  return { ok: cores !== null, cores };
}

// The extract has no richer list to fall back to. A consumer whose figure
// is not a measurement rejects the whole extract, as the inventory path
// rejects the whole snapshot: dropping that row would keep a host total the
// remaining rows no longer add up to. The user/system split is sanitised as
// the inventory path does it, so it never prints NaN.
function fromExtract(summary: CPUConsumersSummary): RowSource {
  const other = optionalCores(summary.other_cores);
  const unattributed = optionalCores(summary.unattributed_cores);
  const hostBusy = optionalCores(summary.host_busy_cores);
  const consumers: CPUConsumer[] = [];
  let malformed = !other.ok || !unattributed.ok || !hostBusy.ok;
  for (const consumer of summary.top ?? []) {
    const cores = finiteCores(consumer.cores);
    if (cores === null || typeof consumer.id !== "string") {
      malformed = true;
      break;
    }
    consumers.push({ ...consumer, cores, user_cores: finiteCores(consumer.user_cores) ?? 0, system_cores: finiteCores(consumer.system_cores) ?? 0 });
  }
  if (malformed) return { consumers: [], other: null, unattributed: null, hostBusy: null };
  return { consumers, other: other.cores, unattributed: unattributed.cores, hostBusy: hostBusy.cores };
}

// Without the host total and without a single row nobody measured anything:
// that is no distribution, never "idle".
function distributionOf(rows: ConsumerRow[], busy: number | null): ConsumerDistribution | null {
  if (busy === null && rows.length === 0) return null;
  const total = busy ?? rows.reduce((sum, row) => sum + row.cores, 0);
  if (total < CPU_CONSUMERS_IDLE_BUSY_CORES) return "idle";
  const top = rows.find((row) => row.type === "consumer");
  if (!top) return null;
  const share = top.cores / total;
  if (share >= DOMINANT_SHARE) return "dominant";
  const tail = rows.find((row) => row.type === "other")?.cores ?? 0;
  if (share < SPREAD_SHARE && tail / total >= SPREAD_TAIL_SHARE) return "spread";
  return "mixed";
}

// hasFigures tells a snapshot that carries figures from one that carries
// none usable: the latter is drawn as "no data", never as an idle host.
export function hasFigures(view: ConsumerView): boolean {
  return view.hostBusyCores !== null || view.rows.length > 0;
}

export function buildConsumerView(summary: CPUConsumersSummary | undefined, inventory: Inventory | null): ConsumerView | null {
  // A hub older than ADR-0033 sends no field at all: there is nothing to
  // say, and the panel renders nothing rather than guessing a state.
  if (!summary) return null;
  const snapshot = hasSnapshot(summary.state);
  const base: ConsumerView = {
    state: summary.state,
    reason: summary.state === "unavailable" ? nonEmpty(summary.reason) ?? null : null,
    intervalSeconds: summary.interval_seconds,
    windowStart: snapshot ? summary.window_start ?? null : null,
    windowEnd: snapshot ? summary.window_end ?? null : null,
    onlineCPUs: snapshot && typeof summary.online_cpus === "number" && summary.online_cpus > 0 ? summary.online_cpus : null,
    hostBusyCores: null,
    coverage: snapshot ? nonEmpty(summary.coverage) ?? null : null,
    coverageReason: snapshot ? nonEmpty(summary.coverage_reason) ?? null : null,
    rows: [],
    source: null,
    distribution: null,
  };
  if (!snapshot) return base;

  const full = inventory !== null && inventory.kind === "cpu_consumers" && sameInstant(inventory.attrs?.window_end, summary.window_end)
    ? fromSnapshot(inventory)
    : null;
  const source = full ?? fromExtract(summary);
  const rows: ConsumerRow[] = source.consumers.map((consumer, index) => ({ key: `c-${index}-${consumer.id}`, type: "consumer", consumer, cores: consumer.cores }));
  // A remainder of exactly zero is a measurement, but a row of nothing is
  // noise; one the hub did not send is absent, never zero.
  if (source.other !== null && source.other > 0) rows.push({ key: "other", type: "other", consumer: null, cores: source.other });
  if (source.unattributed !== null && source.unattributed > 0) rows.push({ key: "unattributed", type: "unattributed", consumer: null, cores: source.unattributed });

  // The snapshot path may lack host_busy_cores; the extract's figure of
  // the same window is then the total, unless the extract itself is
  // malformed (fromExtract already rejected it).
  const hostBusy = source.hostBusy ?? (full ? fromExtract(summary).hostBusy : null);
  return { ...base, hostBusyCores: hostBusy, rows, source: full ? "snapshot" : "extract", distribution: distributionOf(rows, hostBusy) };
}

// unescapeSystemd reverses systemd's \xNN escaping for display (ADR-0033
// section 2). Only printable characters are unescaped: an escaped control
// byte stays in its escaped, visible form. The result is text, never markup.
export function unescapeSystemd(value: string): string {
  return value.replace(/\\x([0-9a-fA-F]{2})/g, (escaped, hex: string) => {
    const code = Number.parseInt(hex, 16);
    return code >= 0x20 && code < 0x7f ? String.fromCharCode(code) : escaped;
  });
}

export interface ConsumerLabel {
  // What the row leads with: the unit, the user, the container.
  name: string;
  // Where it lives, as context: the parent slice. Empty at the root.
  parent: string;
  // A container the hub could not name: the panel says so in words, with
  // the id in place of the name.
  unnamed: boolean;
}

function splitPath(id: string): { leaf: string; parent: string } {
  const readable = unescapeSystemd(id);
  const cut = readable.lastIndexOf("/");
  return cut < 0 ? { leaf: readable, parent: "" } : { leaf: readable.slice(cut + 1), parent: readable.slice(0, cut) };
}

// The unit-type suffix adds nothing once the row states the kind, and on a
// phone it spends the room the distinguishing part of the name needs. The
// full id, suffix included, stays in the title and the row's detail.
const DISPLAY_SUFFIX: Record<string, RegExp> = {
  systemd_unit: /\.service$/,
  container: /\.scope$/,
  vm: /\.scope$/,
};

function trimSuffix(leaf: string, kind: string): string {
  const suffix = DISPLAY_SUFFIX[kind];
  const trimmed = suffix ? leaf.replace(suffix, "") : leaf;
  return trimmed === "" ? leaf : trimmed;
}

export function consumerLabel(consumer: CPUConsumer): ConsumerLabel {
  const split = splitPath(consumer.id);
  const parent = split.parent;
  const leaf = consumer.residual ? split.leaf : trimSuffix(split.leaf, consumer.kind);
  if (consumer.kind === "user_slice") {
    const name = consumer.user_name ?? (consumer.uid ? `UID ${consumer.uid}` : leaf);
    return { name, parent, unnamed: false };
  }
  if (consumer.kind === "container") {
    if (consumer.container_name) return { name: consumer.container_name, parent, unnamed: false };
    return { name: consumer.container_id ?? leaf, parent, unnamed: true };
  }
  return { name: leaf, parent, unnamed: false };
}

// containersShare is the containers' share of the host's busy CPU, or null
// when either figure is missing. It only compares two measured numbers.
export function containersShare(containersCores: number | null, hostBusyCores: number | null): number | null {
  if (containersCores === null || hostBusyCores === null || !Number.isFinite(containersCores) || !(hostBusyCores > 0)) return null;
  return containersCores / hostBusyCores;
}

export function topConsumer(view: ConsumerView | null): ConsumerRow | null {
  return view?.rows.find((row) => row.type === "consumer") ?? null;
}

// middleEllipsis splits a name so the panel can cut it in the middle rather
// than at the end. Consumers of one family share a long prefix and differ
// in their last segment — actions.runner.…runner-01, …runner-02 — so an end
// ellipsis turns eight different units into eight identical lines. The tail
// starts at a separator when one leaves 6 to 20 characters, otherwise it is
// the last 12. A short name is not split.
export function middleEllipsis(name: string): [head: string, tail: string] {
  if (name.length <= 24) return [name, ""];
  for (let i = name.length - 7; i >= 0 && name.length - i <= 21; i -= 1) {
    if (".-@_/:".includes(name[i])) return [name.slice(0, i + 1), name.slice(i + 1)];
  }
  return [name.slice(0, -12), name.slice(-12)];
}
