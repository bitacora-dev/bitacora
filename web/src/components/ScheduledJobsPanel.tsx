import { useEffect, useState, type ReactNode } from "react";
import type { ScheduledJobEvaluation } from "../api";
import { parseCadence } from "../scheduleCadence";
import { useTranslation } from "../i18n";
import { formatAge, formatRelativeInstant, formatSpan, instantMillis } from "../relativeTime";

// Scheduled jobs (ADR-0030 and ADR-0031). The hub evaluates each declared job against
// the runs it knows and sends the verdict; this panel renders that verdict and
// never recomputes lateness. Relative-time wording is formatting, not
// evaluation, so it is done here against `now`.
//
// Three rules it keeps:
//  - No declaration, no panel. A host that watches no job must not grow an
//    empty "0 scheduled" block (web/DESIGN.md, optional inventory).
//  - Absent is not OK. A declared job with no run says "never run" in words
//    and is counted as needing attention in the header.
//  - Colour never carries the state alone: an overdue row is red AND says
//    "overdue 5 days".
//
// The panel does not fold on a phone. It is status, not detail, and it is
// short; the rows that need attention are ordered first by the hub, and the
// header already says in words how many of them there are.

interface Props {
  evaluations: ScheduledJobEvaluation[] | undefined;
  // The instant the hub evaluated at (the summary's generated_at), so the
  // relative wording agrees with the verdict. Injected for the render tests.
  now?: number;
}

