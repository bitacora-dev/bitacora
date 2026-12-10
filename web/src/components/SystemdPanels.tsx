import type { RunnerSummary, ServiceSummary } from "../api";
import { useTranslation } from "../i18n";
import { formatAge } from "../relativeTime";

export function RunnersPanel({ runners = [] }: { runners?: RunnerSummary[] }) {
  const { t, intlTag } = useTranslation();
  if (!runners.length) return null;
  return <article className="control-panel inventory-panel systemd-panel">
    <div className="panel-title-row"><h2>{t.runnersHeading}</h2><span className="inventory-count">{t.runnersBusy(runners.filter(r => r.status === "busy").length, runners.length)}</span></div>
    <ul className="systemd-list">{runners.map(r => {
      const since = formatAge(r.status === "busy" ? r.busy_since : r.active_since, intlTag);
      return <li key={r.unit}><strong>{r.name || r.id}</strong>{r.scope && <span>{r.scope}</span>}<span className={r.status === "down" ? "schedule-state--overdue" : ""}>{t.runnerState[r.status] ?? t.runnerState.unknown}</span>{since && <span>{t.systemdSince(since)}</span>}{r.stale && <span className="schedule-state--never">{t.systemdStale}</span>}</li>;
    })}</ul>
  </article>;
}

export function ServicesPanel({ services = [] }: { services?: ServiceSummary[] }) {
  const { t, intlTag } = useTranslation();
  if (!services.length) return null;
  return <article className="control-panel inventory-panel systemd-panel">
    <div className="panel-title-row"><h2>{t.servicesHeading}</h2><span className="inventory-count">{services.length}</span></div>
    <ul className="systemd-list">{services.map(s => {
      const since = formatAge(s.active_since, intlTag);
      const state = t.systemdState[s.active_state as keyof typeof t.systemdState] ?? s.active_state;
      return <li key={s.unit}><strong>{s.unit}</strong>{s.description && <span>{s.description}</span>}<span className={s.active_state === "failed" ? "schedule-state--overdue" : ""}>{state}{s.last_result && ` · ${s.last_result}`}</span>{since && <span>{t.systemdSince(since)}</span>}{s.stale && <span className="schedule-state--never">{t.systemdStale}</span>}</li>;
    })}</ul>
  </article>;
}
