import { useState } from "react";
import type { ContainerHealth, ContainerSeries, ContainerState, Inventory, SeriesPoint } from "../api";
import { useTranslation } from "../i18n";
import type { Dictionary } from "../i18n/types";
import { useNarrowViewport } from "../narrowViewport";
import { ageSeconds, formatAge } from "../relativeTime";
import { CONTAINERS_MINOR_SHARE, containersShare } from "../cpuConsumers";

const CONTAINER_PANEL_PREFERENCES_KEY = "bitacora_container_panel_preferences";

// One logical CPU is the reference a per-container meter is read against, so a
// quarter-core container does not look saturated on an idle host. A container
// that genuinely exceeds one core raises the ceiling for everyone, keeping the
// bars comparable to each other instead of clipping the busiest one.
const CPU_METER_FLOOR_CORES = 1;

// The docker collector runs every 30 s (cmd/bitacora-agent/main.go) and
// publishes no inventory while docker-socket-proxy is failing, so the hub
// keeps the last good snapshot and its reported_at. Two minutes is four
// cycles: past a single slow or skipped cycle, short enough that an outage
// is named before the operator acts on the states.
export const CONTAINER_STATE_STALE_AFTER_SECONDS = 120;

export function containerStateIsStale(reportedAt: string | undefined | null, now = Date.now()): boolean {
  const age = ageSeconds(reportedAt, now);
  return age !== null && age > CONTAINER_STATE_STALE_AFTER_SECONDS;
}

export interface ContainerPanelPreferences { expanded: boolean; }
// Expanded by default on a desktop: the per-container grid is the answer to
// "what is eating this machine", and a collapsed panel made the operator
// click before the page said anything at all. The toggle stays, so a host
// with forty containers can still be folded back to its totals.
//
// On a phone the default flips. The header keeps the totals — active count,
// cores and memory, all in words — so the collapsed panel still answers the
// question; what folds is the per-container breakdown behind it, which on a
// forty-container host was several screens of a page ADR-0014 wants read on
// a phone. An operator's own stored choice always wins over both defaults.
export function defaultContainerPanelPreferences(narrow: boolean): ContainerPanelPreferences {
  return { expanded: !narrow };
}

// ContainerLiveness is what the panel actually needs to decide: is this
// container serving, held, finished, or did nobody say?
//
// "unreported" is the one that must not be collapsed into the others. It
// is the state of a host with no docker-socket-proxy deployed (ADR-0005's
// documented degraded mode) and of a container the proxy did not mention,
// and in both cases the honest answer is silence. Folding it into
// "running" would be the panel reassuring an operator on no evidence;
// folding it into "stopped" would raise an alarm on just as little.
export type ContainerLiveness = "running" | "paused" | "stopped" | "unreported";

// ContainerStateReport is one container's entry in the "docker_container"
// inventory. Every field is null when the agent did not report it — an
// image with no healthcheck has no health, and that is not "healthy".
export interface ContainerStateReport {
  // The Docker name the agent sent in InventoryItem.Name. It is what a
  // stopped container is shown as, since it has no series to name it.
  name: string | null;
  state: ContainerState | null;
  health: ContainerHealth | null;
  image: string | null;
  // Docker's own status line ("Up 3 hours", "Exited (0) 2 days ago").
  status: string | null;
  startedAt: string | null;
}

const RUNNING_STATES = new Set<string>(["running", "restarting"]);
const STOPPED_STATES = new Set<string>(["created", "exited", "dead", "removing"]);

// livenessOf classifies Docker's state word. A state this build does not
// know is deliberately NOT guessed at: it is still printed verbatim in the
// cell, but it is counted as unreported, because "removing" and "running"
// are opposite answers and picking the wrong default is worse than
// admitting the word is new.
export function livenessOf(state: ContainerState | null): ContainerLiveness {
  if (state === null || state === "") return "unreported";
  if (RUNNING_STATES.has(state)) return "running";
  if (state === "paused") return "paused";
  if (STOPPED_STATES.has(state)) return "stopped";
  return "unreported";
}

