import { useEffect, useState } from "react";
import { createEnrollment, fetchHosts, type Host } from "../api";
import {
  AGENT_STATUS_COMMAND,
  flowTiming,
  installCommand,
  kitState,
  MIN_GLIBC,
  newServerState,
  remainingMinutes,
  servedOverHTTPS,
  type FlowTiming,
  type ReportState,
} from "../agentInstall";
import { hostLabel } from "../hostLabel";
import { useTranslation } from "../i18n";
import { startPolling } from "../polling";

interface AddServerPanelProps {
  onClose: () => void;
  onViewHost: (hostID: string) => void;
  // ADR-0024 fixes the polling cadence: the caller passes its one constant.
  pollIntervalMs: number;
  // When set, the code is issued for this existing server: it replaces the
  // server's credential instead of creating a new server.
  replaceHost?: Host | null;
}

// What the panel can show after the operator asked for a command.
export type InstallStep =
  | { kind: "form" }
  | { kind: "kit"; kit: "missing" | "unknown" }
  | { kind: "command"; command: string; report: ReportState; timing: FlowTiming };

export type CopyStatus = "idle" | "copied" | "failed";

export interface AddServerViewProps {
  hubOrigin: string;
  https: boolean;
  step: InstallStep;
  name: string;
  pending: boolean;
  error: string | null;
  copyStatus: CopyStatus;
  // The display name of the server being re-enrolled, or null for a new one.
  replaceName?: string | null;
  onNameChange: (name: string) => void;
  onGenerate: () => void;
  onCopy: () => void;
  onViewHost: (hostID: string) => void;
  onClose: () => void;
}

interface Issued {
  command: string;
  expiresAt: string;
  receivedAtMs: number;
  name: string;
}

// enrollmentName is the name sent with a new enrollment code. A new server
// gets the name typed in the form. A replaced server keeps its operator's
// name and nothing else: its agent-reported hostname is not turned into an
// operator name, which would hide the short id the panel shows beside a
// hostname (see hostLabel). The hub keeps an existing host's name anyway.
export function enrollmentName(replaceHost: Host | null, typed: string): string {
  return replaceHost ? (replaceHost.name?.trim() ?? "") : typed.trim();
}

// ADR-0032's "Add server": asks the hub for a single-use enrollment code and
// shows one command that installs and enrolls the agent, then watches
// GET /v1/hosts until the new server reports. The permanent ingest token is
// never requested here: the installer redeems the code on the new machine.
export default function AddServerPanel({ onClose, onViewHost, pollIntervalMs, replaceHost = null }: AddServerPanelProps) {
  const { t } = useTranslation();
  const https = servedOverHTTPS(window.location.protocol);
  const hubOrigin = window.location.origin;
  const [name, setName] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [kit, setKit] = useState<"missing" | "unknown" | null>(null);
  const [issued, setIssued] = useState<Issued | null>(null);
  const [report, setReport] = useState<ReportState>({ kind: "waiting" });
  const [now, setNow] = useState(() => Date.now());
  const [copyStatus, setCopyStatus] = useState<CopyStatus>("idle");

  const timing = issued ? flowTiming(report, issued.receivedAtMs, now) : null;
  const polling = timing?.polling ?? false;

  // Polls only while there is a code whose server may still appear, and
  // stops with the panel: the effect's teardown runs on unmount.
  useEffect(() => {
    if (!issued || !polling) return undefined;
    return startPolling(async (alive) => {
      try {
        const hosts = await fetchHosts();
        if (!alive()) return;
        setReport(newServerState(hosts, issued.expiresAt, issued.name));
      } catch {
        // A failed poll keeps the last state; the next cycle tries again.
      }
      if (alive()) setNow(Date.now());
    }, pollIntervalMs);
  }, [issued, polling, pollIntervalMs]);

  const generate = async () => {
    if (!https) return;
    setPending(true);
    setError(null);
    setCopyStatus("idle");
    try {
      const trimmed = enrollmentName(replaceHost, name);
      const enrollment = await createEnrollment(trimmed || undefined, replaceHost?.id);
      // The kit is only known from this response, so a hub without it
      // spends a code that is never shown; it expires unused.
      const state = kitState(enrollment.agent_kit_available);
      if (state !== "available") {
        setKit(state);
        setIssued(null);
        return;
      }
      const command = installCommand(hubOrigin, enrollment.code, replaceHost !== null);
      if (!command) {
        setError(t.installCodeMalformed);
        return;
      }
      const receivedAtMs = Date.now();
      setKit(null);
      setReport({ kind: "waiting" });
      setNow(receivedAtMs);
      setIssued({ command, expiresAt: enrollment.expires_at, receivedAtMs, name: trimmed });
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setPending(false);
    }
  };

  const copy = async () => {
    if (!issued) return;
    try {
      // navigator.clipboard is undefined outside a secure context; the
      // command stays selectable on screen either way.
      await navigator.clipboard.writeText(issued.command);
      setCopyStatus("copied");
    } catch {
      setCopyStatus("failed");
    }
  };

  let step: InstallStep = { kind: "form" };
  if (kit) step = { kind: "kit", kit };
  else if (issued && timing) step = { kind: "command", command: issued.command, report, timing };

  return (
    <AddServerView
      hubOrigin={hubOrigin}
      https={https}
      step={step}
      name={name}
      pending={pending}
      error={error}
      copyStatus={copyStatus}
      replaceName={replaceHost ? hostLabel(replaceHost) : null}
      onNameChange={setName}
      onGenerate={() => { void generate(); }}
      onCopy={() => { void copy(); }}
      onViewHost={onViewHost}
      onClose={onClose}
    />
  );
}

