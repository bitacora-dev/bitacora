import { useEffect, useMemo, useRef, useState } from "react";
import { confirmAction, fetchJob, fetchPackageOrderStatus, issueActionToken, type ActionToken, type Inventory, type InventoryItem, type JobOutputLine, type PackageOperation } from "../api";
import { useTranslation, type Dictionary } from "../i18n";
import { packageVersions } from "../overview";
import { ageSeconds, formatAge } from "../relativeTime";
import NarrowCollapse from "./NarrowCollapse";

const POLL_INTERVAL_MS = 3_000;
const DEFAULT_MAX_CACHE_AGE_SECONDS = 24 * 60 * 60;

// pkgupdates runs every 6 hours (cmd/bitacora-agent/main.go), so an inventory
// that is a few hours old is normal, not late. The threshold sits half a cycle
// past the cadence: at exactly 6 hours the next cycle simply has not run yet,
// and calling that stale would paint every healthy host gold.
const PACKAGE_INVENTORY_INTERVAL_SECONDS = 6 * 60 * 60;
export const INVENTORY_STALE_AFTER_SECONDS = PACKAGE_INVENTORY_INTERVAL_SECONDS * 1.5;

type Phase = "idle" | "confirming" | "pending" | "expired" | "picked" | "stalled" | "running" | "awaiting_inventory" | "failed" | "refreshed" | "refresh_still_stale" | "complete";

export function inProgressPhase(trigger: string | undefined, expiresAt: string): "picked" | "stalled" | "running" {
  return trigger === "package-order-stalled" ? "stalled" : trigger === "package-order-picked" ? pickedPhase(expiresAt) : "running";
}

export function pickedPhase(expiresAt: string, now = Date.now()): "picked" | "stalled" {
  const deadline = Date.parse(expiresAt);
  return Number.isFinite(deadline) && now >= deadline ? "stalled" : "picked";
}

interface Props {
  hostID: string;
  inventory: Inventory | null;
  secondFactorAvailable: boolean;
  onRefreshInventory: () => Promise<Inventory | null>;
}

function actionMetadata(inventory: Inventory | null) {
  return inventory?.items.find((item) => item.id === "package-actions")?.attrs ?? {};
}

function cacheAge(inventory: Inventory | null) {
  const value = inventory?.items.find((item) => item.attrs.cache_age_seconds !== undefined)?.attrs.cache_age_seconds;
  const age = Number(value);
  return Number.isFinite(age) && age >= 0 ? age : null;
}

// The panel used to print the report instant alone, in small muted type:
// "Reportado: 29/9/2026, 10:14:49". That is literal and still says nothing —
// an operator read a four-hour-old package list as the current one, because
// nothing on screen subtracted the two numbers for them. The age is the fact
// that decides whether the list can be trusted, so it is the fact that is
// shown; the exact instant stays one hover or one screen reader away.
export function inventoryIsStale(reportedAt: string | undefined | null, now = Date.now()): boolean {
  const age = ageSeconds(reportedAt, now);
  return age !== null && age > INVENTORY_STALE_AFTER_SECONDS;
}

// A successful apt update can still leave the reported age above the limit.
// The age no longer tracks per-source staleness — it tracks when apt last
// refreshed, so this means the inventory on screen predates the refresh, or
// nothing on the host recorded it (the update stamp ships with
// update-notifier-common, and an index nobody republished is never replaced).
// Return to the recoverable state so the stale explanation and refresh action
// remain available; never silently strand the operator in a success notice.
export function phaseAfterSuccessfulCacheRefresh(inventory: Inventory | null, maxAge: number): Phase {
  const age = cacheAge(inventory);
  return age === null || age > maxAge ? "refresh_still_stale" : "refreshed";
}

// Every output line names the job it belongs to. A poll issued before the
// operator started another operation can still land after begin() cleared the
// buffer, so foreign lines are dropped instead of being appended to the wrong
// run. An unset job_id is treated as belonging to the polled job: that is what
// a hub older than this field sends.
export function linesForJob(jobID: string, lines: JobOutputLine[]): JobOutputLine[] {
  return lines.filter((line) => !line.job_id || line.job_id === jobID);
}

