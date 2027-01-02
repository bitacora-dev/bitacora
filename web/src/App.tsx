import { hostIDFromURL, restoreNavigationOnPopState, useNavigation } from "./navigation";
import { fleetRefreshIsStale, showFleetOverview } from "./fleetView";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import QRCode from "qrcode";
import { claimPairing, describeThisDevice, fetchActionAvailability, fetchEventHistory, fetchFleet, fetchHosts, fetchInventory, fetchLogHistory, fetchSummary, getDeviceToken, hasInstant, setDeviceToken, startPairing, type BitacoraEvent, type FleetHost, type Host, type Inventory, type LogEntry, type SeriesPoint, type Summary } from "./api";
import { LOG_PAGE_SIZE, logRefPageOffset, logRefRange, type LogRefTarget } from "./logrefs";
import TimeSeriesChart from "./components/TimeSeriesChart";
import { FoldedEventsList } from "./components/EventsList";
import LogsList from "./components/LogsList";
import AddServerPanel from "./components/AddServerPanel";
import DevicesPanel from "./components/DevicesPanel";
import ScheduledJobsPanel from "./components/ScheduledJobsPanel";
import { RunnersPanel, ServicesPanel } from "./components/SystemdPanels";
import UnitVisibilityPanel from "./components/UnitVisibilityPanel";
import DiskArrayPanel from "./components/DiskArrayPanel";
import PackageUpdatePanel from "./components/PackageUpdatePanel";
import NarrowCollapse from "./components/NarrowCollapse";
import JobsList from "./components/JobsList";
import CPUCorePanel, { cpuTemperature, powerWatts } from "./components/CPUCorePanel";
import ConstantsBand from "./components/ConstantsBand";
import HostBar from "./components/HostBar";
import FleetOverview from "./components/FleetOverview";
import MemoryPanel from "./components/MemoryPanel";
import MotherboardPanel from "./components/MotherboardPanel";
import PublicSurfacePanel from "./components/PublicSurfacePanel";
import PowerPanel from "./components/PowerPanel";
import AccessTunnelsPanel from "./components/AccessTunnelsPanel";
import SharesPanel from "./components/SharesPanel";
import ContainerPanel, { readContainerStates, summariseContainers } from "./components/ContainerPanel";
import { buildConsumerView } from "./cpuConsumers";
import VirtualMachinePanel from "./components/VirtualMachinePanel";
import { discoveredScriptNames, loadAverage, newestSampleAt, systemIdentity, uptimeParts } from "./overview";
import { startPolling } from "./polling";
import { settleIfCurrent } from "./requestGuard";
import { hostReporting, selectAccessibleHost } from "./serverSelection";
import { formatBytes } from "./bytes";
import { useTranslation } from "./i18n";
import LoginPanel from "./components/LoginPanel";
import SetupPanel from "./components/SetupPanel";
import EventHistoryPanel, { HISTORY_PAGE_SIZE, historyFailureFrom, historyRangeProblem, type HistoryFailure } from "./components/EventHistoryPanel";
import { collectorStop } from "./components/CollectorStopNote";

const POLL_INTERVAL_MS = 10_000;
// Shares, accounts, and share sizes are collected every five minutes, five
// minutes, and twenty-four hours respectively. Re-requesting them on the
// ten-second dashboard poll would triple the request count to redraw figures
// that cannot have changed.
const SLOW_INVENTORY_POLL_INTERVAL_MS = 5 * 60_000;
const CPU_Y_RANGE: [number, number] = [0, 1];
// How many rows the overview's events and operations panels keep. They are
// the newest N, not a window (web/DESIGN.md), and the cap exists so one noisy
// hour cannot push the other two columns off a 1440×900 screen. The full
// history is one click away in its own view.
const OVERVIEW_EVENT_ROWS = 12;
const OVERVIEW_JOB_ROWS = 8;
// The agent reports on its own cadence; a host that has said nothing for
// several polling rounds is the answer to "is this server still alive?".
const HOST_STALE_AFTER_MS = 5 * 60_000;

function pairCodeFromURL(): string | null {
  return new URLSearchParams(window.location.search).get("pair");
}

function stripPairParam(): void {
  const url = new URL(window.location.href);
  url.searchParams.delete("pair");
  window.history.replaceState(null, "", url);
}

const formatRatio = (v: number, locale: string) =>
  new Intl.NumberFormat(locale, {
    style: "percent",
    minimumFractionDigits: 1,
    maximumFractionDigits: 1,
  }).format(v);

function latest(points: SeriesPoint[]): SeriesPoint | null {
  return points.length > 0 ? points[points.length - 1] : null;
}

interface PairPanelData {
  url: string;
  qr: string;
  expiresAt: string;
}

function Brand() {
  const { t } = useTranslation();
  return (
    <div className="brand-lockup">
      <img className="brand-mark" src="/bitacora-logo.png" alt="" aria-hidden="true" />
      <h1>{t.brand}</h1>
    </div>
  );
}

