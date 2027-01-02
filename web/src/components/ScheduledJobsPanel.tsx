import { useEffect, useState, type ReactNode } from "react";
import { isManualAbortFromDiscovery, type ScheduledJobEvaluation, type UnraidUserScriptsSummary } from "../api";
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
// Unraid User Scripts (ADR-0034) share the panel: each script is a row with
// source "unraid_user_scripts", shown by its visible name, and the source's
// own state (plugin not installed, no scripts, degraded, not reported) is a
// line under the heading, so an Unraid host without a single script still
// says why. A script with no known run says "no record since boot" and is not
// counted: the plugin's logs live in /tmp, which every boot empties.
//
// The panel does not fold on a phone. It is status, not detail, and it is
// short; the rows that need attention are ordered first by the hub, and the
// header already says in words how many of them there are.

interface Props {
  evaluations: ScheduledJobEvaluation[] | undefined;
  // The instant the hub evaluated at (the summary's generated_at), so the
  // relative wording agrees with the verdict. Injected for the render tests.
  now?: number;
  // The Unraid User Scripts source state (ADR-0034 section 4); absent off
  // Unraid and from an older hub.
  userScripts?: UnraidUserScriptsSummary;
}

const isUserScript = (e: ScheduledJobEvaluation) => e.source === "unraid_user_scripts";

export default function ScheduledJobsPanel({ evaluations, now, userScripts }: Props) {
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
  const sourceState = userScripts && userScripts.state !== "not_applicable" && userScripts.state !== "current" ? userScripts.state : null;
  if (declared.length === 0 && sourceState === null) return null;
  const undeclared = all.filter((e) => e.state === "undeclared");
  const overdue = declared.filter((e) => e.state === "overdue").length;
  // A script with no known run has "no record since boot", not a miss.
  const neverRun = declared.filter((e) => e.state === "never_run" && !isUserScript(e)).length;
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
      {sourceState && (
        <p className={sourceState === "degraded" ? "schedule-source-status schedule-state--never" : "schedule-source-status"}>
          {t.userScriptsState[sourceState]}
          {sourceState === "degraded" && (userScripts?.degraded ?? []).map((reason) => <span key={reason}> · {t.userScriptsDegradedReason[reason] ?? reason}</span>)}
          {userScripts?.stale && declared.some(isUserScript) && <span className="schedule-last-age">{t.userScriptsStaleNote}</span>}
        </p>
      )}
      {declared.length > 0 && <>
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
          {[...declared, ...undeclared].map((e) => <ScheduleRow key={`${e.source ?? ""}:${e.job}`} evaluation={e} now={displayNow} />)}
        </tbody>
      </table>
      </>}
    </article>
  );
}