// A candidate from a NotAutomatic suite (Ubuntu's backports) is a real newer
// version, but `apt upgrade` never installs it. It is listed on its own and is
// neither counted as a pending update nor part of what "apply" is confirmed
// against; the agent only reports one when nothing apt would take is newer.
export function splitPackageItems(items: InventoryItem[]): { pending: InventoryItem[]; notAutomatic: InventoryItem[] } {
  const pending: InventoryItem[] = [];
  const notAutomatic: InventoryItem[] = [];
  for (const item of items) (item.attrs.candidate_automatic === "false" ? notAutomatic : pending).push(item);
  return { pending, notAutomatic };
}

// Inventory attributes are strings on the wire; a boolean one is shown as a
// translated yes/no, never as a raw "true"/"false".
export function packageAttributeValue(value: string, t: Pick<Dictionary, "inventoryBoolean">): string {
  if (value === "true") return t.inventoryBoolean(true);
  if (value === "false") return t.inventoryBoolean(false);
  return value;
}

// Attributes the row itself already states. Everything else stays reachable
// behind the row's disclosure rather than being dropped: a digest or an
// architecture the hub sends and the panel discards is a defect, not tidying.
const ROW_ATTRIBUTES = new Set(["cache_age_seconds", "installed_version", "candidate_version", "source"]);

// One compact row per package, image or plugin: what it is, the version it
// runs and the version waiting. The previous shape printed every attribute as
// a definition list under each name, which turned eleven pending packages
// into a page of its own.
function PackageItemList({ items, t }: { items: InventoryItem[]; t: Dictionary }) {
  return <ul className="package-rows">{items.map((item) => {
    const versions = packageVersions(item);
    const rest = Object.entries(item.attrs).filter(([key]) => !ROW_ATTRIBUTES.has(key));
    return <li className="package-row" key={item.id}>
      <div className="package-row-head">
        <strong title={item.id}>{item.name}</strong>
        <span className="package-row-versions">
          {/* An unreported version is said in words. An empty cell beside an
              arrow reads as "upgrading to nothing". */}
          <span className="package-version package-version--installed">{versions.installed ?? t.packageVersionUnreported}</span>
          <span className="package-version-arrow" aria-hidden="true" />
          <span className="sr-only">{t.packageVersionTransition}</span>
          <span className="package-version package-version--candidate">{versions.candidate ?? t.packageVersionUnreported}</span>
        </span>
        {versions.source && <span className="inventory-badge">{versions.source}</span>}
      </div>
      {rest.length > 0 && <details className="package-row-details">
        <summary>{t.packageRowDetails}</summary>
        <dl>{rest.map(([key, value]) => <div key={key}><dt>{t.inventoryAttribute(key)}</dt><dd>{packageAttributeValue(value, t)}</dd></div>)}</dl>
      </details>}
    </li>;
  })}</ul>;
}

export function packageCapability(attrs: Record<string, string>, operation: "refresh_package_cache" | "apply_pending_package_updates"): "available" | "unknown" | "executor" | "unit" | "service" | "allowlist" {
  if (attrs.executor_binary === "unavailable") return "executor";
  if (attrs.executor_path_unit === "unavailable") return "unit";
  if (attrs.executor_service_unit === "unavailable") return "service";
  if (attrs.helper_allowlist === "unavailable") return "allowlist";
  if (attrs.allowlist === "unknown" || attrs.helper_allowlist !== "available" || !attrs[operation] || !attrs[`helper_${operation}`] || attrs.executor_binary !== "available" || attrs.executor_path_unit !== "available" || attrs.executor_service_unit !== "available") return "unknown";
  if (attrs[operation] !== "true" || attrs[`helper_${operation}`] !== "true") return "allowlist";
  return "available";
}

