import type { ReactNode } from "react";
import type { Inventory, SeriesPoint, Summary } from "../api";
import { formatBytes } from "../bytes";
import { topConsumer, consumerLabel, hasFigures, type ConsumerView } from "../cpuConsumers";
import { useTranslation } from "../i18n";
import type { Dictionary } from "../i18n/types";
import { diskIOSnapshot, latestValue, memorySnapshot, storageSnapshot, sumSeries } from "../overview";
import { formatAge, instantMillis } from "../relativeTime";
import { ConsumerName } from "./CPUConsumersSection";
import CollectorStopNote, { collectorStop } from "./CollectorStopNote";
import type { CPUTemperatureReading } from "./CPUCorePanel";
import Sparkline from "./Sparkline";

// The band of constants: one container with cells divided by lines, not five
// floating cards. It is the dense overview's first answer to "is my server
// OK?" — the five host-wide numbers an operator scans before reading any
// panel, each with its own window trace behind it.
//
// It is a band rather than a card row on purpose: cards put a border, a
// radius and a shadow around every number, which is three pieces of chrome
// per fact and pushes the three columns below the fold on a 1440×900 screen.
//
// Disk I/O is a sixth cell: its value is read plus write throughput and its
// context line names each direction, so a host that only reports one of them
// says which one is missing instead of showing half a total.
//
// Nothing here substitutes zero for an unreported signal. A cell with no
// samples says so in words and draws no trace. A cell whose collector the
// agent stopped at runtime (summary.collector_stops) says that instead, with
// since when, and never prints a value read before the stop as the current
// one.

interface CellProps {
  label: string;
  value: string;
  context: ReactNode;
  points?: SeriesPoint[];
  ceiling?: number;
  tone: "cyan" | "gold" | "green";
}

function BandCell({ label, value, context, points, ceiling, tone }: CellProps) {
  return (
    <div className="band-cell">
      {points && points.length > 0 && <Sparkline points={points} ceiling={ceiling} tone={tone} />}
      <div className="band-cell-body">
        <span className="band-cell-label">{label}</span>
        <strong className="band-cell-value">{value}</strong>
        <span className="band-cell-context">{context}</span>
      </div>
    </div>
  );
}

interface Props {
  summary: Summary;
  disks: Inventory | null;
  // The whole reading the processor panel already resolved, not just its
  // number: a host with no package sensor falls back to its hottest core, and
  // the band has to say so for the same reason the panel does. Passing only
  // the value would let the band print a core reading as the package one.
  temperature: CPUTemperatureReading | null;
  powerWatts: number | null;
  // Who is using the CPU (ADR-0033), already reduced by buildConsumerView.
  // Null on a hub that predates it: the cell then reads as it always did.
  consumers?: ConsumerView | null;
  now?: number;
}

