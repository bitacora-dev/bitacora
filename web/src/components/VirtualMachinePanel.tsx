import type { Inventory, InventoryItem, SeriesPoint, VMSeries } from "../api";
import { useTranslation } from "../i18n";

// The panel answers one question — "what virtual machines does this host
// have, and what are they doing" — from two sources that have to be joined,
// because neither one answers it alone:
//
//   * the `vm` Inventory lists every domain, running or not, with its state
//     and its declared allocation. A shut-off VM exists only here.
//   * summary.vms carries the CPU rate the hub differentiated per domain,
//     and only running domains have one at all.
//
// The join key is the libvirt UUID, the only identity libvirt keeps stable
// across a rename.
//
// A host without libvirt renders nothing. The `vm` collector only registers
// when the vm.libvirt capability is detected, so a missing inventory means
// "no libvirt here" — not "zero VMs". An inventory that arrived with no
// items does say "libvirt is here and has no domains", and that is a
// different sentence worth printing.

// A VM is read against its own vCPU allocation, not against the host: a
// 1-vCPU VM pinning its single core is at 100 %, which is the fact an
// operator needs, even on a 32-core host where it is 3 % of the machine.
const CPU_RATIO_CEILING = 1;

export interface VMRow {
  uuid: string;
  name: string;
  // The raw libvirt state key ("running", "shutoff", "paused", ...). The
  // dictionary turns it into words; nothing here parses it for meaning
  // beyond the `running` flag the collector already derived.
  state: string;
  running: boolean;
  vcpuCount: number | null;
  memoryBytes: number | null;
  maxMemoryBytes: number | null;
  // Fractions of one logical CPU, as the hub reports it. null means no
  // reading — never zero, which would claim the VM is up and idle.
  cpuCoresUsed: number | null;
  // cpuCoresUsed against vcpuCount, 0–1. null when either side is missing:
  // a percentage of an unknown allocation is not a number worth drawing.
  cpuRatio: number | null;
}

export interface VMOverview {
  rows: VMRow[];
  runningCount: number;
  totalCount: number;
}

function text(attrs: Record<string, string> | undefined, key: string): string | null {
  const value = attrs?.[key];
  return typeof value === "string" && value.trim() !== "" ? value.trim() : null;
}

// A count or a byte figure the agent could not determine must stay absent
// rather than collapse into 0: "0 vCPU" and "no reading" are different
// claims and only one of them can be true.
export function wholeNumber(value: string | undefined): number | null {
  if (value === undefined || value.trim() === "") return null;
  const parsed = Number(value);
  if (!Number.isFinite(parsed) || parsed < 0) return null;
  return Math.trunc(parsed);
}

function latestPoint(points: SeriesPoint[] | undefined): number | null {
  if (!points || points.length === 0) return null;
  let latest: SeriesPoint | null = null;
  for (const point of points) {
    if (!Number.isFinite(point.value) || Number.isNaN(new Date(point.ts).getTime())) continue;
    if (latest === null || new Date(point.ts).getTime() > new Date(latest.ts).getTime()) latest = point;
  }
  return latest?.value ?? null;
}

// cpuRatio is the domain's current usage against its own vCPU allocation.
// Zero vCPUs is rejected rather than divided by: it means the allocation is
// unknown, not that the VM has no processor.
export function cpuRatio(cpuCoresUsed: number | null, vcpuCount: number | null): number | null {
  if (cpuCoresUsed === null || vcpuCount === null || vcpuCount <= 0) return null;
  const ratio = cpuCoresUsed / vcpuCount;
  if (!Number.isFinite(ratio) || ratio < 0) return null;
  // A VM can briefly measure over its own allocation (the hypervisor's
  // accounting and the sampling interval do not line up exactly). Clamping
  // keeps the meter inside its track; the number itself is still the
  // measured one.
  return Math.min(ratio, CPU_RATIO_CEILING);
}

export function readVMRow(item: InventoryItem, series: VMSeries | undefined): VMRow {
  const vcpuCount = wholeNumber(item.attrs?.vcpu_count);
  const cpuCoresUsed = latestPoint(series?.cpu_cores_used);
  return {
    uuid: item.id,
    // The inventory guarantees an id but a name can in principle be blank;
    // never render an empty row label.
    name: item.name || item.id,
    state: text(item.attrs, "state") ?? "nostate",
    running: item.attrs?.running === "true",
    vcpuCount,
    memoryBytes: wholeNumber(item.attrs?.memory_bytes),
    maxMemoryBytes: wholeNumber(item.attrs?.max_memory_bytes),
    cpuCoresUsed,
    cpuRatio: cpuRatio(cpuCoresUsed, vcpuCount),
  };
}