function attr(attrs: Record<string, string> | undefined, key: string): string | null {
  const value = attrs?.[key];
  return typeof value === "string" && value.trim() !== "" ? value.trim() : null;
}

// readContainerStates indexes the inventory by the same 12-character
// container id the metrics are labelled with (ADR-0006), which is what
// lets a series and a state be recognised as the same container.
//
// A null inventory is "the hub has no snapshot": no proxy deployed, or a
// proxy that could not be reached. It yields an empty map, and an empty
// map is what makes the panel say nothing rather than guess.
export function readContainerStates(inventory: Inventory | null): Map<string, ContainerStateReport> {
  const states = new Map<string, ContainerStateReport>();
  for (const item of inventory?.items ?? []) {
    if (!item.id) continue;
    states.set(item.id, {
      name: typeof item.name === "string" && item.name.trim() !== "" ? item.name.trim() : null,
      state: attr(item.attrs, "state"),
      health: attr(item.attrs, "health"),
      image: attr(item.attrs, "image"),
      status: attr(item.attrs, "status"),
      startedAt: attr(item.attrs, "started_at"),
    });
  }
  return states;
}

// ContainerSnapshot is one container's current state: the latest point of each
// of its own series, plus whether it is still reporting.
//
// A null value is "no reading", never zero. The two are different answers and
// only one of them is true for a container that has stopped.
export interface ContainerSnapshot {
  container: ContainerSeries;
  cpuCoresUsed: number | null;
  memoryBytes: number | null;
  lastSeen: string | null;
  // active is a fact about telemetry, not about Docker: this container
  // had a sample in the most recent collection cycle. It drives the
  // totals, because that is the resource usage actually being observed.
  active: boolean;
  // report is what the proxy said, or null when it said nothing.
  report: ContainerStateReport | null;
  liveness: ContainerLiveness;
}

export interface ContainerOverview {
  rows: ContainerSnapshot[];
  activeCount: number;
  totalCPUCoresUsed: number | null;
  totalMemoryBytes: number | null;
  cpuMeterCeiling: number;
  memoryMeterCeiling: number;
  // stateReported is false when not one container came with a state, i.e.
  // nothing is deployed to tell us. The panel then renders exactly as it
  // did before this existed: no dots, no state words, no claim.
  stateReported: boolean;
  // runningCount is Docker state "running" only. A container in
  // "restarting" is crash-looping, not serving, and is counted apart so the
  // header never folds it into a reassuring "running".
  runningCount: number;
  restartingCount: number;
  pausedCount: number;
  stoppedCount: number;
  unreportedCount: number;
  // unhealthyCount is independent of the lifecycle counts: an unhealthy
  // container is still "running". Containers with no healthcheck are never
  // counted here (absent is not healthy, and not unhealthy either).
  unhealthyCount: number;
}

function latestPoint(points: SeriesPoint[]): SeriesPoint | null {
  let latest: SeriesPoint | null = null;
  for (const point of points) {
    if (!Number.isFinite(point.value) || !Number.isFinite(new Date(point.ts).getTime())) continue;
    if (latest === null || new Date(point.ts).getTime() > new Date(latest.ts).getTime()) latest = point;
  }
  return latest;
}

function laterInstant(left: string | null, right: string | null): string | null {
  if (left === null) return right;
  if (right === null) return left;
  return new Date(right).getTime() > new Date(left).getTime() ? right : left;
}

