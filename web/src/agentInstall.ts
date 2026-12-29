import { hasInstant, type Host } from "./api";

// The "Add server" flow of ADR-0032: one command, run as root on the new
// machine, that downloads the installer from this hub and enrolls with a
// single-use code (ADR-0027). Everything that decides what the panel shows
// lives here as pure functions, so the rules that must not be wrong — never
// offer a command that cannot work, never mistake an old host for the new
// one, never present an expired code as usable — are tested without a DOM.

// Oldest glibc the served agent runs on. It is the base the hub image builds
// the agent on (packaging/scripts/build-agent-kit.sh, MIN_GLIBC), and the
// installer refuses an older one before changing anything.
export const MIN_GLIBC = "2.28";

// ADR-0027: an enrollment code is redeemable for fifteen minutes, once.
export const ENROLLMENT_CODE_TTL_MS = 15 * 60_000;

// How long the panel waits for the new server before it says what to check.
// Installing downloads and verifies the kit and starts the agent, which then
// reports on its first cycle: a couple of minutes on a healthy machine.
export const REPORT_WAIT_MS = 5 * 60_000;

// How long the panel keeps polling after a code was redeemed but the server
// has not reported yet. The code can no longer be the problem then, so the
// limit is measured from the expiry, not from issue.
export const ENROLLED_GRACE_MS = 10 * 60_000;

// How long an unredeemed code is still polled for after it expired.
const EXPIRED_GRACE_MS = 60_000;

// The hub mints codes of base32 (a-z, 2-7) and '-' (older ones were base64url
// without padding); both sit inside [A-Za-z0-9_-]. The command is pasted
// into a root shell, so a value outside that alphabet is refused rather than
// quoted: it would mean the response is not what this hub sends.
const CODE_PATTERN = /^[A-Za-z0-9_-]+$/;

// Only a hub served over HTTPS gets a command. The installer itself refuses
// an http:// hub (it would be downloading code to run as root in clear), so a
// command for one would only fail later, on the operator's machine.
export function servedOverHTTPS(protocol: string): boolean {
  return protocol === "https:";
}

export type KitState = "available" | "missing" | "unknown";

// agent_kit_available is always present on a hub that has part 1 of
// ADR-0032. Absent means a hub older than that, which does not serve the
// installer either; it is reported apart so the reason shown is the true one.
export function kitState(agentKitAvailable: boolean | undefined): KitState {
  if (agentKitAvailable === true) return "available";
  if (agentKitAvailable === false) return "missing";
  return "unknown";
}

