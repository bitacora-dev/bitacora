import type { FleetHost } from "../api";
import { formatBytes } from "../bytes";
import { useTranslation } from "../i18n";
import { formatAge, formatSpan } from "../relativeTime";

interface Props { hosts: FleetHost[]; onSelect: (id: string) => void; staleSince?: number }

export default function FleetOverview({ hosts, onSelect, staleSince }: Props) {
  const { t, intlTag } = useTranslation();
  const percent = (v: number | undefined) => v == null ? "—" : `${new Intl.NumberFormat(intlTag, { maximumFractionDigits: 1 }).format(v)} %`;
  const number = (v: number | undefined) => v == null ? "—" : String(v);
  const rate = (v: number | undefined) => v == null ? "—" : `${formatBytes(v, intlTag)}/s`;
  const attention = (host: FleetHost) => [host.updates, host.jobs_attention, host.failed_services, host.disks_attention, host.events_attention].some((value) => value != null && value > 0);
  return <section className="fleet-overview" aria-label={t.fleetHeading}>
    <h2>{t.fleetHeading}</h2>
    {staleSince != null && <p role="status">{t.fleetNotUpdatingSince} {new Intl.DateTimeFormat(intlTag, { dateStyle: "short", timeStyle: "medium" }).format(staleSince)}</p>}
    <div className="fleet-grid">{hosts.map((host) => <button type="button" className={`fleet-card fleet-card--${host.reporting}${attention(host) ? " fleet-card--attention" : ""}`} key={host.id} onClick={() => onSelect(host.id)}>
      <span className="fleet-card-title"><strong>{host.name || host.hostname || host.id}</strong><span>{host.revoked ? t.serverRevoked : host.reporting === "reporting" ? (attention(host) ? t.fleetAttention : t.serverReporting) : host.reporting === "stale" ? t.serverStale : t.serverUnknown}</span></span>
      <span className="fleet-card-meta">{host.os || "—"} · {t.fleetSample} {formatAge(host.sample_at, intlTag) || "—"}</span>
      <span className="fleet-readings">
        <span>{t.fleetCPU} <b>{percent(host.cpu_percent)}</b></span><span>{t.fleetMemory} <b>{percent(host.memory_percent)}</b></span><span>{t.fleetStorage} <b>{percent(host.storage_percent)}</b></span>
        <span>{t.fleetNetwork} <b>↓ {rate(host.network_in)} ↑ {rate(host.network_out)}</b></span><span>{t.fleetUptime} <b>{host.uptime_seconds == null ? "—" : formatSpan(host.uptime_seconds, intlTag)}</b></span>
      </span>
      <span className="fleet-attention"><span>{t.fleetUpdates} {number(host.updates)}</span><span>{t.fleetJobs} {number(host.jobs_attention)}</span><span>{t.fleetServices} {number(host.failed_services)}</span><span>{t.fleetDisks} {number(host.disks_attention)}</span><span>{t.fleetEvents} {number(host.events_attention)}</span></span>
    </button>)}</div>
  </section>;
}
