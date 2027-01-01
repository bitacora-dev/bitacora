import type { ReactNode } from "react";
import type { CollectorStop, Summary } from "../api";
import { useTranslation } from "../i18n";
import { formatAge, formatRelativeInstant, instantMillis } from "../relativeTime";

// collectorStop returns the hub's runtime stop for one collector, or null.
// A hub older than collector_stops simply reports none.
export function collectorStop(summary: Pick<Summary, "collector_stops">, collector: string): CollectorStop | null {
  return summary.collector_stops?.find((stop) => stop.collector === collector) ?? null;
}

// CollectorStopNote is the context line of a reading the agent stopped:
// since when (relative, with the exact instant on hover), when the agent
// retries it (ADR-0036) and that an agent restart resumes it at once. It
// exists so "no samples yet" is never said about a host that reported for
// days and was then stopped by its own agent.
//
// A retry instant that has passed is not repeated as if it were still
// ahead: the agent reports repeated stops at most once an hour, so the hub
// may hold an older announcement while the agent keeps retrying.
export default function CollectorStopNote({ stop }: { stop: CollectorStop }) {
  const { t, intlTag } = useTranslation();
  const age = formatAge(stop.since, intlTag);
  const exactTime = (value: string | undefined) => {
    const millis = instantMillis(value);
    return millis === null ? null : new Date(millis).toLocaleString(intlTag, { dateStyle: "medium", timeStyle: "short" });
  };
  const stoppedAt = exactTime(stop.since);
  const retryMillis = instantMillis(stop.retry_at);
  let retry: ReactNode = null;
  if (retryMillis !== null && retryMillis > Date.now()) {
    const exact = exactTime(stop.retry_at);
    retry = <time dateTime={stop.retry_at} title={exact === null ? undefined : t.collectorRetryAt(exact)}>{t.collectorRetryIn(formatRelativeInstant(stop.retry_at, intlTag) ?? "")}</time>;
  } else if (retryMillis !== null) {
    retry = <>{t.collectorRetryHourly}</>;
  }
  return <span className="collector-stop-note">
    {age !== null && <><time dateTime={stop.since} title={stoppedAt === null ? undefined : t.collectorStoppedAt(stoppedAt)}>{t.collectorStoppedSince(age)}</time>{" · "}</>}
    {retry === null ? t.collectorStoppedHint : <>{retry}{" · "}{t.collectorRestartNow}</>}
  </span>;
}