// summariseContainers reduces each container's series to its current reading.
//
// "Current" is the most recent collection cycle present in the window, not
// "each container's own last point". The agent stamps every metric of one
// cycle with the same instant (collector.CycleSink), so a container missing
// from that instant is a container that is no longer running. Carrying its
// last known values into the header totals would report resources that are not
// being used; reporting it as zero would claim it is running and idle. It is
// listed, marked, and left out of the totals.
//
// The CPU values here are the per-container rates the hub already derived
// inside each container's own series. They are only ever added up afterwards,
// which is the whole reason a container starting or stopping mid-window does
// not show up as a spike.
export function summariseContainers(containers: ContainerSeries[], states: Map<string, ContainerStateReport> = new Map()): ContainerOverview {
  const snapshots: ContainerSnapshot[] = containers.map((container) => {
    const cpu = latestPoint(container.cpu_cores_used);
    const memory = latestPoint(container.memory_bytes);
    const report = states.get(container.container_id) ?? null;
    return {
      container,
      cpuCoresUsed: cpu?.value ?? null,
      memoryBytes: memory?.value ?? null,
      lastSeen: laterInstant(cpu?.ts ?? null, memory?.ts ?? null),
      active: false,
      report,
      liveness: livenessOf(report?.state ?? null),
    };
  });

  // A stopped container has no cgroup scope, so it produces no series at
  // all — which is exactly why it used to vanish from this panel instead
  // of appearing as stopped. The inventory is the only place it exists,
  // so rows are the union of the two sources, not just the series.
  const seen = new Set(containers.map((container) => container.container_id));
  for (const [id, report] of states) {
    if (seen.has(id)) continue;
    snapshots.push({
      container: { container_id: id, container_name: report.name ?? id, cpu_cores_used: [], memory_bytes: [] },
      cpuCoresUsed: null,
      memoryBytes: null,
      lastSeen: null,
      active: false,
      report,
      liveness: livenessOf(report.state),
    });
  }

  const currentCycle = snapshots.reduce<string | null>((latest, snapshot) => laterInstant(latest, snapshot.lastSeen), null);
  const rows = snapshots.map((snapshot) => ({ ...snapshot, active: snapshot.lastSeen !== null && snapshot.lastSeen === currentCycle }));

  rows.sort((left, right) => {
    // With a reported state, the state decides the order: a running
    // container the agent has not sampled yet still belongs above a
    // container Docker says has exited.
    const byLiveness = livenessRank(left) - livenessRank(right);
    if (byLiveness !== 0) return byLiveness;
    const byLoad = (right.cpuCoresUsed ?? -1) - (left.cpuCoresUsed ?? -1);
    if (byLoad !== 0) return byLoad;
    return left.container.container_name.localeCompare(right.container.container_name);
  });

  const active = rows.filter((row) => row.active);
  const cpuReadings = active.map((row) => row.cpuCoresUsed).filter((value): value is number => value !== null);
  const memoryReadings = active.map((row) => row.memoryBytes).filter((value): value is number => value !== null);
  const countOf = (liveness: ContainerLiveness) => rows.filter((row) => row.liveness === liveness).length;
  const restartingCount = rows.filter((row) => row.report?.state === "restarting").length;

  return {
    rows,
    activeCount: active.length,
    totalCPUCoresUsed: cpuReadings.length === 0 ? null : cpuReadings.reduce((total, value) => total + value, 0),
    totalMemoryBytes: memoryReadings.length === 0 ? null : memoryReadings.reduce((total, value) => total + value, 0),
    cpuMeterCeiling: Math.max(CPU_METER_FLOOR_CORES, ...cpuReadings),
    memoryMeterCeiling: Math.max(0, ...memoryReadings),
    // Every count below is derived from the same per-row liveness the
    // cells render, so the header cannot disagree with the grid under it.
    stateReported: rows.some((row) => row.report?.state != null),
    runningCount: countOf("running") - restartingCount,
    restartingCount,
    unhealthyCount: rows.filter((row) => row.report?.health === "unhealthy").length,
    pausedCount: countOf("paused"),
    stoppedCount: countOf("stopped"),
    unreportedCount: countOf("unreported"),
  };
}

// livenessRank orders the grid: serving first, held next, finished after
// that. Without a reported state it falls back to "is it still sending
// samples", which is the order this panel had before states existed.
function livenessRank(row: ContainerSnapshot): number {
  switch (row.liveness) {
    case "running":
      return 0;
    case "paused":
      return 1;
    case "stopped":
      return 3;
    default:
      return row.active ? 0 : 2;
  }
}

