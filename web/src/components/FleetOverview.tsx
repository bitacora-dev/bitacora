import type { FleetHost } from "../api";
import { formatBytes } from "../bytes";
import { hostLabel } from "../hostLabel";
import { useTranslation } from "../i18n";
import type { Dictionary } from "../i18n/types";
import { formatAge, formatSpan } from "../relativeTime";

interface Props { hosts: FleetHost[]; onSelect: (id: string) => void; staleSince?: number }

type Severity = "fault" | "pending";
interface Cause { value: number | undefined; label: string; describe: (count: number) => string; severity: Severity }

// Faults come first and pending updates last, so the line a reader sees first
// is always the most serious one. Updates are pending work, not a failure.
function causesOf(host: FleetHost, t: Dictionary): Cause[] {
  return [
    { value: host.failed_services, label: t.fleetServices, describe: t.fleetCauseServices, severity: "fault" },
    { value: host.disks_attention, label: t.fleetDisks, describe: t.fleetCauseDisks, severity: "fault" },
    { value: host.jobs_attention, label: t.fleetJobs, describe: t.fleetCauseJobs, severity: "fault" },
    { value: host.events_attention, label: t.fleetEvents, describe: t.fleetCauseEvents, severity: "fault" },
    { value: host.updates, label: t.fleetUpdates, describe: t.fleetCauseUpdates, severity: "pending" },
  ];
}

// Text glyphs carry the state next to its colour, so nothing depends on hue.
const STATE_MARK = { fault: "!", pending: "↑", ok: "✓", stale: "◷", unknown: "?", revoked: "⊘" } as const;

export default function FleetOverview({ hosts, onSelect, staleSince }: Props) {
  const { t, intlTag } = useTranslation();
  const number = new Intl.NumberFormat(intlTag, { maximumFractionDigits: 1 });
  const percent = (v: number | undefined) => v == null ? "—" : `${number.format(v)}\u00a0%`;
  const rate = (v: number | undefined) => v == null ? "—" : `${formatBytes(v, intlTag)}/s`;
  return <section className="fleet-overview" aria-label={t.fleetHeading}>
    <h2>{t.fleetHeading}</h2>
    {staleSince != null && <p role="status">{t.fleetNotUpdatingSince} {new Intl.DateTimeFormat(intlTag, { dateStyle: "short", timeStyle: "medium" }).format(staleSince)}</p>}
    <div className="fleet-grid">{hosts.map((host) => {
      const causes = causesOf(host, t);
      const active = causes.filter(({ value }) => value != null && value > 0);
      const missing = causes.filter(({ value }) => value == null);
      const fault = active.some(({ severity }) => severity === "fault");
      const pending = active.some(({ severity }) => severity === "pending");
      const current = host.reporting === "reporting" && !host.revoked;
      const tone = host.revoked ? "revoked" : host.reporting !== "reporting" ? host.reporting : fault ? "fault" : pending ? "pending" : "ok";
      const state = { revoked: t.serverRevoked, stale: t.serverStale, unknown: t.serverUnknown, fault: t.fleetAttention, pending: t.fleetPending, ok: t.serverReporting }[tone];
      const name = hostLabel(host);
      const age = formatAge(host.sample_at, intlTag);
      const readings = [host.cpu_percent, host.memory_percent, host.storage_percent, host.network_in, host.network_out, host.uptime_seconds];
      // A host that never reported has nothing to show; a stale or revoked
      // host shows its last readings, labelled as such, never as live values.
      const showReadings = host.reporting !== "unknown" && (current || readings.some((v) => v != null));
      const allMissing = missing.length === causes.length;
      const clear = active.length === 0 && !allMissing;
      const unreported = missing.length > 0 && !allMissing ? `${t.fleetUnreported}: ${missing.map(({ label }) => label).join(", ")}` : "";
      const summary = !current ? (host.reporting === "unknown" ? "" : t.fleetCurrentUnavailable)
        : allMissing ? t.fleetNoIssueData
        : [active.length ? active.map(({ value, describe }) => describe(value!)).join(", ") : missing.length ? t.fleetReportedClear : t.fleetNoIssues, unreported].filter(Boolean).join(". ");
      return <button type="button" aria-label={[name, state, summary].filter(Boolean).join(". ")} className={`fleet-card fleet-card--${tone}`} key={host.id} onClick={() => onSelect(host.id)}>
        <span className="fleet-card-title">
          <strong>{name}</strong>
          <span className="fleet-card-state"><span className="fleet-mark" aria-hidden="true">{STATE_MARK[tone]}</span>{state}</span>
        </span>
        {(current || host.os) && <span className="fleet-card-meta">{host.os || "—"}{current && <> · {t.fleetSample} {age || "—"}</>}</span>}
        {current && <span className="fleet-causes">
          {allMissing ? <span className="fleet-unreported">{t.fleetNoIssueData}</span> : <>
            {active.map(({ value, label, describe, severity }) => <span key={label} className={`fleet-cause fleet-cause--${severity}`}><span className="fleet-mark" aria-hidden="true">{STATE_MARK[severity]}</span>{describe(value!)}</span>)}
            {clear && <span className="fleet-cause fleet-cause--ok"><span className="fleet-mark" aria-hidden="true">{STATE_MARK.ok}</span>{missing.length ? t.fleetReportedClear : t.fleetNoIssues}</span>}
            {unreported && <span className="fleet-unreported">{unreported}</span>}
          </>}
        </span>}
        {!current && summary && <span className="fleet-causes"><span className="fleet-unreported">{summary}</span></span>}
        {showReadings && <span className={`fleet-readings${current ? "" : " fleet-readings--last-known"}`}>
          {!current && <span className="fleet-readings-caption">{age ? `${t.fleetLastKnown} · ${age}` : t.fleetLastKnown}</span>}
          <span className="fleet-reading"><span>{t.fleetCPU}</span><b>{percent(host.cpu_percent)}</b></span>
          <span className="fleet-reading"><span>{t.fleetMemory}</span><b>{percent(host.memory_percent)}</b></span>
          <span className="fleet-reading"><span>{t.fleetStorage}</span><b>{percent(host.storage_percent)}</b></span>
          <span className="fleet-reading fleet-reading--row"><span>{t.fleetNetwork}</span><b><span className="fleet-nowrap">↓ {rate(host.network_in)}</span> <span className="fleet-nowrap">↑ {rate(host.network_out)}</span></b></span>
          <span className="fleet-reading fleet-reading--row"><span>{t.fleetUptime}</span><b>{host.uptime_seconds == null ? "—" : formatSpan(host.uptime_seconds, intlTag)}</b></span>
        </span>}
      </button>;
    })}</div>
  </section>;
}
