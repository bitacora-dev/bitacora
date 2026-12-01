import type { Summary } from "../api";
import { formatBytes } from "../bytes";
import { useTranslation } from "../i18n";
import { memoryBreakdown, memorySnapshot } from "../overview";
import Sparkline from "./Sparkline";

// Memory as a meter, not a chart. The question is "how much room is left",
// which a bar answers at a glance and a line chart makes the reader estimate
// off an axis. The window still shows as a trace behind the bar, so a host
// that has been climbing all window looks different from one that is simply
// busy.
//
// The bar is segmented when the host reports enough to split it: in use, ZFS
// cache (only on ZFS hosts), cache, and free. Each segment is named in a
// legend with its size, so no segment is told apart by colour alone. A host
// that reports no cache split gets in use and available, and the panel says
// the split is missing rather than drawing a cache of zero.
//
// Swap is a separate bar because it answers a separate question: RAM at 80 %
// is a well-used machine, swap at 80 % is a machine in trouble.
export default function MemoryPanel({ summary }: { summary: Summary }) {
  const { t, intlTag } = useTranslation();
  const memory = memorySnapshot(summary);
  const percent = new Intl.NumberFormat(intlTag, { style: "percent", maximumFractionDigits: 1 });
  const bytes = (value: number) => formatBytes(value, intlTag);

  const breakdown = memoryBreakdown(summary);
  const segments = breakdown === null
    ? []
    : [
        // On a ZFS host the ARC is carved out of "in use", so this segment is
        // smaller than the used figure in the line below, which counts the
        // ARC. The label says so instead of showing two unexplained "used".
        { key: "used", label: breakdown.zfsArcBytes === null ? t.memoryLegendUsed : t.memoryLegendUsedWithoutArc, value: breakdown.usedBytes },
        ...(breakdown.zfsArcBytes === null ? [] : [{ key: "arc", label: t.memoryLegendZfsArc, value: breakdown.zfsArcBytes }]),
        ...(breakdown.cacheBytes === null ? [] : [{ key: "cache", label: t.memoryLegendCache, value: breakdown.cacheBytes }]),
        { key: "free", label: breakdown.cacheReported ? t.memoryLegendFree : t.memoryLegendAvailable, value: breakdown.freeBytes },
      ];

  const swapRatio =
    memory.swapTotalBytes !== null && memory.swapUsedBytes !== null && memory.swapTotalBytes > 0
      ? memory.swapUsedBytes / memory.swapTotalBytes
      : null;

  return (
    <article className="control-panel memory-panel">
      <div className="panel-title-row">
        <h2>{t.bandMemoryLabel}</h2>
        <strong className="memory-panel-value">{memory.usedRatio === null ? t.noSamples : percent.format(memory.usedRatio)}</strong>
      </div>

      <div className="memory-meter">
        <Sparkline points={summary.memory} ceiling={1} tone="gold" />
        {breakdown === null ? (
          <div
            className="usage-bar usage-bar--memory"
            role="img"
            aria-label={memory.usedRatio === null ? t.noSamples : t.memoryUsedRatio(percent.format(memory.usedRatio))}
          >
            <span style={{ width: `${(memory.usedRatio ?? 0) * 100}%` }} />
          </div>
        ) : (
          <div
            className="usage-bar memory-segments"
            role="img"
            aria-label={t.memoryBreakdownAria(segments.map((segment) => `${segment.label} ${bytes(segment.value)}`).join(", "))}
          >
            {segments.map((segment) => (
              <span key={segment.key} className={`memory-segment memory-segment--${segment.key}`} style={{ width: `${(segment.value / breakdown.totalBytes) * 100}%` }} />
            ))}
          </div>
        )}
      </div>

      {breakdown !== null && (
        <>
          <ul className="memory-legend">
            {segments.map((segment) => (
              <li key={segment.key}>
                <span className={`memory-swatch memory-swatch--${segment.key}`} aria-hidden="true" />
                <span>{segment.label}</span>
                <strong>{bytes(segment.value)}</strong>
              </li>
            ))}
          </ul>
          {!breakdown.cacheReported && <p className="memory-panel-context">{t.memoryCacheUnreported}</p>}
        </>
      )}

      <p className="memory-panel-context">
        {memory.usedBytes !== null && memory.totalBytes !== null
          ? t.memoryOfTotal(bytes(memory.usedBytes), bytes(memory.totalBytes))
          : t.noSamples}
        {memory.availableBytes !== null && <span>{t.memoryAvailable(bytes(memory.availableBytes))}</span>}
      </p>

      {/* A host with no swap configured reports a total of zero, which is a
          measurement and is said as such. A host that reported neither half
          of swap gets no swap line at all, because "0 of 0" there would be
          an answer the hub never gave. */}
      {memory.swapTotalBytes !== null && memory.swapUsedBytes !== null && (
        memory.swapTotalBytes === 0 ? (
          <p className="memory-panel-swap">{t.memorySwapNone}</p>
        ) : (
          <div className="memory-panel-swap">
            <div className="memory-swap-head">
              <span>{t.memorySwapLabel}</span>
              <strong>{t.memoryOfTotal(bytes(memory.swapUsedBytes), bytes(memory.swapTotalBytes))}</strong>
            </div>
            <div
              className="usage-bar usage-bar--swap"
              role="img"
              aria-label={t.memorySwapUsage(percent.format(swapRatio ?? 0))}
            >
              <span style={{ width: `${(swapRatio ?? 0) * 100}%` }} />
            </div>
          </div>
        )
      )}
    </article>
  );
}
