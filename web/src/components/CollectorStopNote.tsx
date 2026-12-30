import type { CollectorStop, Summary } from "../api";
import { useTranslation } from "../i18n";
import { formatAge } from "../relativeTime";

// collectorStop returns the hub's runtime stop for one collector, or null.
// A hub older than collector_stops simply reports none.
export function collectorStop(summary: Pick<Summary, "collector_stops">, collector: string): CollectorStop | null {
  return summary.collector_stops?.find((stop) => stop.collector === collector) ?? null;
}

// CollectorStopNote is the context line of a reading the agent stopped:
// since when (relative, with the exact instant on hover) and that an agent
// restart resumes it. It exists so "no samples yet" is never said about a
// host that reported for days and was then stopped by its own agent.
export default function CollectorStopNote({ stop }: { stop: CollectorStop }) {
  const { t, intlTag } = useTranslation();
  const age = formatAge(stop.since, intlTag);
  const instant = new Date(stop.since);
  const exact = Number.isNaN(instant.getTime())
    ? null
    : instant.toLocaleString(intlTag, { dateStyle: "medium", timeStyle: "short" });
  return <span className="collector-stop-note">
    {age !== null && <><time dateTime={stop.since} title={exact === null ? undefined : t.collectorStoppedAt(exact)}>{t.collectorStoppedSince(age)}</time>{" · "}</>}
    {t.collectorStoppedHint}
  </span>;
}