// readContainerPanelChoice returns the operator's own stored choice, or null
// when they have never made one. The distinction matters: with no choice
// stored the panel follows the viewport, so a phone folds the grid and a
// desktop does not. Collapsing them into a single boolean is what would let
// one visit on a phone decide how the desktop opens forever.
export function readContainerPanelChoice(storage?: Storage | null): boolean | null {
  try {
    const target = storage === undefined && typeof window !== "undefined" ? window.localStorage : storage;
    const value = target?.getItem(CONTAINER_PANEL_PREFERENCES_KEY);
    if (!value) return null;
    const parsed: unknown = JSON.parse(value);
    if (typeof parsed !== "object" || parsed === null) return null;
    const candidate = parsed as Partial<ContainerPanelPreferences>;
    return typeof candidate.expanded === "boolean" ? candidate.expanded : null;
  } catch { return null; }
}

export function readContainerPanelPreferences(storage?: Storage | null, narrow = false): ContainerPanelPreferences {
  const chosen = readContainerPanelChoice(storage);
  return chosen === null ? defaultContainerPanelPreferences(narrow) : { expanded: chosen };
}

function saveContainerPanelPreferences(preferences: ContainerPanelPreferences): void {
  try { window.localStorage.setItem(CONTAINER_PANEL_PREFERENCES_KEY, JSON.stringify(preferences)); } catch {
    // Storage can be unavailable in private browsing or restricted embeds.
  }
}

// NO_READING is the numeric column's placeholder, matching formatBytes' own
// dash for an unusable value. The readable sentence lives in the row's
// screen-reader text: "Sin muestras todavía" does not fit a numeric slot and
// pushed the value out of its column when it was rendered there.
const NO_READING = "\u2014";

function meterWidth(value: number | null, ceiling: number): string {
  if (value === null || ceiling <= 0) return "0%";
  return `${Math.max(0, Math.min(1, value / ceiling)) * 100}%`;
}

interface Props {
  containers: ContainerSeries[];
  formatBytes: (value: number) => string;
  // state is the "docker_container" inventory, or null when the hub has
  // none for this host. Null is a supported state of the world, not an
  // error: without docker-socket-proxy the panel keeps showing resources
  // and simply does not speak about lifecycle (ADR-0005, ADR-0012).
  state?: Inventory | null;
  // The host's busy cores from the current CPU consumer snapshot (ADR-0033),
  // or null without one. With it, the panel says in words when containers
  // are not where the host's CPU goes, instead of leaving a small total for
  // the reader to interpret.
  hostBusyCores?: number | null;
}

// Below this many busy cores the host is idle, and "containers are not the
// cause" would be answering a question nobody is asking.
const NOT_THE_CAUSE_MIN_BUSY_CORES = 0.5;

// stateClass keeps colour as reinforcement only — the word beside the dot
// is the answer, exactly as .tunnel-state does for VPN tunnels.
function stateClass(row: ContainerSnapshot): string {
  // Restarting is its own look: it is counted apart from "running" in the
  // header and must not be drawn in the green of a healthy service.
  return row.report?.state === "restarting" ? "container-state container-state--restarting" : `container-state container-state--${row.liveness}`;
}

// healthClass maps the health words this build knows onto CSS classes. An
// agent-supplied string is never interpolated into a class name: anything
// else gets the neutral class and is still printed as text.
function healthClass(health: string): string {
  switch (health) {
    case "healthy":
    case "unhealthy":
    case "starting":
      return `container-health container-health--${health}`;
    default:
      return "container-health container-health--other";
  }
}

// stateText prints Docker's own word, translated when we have a word for
// it and verbatim when we do not. An unrecognised state is still
// information; replacing it with "unknown" would throw it away.
function stateText(t: Dictionary, row: ContainerSnapshot): string {
  const state = row.report?.state ?? null;
  if (state === null) return t.containersStateUnreported;
  return t.containersStateLabel(state);
}