export default function App() {
  const { t, intlTag } = useTranslation();
  if (window.location.pathname === "/auth/login") return <LoginPanel />;
  if (window.location.pathname === "/auth/setup") return <SetupPanel />;
  const popStateHandler = useRef<(() => void) | null>(null);
  const { hostID, setHostID, view, setView, goToView } = useNavigation(popStateHandler);
  const hostIDRef = useRef(hostID);
  hostIDRef.current = hostID;
  const [summary, setSummary] = useState<Summary | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [hosts, setHosts] = useState<Host[]>([]);
  const [fleet, setFleet] = useState<FleetHost[]>([]);
  const [fleetView, setFleetView] = useState<"auto" | "open" | "dashboard">(() => hostIDFromURL() ? "dashboard" : "auto");
  const [hostsLoaded, setHostsLoaded] = useState(false);
  const [hostsError, setHostsError] = useState(false);
  const [lastFleetSuccess, setLastFleetSuccess] = useState<number | null>(null);
  const [fleetClock, setFleetClock] = useState(Date.now);
  const [disks, setDisks] = useState<Inventory | null>(null);
  const [updates, setUpdates] = useState<Inventory | null>(null);
  const [hardwareIdentity, setHardwareIdentity] = useState<Inventory | null>(null);
  const [cpuTopology, setCPUTopology] = useState<Inventory | null>(null);
  const [ups, setUPS] = useState<Inventory | null>(null);
  const [tunnels, setTunnels] = useState<Inventory | null>(null);
  const [vms, setVMs] = useState<Inventory | null>(null);
  const [cpuConsumers, setCPUConsumers] = useState<Inventory | null>(null);
  const [shares, setShares] = useState<Inventory | null>(null);
  const [shareUsage, setShareUsage] = useState<Inventory | null>(null);
  const [shareUsers, setShareUsers] = useState<Inventory | null>(null);
  const [containerState, setContainerState] = useState<Inventory | null>(null);
  const [secondFactorAvailable, setSecondFactorAvailable] = useState(false);

  const [token, setToken] = useState<string | null>(getDeviceToken);
  const [claimingFromURL, setClaimingFromURL] = useState(() => pairCodeFromURL() !== null);
  const [pairError, setPairError] = useState<string | null>(null);

  const [pairPanel, setPairPanel] = useState<PairPanelData | null>(null);
  const [pairPanelError, setPairPanelError] = useState<string | null>(null);
  const [pairPanelOpen, setPairPanelOpen] = useState(false);
  const [addServerOpen, setAddServerOpen] = useState(false);
  // The server the enrollment panel is re-enrolling, or null for a new one.
  const [replaceHost, setReplaceHost] = useState<Host | null>(null);
  const [hostIDCopyStatus, setHostIDCopyStatus] = useState<"idle" | "copied" | "failed">("idle");
  const [historyEvents, setHistoryEvents] = useState<BitacoraEvent[]>([]);
  const [historyTotal, setHistoryTotal] = useState(0);
  const [historyFailure, setHistoryFailure] = useState<HistoryFailure | null>(null);
  const [historyOffset, setHistoryOffset] = useState(0);
  const [historySeverity, setHistorySeverity] = useState<BitacoraEvent["severity"] | "">("");
  const [historyType, setHistoryType] = useState("");
  const [historyFrom, setHistoryFrom] = useState(() => new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString().slice(0, 16));
  const [historyTo, setHistoryTo] = useState(() => new Date().toISOString().slice(0, 16));
  const [logEntries, setLogEntries] = useState<LogEntry[]>([]);
  const [logTotal, setLogTotal] = useState(0);
  const [logError, setLogError] = useState<string | null>(null);
  const [logOffset, setLogOffset] = useState(0);
  const [logText, setLogText] = useState("");
  const [logSource, setLogSource] = useState("");
  const [logUnit, setLogUnit] = useState("");
  const [logBlock, setLogBlock] = useState("");
  const [logReferencedIDs, setLogReferencedIDs] = useState<string[]>([]);
  const [logRefSubject, setLogRefSubject] = useState("");
  const [logFrom, setLogFrom] = useState(() => new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString().slice(0, 16));
  const [logTo, setLogTo] = useState(() => new Date().toISOString().slice(0, 16));

  useEffect(() => {
    const checkSession = async () => {
      const response = await fetch("/auth/me");
      if (response.status !== 401) return;
      window.location.assign(`/auth/login?return_to=${encodeURIComponent(window.location.pathname + window.location.search)}&expired=1`);
    };
    const interval = window.setInterval(() => { void checkSession(); }, 60_000);
    return () => window.clearInterval(interval);
  }, []);

  const memoryTotalByTS = useMemo(() => {
    const byTS = new Map<string, number>();
    for (const point of summary?.memory_total_bytes ?? []) byTS.set(point.ts, point.value);
    return byTS;
  }, [summary?.memory_total_bytes]);

  const memoryAvailableByTS = useMemo(() => {
    const byTS = new Map<string, number>();
    for (const point of summary?.memory_available_bytes ?? []) byTS.set(point.ts, point.value);
    return byTS;
  }, [summary?.memory_available_bytes]);

  // bitacora_memory_used_ratio is polled every 10 seconds whether or not the
  // derived byte series exists. It is the share-of-RAM number an operator
  // scans for, so it is read here rather than only as a fallback below.
  const memoryRatioByTS = useMemo(() => {
    const byTS = new Map<string, number>();
    for (const point of summary?.memory ?? []) byTS.set(point.ts, point.value);
    return byTS;
  }, [summary?.memory]);

  const memoryAvailable = latest(summary?.memory_available_bytes ?? []);
  // Null, not zero: the averaging window is a fact the hub reports with the
  // summary, and the host bar is on screen before the first one arrives.
  const windowMinutes = summary ? Math.round(summary.window_secs / 60) : null;
  const ratio = useCallback((value: number) => formatRatio(value, intlTag), [intlTag]);
  const bytes = useCallback((value: number) => formatBytes(value, intlTag), [intlTag]);
  const bytesPerSecond = useCallback((value: number) => t.bytesPerSecond(formatBytes(value, intlTag)), [intlTag, t]);
  const selectedHost = hosts.find((host) => host.id === hostID);
  const accessibleHost = hostsLoaded && !!selectedHost;
  const lastSeenAt = hasInstant(selectedHost?.last_seen_at) ? selectedHost.last_seen_at : null;
  const hostStale = lastSeenAt !== null && Date.now() - new Date(lastSeenAt).getTime() > HOST_STALE_AFTER_MS;
  const sampleAt = newestSampleAt(summary);
  // Who is using the CPU, reduced once for both the band and the processor
  // panel so the two can never name different consumers.
  const consumerView = useMemo(() => buildConsumerView(summary?.cpu_consumers, cpuConsumers), [summary?.cpu_consumers, cpuConsumers]);
  const containersCores = useMemo(
    () => summariseContainers(summary?.containers ?? [], readContainerStates(containerState)).totalCPUCoresUsed,
    [summary?.containers, containerState],
  );

  const refreshInventories = useCallback(async (alive: () => boolean = () => true) => {
    // The UPS reports every minute and the VPN helper every thirty seconds:
    // both describe the server's current state, so they poll with the rest of
    // the live dashboard rather than on the slow inventory cadence.
    // Container state belongs in this group, not the slow one: the docker
    // collector runs every 30s and the answer is "what is running right
    // now", which goes stale as fast as the rest of the live dashboard.
    const [nextDisks, nextUpdates, nextHardwareIdentity, nextCPUTopology, nextUPS, nextTunnels, nextContainerState, nextVMs, nextCPUConsumers] = await Promise.all([
      fetchInventory(hostID, "disk"),
      fetchInventory(hostID, "package_update"),
      fetchInventory(hostID, "hardware_identity"),
      fetchInventory(hostID, "cpu_topology"),
      fetchInventory(hostID, "ups"),
      fetchInventory(hostID, "vpn_tunnel"),
      fetchInventory(hostID, "docker_container"),
      // VMs poll with the live dashboard, not on the slow inventory
      // cadence: the panel pairs this snapshot with the CPU rate in
      // summary.vms, and a stale state next to a live percentage would
      // show a VM as shut off while it is visibly burning CPU.
      fetchInventory(hostID, "vm"),
      // The full CPU consumer snapshot (ADR-0033): up to ten rows where the
      // summary carries three. It polls live because it answers "who is
      // using the CPU now"; the panel only uses it when its window is the
      // summary's, so a lagging fetch can never mix two snapshots.
      fetchInventory(hostID, "cpu_consumers"),
    ]);
    if (!alive() || hostIDRef.current !== hostID) return nextUpdates;
    setDisks(nextDisks);
    setUpdates(nextUpdates);
    setHardwareIdentity(nextHardwareIdentity);
    setCPUTopology(nextCPUTopology);
    setUPS(nextUPS);
    setTunnels(nextTunnels);
    setContainerState(nextContainerState);
    setVMs(nextVMs);
    setCPUConsumers(nextCPUConsumers);
    return nextUpdates;
  }, [hostID]);

  const refreshShareInventories = useCallback(async (alive: () => boolean = () => true) => {
    const [nextShares, nextUsage, nextUsers] = await Promise.all([
      fetchInventory(hostID, "share"),
      fetchInventory(hostID, "share_usage"),
      fetchInventory(hostID, "user"),
    ]);
    if (!alive() || hostIDRef.current !== hostID) return;
    setShares(nextShares);
    setShareUsage(nextUsage);
    setShareUsers(nextUsers);
  }, [hostID]);

  const copyHostID = async () => {
    try {
      await navigator.clipboard.writeText(hostID);
      setHostIDCopyStatus("copied");
    } catch {
      setHostIDCopyStatus("failed");
    }
  };

  popStateHandler.current = () => restoreNavigationOnPopState(hostIDRef.current, {
    setView,
    setHostID,
    changeHost: goToHost,
    closeAddServer: () => setAddServerOpen(false),
    setFleetView,
  });

  const goToHost = (value: string) => {
    const changed = hostIDRef.current !== value;
    hostIDRef.current = value;
    setFleetView(value ? "dashboard" : "open");
    const url = new URL(window.location.href);
    if (value) url.searchParams.set("host_id", value); else url.searchParams.delete("host_id");
    window.history.replaceState(null, "", url);
    setHostID(value);
    setAddServerOpen(false);
    if (!changed) return;
    resetViewState();
    setSummary(null);
    setHistoryEvents([]);
    setHistoryTotal(0);
    setHistoryFailure(null);
    setLogEntries([]);
    setLogTotal(0);
    setLogError(null);
    setDisks(null);
    setUpdates(null);
    setHardwareIdentity(null);
    setCPUTopology(null);
    setUPS(null);
    setTunnels(null);
    setContainerState(null);
    setVMs(null);
    setCPUConsumers(null);
    setShares(null);
    setShareUsage(null);
    setShareUsers(null);
    setHostIDCopyStatus("idle");
    setAddServerOpen(false);
    setReplaceHost(null);
  };

  const resetViewState = () => {
    const now = Date.now();
    const from = new Date(now - 24 * 60 * 60 * 1000).toISOString().slice(0, 16);
    const to = new Date(now).toISOString().slice(0, 16);
    setHistoryOffset(0);
    setHistorySeverity("");
    setHistoryType("");
    setHistoryFrom(from);
    setHistoryTo(to);
    setLogOffset(0);
    setLogText("");
    setLogSource("");
    setLogUnit("");
    setLogBlock("");
    setLogReferencedIDs([]);
    setLogRefSubject("");
    setLogFrom(from);
    setLogTo(to);
  };

  // An event or a job names the exact durable block and lines it came from.
  // Opening the log viewer on that block is what makes the timeline correlated
  // instead of three lists the operator has to cross-reference by eye.
  const showReferencedLogs = (subject: string, target: LogRefTarget) => {
    const range = logRefRange(target.anchorTS);
    if (range) {
      setLogFrom(range.from);
      setLogTo(range.to);
    }
    setLogText("");
    setLogSource("");
    setLogUnit("");
    setLogBlock(target.blockID);
    setLogReferencedIDs(target.entryIDs);
    setLogRefSubject(subject);
    setLogOffset(logRefPageOffset(target.firstLine));
    goToView("logs");
  };

  const clearReferencedLogs = () => {
    setLogBlock("");
    setLogReferencedIDs([]);
    setLogRefSubject("");
    setLogOffset(0);
  };

  useEffect(() => {
    const code = pairCodeFromURL();
    if (!code) return;

    claimPairing(code, describeThisDevice(navigator.userAgent))
      .then(({ token: claimed }) => {
        setDeviceToken(claimed);
        setToken(claimed);
        stripPairParam();
      })
      .catch((err) => {
        setPairError(err instanceof Error ? err.message : String(err));
        stripPairParam();
      })
      .finally(() => setClaimingFromURL(false));
  }, []);

  useEffect(() => {
    if (!accessibleHost || fleetView !== "dashboard") return;

    let cancelled = false;

    const poll = async () => {
      try {
        const s = await fetchSummary(hostID);
        if (!cancelled) {
          setSummary(s);
          setError(null);
        }
      } catch (err) {
        if (!cancelled) setError(err instanceof Error ? err.message : String(err));
      }
    };

    poll();
    const id = setInterval(poll, POLL_INTERVAL_MS);
    return () => {
      cancelled = true;
      clearInterval(id);
    };
  }, [hostID, token, accessibleHost, fleetView]);

  // A range the hub would reject is explained next to its fields and never
  // requested: asking anyway only turned it into a raw 400 on screen.
  const historyRange = historyRangeProblem(historyFrom, historyTo);
  useEffect(() => {
    if (!accessibleHost || fleetView !== "dashboard" || view !== "events" || historyRange !== null) return;
    const from = new Date(historyFrom).toISOString();
    const to = new Date(historyTo).toISOString();
    let cancelled = false;
    void settleIfCurrent(
      fetchEventHistory(hostID, { from, to, severity: historySeverity, type: historyType, limit: HISTORY_PAGE_SIZE, offset: historyOffset }),
      () => !cancelled,
      (page) => { setHistoryEvents(page.events); setHistoryTotal(page.total); setHistoryFailure(null); },
      // A failed page is not an empty one: drop the previous page so it is
      // not read as the answer for this range, and show the failure.
      (err) => { setHistoryEvents([]); setHistoryTotal(0); setHistoryFailure(historyFailureFrom(err)); },
    );
    return () => { cancelled = true; };
  }, [hostID, token, accessibleHost, fleetView, view, historyFrom, historyTo, historySeverity, historyType, historyOffset, historyRange]);

  useEffect(() => {
    if (!accessibleHost || fleetView !== "dashboard" || view !== "logs") return;
    let cancelled = false;
    void settleIfCurrent(
      fetchLogHistory(hostID, { from: new Date(logFrom).toISOString(), to: new Date(logTo).toISOString(), text: logText, source: logSource, unit: logUnit, block: logBlock, limit: LOG_PAGE_SIZE, offset: logOffset }),
      () => !cancelled,
      (page) => { setLogEntries(page.entries); setLogTotal(page.total); setLogError(null); },
      (err) => setLogError(err instanceof Error ? err.message : String(err)),
    );
    return () => { cancelled = true; };
  }, [hostID, token, accessibleHost, fleetView, view, logFrom, logTo, logText, logSource, logUnit, logBlock, logOffset]);

  useEffect(() => {
    if (!accessibleHost || fleetView !== "dashboard") return;

    let cancelled = false;
    const poll = async () => {
      try {
        await refreshInventories(() => !cancelled);
      } catch {
        // Inventory is optional. Keep the latest readable snapshot while a
        // collector or its dedicated endpoint is temporarily unavailable.
      }
    };

    poll();
    const id = setInterval(poll, POLL_INTERVAL_MS);
    return () => { cancelled = true; clearInterval(id); };
  }, [hostID, token, accessibleHost, fleetView, refreshInventories]);

  useEffect(() => {
    if (!accessibleHost || fleetView !== "dashboard") return;

    let cancelled = false;
    const poll = async () => {
      try {
        await refreshShareInventories(() => !cancelled);
      } catch {
        // Same contract as the fast inventories: an optional collector that
        // is momentarily unreachable keeps its last readable snapshot.
      }
    };

    poll();
    const id = setInterval(poll, SLOW_INVENTORY_POLL_INTERVAL_MS);
    return () => { cancelled = true; clearInterval(id); };
  }, [hostID, token, accessibleHost, fleetView, refreshShareInventories]);

  useEffect(() => {
    if (!accessibleHost || fleetView !== "dashboard") return;
    let cancelled = false;
    fetchActionAvailability(hostID).then((available) => { if (!cancelled) setSecondFactorAvailable(available); });
    return () => { cancelled = true; };
  }, [hostID, token, accessibleHost, fleetView]);

  useEffect(() => {
    const id = window.setInterval(() => setFleetClock(Date.now()), POLL_INTERVAL_MS);
    return () => window.clearInterval(id);
  }, []);

  // Refresh authorization and liveness together on the existing cadence.
  useEffect(() => startPolling(async (alive) => {
    try {
      if (document.hidden) return;
      const next = await fetchFleet();
      if (!alive()) return;
      setFleet(next);
      setLastFleetSuccess(Date.now());
      setFleetClock(Date.now());
      setHosts(next);
      setHostsLoaded(true);
      setHostsError(false);
    } catch {
      if (alive()) { setHostsError(true); setFleetClock(Date.now()); }
    }
  }, POLL_INTERVAL_MS), [token]);

  useEffect(() => {
    if (!hostsLoaded) return;
    if (showFleetOverview(fleetView, hosts.length)) return;
    const next = !hostID && addServerOpen ? "" : selectAccessibleHost(hostID, hosts);
    if (next && fleetView === "auto") setFleetView("dashboard");
    if (next !== hostID) {
      const url = new URL(window.location.href);
      if (next) url.searchParams.set("host_id", next); else url.searchParams.delete("host_id");
      window.history.replaceState(null, "", url);
      setHostID(next);
      setSummary(null);
    }
  }, [hostID, hosts, hostsLoaded, addServerOpen, fleetView]);

  const openPairPanel = async () => {
    setPairPanelOpen(true);
    setPairPanelError(null);
    setPairPanel(null);
    try {
      const { pair_path, expires_at } = await startPairing();
      const url = `${window.location.origin}${pair_path}`;
      const qr = await QRCode.toDataURL(url);
      setPairPanel({ url, qr, expiresAt: expires_at });
    } catch (err) {
      setPairPanelError(err instanceof Error ? err.message : String(err));
    }
  };

  if (claimingFromURL) {
    return (
      <main className="auth-shell">
        <p>{t.pairingDevice}</p>
      </main>
    );
  }

  if (hostsLoaded && hosts.length > 0 && showFleetOverview(fleetView, hosts.length)) {
    // Enrolling a server is not tied to any host, so the overview offers it
    // too. Re-enrolling is host-specific and stays in the host bar.
    const closeFleetAddServer = () => { setAddServerOpen(false); setReplaceHost(null); };
    return <main className="dashboard-shell">
      <header className="fleet-header">
        <Brand />
        <button type="button" onClick={() => { setReplaceHost(null); setAddServerOpen((open) => !open || replaceHost !== null); }} className="link-button">{t.addServerButton}</button>
      </header>
      {addServerOpen && replaceHost === null && <AddServerPanel key="new" pollIntervalMs={POLL_INTERVAL_MS} onClose={closeFleetAddServer} onViewHost={(id) => { void fetchHosts().then((next) => { setHosts(next); goToHost(id); }); }} />}
      <FleetOverview hosts={fleet} onSelect={goToHost} staleSince={lastFleetSuccess !== null && fleetRefreshIsStale(lastFleetSuccess, fleetClock) ? lastFleetSuccess : undefined} /></main>;
  }

  if (!accessibleHost) {
    return (
      <main className="auth-shell">
        <section className="auth-panel auth-panel-wide">
          <Brand />
          {pairError && <div className="error-panel">{pairError}</div>}
          {!hostsLoaded ? <p>{hostsError ? t.serverListError : t.serverListLoading}</p> : (
            <>
              <h2>{t.hostSelectorLabel}</h2>
              {hosts.length === 0 ? <p>{t.noServers}</p> : (
                <ul className="server-list">
                  {hosts.map((host) => (
                    <li key={host.id}>
                      <button type="button" className="server-list-item" onClick={() => goToHost(host.id)}>
                        <strong>{host.name || host.hostname || host.id}</strong>
                        <span>{hostReporting(host.last_seen_at) === "reporting" ? t.serverReporting : hostReporting(host.last_seen_at) === "stale" ? t.serverStale : t.serverUnknown}</span>
                      </button>
                    </li>
                  ))}
                </ul>
              )}
              {addServerOpen ? (
                <AddServerPanel pollIntervalMs={POLL_INTERVAL_MS} onClose={() => setAddServerOpen(false)} onViewHost={(id) => { void fetchHosts().then((next) => { setHosts(next); goToHost(id); }); }} />
              ) : (
                <button type="button" onClick={() => setAddServerOpen(true)} className="link-button">{t.addServerButton}</button>
              )}
            </>
          )}
        </section>
      </main>
    );
  }

  return (
    <main className="dashboard-shell">
      <HostBar
        onFleet={() => { const url = new URL(window.location.href); url.searchParams.delete("host_id"); window.history.replaceState(null, "", url); setAddServerOpen(false); setReplaceHost(null); setFleetView("open"); }}
        hostID={hostID}
        host={selectedHost}
        hosts={hosts}
        sampleAt={sampleAt}
        windowMinutes={windowMinutes}
        lastSeenAt={lastSeenAt}
        hostStale={hostStale}
        ups={ups}
        updates={updates}
        // A silent host's last uptime and load would read as current, so the
        // bar drops them until the agent is heard from again. OS and kernel
        // are identity, not liveness, and stay.
        uptime={hostStale || !summary ? null : uptimeParts(summary)}
        load={hostStale || !summary ? null : loadAverage(summary)}
        system={systemIdentity(hardwareIdentity)}
        hostIDCopyStatus={hostIDCopyStatus}
        onCopyHostID={() => { void copyHostID(); }}
        onAddServer={() => { setReplaceHost(null); setAddServerOpen((open) => !open || replaceHost !== null); }}
        onReplaceServer={hostID ? () => { setReplaceHost(selectedHost ?? { id: hostID }); setAddServerOpen(true); } : undefined}
        onAddDevice={() => { void openPairPanel(); }}
        view={view}
        onNavigate={goToView}
        onSelectHost={goToHost}
      />

      {addServerOpen && <AddServerPanel key={replaceHost?.id ?? "new"} replaceHost={replaceHost} pollIntervalMs={POLL_INTERVAL_MS} onClose={() => { setAddServerOpen(false); setReplaceHost(null); }} onViewHost={(id) => { void fetchHosts().then((next) => { setHosts(next); goToHost(id); }); }} />}

      {pairPanelOpen && (
        <section className="control-panel pair-panel">
          <div className="panel-title-row">
            <h2>{t.pairNewDeviceHeading}</h2>
            <button type="button" onClick={() => setPairPanelOpen(false)} className="icon-button" aria-label={t.closeAria} />
          </div>
          {pairPanelError && <div className="error-panel">{pairPanelError}</div>}
          {!pairPanel && !pairPanelError && <p className="muted-text">{t.generatingCode}</p>}
          {pairPanel && (
            <div className="qr-layout">
              <img src={pairPanel.qr} alt={t.qrAlt} />
              <p>{t.expiresAt(new Date(pairPanel.expiresAt).toLocaleTimeString(intlTag))}</p>
              <p>{pairPanel.url}</p>
            </div>
          )}
          <DevicesPanel />
        </section>
      )}

      {error && <div className="error-panel">{t.hubUnreachable(error)}</div>}

      {/* A power cut has a countdown attached, and everything else on this
          page is moot if the machine is about to go down, so it keeps a fixed
          slot above the dashboard and follows the operator into the event and
          log views. This full strip is the alarm, not the readout: it renders
          nothing on a host with no UPS AND nothing while that UPS is on
          mains. The steady-state reading lives in the host bar's PowerChip. */}
      <PowerPanel inventory={ups} />

      {view === "events" ? (
        <EventHistoryPanel
          from={historyFrom}
          to={historyTo}
          severity={historySeverity}
          type={historyType}
          rangeProblem={historyRange}
          failure={historyFailure}
          events={historyEvents}
          total={historyTotal}
          offset={historyOffset}
          onFromChange={(value) => { setHistoryOffset(0); setHistoryFrom(value); }}
          onToChange={(value) => { setHistoryOffset(0); setHistoryTo(value); }}
          onSeverityChange={(value) => { setHistoryOffset(0); setHistorySeverity(value); }}
          onTypeChange={(value) => { setHistoryOffset(0); setHistoryType(value); }}
          onPrevious={() => setHistoryOffset((offset) => Math.max(0, offset - HISTORY_PAGE_SIZE))}
          onNext={() => setHistoryOffset((offset) => offset + HISTORY_PAGE_SIZE)}
          onShowLogs={(event, target) => showReferencedLogs(event.title, target)}
        />
      ) : view === "logs" ? (
        <article className="control-panel events-history-panel">
          <div className="panel-title-row"><h2>{t.logsHistoryHeading}</h2></div>
          <p>{t.logsHistoryIntro}</p><p className="events-retention-notice">{t.logsRetentionNotice}</p>
          <div className="events-history-filters">
            <label>{t.logsFromLabel}<input type="datetime-local" value={logFrom} onChange={(e) => { setLogOffset(0); setLogFrom(e.target.value); }} /></label>
            <label>{t.logsToLabel}<input type="datetime-local" value={logTo} onChange={(e) => { setLogOffset(0); setLogTo(e.target.value); }} /></label>
            <label>{t.logsTextLabel}<input value={logText} onChange={(e) => { setLogOffset(0); setLogText(e.target.value); }} /></label>
            <label>{t.logsSourceLabel}<input value={logSource} onChange={(e) => { setLogOffset(0); setLogSource(e.target.value); }} /></label>
            <label>{t.logsUnitLabel}<input value={logUnit} onChange={(e) => { setLogOffset(0); setLogUnit(e.target.value); }} /></label>
          </div>
          {logBlock && (
            <div className="log-ref-notice">
              <div>
                <strong>{t.logsReferencedFrom(logRefSubject)}</strong>
                <span>{t.logsReferencedBlock(logBlock)}</span>
              </div>
              <button type="button" className="link-button" onClick={clearReferencedLogs}>{t.logsClearBlockFilter}</button>
            </div>
          )}
          {logError && <div className="error-panel">{t.hubUnreachable(logError)}</div>}
          {logBlock && logEntries.length > 0 && !logEntries.some((entry) => logReferencedIDs.includes(entry.id)) && <p className="muted-text">{t.logsReferencedMissing}</p>}
          <LogsList entries={logEntries} referencedIDs={logReferencedIDs} />
          <div className="events-history-pagination"><button type="button" className="link-button" disabled={logOffset === 0} onClick={() => setLogOffset((offset) => Math.max(0, offset - LOG_PAGE_SIZE))}>{t.eventsPreviousPage}</button><span>{t.eventsPage(logTotal === 0 ? 0 : logOffset + 1, Math.min(logOffset + logEntries.length, logTotal), logTotal)}</span><button type="button" className="link-button" disabled={logOffset + logEntries.length >= logTotal} onClick={() => setLogOffset((offset) => offset + LOG_PAGE_SIZE)}>{t.eventsNextPage}</button></div>
        </article>
      ) : summary && (
        <>
          {/* The band of constants answers the page's question before any
              panel does: five host-wide numbers, each with its own window
              trace, in one container divided by lines. */}
          <ConstantsBand
            summary={summary}
            disks={disks}
            temperature={cpuTemperature(summary.temperatures)}
            powerWatts={powerWatts(hardwareIdentity?.items.find((item) => item.id === "system")?.attrs.cpu_power_watts)}
            consumers={consumerView}
          />

          {/* Three stacked columns rather than one column of full-width
              rows. The order inside each is the same answer order
              web/DESIGN.md records, read top to bottom per column instead of
              top to bottom per page: the host's own hardware, then what it
              is running, then what it stores and what has happened. */}
          <div className="overview-columns">
            <section className="overview-column" aria-label={t.columnSystemLabel}>
              <CPUCorePanel cores={summary.cpu_cores} topology={cpuTopology} identity={hardwareIdentity} total={summary.cpu} temperatures={summary.temperatures} generatedAt={summary.generated_at} stop={collectorStop(summary, "cpu")} consumers={consumerView} containersCores={containersCores} />
              <MemoryPanel summary={summary} />
              {/* Receive up, transmit down, one shared scale. The hub only
                  reports host-wide totals, so there is no per-interface
                  table: inventing one would need a collector change. */}
              <TimeSeriesChart
                title={t.networkTrafficTitle}
                mirror
                series={[
                  { name: t.networkReceiveLabel, points: summary.network_rx_bytes_per_second, color: "#38bdf8", describePoint: (point) => ({ primary: bytesPerSecond(point.value) }) },
                  { name: t.networkTransmitLabel, points: summary.network_tx_bytes_per_second, color: "#4ade80", describePoint: (point) => ({ primary: bytesPerSecond(point.value) }) },
                ]}
                formatAxisValue={bytesPerSecond}
              />
              {/* "Can I still get in?" stays with the host's own hardware:
                  it is how this machine meets the outside world, and it is
                  asked exactly when the rest of the page is bad news. */}
              <AccessTunnelsPanel inventory={tunnels} />
              <MotherboardPanel identity={hardwareIdentity} temperatures={summary.temperatures} sensorTemperatures={summary.sensor_temperatures ?? []} fans={summary.fans ?? []} />
            </section>

            <section className="overview-column" aria-label={t.columnServicesLabel}>
              <RunnersPanel runners={summary.runners} />
              <ServicesPanel services={summary.services} />
              <UnitVisibilityPanel key={hostID} hostID={hostID} />
              <ContainerPanel containers={summary.containers ?? []} formatBytes={bytes} state={containerState} hostBusyCores={consumerView?.state === "current" ? consumerView.hostBusyCores : null} />
              {/* "What is this host running" is the services column's
                  question, and a VM is the heavier half of the answer, so
                  the panel sits directly under the containers it is
                  comparable to. It renders nothing on a host without
                  libvirt. */}
              <VirtualMachinePanel inventory={vms} vms={summary.vms ?? []} formatBytes={bytes} />
              <PackageUpdatePanel key={hostID} hostID={hostID} inventory={updates} secondFactorAvailable={secondFactorAvailable} onRefreshInventory={refreshInventories} />
              <SharesPanel shares={shares} usage={shareUsage} users={shareUsers} />
              <PublicSurfacePanel surface={summary.public_surface} windowMinutes={Math.round(summary.window_secs / 60)} compact />
            </section>

            <section className="overview-column" aria-label={t.columnOperationsLabel}>
              <ScheduledJobsPanel evaluations={summary.scheduled_jobs} userScripts={summary.unraid_user_scripts} />
              <article className="control-panel events-panel">
                <div className="panel-title-row">
                  <h2>{t.jobsHeading}</h2>
                  <span className="inventory-count">{summary.jobs.length}</span>
                </div>
                <JobsList jobs={summary.jobs} maxRows={OVERVIEW_JOB_ROWS} discoveredScripts={discoveredScriptNames(summary.scheduled_jobs)} onShowLogs={(job, target) => showReferencedLogs(job.job_name, target)} />
              </article>

              <DiskArrayPanel inventory={disks} jobs={summary.jobs} />

              <article className="control-panel events-panel">
                <div className="panel-title-row">
                  <h2>{t.eventsHeading}</h2>
                  <div className="panel-title-actions">
                    <span className="inventory-count">{summary.events.length}</span>
                    <button type="button" className="link-button" onClick={() => goToView("events")}>{t.eventsSeeAll}</button>
                  </div>
                </div>
                {/* Keyed by the host the summary itself came from, so the
                    list remounts exactly when its events change source. The
                    arrival highlight remembers which ids it has already
                    drawn; without the key the whole of the new host's list
                    would be "new", which would mean "you switched host", not
                    "something happened". The selected `hostID` is the wrong
                    key: it changes one render before the summary does, so the
                    list would remount while still holding the previous host's
                    events and then mark every row of the arriving host. */}
                {/* The event list is the page's longest block and it is
                    history, not current state: everything it says about now
                    is already in the panels above. On a phone it folds, with
                    the count and the number of errors and warnings stated in
                    words in the summary line, so a closed list still says
                    whether anything in it went wrong. "Ver todos"
                    stays outside the disclosure. */}
                <FoldedEventsList key={summary.host_id} events={summary.events} maxRows={OVERVIEW_EVENT_ROWS} highlightNew onShowLogs={(event, target) => showReferencedLogs(event.title, target)} />
              </article>
            </section>
          </div>

          {/* The two inspectable window charts stay on the page, below the
              columns. The band's traces and the processor panel's strip say
              whether something moved; these still say exactly when, and
              dropping them would have removed the only cursor on the
              dashboard. Below the fold is the right place for them, not
              gone. */}
          <NarrowCollapse className="window-detail-collapse" summary={t.narrowWindowDetailSummary}>
          <section className="window-detail" aria-label={t.windowDetailLabel}>
            <TimeSeriesChart title={t.cpuUsageTitle} points={summary.cpu} color="#38bdf8" yRange={CPU_Y_RANGE} formatAxisValue={ratio} describePoint={(point) => ({ primary: ratio(point.value) })} />
            <TimeSeriesChart title={t.memoryUsedTitle} points={summary.memory_used_bytes.length > 0 ? summary.memory_used_bytes : summary.memory} color="#f8d66d" formatAxisValue={(value) => (summary.memory_used_bytes.length > 0 ? bytes(value) : ratio(value))} describePoint={(point) => {
              if (summary.memory_used_bytes.length === 0) return { primary: ratio(point.value) };
              const total = memoryTotalByTS.get(point.ts) ?? latest(summary.memory_total_bytes)?.value;
              const available = memoryAvailableByTS.get(point.ts) ?? memoryAvailable?.value;
              const used = memoryRatioByTS.get(point.ts) ?? (total ? point.value / total : undefined);
              const context: string[] = [];
              if (used !== undefined) context.push(t.memoryUsedRatio(ratio(used)));
              if (available) context.push(t.memoryAvailable(bytes(available)));
              return { primary: total ? t.memoryOfTotal(bytes(point.value), bytes(total)) : bytes(point.value), secondary: context.length > 0 ? context.join(" · ") : undefined };
            }} />
          </section>
          </NarrowCollapse>

          {/* Pending collector coverage is the last thing on the page: it
              describes what Bitácora will one day show, which is never the
              answer to "is my server OK right now" — so on a phone it is the
              first thing that folds. */}
          <NarrowCollapse className="coverage-collapse" summary={t.narrowCoverageSummary}>
          <article className="control-panel signal-panel overview-coverage">
            <h2>{t.collectorStateHeading}</h2>
            <p>{t.collectorStateIntro}</p>
            <dl>
              <div>
                <dt>{t.collectorCoreLabel}</dt>
                <dd>{t.collectorCoreValue}</dd>
              </div>
              <div>
                <dt>{t.collectorOptionalLabel}</dt>
                <dd>{t.collectorOptionalValue}</dd>
              </div>
            </dl>
          </article>
          </NarrowCollapse>
        </>
      )}

      {!summary && !error && <p className="loading-text">{t.loading}</p>}
    </main>
  );
}
