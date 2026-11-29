import { useState } from "react";
import type { ContainerSeries, SeriesPoint } from "../api";
import { useTranslation } from "../i18n";
import { useNarrowViewport } from "../narrowViewport";

const CONTAINER_PANEL_PREFERENCES_KEY = "bitacora_container_panel_preferences";

// One logical CPU is the reference a per-container meter is read against, so a
// quarter-core container does not look saturated on an idle host. A container
// that genuinely exceeds one core raises the ceiling for everyone, keeping the
// bars comparable to each other instead of clipping the busiest one.
const CPU_METER_FLOOR_CORES = 1;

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
  active: boolean;
}

export interface ContainerOverview {
  rows: ContainerSnapshot[];
  activeCount: number;
  totalCPUCoresUsed: number | null;
  totalMemoryBytes: number | null;
  cpuMeterCeiling: number;
  memoryMeterCeiling: number;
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
export function summariseContainers(containers: ContainerSeries[]): ContainerOverview {
  const snapshots: ContainerSnapshot[] = containers.map((container) => {
    const cpu = latestPoint(container.cpu_cores_used);
    const memory = latestPoint(container.memory_bytes);
    return {
      container,
      cpuCoresUsed: cpu?.value ?? null,
      memoryBytes: memory?.value ?? null,
      lastSeen: laterInstant(cpu?.ts ?? null, memory?.ts ?? null),
      active: false,
    };
  });

  const currentCycle = snapshots.reduce<string | null>((latest, snapshot) => laterInstant(latest, snapshot.lastSeen), null);
  const rows = snapshots.map((snapshot) => ({ ...snapshot, active: snapshot.lastSeen !== null && snapshot.lastSeen === currentCycle }));

  rows.sort((left, right) => {
    if (left.active !== right.active) return left.active ? -1 : 1;
    const byLoad = (right.cpuCoresUsed ?? -1) - (left.cpuCoresUsed ?? -1);
    if (byLoad !== 0) return byLoad;
    return left.container.container_name.localeCompare(right.container.container_name);
  });

  const active = rows.filter((row) => row.active);
  const cpuReadings = active.map((row) => row.cpuCoresUsed).filter((value): value is number => value !== null);
  const memoryReadings = active.map((row) => row.memoryBytes).filter((value): value is number => value !== null);

  return {
    rows,
    activeCount: active.length,
    totalCPUCoresUsed: cpuReadings.length === 0 ? null : cpuReadings.reduce((total, value) => total + value, 0),
    totalMemoryBytes: memoryReadings.length === 0 ? null : memoryReadings.reduce((total, value) => total + value, 0),
    cpuMeterCeiling: Math.max(CPU_METER_FLOOR_CORES, ...cpuReadings),
    memoryMeterCeiling: Math.max(0, ...memoryReadings),
  };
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

interface Props { containers: ContainerSeries[]; formatBytes: (value: number) => string; }

export default function ContainerPanel({ containers, formatBytes }: Props) {
  const { t, intlTag } = useTranslation();
  const narrow = useNarrowViewport();
  const [chosen, setChosen] = useState(() => readContainerPanelChoice());
  const expanded = chosen ?? !narrow;
  const overview = summariseContainers(containers);
  const cores = new Intl.NumberFormat(intlTag, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  const detailsID = "container-details";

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
      </div>
      {/* The totals have to survive the collapsed state: a panel that hides
          both the detail and the sum answers nothing. The toggle sits with
          them so the collapsed panel stays one compact band. */}
      <div className="container-panel-totals">
        <span className="container-panel-count">{t.containersActiveCount(overview.activeCount)}</span>
        {overview.rows.length - overview.activeCount > 0 && <span className="container-panel-count container-panel-stopped">{t.containersStoppedCount(overview.rows.length - overview.activeCount)}</span>}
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
        {overview.rows.map((row) => <li className={`container-cell${row.active ? "" : " container-cell--stopped"}`} key={row.container.container_id}>
          <div className="container-cell-identity">
            <strong title={`${row.container.container_name} · ${row.container.container_id}`}>{row.container.container_name}</strong>
            {!row.active && <small className="container-stopped-badge">{t.containersStopped}</small>}
          </div>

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
        </li>)}
      </ul>
    )}
  </article>;
}