export function packageActionVisibility(canRefresh: boolean, canApply: boolean, stale: boolean, phase: Phase) {
  return {
    showApply: canApply && !stale && (phase === "idle" || phase === "refreshed" || phase === "expired" || phase === "failed"),
    showRefresh: canRefresh && stale && (phase === "idle" || phase === "refresh_still_stale" || phase === "expired" || phase === "failed"),
  };
}

export default function PackageUpdatePanel({ hostID, inventory, secondFactorAvailable, onRefreshInventory }: Props) {
  const { t, intlTag } = useTranslation();
  const [phase, setPhase] = useState<Phase>("idle");
  const [operation, setOperation] = useState<PackageOperation | null>(null);
  const [issued, setIssued] = useState<ActionToken | null>(null);
  const [lines, setLines] = useState<JobOutputLine[]>([]);
  const [times, setTimes] = useState<{ queued?: string; picked?: string; running?: string; finished?: string }>({});
  const [refreshFinishedAt, setRefreshFinishedAt] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const afterRef = useRef(0);
  const metadata = actionMetadata(inventory);
  const age = cacheAge(inventory);
  const maxAge = Number(metadata.package_cache_max_age_seconds) || DEFAULT_MAX_CACHE_AGE_SECONDS;
  const stale = age === null || age > maxAge;
  const capability = packageCapability(metadata, stale ? "refresh_package_cache" : "apply_pending_package_updates");
  const canRefresh = packageCapability(metadata, "refresh_package_cache") === "available" && secondFactorAvailable;
  const canApply = packageCapability(metadata, "apply_pending_package_updates") === "available" && secondFactorAvailable;
  const { pending: packageItems, notAutomatic } = useMemo(() => splitPackageItems(inventory?.items.filter((item) => item.id !== "package-actions") ?? []), [inventory]);

  useEffect(() => {
    if (!issued || (phase !== "pending" && phase !== "picked" && phase !== "stalled" && phase !== "running")) return;
    let cancelled = false;
    const poll = async () => {
      try {
        const status = await fetchPackageOrderStatus(hostID, issued.request_id);
        if (cancelled) return;
        setTimes((previous) => ({...previous, queued: status.created_at, picked: status.picked_at ?? previous.picked}));
        if (status.state === "expired") { setPhase("expired"); return; }
        let result;
        try {
          result = await fetchJob(hostID, issued.request_id, afterRef.current);
        } catch {
          if (!cancelled && status.state === "picked") setPhase(pickedPhase(status.expires_at));
          return;
        }
        if (cancelled) return;
        afterRef.current = result.next_after;
        setLines((previous) => [...previous, ...linesForJob(issued.request_id, result.lines)]);
        const job = result.job;
        const pickedMillis = Number(job.stats?.picked_up_at_ms);
        setTimes((previous) => ({ ...previous,
          picked: previous.picked ?? (job.trigger === "package-order-picked" ? job.started_at : Number.isFinite(pickedMillis) && pickedMillis > 0 ? new Date(pickedMillis).toISOString() : undefined),
          running: job.trigger === "package-order-picked" || job.trigger === "package-action-rejected" ? previous.running : job.started_at,
          finished: result.complete ? job.finished_at : previous.finished,
        }));
        if (!result.complete) {
          setPhase(inProgressPhase(job.trigger, status.expires_at));
          return;
        }
        if (result.job.status === "success") {
          if (operation === "REFRESH_PACKAGE_CACHE") {
            setRefreshFinishedAt(result.job.finished_at ?? null);
            setPhase("awaiting_inventory");
          } else if (!cancelled) {
            setPhase("complete");
          }
        } else if (!cancelled) {
          setError(t.packageActionFailed);
          setPhase("failed");
        }
      } catch (err) {
        // A confirmed order has no Job until the disconnected host collects it.
        // This is an honest pending state, not an animation or inferred start.
        // The order-status endpoint, not a missing or delayed Job, decides
        // whether it is queued, picked up, or expired.
      }
    };
    poll();
    const id = window.setInterval(poll, POLL_INTERVAL_MS);
    return () => { cancelled = true; window.clearInterval(id); };
  }, [hostID, issued, maxAge, operation, onRefreshInventory, phase, t.packageActionFailed]);

  useEffect(() => {
    if (phase !== "awaiting_inventory" || !refreshFinishedAt) return;
    let cancelled = false;
    const poll = async () => {
      try {
        const next = await onRefreshInventory();
        if (!cancelled && next && Date.parse(next.reported_at) >= Date.parse(refreshFinishedAt)) {
          setPhase(phaseAfterSuccessfulCacheRefresh(next, maxAge));
        }
      } catch { /* Retry inventory reads while the host reports the new plan. */ }
    };
    void poll();
    const id = window.setInterval(poll, POLL_INTERVAL_MS);
    return () => { cancelled = true; window.clearInterval(id); };
  }, [phase, refreshFinishedAt, onRefreshInventory, maxAge]);

  const begin = async (next: PackageOperation) => {
    setError(null);
    setTimes({});
    setLines([]);
    afterRef.current = 0;
    try {
      setIssued(await issueActionToken(hostID, next));
      setOperation(next);
      setPhase("confirming");
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      setPhase("failed");
    }
  };

  const confirm = async () => {
    if (!operation || !issued) return;
    try {
      await confirmAction(hostID, operation, issued);
      setTimes({queued: new Date().toISOString()});
      setPhase("pending");
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      setPhase("failed");
    }
  };

  const { showApply, showRefresh } = packageActionVisibility(canRefresh, canApply, stale, phase);
  const reportedAt = inventory ? new Date(inventory.reported_at) : null;
  const reportedInstant = reportedAt && Number.isFinite(reportedAt.getTime()) ? reportedAt.toLocaleString(intlTag) : "";
  const reportedAge = inventory ? formatAge(inventory.reported_at, intlTag) : null;
  const inventoryStale = inventoryIsStale(inventory?.reported_at);

  return (
    <article className="control-panel package-update-panel">
      <div className="panel-title-row"><div><h2>{t.updatesHeading}</h2>{inventory && <p className={inventoryStale ? "inventory-reported inventory-reported--stale" : "inventory-reported"}>{reportedAge === null
        ? t.inventoryReportedAt(reportedInstant)
        : <time dateTime={reportedAt?.toISOString()} title={reportedInstant} aria-label={t.inventoryReportedAria(reportedInstant)}>{t.inventoryAge(reportedAge, inventoryStale)}</time>}</p>}</div>{/* No badge until the agent reports: a "0" beside "not reported
        yet" would read as "nothing pending", which is a fact the hub never
        sent. Absent is not zero. */}{inventory && <span className="inventory-count">{packageItems.length}</span>}</div>
      {/* The count badge and the cache age above are the status; the version
          list is the detail behind it. On a phone the detail folds away so
          the panel still fits in a glance, and the summary line repeats the
          count in words rather than only in the badge. */}
      {!inventory ? <p className="inventory-empty">{t.inventoryPending}</p> : packageItems.length === 0 ? <p className="inventory-empty">{t.updatesEmpty}</p> : (
        <NarrowCollapse className="package-list-collapse" summary={t.narrowUpdatesListSummary(packageItems.length)}>
          <PackageItemList items={packageItems} t={t} />
        </NarrowCollapse>
      )}
      {notAutomatic.length > 0 && <section className="package-not-automatic" aria-labelledby="package-not-automatic-heading"><h3 id="package-not-automatic-heading">{t.updatesNotAutomaticHeading}</h3><PackageItemList items={notAutomatic} t={t} /></section>}
      {age !== null && <p className={stale ? "cache-age cache-age--stale" : "cache-age"}>{t.cacheAge(new Intl.NumberFormat(intlTag, { maximumFractionDigits: 1 }).format(age / 86400), stale)}</p>}
      {stale && <p>{t.packageRefreshFirst}</p>}
      {capability !== "available" && <p>{t.packageCapability[capability]} <a href="https://github.com/bitacora-dev/bitacora/blob/development/packaging/README.md">{t.packageSetupDocs}</a></p>}
      {/* One control for the whole pending plan, and deliberately no
          per-package button. ADR-0022 authorises exactly two named operations
          and states that the order "no acepta argumentos, rutas, nombres de
          paquetes, cadenas de comando ni datos de inventario": a package name
          has no path from this screen to the agent. A per-row button that
          silently applied everything would be worse than none, so the rows
          inform and this control acts, and the note says which is which. */}
      <div className="package-action-controls">
        {showRefresh && <button type="button" className="primary-button package-action-button" onClick={() => begin("REFRESH_PACKAGE_CACHE")}>{t.refreshPackageCache}</button>}
        {showApply && <button type="button" className="primary-button package-action-button" onClick={() => begin("APPLY_PENDING_PACKAGE_UPDATES")}>{t.applyPackageUpdates}</button>}
      </div>
      {showApply && <p className="package-plan-note">{t.updatesWholePlanNote}</p>}
      {phase === "confirming" && operation && <section className="action-confirmation" aria-labelledby="action-confirmation-heading"><h3 id="action-confirmation-heading">{t.actionConfirmHeading}</h3><dl><div><dt>{t.actionHost}</dt><dd>{hostID}</dd></div><div><dt>{t.actionOperation}</dt><dd>{t.packageOperation(operation)}</dd></div><div><dt>{t.actionReason}</dt><dd>{stale ? t.actionReasonStaleCache : t.actionReasonApply}</dd></div><div><dt>{t.actionSnapshot}</dt><dd>{t.actionSnapshotCount(packageItems.length)}</dd></div><div><dt>{t.actionConsequences}</dt><dd>{operation === "REFRESH_PACKAGE_CACHE" ? t.refreshConsequences : t.applyConsequences}</dd></div></dl><div className="action-confirmation-controls"><button type="button" className="link-button" onClick={() => setPhase("idle")}>{t.actionCancel}</button><button type="button" className="primary-button package-action-button" onClick={confirm}>{t.actionConfirm}</button></div></section>}
      {(phase === "pending" || phase === "picked" || phase === "stalled" || phase === "running") && <section className="action-progress" aria-live="polite"><strong>{phase === "pending" ? t.actionPending : phase === "stalled" ? t.actionStalled : phase === "picked" ? t.actionPicked : t.actionRunning}</strong><p>{phase === "pending" ? t.actionPendingBody : phase === "stalled" ? t.actionStalledBody : phase === "picked" ? t.actionPickedBody : t.actionRunningBody}</p>{lines.length > 0 && <pre>{lines.map((line) => line.message).join("\n")}</pre>}</section>}
      {Object.keys(times).length > 0 && <dl className="action-timeline">{(["queued", "picked", "running", "finished"] as const).map((state) => times[state] && <div key={state}><dt>{t.packageTimeline[state]}</dt><dd><time dateTime={times[state]}>{new Date(times[state]!).toLocaleString(intlTag)}</time></dd></div>)}</dl>}
      {phase === "expired" && <p className="action-notice">{t.packageOrderExpired}</p>}
      {phase === "awaiting_inventory" && <p className="action-notice">{t.packageWaitingInventory}</p>}
      {phase === "refreshed" && <p className="action-notice">{t.refreshCompletedReviewPlan}</p>}
      {phase === "refresh_still_stale" && <section className="action-notice" aria-live="polite">{t.refreshCompletedStillStale}</section>}
      {phase === "complete" && <p className="action-notice">{t.packageActionComplete}</p>}
      {phase === "failed" && <section className="error-panel" aria-live="assertive"><strong>{t.packageActionFailed}</strong>{error && <pre>{error}</pre>}{lines.length > 0 && <pre>{lines.map((line) => line.message).join("\n")}</pre>}</section>}
    </article>
  );
}
