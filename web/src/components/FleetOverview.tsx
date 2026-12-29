import type { FleetHost } from "../api";
import { formatBytes } from "../bytes";
import { useTranslation } from "../i18n";
import { formatAge, formatSpan } from "../relativeTime";

interface Props { hosts: FleetHost[]; onSelect: (id: string) => void; staleSince?: number }

export default function FleetOverview({ hosts, onSelect, staleSince }: Props) {
  const { t, intlTag } = useTranslation();
  const percent = (v: number | undefined) => v == null ? "—" : `${new Intl.NumberFormat(intlTag, { maximumFractionDigits: 1 }).format(v)} %`;
  const rate = (v: number | undefined) => v == null ? "—" : `${formatBytes(v, intlTag)}/s`;
  return <section className="fleet-overview" aria-label={t.fleetHeading}>
    <h2>{t.fleetHeading}</h2>
    {staleSince != null && <p role="status">{t.fleetNotUpdatingSince} {new Intl.DateTimeFormat(intlTag, { dateStyle: "short", timeStyle: "medium" }).format(staleSince)}</p>}
    <div className="fleet-grid">{hosts.map((host) => {
      const causes = [
        { value: host.failed_services, label: t.fleetServices, describe: t.fleetCauseServices },
        { value: host.disks_attention, label: t.fleetDisks, describe: t.fleetCauseDisks },
        { value: host.jobs_attention, label: t.fleetJobs, describe: t.fleetCauseJobs },
        { value: host.events_attention, label: t.fleetEvents, describe: t.fleetCauseEvents },
        { value: host.updates, label: t.fleetUpdates, describe: t.fleetCauseUpdates },
      ];
      const fault = causes.slice(0, 4).some(({ value }) => value != null && value > 0);
      const pending = host.updates != null && host.updates > 0;
      const active = causes.filter(({ value }) => value != null && value > 0);
      const missing = causes.filter(({ value }) => value == null);
      const state = host.revoked ? t.serverRevoked : host.reporting === "stale" ? t.serverStale : host.reporting === "unknown" ? t.serverUnknown : fault ? t.fleetAttention : pending ? t.fleetPending : t.serverReporting;
      const current = host.reporting === "reporting" && !host.revoked;
      const name = host.name || host.hostname || host.id;
      const issueSummary = !current ? t.fleetCurrentUnavailable : missing.length === causes.length ? t.fleetNoIssueData : [
        active.length ? active.map(({ value, describe }) => describe(value!)).join(", ") : missing.length ? t.fleetReportedClear : t.fleetNoIssues,
        missing.length ? `${t.fleetUnreported}: ${missing.map(({ label }) => label).join(", ")}` : "",
      ].filter(Boolean).join("; ");
      return <button type="button" aria-label={`${name}. ${state}. ${issueSummary}`} className={`fleet-card fleet-card--${host.reporting}${host.revoked ? " fleet-card--revoked" : fault ? " fleet-card--fault" : pending ? " fleet-card--pending" : ""}`} key={host.id} onClick={() => onSelect(host.id)}>
        <span className="fleet-card-title"><strong>{name}</strong><span className="fleet-card-state">{state}</span></span>
        <span className="fleet-card-meta">{host.os || "—"} · {t.fleetSample} {formatAge(host.sample_at, intlTag) || "—"}</span>
        <span className="fleet-attention">{issueSummary}</span>
        <span className="fleet-readings">
          <span>{t.fleetCPU} <b>{percent(host.cpu_percent)}</b></span><span>{t.fleetMemory} <b>{percent(host.memory_percent)}</b></span><span>{t.fleetStorage} <b>{percent(host.storage_percent)}</b></span>
          <span>{t.fleetNetwork} <b>↓ {rate(host.network_in)} ↑ {rate(host.network_out)}</b></span><span>{t.fleetUptime} <b>{host.uptime_seconds == null ? "—" : formatSpan(host.uptime_seconds, intlTag)}</b></span>
        </span>
      </button>;
    })}</div>
  </section>;
}
