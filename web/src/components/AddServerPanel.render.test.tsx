import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { Host } from "../api";
import { ENROLLMENT_CODE_TTL_MS, flowTiming, installCommand, MIN_GLIBC, REPORT_WAIT_MS, type ReportState } from "../agentInstall";
import { LocaleProvider } from "../i18n";
import { es } from "../i18n/locales/es";
import { AddServerView, enrollmentName, type AddServerViewProps, type InstallStep } from "./AddServerPanel";

const HUB = "https://bitacora.example";
const CODE = "c2luZ2xlLXVzZS1jb2RlLW9ubHk";
const COMMAND = installCommand(HUB, CODE)!;
const RECEIVED = Date.parse("2026-12-10T10:00:00Z");
const vps: Host = { id: "01JNEWHOST000000000000000A", name: "vps-nuevo", created_at: "2026-12-10T10:03:00Z" };

// Text a permanent-token flow would put on screen. None of it may appear in
// any state of the panel: the token stays on the new server (ADR-0032).
const TOKEN_TRACES = ["/etc/bitacora/token", "-token-file", "Token de ingesta"];

// The command is rendered as text, so React escapes it (it holds quotes).
const COMMAND_HTML = COMMAND.replace(/&/g, "&amp;").replace(/'/g, "&#x27;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");

function commandStep(report: ReportState, elapsedMs: number): InstallStep {
  return { kind: "command", command: COMMAND, report, timing: flowTiming(report, RECEIVED, RECEIVED + elapsedMs) };
}

function render(overrides: Partial<AddServerViewProps> = {}): string {
  const noop = () => {};
  return renderToStaticMarkup(
    <LocaleProvider>
      <AddServerView
        hubOrigin={HUB}
        https
        step={{ kind: "form" }}
        name=""
        pending={false}
        error={null}
        copyStatus="idle"
        onNameChange={noop}
        onGenerate={noop}
        onCopy={noop}
        onViewHost={noop}
        onClose={noop}
        {...overrides}
      />
    </LocaleProvider>,
  );
}

describe("AddServerView re-enrolling an existing server", () => {
  it("names the server, hides the name field and warns that its credentials are revoked", () => {
    const html = render({ replaceName: "garza" });
    expect(html).toContain(es.replaceServerHeading("garza"));
    expect(html).toContain(es.replaceServerIntro);
    expect(html).toContain(es.replaceServerWarning);
    expect(html).not.toContain('id="server-name"');
    expect(html).not.toContain(es.addServerHeading);
  });

  it("keeps the new-server form for a new server", () => {
    const html = render();
    expect(html).toContain('id="server-name"');
    expect(html).not.toContain(es.replaceServerWarning);
  });
});

describe("AddServerView before a command exists", () => {
  it("states supported systems, root and the code rules before offering a command", () => {
    const html = render();
    expect(html).toContain(es.installRequirements(MIN_GLIBC));
    expect(html).toContain(es.installRunAsRoot);
    expect(html).toContain(es.installCodeRules);
    expect(html).toContain(es.generateInstallCommand);
    expect(html).not.toContain("<pre");
    expect(html.indexOf(es.installRequirements(MIN_GLIBC))).toBeLessThan(html.indexOf(es.generateInstallCommand));
  });

  it("offers no command over plain HTTP and says why", () => {
    const html = render({ https: false });
    expect(html).toContain(es.installNeedsHTTPS);
    expect(html).not.toContain(es.generateInstallCommand);
    expect(html).not.toContain("curl");
  });

  it("says the hub has no kit instead of showing a command that would 404", () => {
    const html = render({ step: { kind: "kit", kit: "missing" } });
    expect(html).toContain(es.installKitMissing);
    expect(html).not.toContain("curl");
    expect(html).not.toContain(es.generateInstallCommand);
  });

  it("tells a hub older than ADR-0032 apart from one without the kit", () => {
    const html = render({ step: { kind: "kit", kit: "unknown" } });
    expect(html).toContain(es.installKitUnknown);
    expect(html).not.toContain(es.installKitMissing);
    expect(html).not.toContain("curl");
  });
});

describe("AddServerView with a command", () => {
  it("shows installation first and credentials second, with one copyable command", () => {
    const html = render({ step: commandStep({ kind: "waiting" }, 60_000) });
    expect(html).toContain(COMMAND_HTML);
    expect(html.match(/<pre/g)).toHaveLength(1);
    expect(html).toContain(es.copyCommand);
    expect(html).toContain(es.installWithVPN);
    expect(html).toContain(es.installCodeHidden);
    expect(html).not.toContain("--code ");
    expect(html).toContain(es.installPackageUpdatesOff);
    expect(html).toContain(es.codeExpiresIn(14));
    expect(html.indexOf(es.installSectionHeading)).toBeLessThan(html.indexOf(COMMAND_HTML));
    expect(html.indexOf(COMMAND_HTML)).toBeLessThan(html.indexOf(es.credentialsSectionHeading));
    expect(html).toContain(es.reportWaiting);
    expect(html).not.toContain(es.reportChecksHeading);
  });

  it("marks an expired code as expired and stops offering to copy it", () => {
    const html = render({ step: commandStep({ kind: "waiting" }, ENROLLMENT_CODE_TTL_MS) });
    expect(html).toContain(es.codeExpired);
    expect(html).toContain('data-state="expired"');
    expect(html).toContain("line-through");
    expect(html).not.toContain(es.copyCommand);
    expect(html).toContain(es.newCodeButton);
    expect(html).toContain(es.reportNoServer);
    expect(html).not.toContain(es.reportWaiting);
  });

  it("names the server once it reports and offers to open it", () => {
    const html = render({ step: commandStep({ kind: "reporting", host: { ...vps, last_seen_at: "2026-12-10T10:04:00Z" } }, 4 * 60_000) });
    expect(html).toContain(es.reportReporting("vps-nuevo"));
    expect(html).toContain(es.viewHostButton);
    expect(html).toContain(es.codeRedeemed);
    expect(html).not.toContain(es.copyCommand);
    expect(html).not.toContain(es.reportChecksHeading);
    expect(html).not.toContain(es.newCodeButton);
  });

  it("shows an enrolled server that has not reported yet as such", () => {
    const html = render({ step: commandStep({ kind: "enrolled", host: vps }, 60_000) });
    expect(html).toContain(es.reportEnrolled("vps-nuevo"));
    expect(html).toContain(es.codeRedeemed);
  });

  it("says what to check after the bounded wait and offers a new code", () => {
    const html = render({ step: commandStep({ kind: "waiting" }, REPORT_WAIT_MS) });
    expect(html).toContain(es.reportChecksHeading);
    expect(html).toContain("systemctl status bitacora-agent");
    expect(html).toContain(es.reportCheckHub(HUB));
    expect(html).toContain(es.reportCheckCode);
    expect(html).toContain(es.newCodeButton);
    // The code itself is still good: it stays copyable next to the checks.
    expect(html).toContain(es.copyCommand);
  });
});

describe("AddServerView never shows the permanent token", () => {
  const steps: InstallStep[] = [
    { kind: "form" },
    { kind: "kit", kit: "missing" },
    { kind: "kit", kit: "unknown" },
    commandStep({ kind: "waiting" }, 0),
    commandStep({ kind: "waiting" }, REPORT_WAIT_MS),
    commandStep({ kind: "waiting" }, ENROLLMENT_CODE_TTL_MS),
    commandStep({ kind: "enrolled", host: vps }, 60_000),
    commandStep({ kind: "reporting", host: { ...vps, last_seen_at: "2026-12-10T10:04:00Z" } }, 60_000),
  ];

  it.each(steps.map((step, index) => [index, step] as const))("state %i carries no token trace", (_index, step) => {
    const html = render({ step });
    for (const trace of TOKEN_TRACES) {
      expect(html).not.toContain(trace);
    }
    // The two printf are the command's: one sends the single-use code, the
    // other the constant guard that runs the response only if it is the
    // installer.
    expect(html.replace(/printf &#x27;(?:export BITACORA_ENROLL_CODE=|IFS=)/g, "")).not.toContain("printf");
    // The only secret on screen is the single-use code, inside the command.
    expect(html.split(CODE).length - 1).toBeLessThanOrEqual(1);
  });
});

describe("enrollmentName", () => {
  it("sends the name typed for a new server, trimmed", () => {
    expect(enrollmentName(null, "  vps-nuevo ")).toBe("vps-nuevo");
  });
  it("keeps the operator's name of a replaced server and never turns its agent-reported hostname into one", () => {
    expect(enrollmentName({ id: "01JOLDHOST00000000000000AA", name: "garza", hostname: "web-01.example.net" }, "")).toBe("garza");
    expect(enrollmentName({ id: "01JOLDHOST00000000000000AA", name: "", hostname: "web-01.example.net" }, "")).toBe("");
    expect(enrollmentName({ id: "01JOLDHOST00000000000000AA", hostname: "web-01.example.net" }, "typed")).toBe("");
  });
});

