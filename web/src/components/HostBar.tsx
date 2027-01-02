import { useEffect, useState } from "react";
import type { Host, Inventory } from "../api";
import { useTranslation } from "../i18n";
import { ageSeconds, formatAge } from "../relativeTime";
import { pendingUpdateItems, type LoadAverage, type SystemIdentity, type UptimeParts } from "../overview";
import type { View } from "../navigation";
import { PowerChip } from "./PowerPanel";

// Six collector cycles without a sample, the same threshold the processor
// panel uses. Past it the dot stops moving and turns gold: an animated dot
// over a silent agent asserts freshness the page cannot know.
export const HOST_BAR_STALE_AFTER_SECONDS = 60;

// The host bar is the dense overview's single line of identity and liveness:
// who this is, whether the page is still hearing from it, whether the power
// is holding, how many updates are waiting, and the ways out of this view.
//
// It replaces the old two-column dashboard header, which spent a 2.25rem
// brand lockup, a subtitle and a four-entry definition list on facts the
// operator reads once. Everything it dropped is either still here in one
// line or lives in the panel that owns it.

interface Props {
  hostID: string;
  onFleet?: () => void;
  host: Host | undefined;
  sampleAt: string | null;
  // Null until the first summary lands. The averaging window is the hub's
  // fact, so before it arrives the chip is absent rather than reading
  // "0 min window" — a window nothing reported.
  windowMinutes: number | null;
  // The agent's own last ingest, which is a different fact from the sample
  // instant above: the hub can be answering happily about a host that went
  // quiet ten minutes ago.
  lastSeenAt: string | null;
  hostStale: boolean;
  ups: Inventory | null;
  updates: Inventory | null;
  // Each of these is null when the agent has not reported it, and a null
  // draws no chip at all: an uptime or a load the host never gave is not
  // "up 0 min" or "load 0.00".
  uptime: UptimeParts | null;
  load: LoadAverage | null;
  system: SystemIdentity;
  hostIDCopyStatus: "idle" | "copied" | "failed";
  onCopyHostID: () => void;
  onAddServer: () => void;
  // Opens the enrollment panel for this server, so it can be re-enrolled
  // with a code issued for it. Absent when the caller cannot offer it.
  onReplaceServer?: () => void;
  onAddDevice: () => void;
  view: View;
  onNavigate: (view: View) => void;
  hosts: Host[];
  onSelectHost: (hostID: string) => void;
}