export function AddServerView({
  hubOrigin,
  https,
  step,
  name,
  pending,
  error,
  copyStatus,
  replaceName = null,
  onNameChange,
  onGenerate,
  onCopy,
  onViewHost,
  onClose,
}: AddServerViewProps) {
  const { t } = useTranslation();
  const command = step.kind === "command" ? step : null;
  const codeUsable = command !== null && command.report.kind === "waiting" && !command.timing.expired;
  const reportingHost = command?.report.kind === "reporting" ? command.report.host : null;
  const offerNewCode = command !== null && command.report.kind !== "reporting" && (command.timing.expired || command.timing.overdue);

  return (
    <div className="bg-neutral-900 border border-neutral-700 rounded p-4 flex flex-col gap-4 min-w-0">
      <div className="flex items-center justify-between gap-2">
        <h2 className="text-sm font-medium">{replaceName !== null ? t.replaceServerHeading(replaceName) : t.addServerHeading}</h2>
        {/* The X is drawn by .icon-button's two rotated pseudo-elements, not
            by a unicode glyph. This panel is reached from a phone and from a
            tablet alike, so its hit areas are 44 px at every width: only the
            box grows, the drawn X keeps its size. */}
        <button type="button" onClick={onClose} className="icon-button min-h-11 min-w-11" aria-label={t.closeAria} />
      </div>

      {error && <div role="alert" className="bg-red-950 border border-red-800 text-red-300 text-sm rounded p-3 break-words">{t.installCommandError(error)}</div>}

      {/* Installation first: what is supported and what the command needs,
          before any command is on screen. */}
      <section className="flex flex-col gap-2 min-w-0" aria-labelledby="add-server-install">
        <h3 id="add-server-install" className="text-xs font-medium uppercase tracking-wide text-neutral-400">{t.installSectionHeading}</h3>
        {!command && <p className="text-sm text-neutral-300">{replaceName !== null ? t.replaceServerIntro : t.addServerIntro}</p>}
        <ul className="text-sm text-neutral-300 flex flex-col gap-1 list-disc pl-5">
          <li>{t.installRequirements(MIN_GLIBC)}</li>
          <li>{t.installRunAsRoot}</li>
          <li>{t.installCodeRules}</li>
        </ul>

        {!https && (
          <div role="status" className="bg-amber-950 border border-amber-800 text-amber-200 text-sm rounded p-3">{t.installNeedsHTTPS}</div>
        )}

        {https && step.kind === "kit" && (
          <div role="status" className="bg-amber-950 border border-amber-800 text-amber-200 text-sm rounded p-3">
            {step.kit === "missing" ? t.installKitMissing : t.installKitUnknown}
          </div>
        )}

        {https && step.kind === "form" && (
          <div className="host-form">
            {replaceName === null && (
              <label className="flex flex-col gap-1" htmlFor="server-name">
                {t.serverNameLabel}
                <input id="server-name" value={name} onChange={(event) => onNameChange(event.target.value)} placeholder={t.serverNamePlaceholder} />
              </label>
            )}
            <button type="button" onClick={onGenerate} disabled={pending} className="primary-button px-3">
              {pending ? t.generatingInstallCommand : t.generateInstallCommand}
            </button>
          </div>
        )}

        {replaceName !== null && (
          <div role="status" className="bg-amber-950 border border-amber-800 text-amber-200 text-sm rounded p-3">{t.replaceServerWarning}</div>
        )}

        {command && (
          <>
            <ol className="text-sm text-neutral-300 flex flex-col gap-1 list-decimal pl-5">
              {t.installSteps.map((line) => <li key={line}>{line}</li>)}
            </ol>
            <p className="text-sm text-neutral-300">{t.installPasteAsRoot}</p>
            {/* A long command scrolls inside its own box, never the page. An
                unusable code is dimmed with a dimmer colour, not opacity. */}
            <pre
              className={`max-w-full bg-neutral-950 border rounded p-3 text-xs overflow-x-auto whitespace-pre ${codeUsable ? "border-neutral-800 text-neutral-100 select-all" : "border-neutral-800 text-neutral-400 line-through"}`}
              data-state={codeUsable ? "usable" : command.timing.expired ? "expired" : "redeemed"}
            >
              {command.command}
            </pre>
            {codeUsable && (
              <div className="flex flex-wrap items-center gap-2">
                <button type="button" onClick={onCopy} className="bg-neutral-800 hover:bg-neutral-700 rounded px-3 py-2 text-sm min-h-11">
                  {copyStatus === "copied" ? t.copyDone : copyStatus === "failed" ? t.copyCommandFailed : t.copyCommand}
                </button>
                <span className="sr-only" aria-live="polite">
                  {copyStatus === "copied" ? t.copyDone : copyStatus === "failed" ? t.copyCommandFailed : ""}
                </span>
              </div>
            )}
            <p className="text-sm text-neutral-400">{t.installCodeHidden}</p>
            <p className="text-sm text-neutral-400">{t.installWithVPN}</p>
            <p className="text-sm text-neutral-400">{t.installPackageUpdatesOff}</p>
          </>
        )}
      </section>

      {command && (
        <section className="flex flex-col gap-2 min-w-0" aria-labelledby="add-server-credentials">
          <h3 id="add-server-credentials" className="text-xs font-medium uppercase tracking-wide text-neutral-400">{t.credentialsSectionHeading}</h3>
          <p className="text-sm text-neutral-300">{t.credentialsCode}</p>
          {command.report.kind !== "waiting" ? (
            <p className="text-sm text-neutral-300" data-code="redeemed">{t.codeRedeemed}</p>
          ) : command.timing.expired ? (
            <div role="status" className="bg-red-950 border border-red-800 text-red-300 text-sm rounded p-3" data-code="expired">{t.codeExpired}</div>
          ) : (
            <p className="text-sm text-neutral-300" data-code="valid">{t.codeExpiresIn(remainingMinutes(command.timing.remainingMs))}</p>
          )}
        </section>
      )}

      {command && (
        <section className="flex flex-col gap-2 min-w-0" aria-labelledby="add-server-status">
          <h3 id="add-server-status" className="text-xs font-medium uppercase tracking-wide text-neutral-400">{t.reportStatusHeading}</h3>
          <p role="status" className={`text-sm ${command.report.kind === "reporting" ? "text-emerald-300" : "text-neutral-300"}`} data-report={command.report.kind}>
            {command.report.kind === "reporting"
              ? t.reportReporting(hostLabel(command.report.host))
              : command.report.kind === "enrolled"
                ? t.reportEnrolled(hostLabel(command.report.host))
                : command.timing.expired
                  ? t.reportNoServer
                  : t.reportWaiting}
          </p>

          {command.report.kind !== "reporting" && command.timing.overdue && (
            <div className="flex flex-col gap-2 min-w-0" data-checks="shown">
              <p className="text-sm text-neutral-300">{t.reportChecksHeading}</p>
              <ul className="text-sm text-neutral-300 flex flex-col gap-2 list-disc pl-5 min-w-0">
                <li className="min-w-0">
                  {t.reportCheckService}
                  <pre className="max-w-full mt-1 bg-neutral-950 border border-neutral-800 rounded p-2 text-xs overflow-x-auto whitespace-pre select-all">{AGENT_STATUS_COMMAND}</pre>
                </li>
                <li className="break-words">{t.reportCheckHub(hubOrigin)}</li>
                <li>{t.reportCheckCode}</li>
              </ul>
            </div>
          )}

          {reportingHost && (
            <button type="button" onClick={() => onViewHost(reportingHost.id)} className="primary-button px-3">
              {t.viewHostButton}
            </button>
          )}
          {offerNewCode && (
            <button type="button" onClick={onGenerate} disabled={pending} className="primary-button px-3">
              {pending ? t.generatingInstallCommand : t.newCodeButton}
            </button>
          )}
        </section>
      )}
    </div>
  );
}