// containerTitle keeps the identifiers and the detail the cell has no room
// for — image, Docker's status line, start instant — on hover, where
// #2077 already put the container id.
function containerTitle(row: ContainerSnapshot): string {
  const parts = [row.container.container_name, row.container.container_id];
  if (row.report?.image != null) parts.push(row.report.image);
  if (row.report?.status != null) parts.push(row.report.status);
  if (row.report?.startedAt != null) parts.push(row.report.startedAt);
  return parts.join(" · ");
}

export default function ContainerPanel({ containers, formatBytes, state = null, hostBusyCores = null }: Props) {
  const { t, intlTag } = useTranslation();
  const narrow = useNarrowViewport();
  const [chosen, setChosen] = useState(() => readContainerPanelChoice());
  const expanded = chosen ?? !narrow;
  const overview = summariseContainers(containers, readContainerStates(state));
  const cores = new Intl.NumberFormat(intlTag, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  const detailsID = "container-details";
  // Said in the always-visible header, in words: the grid that shows the
  // states is folded on a phone, and a kept snapshot looks identical to a
  // fresh one otherwise.
  const stateStale = overview.stateReported && containerStateIsStale(state?.reported_at);
  const stateAge = stateStale ? formatAge(state?.reported_at, intlTag) : null;
  const share = containersShare(overview.totalCPUCoresUsed, hostBusyCores);
  const notTheCause = share !== null && share <= CONTAINERS_MINOR_SHARE && hostBusyCores !== null && hostBusyCores >= NOT_THE_CAUSE_MIN_BUSY_CORES;

  // Written only when the operator actually toggles. Persisting the viewport
  // default instead would turn "this page was once opened on a phone" into a
  // stored preference the operator never expressed.
  const toggle = () => {
    const next = !expanded;
    setChosen(next);
    saveContainerPanelPreferences({ expanded: next });
  };

  return <article className="control-panel container-panel">
    <div className="panel-title-row container-panel-header">
      <div>
        <h2>{t.containersTitle}</h2>
        <p className="container-panel-note">{t.containersSubtitle}</p>
        {/* Said once, in words, rather than left for the operator to
            infer from cells that show no state: the panel is not claiming
            everything is fine, it was never told. */}
        {!overview.stateReported && overview.rows.length > 0 && <p className="container-panel-note">{t.containersStateUnavailable}</p>}
        {notTheCause && <p className="container-panel-note container-panel-not-cause">{t.containersNotTheCause(cores.format(overview.totalCPUCoresUsed ?? 0), cores.format(hostBusyCores ?? 0))}</p>}
      </div>
      {/* The totals have to survive the collapsed state: a panel that hides
          both the detail and the sum answers nothing. The toggle sits with
          them so the collapsed panel stays one compact band. */}
      <div className="container-panel-totals">
        {/* Lifecycle counts are shown only when Docker reported lifecycle
            state. A missing proxy makes resource telemetry possible, but it
            cannot prove that a quiet container has stopped or that a sampled
            one is running. */}
        {overview.stateReported && <>
          <span className="container-panel-count">{t.containersActiveCount(overview.runningCount)}</span>
          {/* A folded summary states the worst thing it hides (DESIGN.md):
              unhealthy, restarting and state-less containers are spelled out
              in words here, because the grid that shows them is folded on a
              phone. Zero counts are never printed. */}
          {overview.unhealthyCount > 0 && <span className="container-panel-count container-panel-alert">{t.containersUnhealthyCount(overview.unhealthyCount)}</span>}
          {overview.restartingCount > 0 && <span className="container-panel-count container-panel-alert">{t.containersRestartingCount(overview.restartingCount)}</span>}
          {overview.pausedCount > 0 && <span className="container-panel-count">{t.containersPausedCount(overview.pausedCount)}</span>}
          {overview.stoppedCount > 0 && <span className="container-panel-count container-panel-stopped">{t.containersStoppedCount(overview.stoppedCount)}</span>}
          {overview.unreportedCount > 0 && <span className="container-panel-count">{t.containersUnreportedCount(overview.unreportedCount)}</span>}
        </>}
        {stateAge !== null && <span className="container-panel-count inventory-reported--stale">{t.containersStateAge(stateAge)}</span>}
        {overview.totalCPUCoresUsed !== null && <strong>{t.containersCoresUsed(cores.format(overview.totalCPUCoresUsed))}</strong>}
        {overview.totalMemoryBytes !== null && <strong className="container-panel-memory">{t.containersMemoryUsed(formatBytes(overview.totalMemoryBytes))}</strong>}
        {overview.rows.length > 0 && <button type="button" className="cpu-details-toggle" aria-expanded={expanded} aria-controls={detailsID} onClick={toggle}>
          {expanded ? t.containersDetailsHide : t.containersDetailsShow}
        </button>}
      </div>
    </div>

    {overview.rows.length === 0 ? <p className="container-empty">{t.containersPending}</p> : (
      /* A grid of cells rather than one full-width row per container: three
         columns fit roughly three times as many containers into the same
         height, which is what lets the services column stay on the first
         screen beside the other two. The container id moves into the cell's
         title; it is an identifier, not something the eye scans. */
      expanded && <ul className="container-grid" id={detailsID} aria-label={t.containersTitle}>
        {overview.rows.map((row) => {
          // A container Docker calls stopped reads as stopped whatever
          // the samples say, and one that merely went quiet keeps the
          // older, weaker claim: it is no longer reporting.
          const stopped = row.liveness === "stopped";
          const dimmed = stopped || !row.active;
          return <li className={`container-cell${dimmed ? " container-cell--stopped" : ""}`} key={row.container.container_id}>
            <div className="container-cell-identity">
              <strong title={containerTitle(row)}>{row.container.container_name}</strong>
              {/* Only one badge: Docker's own word when there is one,
                  and the telemetry observation only when there is not.
                  Printing both would say the same thing twice in a cell
                  three columns wide. */}
              {overview.stateReported && <span className={stateClass(row)}>{stateText(t, row)}</span>}
              {row.report?.health != null && <small className={healthClass(row.report.health)}>{t.containersHealthLabel(row.report.health)}</small>}
            </div>

            {/* A stopped container has no current CPU or memory to show,
                and a dash in a numeric column does not say why. The word
                replaces both readings, and the meters go with them: an
                empty track still reads as a live measurement of zero. */}
            {stopped ? (
              <div className="container-cell-reading container-cell-reading--stopped">
                <strong>{t.containersStoppedReading}</strong>
                <span className="sr-only">{t.containersStateReading(row.container.container_name, stateText(t, row))}</span>
              </div>
            ) : (
              <>
                <div className="container-cell-reading">
                  <span className="container-meter" aria-hidden="true"><span style={{ width: meterWidth(row.active ? row.cpuCoresUsed : null, overview.cpuMeterCeiling) }} /></span>
                  <strong>{row.cpuCoresUsed === null ? NO_READING : t.containersCoresUsed(cores.format(row.cpuCoresUsed))}</strong>
                  <span className="sr-only">{t.containersCPUReading(row.container.container_name, row.cpuCoresUsed === null ? t.noSamples : cores.format(row.cpuCoresUsed))}</span>
                </div>

                <div className="container-cell-reading">
                  <span className="container-meter container-meter--memory" aria-hidden="true"><span style={{ width: meterWidth(row.active ? row.memoryBytes : null, overview.memoryMeterCeiling) }} /></span>
                  <strong>{row.memoryBytes === null ? NO_READING : formatBytes(row.memoryBytes)}</strong>
                  <span className="sr-only">{t.containersMemoryReading(row.container.container_name, row.memoryBytes === null ? t.noSamples : formatBytes(row.memoryBytes))}</span>
                </div>
              </>
            )}
          </li>;
        })}
      </ul>
    )}
  </article>;
}