export default function ScheduledJobsPanel({ evaluations, now }: Props) {
  const [clock, setClock] = useState(Date.now);
  const hasRunning = (evaluations ?? []).some(e => e.state === "running" && !e.stale);
  useEffect(() => {
    if (now === undefined) setClock(Date.now());
  }, [evaluations, now]);
  useEffect(() => {
    if (!hasRunning || now !== undefined) return;
    const id = window.setInterval(() => setClock(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [hasRunning, now]);
  const displayNow = now ?? clock;
  const { t } = useTranslation();
  const all = evaluations ?? [];
  const declared = all.filter((e) => e.state !== "undeclared");
  if (declared.length === 0) return null;
  const undeclared = all.filter((e) => e.state === "undeclared");
  const overdue = declared.filter((e) => e.state === "overdue").length;
  const neverRun = declared.filter((e) => e.state === "never_run").length;
  // Each job is counted once in the header, under its most urgent label:
  // overdue wins over never run, which wins over a failed last run. The row
  // still shows the failed result.
  const failed = declared.filter((e) => e.last_status === "failed" && e.state !== "overdue" && e.state !== "never_run").length;
  const attention = overdue + neverRun + failed > 0;

  return (
    <article className="control-panel inventory-panel schedule-panel">
      <div className="panel-title-row">
        <h2>{t.scheduleHeading}</h2>
      </div>
      <p className={attention ? "schedule-summary schedule-summary--attention" : "schedule-summary"} role="status">
        {t.scheduleSummary(declared.length, overdue, neverRun, failed)}
      </p>
      <table className="schedule-table" aria-label={t.scheduleTableLabel}>
        <thead>
          <tr>
            <th scope="col">{t.scheduleColumn.job}</th>
            <th scope="col" className="schedule-col-cadence">{t.scheduleColumn.cadence}</th>
            <th scope="col">{t.scheduleColumn.next}</th>
            <th scope="col">{t.scheduleColumn.last}</th>
          </tr>
        </thead>
        <tbody>
          {[...declared, ...undeclared].map((e) => <ScheduleRow key={e.job} evaluation={e} now={displayNow} />)}
        </tbody>
      </table>
    </article>
  );
}

function ScheduleRow({ evaluation: e, now }: { evaluation: ScheduledJobEvaluation; now: number }) {
  const { t, intlTag } = useTranslation();
  const expectedMillis = instantMillis(e.next_expected_at);
  const expectedAt = expectedMillis === null ? null : new Date(expectedMillis);
  const cadence = e.schedule ? parseCadence(e.schedule) : null;
  const exact = expectedAt && Number.isFinite(expectedAt.getTime()) ? t.scheduleExpectedAria(expectedAt.toLocaleString(intlTag)) : undefined;
  const lastRelative = e.stale && e.state === "running" ? null : formatAge(e.last_started_at, intlTag, now);

  let next: ReactNode;
  if (e.state === "overdue") {
    next = <span className="schedule-state schedule-state--overdue" title={exact}>{t.scheduleOverdueFor(formatSpan(e.overdue_seconds ?? 0, intlTag))}</span>;
  } else if (e.state === "never_run") {
    next = <span className="schedule-state schedule-state--never" title={t.scheduleNeverRunDetail}>{t.scheduleNeverRun}</span>;
  } else if (e.state === "running") {
    const since = formatAge(e.running_since, intlTag, now);
    const start = e.running_since ? new Date(e.running_since) : null;
    const time = start && Number.isFinite(start.getTime()) ? start.toLocaleTimeString(intlTag, { hour: "2-digit", minute: "2-digit" }) : null;
    const relative = expectedMillis !== null && expectedMillis > now ? formatRelativeInstant(e.next_expected_at, intlTag, now) : null;
    next = <><span className={e.stale ? "schedule-state schedule-state--none" : "schedule-state"} title={start?.toLocaleString(intlTag)}>{!e.stale && since ? t.scheduleRunningSince(since) : t.scheduleRunning}{time && ` · ${time}`}</span>{relative && <span className="schedule-last-age">{t.scheduleExpectedIn(relative)}</span>}</>;
  } else if (e.state === "timer_inactive") {
    next = <span className="schedule-state schedule-state--never" title={t.scheduleTimerInactiveDetail}>{t.scheduleTimerInactive}</span>;
  } else if (e.state === "on_time") {
    const relative = formatRelativeInstant(e.next_expected_at, intlTag, now);
    next = <span className="schedule-state" title={exact}>{relative ? t.scheduleExpectedIn(relative) : t.scheduleNoRunKnown}</span>;
  } else {
    next = <span className="schedule-state schedule-state--none">{t.scheduleUndeclared}</span>;
  }

  return (
    <tr className={`schedule-row schedule-row--${e.state}`}>
      <th scope="row" className="schedule-cell-job">{e.job}{e.stale && <span className="schedule-last-age schedule-state--never">{t.systemdStale}</span>}</th>
      <td className="schedule-col-cadence" data-label={t.scheduleColumn.cadence}>
        {cadence ? cadence.kind === "daily" ? t.scheduleDailyAt(cadence.value) : <code className="schedule-cadence-raw">{cadence.value}</code> : (e.every_seconds ? t.scheduleCadence(formatSpan(e.every_seconds, intlTag, true)) : "")}
      </td>
      <td data-label={t.scheduleColumn.next}>{next}</td>
      <td data-label={t.scheduleColumn.last}>
        {e.last_status ? (
          <>
            <span className={`job-status job-status--${e.last_status}`}>{t.scheduleLastResult[e.last_status]}</span>
            {lastRelative && (
              <span className="schedule-last-age" title={e.last_started_at ? new Date(e.last_started_at).toLocaleString(intlTag) : undefined}>
                {t.scheduleLastRun(lastRelative)}
              </span>
            )}
            {e.source === "systemd" && e.last_status === "failed" && e.last_result && e.last_result !== "success" && <span> · {e.last_result}</span>}
          </>
        ) : lastRelative ? (
          <span className="schedule-last-age" title={e.last_started_at ? new Date(e.last_started_at).toLocaleString(intlTag) : undefined}>
            {t.scheduleLastRun(lastRelative)}
          </span>
        ) : e.stale && e.state === "running" && e.last_started_at && Number.isFinite(Date.parse(e.last_started_at)) ? (
          <span className="schedule-last-age">{new Date(e.last_started_at).toLocaleString(intlTag)}</span>
        ) : (
          <span className="schedule-state schedule-state--none">{t.scheduleNoRunKnown}</span>
        )}
      </td>
    </tr>
  );
}