function ScheduleRow({ evaluation: e, now }: { evaluation: ScheduledJobEvaluation; now: number }) {
  const { t, intlTag } = useTranslation();
  const expectedMillis = instantMillis(e.next_expected_at);
  const expectedAt = expectedMillis === null ? null : new Date(expectedMillis);
  const userScript = isUserScript(e);
  const cadence = e.schedule && !userScript ? parseCadence(e.schedule) : null;
  const exact = expectedAt && Number.isFinite(expectedAt.getTime()) ? t.scheduleExpectedAria(expectedAt.toLocaleString(intlTag)) : undefined;
  const lastRelative = e.stale && e.state === "running" ? null : formatAge(e.last_started_at, intlTag, now);

  let next: ReactNode;
  if (e.state === "not_evaluated") {
    const reason = e.stale ? t.userScriptsNotEvaluatedStale : e.unreadable ? t.userScriptsUnreadable : e.schedule_unreadable ? t.userScriptsScheduleUnknown : t.userScriptsNotUnderstood;
    next = <span className="schedule-state schedule-state--none">{reason}</span>;
  } else if (e.state === "event_triggered") {
    next = <span className="schedule-state" title={t.userScriptsEventTriggeredDetail}>{t.userScriptsEventTriggered}</span>;
  } else if (e.state === "never_run" && userScript) {
    const relative = expectedMillis !== null && expectedMillis > now ? formatRelativeInstant(e.next_expected_at, intlTag, now) : null;
    next = <><span className="schedule-state" title={t.userScriptsNoRecordSinceBootDetail}>{t.userScriptsNoRecordSinceBoot}</span>{relative && <span className="schedule-last-age" title={exact}>{t.scheduleExpectedIn(relative)}</span>}</>;
  } else if (e.state === "timer_inactive" && userScript) {
    next = <span className="schedule-state schedule-state--none" title={t.userScriptsInactiveDetail}>{t.userScriptsInactive}</span>;
  } else if (e.state === "overdue") {
    next = <span className="schedule-state schedule-state--overdue" title={exact}>{t.scheduleOverdueFor(formatSpan(e.overdue_seconds ?? 0, intlTag))}</span>;
  } else if (e.state === "never_run") {
    next = <span className="schedule-state schedule-state--never" title={t.scheduleNeverRunDetail}>{t.scheduleNeverRun}</span>;
  } else if (e.state === "running") {
    const since = formatAge(e.running_since, intlTag, now);
    const start = e.running_since ? new Date(e.running_since) : null;
    const relative = expectedMillis !== null && expectedMillis > now ? formatRelativeInstant(e.next_expected_at, intlTag, now) : null;
    next = <><span className={e.stale ? "schedule-state schedule-state--none" : "schedule-state"} title={start?.toLocaleString(intlTag)}>{!e.stale && since ? t.scheduleRunningSince(since) : t.scheduleRunning}</span>{relative && <span className="schedule-last-age">{t.scheduleExpectedIn(relative)}</span>}</>;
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
      <th scope="row" className="schedule-cell-job">
        {userScript ? e.name || e.job : e.job}
        {e.stale && <span className="schedule-last-age schedule-state--never">{t.systemdStale}</span>}
        {userScript && <UserScriptNotes evaluation={e} />}
      </th>
      <td className="schedule-col-cadence" data-label={t.scheduleColumn.cadence}>
        {userScript ? (e.schedule_kind === "cron" && e.schedule ? <code className="schedule-cadence-raw">{e.schedule}</code> : e.schedule_kind && e.schedule_kind !== "cron" ? t.userScriptsScheduleKind[e.schedule_kind] : "") : cadence ? cadence.kind === "daily" ? t.scheduleDailyAt(cadence.value) : <code className="schedule-cadence-raw">{cadence.value.split(/;\s*/).map((entry, index) => <span key={index}>{entry.replace(/^OnCalendar=/, "")}</span>)}</code> : (e.every_seconds ? t.scheduleCadence(formatSpan(e.every_seconds, intlTag, true)) : "")}
      </td>
      <td data-label={t.scheduleColumn.next}>{next}</td>
      <td data-label={t.scheduleColumn.last}>
        {userScript && e.last_status && isManualAbortFromDiscovery({ status: e.last_status, trigger: e.last_trigger }) ? (
          <>
            <span className="job-status job-status--unknown">{t.userScriptsAbortedByHand}</span>
            {lastRelative && <span className="schedule-last-age" title={e.last_started_at ? new Date(e.last_started_at).toLocaleString(intlTag) : undefined}>{t.scheduleLastRun(lastRelative)}</span>}
          </>
        ) : e.last_status ? (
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

// The source label, the description (plain text: React escapes it, so the
// "<br>" the plugin draws stays text) and the plugin's own rules for a script.
function UserScriptNotes({ evaluation: e }: { evaluation: ScheduledJobEvaluation }) {
  const { t } = useTranslation();
  const notes = [
    e.requires_array_started && t.userScriptsRequiresArrayStarted,
    e.skips_during_parity && t.userScriptsSkipsDuringParity,
    e.running_unverified && t.userScriptsRunningUnverified,
  ].filter((note): note is string => Boolean(note));
  return (
    <>
      <span className="schedule-last-age schedule-source">{t.userScriptsSourceLabel}</span>
      {e.description && <span className="schedule-last-age schedule-description">{e.description}</span>}
      {notes.map((note) => <span key={note} className="schedule-last-age">{note}</span>)}
    </>
  );
}