// summariseVMs joins the two sources and orders the table.
//
// Running VMs first, then by load, then by name: the ordering follows what
// an operator is looking for, and a VM that is merely present should not
// push a busy one down the list. The name breaks ties so the order is
// stable between polls rather than reshuffling on every refresh.
export function summariseVMs(inventory: Inventory | null, vms: VMSeries[]): VMOverview {
  const items = inventory?.items ?? [];
  const byUUID = new Map(vms.map((series) => [series.uuid, series]));

  const rows = items.map((item) => readVMRow(item, byUUID.get(item.id)));
  rows.sort((left, right) => {
    if (left.running !== right.running) return left.running ? -1 : 1;
    const byLoad = (right.cpuRatio ?? -1) - (left.cpuRatio ?? -1);
    if (byLoad !== 0) return byLoad;
    return left.name.localeCompare(right.name);
  });

  return {
    rows,
    runningCount: rows.filter((row) => row.running).length,
    totalCount: rows.length,
  };
}

// NO_READING matches the dash the other panels use for a value that exists
// as a column but not as a number.
const NO_READING = "—";

function meterWidth(ratio: number | null): string {
  if (ratio === null) return "0%";
  return `${Math.max(0, Math.min(1, ratio)) * 100}%`;
}

interface Props {
  inventory: Inventory | null;
  vms: VMSeries[];
  formatBytes: (value: number) => string;
}

export default function VirtualMachinePanel({ inventory, vms, formatBytes }: Props) {
  const { t, intlTag } = useTranslation();

  // No libvirt on this host: the capability was never detected, so no
  // collector ran and there is nothing to say. Drawing an empty panel would
  // spend a row of a dense overview on the absence of a feature.
  if (inventory === null) return null;

  const overview = summariseVMs(inventory, vms);
  const percent = new Intl.NumberFormat(intlTag, { style: "percent", maximumFractionDigits: 0 });

  return (
    <article className="control-panel vm-panel">
      <div className="panel-title-row vm-panel-header">
        <div>
          <h2>{t.vmTitle}</h2>
          <p className="vm-panel-note">{t.vmSubtitle}</p>
        </div>
        <div className="vm-panel-totals">
          <span className="vm-panel-count">{t.vmRunningCount(overview.runningCount)}</span>
          {overview.totalCount - overview.runningCount > 0 && (
            <span className="vm-panel-count vm-panel-count--idle">{t.vmNotRunningCount(overview.totalCount - overview.runningCount)}</span>
          )}
        </div>
      </div>

      {overview.rows.length === 0 ? (
        /* libvirt answered and has no domains. That is a real answer, and a
           different one from "this host has no libvirt" above. */
        <p className="vm-empty">{t.vmEmpty}</p>
      ) : (
        <table className="vm-table">
          <caption className="sr-only">{t.vmTitle}</caption>
          <thead>
            <tr>
              <th scope="col">{t.vmColumnName}</th>
              <th scope="col">{t.vmColumnVCPU}</th>
              <th scope="col">{t.vmColumnMemory}</th>
              <th scope="col">{t.vmColumnCPU}</th>
            </tr>
          </thead>
          <tbody>
            {overview.rows.map((row) => (
              <tr key={row.uuid} className={row.running ? "vm-row" : "vm-row vm-row--idle"}>
                <th scope="row" className="vm-cell-identity">
                  {/* The UUID is an identifier, not something the eye
                      scans, so it stays in the row's title like the
                      container id does. */}
                  <strong title={`${row.name} · ${row.uuid}`}>{row.name}</strong>
                  <small className={`vm-state vm-state--${row.state}`}>{t.vmState(row.state)}</small>
                </th>
                <td className="vm-cell-number">{row.vcpuCount === null ? NO_READING : t.vmVCPUCount(row.vcpuCount)}</td>
                <td className="vm-cell-number">
                  {row.memoryBytes === null ? NO_READING : formatBytes(row.memoryBytes)}
                  {/* The ceiling only earns its space when it differs from
                      the current allocation, which is the case that tells an
                      operator the VM can still grow. */}
                  {row.maxMemoryBytes !== null && row.memoryBytes !== null && row.maxMemoryBytes !== row.memoryBytes && (
                    <small className="vm-memory-max">{t.vmMemoryMax(formatBytes(row.maxMemoryBytes))}</small>
                  )}
                </td>
                <td className="vm-cell-number">
                  {row.cpuRatio === null ? (
                    <span className="vm-cpu-unknown">{NO_READING}</span>
                  ) : (
                    <>
                      <span className="vm-meter" aria-hidden="true">
                        <span style={{ width: meterWidth(row.cpuRatio) }} />
                      </span>
                      <strong>{percent.format(row.cpuRatio)}</strong>
                    </>
                  )}
                  <span className="sr-only">
                    {t.vmCPUReading(row.name, row.cpuRatio === null ? t.noSamples : percent.format(row.cpuRatio))}
                  </span>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </article>
  );
}