// ConsumerLine is the Processor cell's answer to "who": the top consumer
// and its figure in cores, on its own line above the temperature. The name
// is cut to one line with the full id in its title; the processor panel
// right below carries the full list with every id reachable on a phone.
//
// A stale snapshot leads with its age in gold, so the name never reads as
// the current consumer. An idle host says it is idle instead of naming the
// largest of a handful of hundredths.
function ConsumerLine({ view, now }: { view: ConsumerView; now: number }) {
  const { t, intlTag } = useTranslation();
  const cores = new Intl.NumberFormat(intlTag, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  const top = topConsumer(view);
  if (view.state !== "current" && view.state !== "stale") return null;
  const stale = view.state === "stale";
  // A snapshot from a host whose clock runs ahead has a negative age, which
  // a relative format would round to "now": say what is wrong instead.
  const endMillis = instantMillis(view.windowEnd);
  const age = !stale ? null : endMillis !== null && endMillis > now ? t.bandConsumersClockAhead : formatAge(view.windowEnd, intlTag, now);
  const online = view.onlineCPUs === null ? null : String(view.onlineCPUs);
  // No usable figure is no data, never "idle".
  if (!hasFigures(view)) {
    return <span className={`band-consumer${stale ? " band-consumer--stale" : ""}`}>
      {age !== null && <span className="band-consumer-age">{age}</span>}
      <span className="band-consumer-name">{t.bandConsumersNoData}</span>
    </span>;
  }
  if (view.distribution === "idle" || top === null || top.consumer === null) {
    return <span className={`band-consumer${stale ? " band-consumer--stale" : ""}`}>
      {age !== null && <span className="band-consumer-age">{age}</span>}
      <span className="band-consumer-name">{t.bandConsumersIdle}</span>
    </span>;
  }
  const label = consumerLabel(top.consumer);
  const name = top.consumer.residual ? t.cpuConsumerResidual(label.name) : label.unnamed ? `${t.cpuConsumerUnnamedContainer} ${label.name}` : label.name;
  return <span className={`band-consumer${stale ? " band-consumer--stale" : ""}`}>
    <span className="sr-only">{t.bandTopConsumerLead} </span>
    {age !== null && <span className="band-consumer-age">{age}</span>}
    <ConsumerName className="band-consumer-name" name={name} title={top.consumer.id} />
    <span className="band-consumer-value">{t.bandTopConsumerCores(cores.format(top.cores), online)}</span>
  </span>;
}

// Without a snapshot, the ADR-0033 states say why there is no consumer,
// but only in place of the generic "no context" line (ADR-0033 section 5):
// a temperature or a power reading is worth more than a standing apology.
function consumerStateText(t: Dictionary, view: ConsumerView | null): string | null {
  switch (view?.state) {
    case "not_declared": return t.bandConsumersNotDeclared;
    case "unavailable": return view.reason === null ? t.cpuConsumersUnavailableNoReason : t.bandConsumersUnavailable(view.reason);
    case "no_data": return t.bandConsumersNoData;
    default: return null;
  }
}

export default function ConstantsBand({ summary, disks, temperature, powerWatts, consumers = null, now = Date.now() }: Props) {
  const { t, intlTag } = useTranslation();
  const percent = new Intl.NumberFormat(intlTag, { style: "percent", maximumFractionDigits: 1 });
  const decimal = new Intl.NumberFormat(intlTag, { maximumFractionDigits: 1 });
  const bytes = (value: number) => formatBytes(value, intlTag);
  const rate = (value: number) => t.bytesPerSecond(bytes(value));

  const cpu = latestValue(summary.cpu);
  const memory = memorySnapshot(summary);
  const rx = latestValue(summary.network_rx_bytes_per_second);
  const tx = latestValue(summary.network_tx_bytes_per_second);
  const diskIO = diskIOSnapshot(summary);
  const storage = storageSnapshot(disks);
  const cpuStop = collectorStop(summary, "cpu");
  const diskStop = collectorStop(summary, "diskio");

  const peak = (points: SeriesPoint[]): string | null => {
    const values = points.map((point) => point.value).filter((value) => Number.isFinite(value));
    return values.length === 0 ? null : t.bandPeak(rate(Math.max(...values)));
  };

  // A hottest-core fallback is tagged here exactly as the processor panel tags
  // it. Printing it bare would state "the package runs at 60 °C", which is not
  // what the host reported.
  const temperatureReadout = temperature === null
    ? null
    : temperature.package
      ? t.temperatureCelsius(decimal.format(temperature.value))
      : t.bandTemperatureHottestCore(decimal.format(temperature.value));

  const processorContext = [
    temperatureReadout,
    powerWatts === null ? null : t.cpuPowerWatts(decimal.format(powerWatts)),
  ].filter((entry): entry is string => entry !== null);

  const memoryContext = [
    memory.usedBytes !== null && memory.totalBytes !== null ? t.memoryOfTotal(bytes(memory.usedBytes), bytes(memory.totalBytes)) : null,
    memory.swapUsedBytes !== null && memory.swapTotalBytes !== null
      ? t.bandSwapUsed(bytes(memory.swapUsedBytes), bytes(memory.swapTotalBytes))
      : null,
  ].filter((entry): entry is string => entry !== null);

  const storageContext: string[] = [];
  if (storage.deviceCount > 0) storageContext.push(t.bandStorageDevices(storage.deviceCount));
  if (storage.usage) storageContext.push(t.memoryOfTotal(bytes(storage.usage.used), bytes(storage.usage.capacity)));
  if (storage.smart.failed > 0) storageContext.push(t.bandSmartFailed(storage.smart.failed));
  else if (storage.smart.passed > 0) storageContext.push(t.bandSmartPassed(storage.smart.passed));
  if (storage.smartUnreported > 0) storageContext.push(t.bandSmartUnreported(storage.smartUnreported));
  if (storage.degradedArrays > 0) storageContext.push(t.bandArraysDegraded(storage.degradedArrays));

  const diskContext = [
    diskIO.readBytesPerSecond === null ? t.bandDiskReadUnreported : t.bandDiskRead(rate(diskIO.readBytesPerSecond)),
    diskIO.writtenBytesPerSecond === null ? t.bandDiskWrittenUnreported : t.bandDiskWritten(rate(diskIO.writtenBytesPerSecond)),
  ];
  if (diskIO.busiest !== null && diskIO.deviceCount > 1) {
    diskContext.push(t.bandDiskBusiest(diskIO.busiest.device, rate(diskIO.busiest.bytesPerSecond)));
  }
  const diskReported = diskIO.readBytesPerSecond !== null || diskIO.writtenBytesPerSecond !== null;

  return (
    <section className="constants-band" aria-label={t.bandSectionLabel}>
      <BandCell
        label={t.cpuCoresTitle}
        value={cpuStop !== null ? t.collectorStopped : cpu === null ? t.noSamples : percent.format(cpu)}
        context={cpuStop !== null
          ? <CollectorStopNote stop={cpuStop} />
          : <>
            {consumers !== null && <ConsumerLine view={consumers} now={now} />}
            {processorContext.length > 0
              ? processorContext.join(" · ")
              : consumers !== null && (consumers.state === "current" || consumers.state === "stale")
                ? null
                : consumerStateText(t, consumers) ?? t.bandNoContext}
          </>}
        points={summary.cpu}
        ceiling={1}
        tone="cyan"
      />
      <BandCell
        label={t.bandMemoryLabel}
        value={memory.usedRatio === null ? t.noSamples : percent.format(memory.usedRatio)}
        context={memoryContext.length === 0 ? t.bandNoContext : memoryContext.join(" · ")}
        points={summary.memory}
        ceiling={1}
        tone="gold"
      />
      <BandCell
        label={t.bandNetworkInLabel}
        value={rx === null ? t.noSamples : rate(rx)}
        context={peak(summary.network_rx_bytes_per_second) ?? t.bandNoContext}
        points={summary.network_rx_bytes_per_second}
        tone="cyan"
      />
      <BandCell
        label={t.bandNetworkOutLabel}
        value={tx === null ? t.noSamples : rate(tx)}
        context={peak(summary.network_tx_bytes_per_second) ?? t.bandNoContext}
        points={summary.network_tx_bytes_per_second}
        tone="green"
      />
      <BandCell
        label={t.bandDiskIoLabel}
        value={diskStop !== null ? t.collectorStopped : diskIO.totalBytesPerSecond === null ? t.bandDiskIoUnreported : rate(diskIO.totalBytesPerSecond)}
        context={diskStop !== null
          ? <CollectorStopNote stop={diskStop} />
          : diskReported ? diskContext.join(" · ") : t.bandNoContext}
        points={sumSeries(summary.disk_read_bytes_per_second, summary.disk_written_bytes_per_second)}
        tone="green"
      />
      <BandCell
        label={t.bandStorageLabel}
        value={storage.usage === null ? t.noSamples : percent.format(storage.usage.ratio)}
        context={storageContext.length === 0 ? t.bandStorageUnreported : storageContext.join(" · ")}
        tone="cyan"
      />
    </section>
  );
}