// shellQuote renders a value as one word for a POSIX shell. A value made only
// of characters that mean nothing to the shell is returned as it is, so the
// common command stays readable; anything else is single-quoted.
export function shellQuote(value: string): string {
  if (/^[A-Za-z0-9_@%+=:,./-]+$/.test(value)) return value;
  return `'${value.replace(/'/g, `'\\''`)}'`;
}

// The text bash reads right after the code and before whatever curl
// delivers, written as a printf call so that it is a builtin with a constant
// format (no %, no single quote, no code, no URL). As script text it is one
// command that ends in exit, so bash never reads the stream as script again:
// the read builtin takes the rest of the stream (the response) into a
// variable, and only a response that starts with install.sh's first two lines
// (its shebang and its start marker) and ends with its end marker line is
// evaluated; anything else gets one message on stderr and exit 1 before a byte
// of it is interpreted. After the installer, exit keeps its own status. The
// \\n are printf's. Keep the markers in sync with packaging/scripts/install.sh.
const INSTALLER_GUARD = `printf 'IFS= read -rd "" i; case $i in "#!/usr/bin/env bash\\n# bitacora-installer:begin\\n"*"\\n# bitacora-installer:end\\n") eval "$i";; *) echo "bitacora: could not download the installer; nothing was installed" >&2; exit 1;; esac; exit\\n'`;

// installCommand renders the one line of ADR-0032's implementation notes.
//
// The enrollment code never appears in the argument list of any process
// (ps and /proc/PID/cmdline show them to every local user). The shape is
//
//   { printf 'export BITACORA_ENROLL_CODE=%s\n' CODE; printf '<guard>'; curl -fsSL URL || echo x; } | sudo bash -s -- --hub URL --require-code
//
// printf is a shell builtin, so no process is started with the code. Its
// output goes first into the pipe that carries the installer to bash, which
// reads its script from that pipe: the first line exports the variable and
// the installer reads it once and unsets it. sudo, bash and curl only ever see
// the URL. Nothing depends on sudoers (env_reset, setenv): the code travels in
// the pipe, not in the environment sudo hands over.
//
// curl -f stops only on HTTP errors. Anything between the machine and the hub
// that answers 200 with its own body (a captive portal, a proxy's block page,
// a login page, a CDN error page) would otherwise be run line by line by a
// root shell. So the second line bash reads is INSTALLER_GUARD: bash reads
// script from a pipe one byte at a time, so the read builtin in the guard gets
// the response untouched, and the guard evaluates it only if it is the whole
// installer: it must start with install.sh's shebang and start marker and end
// with its end marker and final newline, which a cut download, an empty body,
// a foreign page or the installer followed by something else do not. Then it
// prints "could not download the installer; nothing was installed" and exits
// 1; curl's own error, if any, comes before it. A NUL byte stops read early,
// which fails the end check. The status of the whole line is that of
// `sudo bash`, the last element of the pipeline: 1 for a refused response,
// otherwise the installer's own. packaging/scripts/check-install-command-download-failure.sh
// runs all of this in bash, dash and zsh, including prefixes of the real
// install.sh. It guards against accidents, not against someone who can forge
// the hub's TLS response: that response would simply carry the markers.
//
// The code becomes text of the script that root executes, so it must be
// inert there: CODE_PATTERN refuses everything but [A-Za-z0-9_-], and the value
// also goes through shellQuote, as the URLs do, in case that ever changes.
//
// The hub URL is an argument because install.sh is a static file the hub
// does not rewrite. --require-code makes the installer stop with an
// explanation if no code arrives, instead of updating an existing
// installation without enrolling it. Returns null for anything but an
// https:// origin and a well-formed code, so the caller has nothing to
// display in those cases.
//
// replace adds --replace, which is what a machine that already has an agent
// needs; on a machine with none the installer treats it as a fresh install.
export function installCommand(origin: string, code: string, replace = false): string | null {
  let hub: URL;
  try {
    hub = new URL(origin);
  } catch {
    return null;
  }
  if (!servedOverHTTPS(hub.protocol) || !CODE_PATTERN.test(code)) return null;
  const base = shellQuote(hub.origin);
  const source = shellQuote(`${hub.origin}/v1/agent/install.sh`);
  return `{ printf 'export BITACORA_ENROLL_CODE=%s\\n' ${shellQuote(code)}; ${INSTALLER_GUARD}; curl -fsSL ${source} || echo x; } | sudo bash -s -- --hub ${base} --require-code${replace ? " --replace" : ""}`;
}

// The command to look at the agent on the new machine when it does not
// report. It names the unit the installer starts (ADR-0005).
export const AGENT_STATUS_COMMAND = "systemctl status bitacora-agent";

export type ReportState =
  | { kind: "waiting" }
  | { kind: "enrolled"; host: Host }
  | { kind: "reporting"; host: Host };

// newServerState finds the server this code enrolled in GET /v1/hosts.
//
// A host counts when its current credential was created after the code was
// issued. Both instants are the hub's clock — the code's issue time is its
// expires_at minus the TTL — so a browser with a skewed clock cannot make an
// old host look new, and a reinstall that keeps its host_id still counts
// because redeeming issues a new credential. When a name was given, a host
// with that name wins over any other enrolled in the same window.
export function newServerState(hosts: Host[], codeExpiresAt: string, name = ""): ReportState {
  const issuedAt = Date.parse(codeExpiresAt) - ENROLLMENT_CODE_TTL_MS;
  if (!Number.isFinite(issuedAt)) return { kind: "waiting" };

  const enrolled = hosts.filter((host) => {
    if (host.revoked || !hasInstant(host.created_at)) return false;
    const createdAt = Date.parse(host.created_at);
    return Number.isFinite(createdAt) && createdAt >= issuedAt;
  });
  const named = name ? enrolled.filter((host) => host.name === name) : [];
  const candidates = named.length > 0 ? named : enrolled;
  if (candidates.length === 0) return { kind: "waiting" };

  const reporting = candidates.find(hasReported);
  if (reporting) return { kind: "reporting", host: reporting };
  return { kind: "enrolled", host: candidates[0] };
}

// A server reports once the agent's manifest or a batch reached the hub. The
// credential's last use is enough on its own: the manifest can lag a batch.
// The hub encodes a never-seen host as Go's zero instant, not as absent.
function hasReported(host: Host): boolean {
  return hasInstant(host.last_seen_at) || hasInstant(host.token_last_seen_at);
}

export function serverLabel(host: Host): string {
  return host.name || host.hostname || host.id;
}

export interface FlowTiming {
  // Milliseconds left before the code expires; never negative.
  remainingMs: number;
  expired: boolean;
  // The bounded wait passed without a report: say what to check.
  overdue: boolean;
  // Whether GET /v1/hosts is still worth asking.
  polling: boolean;
}

// flowTiming is measured on the browser's clock from when the code arrived,
// not from the hub's expires_at: comparing a server timestamp with Date.now()
// would show a fresh code as expired on a machine whose clock is behind.
export function flowTiming(state: ReportState, receivedAtMs: number, nowMs: number): FlowTiming {
  const expiresAtMs = receivedAtMs + ENROLLMENT_CODE_TTL_MS;
  const remainingMs = Math.max(0, expiresAtMs - nowMs);
  const expired = remainingMs === 0;
  const overdue = state.kind !== "reporting" && nowMs - receivedAtMs >= REPORT_WAIT_MS;

  let polling: boolean;
  switch (state.kind) {
    case "reporting":
      polling = false;
      break;
    case "enrolled":
      polling = nowMs < expiresAtMs + ENROLLED_GRACE_MS;
      break;
    default:
      // An unredeemed code that expired can no longer enroll anything. One
      // more minute covers a code redeemed in its last seconds, which the
      // previous poll could not have seen yet.
      polling = nowMs < expiresAtMs + EXPIRED_GRACE_MS;
  }
  return { remainingMs, expired, overdue, polling };
}

// Whole minutes left, rounded up, so "1 min" is shown until the very end.
export function remainingMinutes(remainingMs: number): number {
  return Math.ceil(remainingMs / 60_000);
}