export default function HostBar({
  hostID,
  onFleet,
  host,
  sampleAt,
  windowMinutes,
  lastSeenAt,
  hostStale,
  ups,
  updates,
  uptime,
  load,
  system,
  hostIDCopyStatus,
  onCopyHostID,
  onAddServer,
  onReplaceServer,
  onAddDevice,
  view,
  onNavigate,
  hosts,
  onSelectHost,
}: Props) {
  const { t, intlTag } = useTranslation();
  const name = host?.name || host?.hostname || hostID;
  const lastSeenAge = formatAge(lastSeenAt, intlTag);
  // Absent inventory is "the collector has not reported", which is not
  // "nothing is pending": the count only appears once a list exists.
  const loadFormat = new Intl.NumberFormat(intlTag, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  const pending = updates === null ? null : pendingUpdateItems(updates).length;

  return (
    <header className="host-bar">
      <div className="host-bar-identity">
        <img className="host-bar-mark" src="/bitacora-logo.png" alt="" aria-hidden="true" />
        <h1>{t.brand}</h1>
        {onFleet && <button type="button" className="link-button fleet-back" onClick={onFleet}>{t.fleetBack}</button>}
        {name && <strong className="host-bar-name">{name}</strong>}
        {hosts.length > 1 && (
          <select
            className="host-bar-select"
            aria-label={t.hostSelectorLabel}
            value={hostID}
            onChange={(event) => onSelectHost(event.target.value)}
          >
            {hosts.map((entry) => (
              <option key={entry.id} value={entry.id}>{hostOptionLabel(entry)}</option>
            ))}
          </select>
        )}
      </div>

      <div className="host-bar-state">
        <HostFreshness sampleAt={sampleAt} />
        {windowMinutes !== null && <span className="host-bar-window">{t.windowLabel(windowMinutes)}</span>}
        {/* The agent's own last ingest only earns a chip once it is late.
            While the host is reporting normally the sample age beside it
            already answers "is this page hearing from the server", and
            printing both filled a third of the bar with one fact said
            twice. When they diverge — a hub answering happily about a host
            that went quiet — the chip appears and says so in words. */}
        {hostStale && lastSeenAge !== null && (
          <span className="host-bar-lastseen host-bar-lastseen--stale">
            {t.hostBarLastSeen(lastSeenAge)}
          </span>
        )}
        {system.os !== null && <span className="host-bar-system">{system.os}</span>}
        {system.kernel !== null && <span className="host-bar-system">{t.hostBarKernel(system.kernel)}</span>}
        {uptime !== null && <span className="host-bar-system">{t.hostBarUptime(uptime.days, uptime.hours, uptime.minutes)}</span>}
        {load !== null && (
          <span className="host-bar-system">
            {t.hostBarLoad(loadFormat.format(load.one), loadFormat.format(load.five), loadFormat.format(load.fifteen))}
          </span>
        )}
        <PowerChip inventory={ups} />
        {pending !== null && (
          <span className={pending > 0 ? "host-bar-updates host-bar-updates--pending" : "host-bar-updates"}>
            {t.hostBarUpdatesPending(pending)}
          </span>
        )}
        {host?.agent_version && <span className="host-bar-agent">{t.hostBarAgent(host.agent_version)}</span>}
      </div>

      <div className="host-bar-actions">
        <button type="button" onClick={onCopyHostID} className="host-id-copy-button">
          {hostIDCopyStatus === "copied" ? t.hostIdCopied : hostIDCopyStatus === "failed" ? t.hostIdCopyFailed : t.copyHostId}
        </button>
        <span className="sr-only" aria-live="polite">
          {hostIDCopyStatus === "copied" ? t.hostIdCopied : hostIDCopyStatus === "failed" ? t.hostIdCopyFailed : ""}
        </span>
        <button type="button" onClick={onAddServer} className="link-button">{t.addServerButton}</button>
        {onReplaceServer && <button type="button" onClick={onReplaceServer} className="link-button">{t.replaceServerButton}</button>}
        <button type="button" onClick={onAddDevice} className="link-button">{t.addDeviceButton}</button>
        <nav aria-label={t.navigationLabel} className="host-bar-navigation">
          {([ ["summary", t.summaryNav], ["events", t.historyNav], ["logs", t.logsNav] ] as const).map(([destination, label]) => (
            <button type="button" key={destination} className="link-button" aria-current={view === destination ? "page" : undefined} onClick={() => onNavigate(destination)}>{label}</button>
          ))}
        </nav>
      </div>
    </header>
  );
}

// freshnessPulseKey is the dot's React key, and therefore the exact rule for
// when the dot beats: React remounts an element whose key changed, and the
// remount is what restarts the one-shot animation.
//
// Keying it on the newest sample instant is what makes the beat mean "a
// sample landed". A key that changed on every render — a poll counter, the
// hub's `generated_at`, `Date.now()` — would beat forever on an open page,
// including over a host that stopped reporting an hour ago. So: same newest
// sample, same key, no beat. A sample that has never arrived gets a constant
// key of its own, so the idle dot does not animate either.
export function freshnessPulseKey(sampleAt: string | null): string {
  return sampleAt ?? "none";
}

// Owns its own one-second tick so only this line re-renders between polls,
// the same contract CPURefreshAge follows.
export function HostFreshness({ sampleAt }: { sampleAt: string | null }) {
  const { t, intlTag } = useTranslation();
  const [now, setNow] = useState(() => Date.now());

  useEffect(() => {
    const tick = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(tick);
  }, []);

  const age = formatAge(sampleAt, intlTag, now);
  const seconds = ageSeconds(sampleAt, now);
  const stale = seconds !== null && seconds > HOST_BAR_STALE_AFTER_SECONDS;

  return (
    <p className={stale ? "host-bar-freshness host-bar-freshness--stale" : "host-bar-freshness"}>
      {/* The beat means "a sample just landed", so with no sample it must not
          beat: an idle dot keeps the line's shape without asserting liveness
          the page has never observed. */}
      <span
        key={freshnessPulseKey(sampleAt)}
        className={sampleAt === null ? "host-bar-pulse host-bar-pulse--idle" : "host-bar-pulse"}
        aria-hidden="true"
      />
      <span>{age === null ? t.noSamples : t.hostBarSampleAge(age)}</span>
      {stale && <span className="host-bar-freshness-note">{t.hostStale}</span>}
    </p>
  );
}

// hostOptionLabel names a host in the selector. The operator's name wins.
// A hostname comes from the agent's own manifest, so any agent can choose
// it and two agents can send the same one: the last six characters of the
// host id (the random part of the ULID) go beside it.
export function hostOptionLabel(entry: Host): string {
  if (entry.name) return entry.name;
  if (entry.hostname) return `${entry.hostname} · ${entry.id.slice(-6)}`;
  return entry.id;
}
