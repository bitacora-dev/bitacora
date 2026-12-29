import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import type { Host } from "./api";
import {
  ENROLLED_GRACE_MS,
  ENROLLMENT_CODE_TTL_MS,
  flowTiming,
  installCommand,
  kitState,
  newServerState,
  remainingMinutes,
  REPORT_WAIT_MS,
  servedOverHTTPS,
  serverLabel,
  shellQuote,
} from "./agentInstall";

const CODE = "Zm9vYmFyYmF6cXV4LXF1dXg_MDEyMzQ";
// Where the guard starts in the rendered command: the second printf.
const GUARD_START = "; printf 'IFS=";

describe("servedOverHTTPS", () => {
  it("accepts only https", () => {
    expect(servedOverHTTPS("https:")).toBe(true);
    expect(servedOverHTTPS("http:")).toBe(false);
    expect(servedOverHTTPS("file:")).toBe(false);
  });
});

describe("shellQuote", () => {
  it("leaves a word with nothing special for the shell as it is", () => {
    expect(shellQuote("https://hub.example:8443/v1/agent/install.sh")).toBe("https://hub.example:8443/v1/agent/install.sh");
    expect(shellQuote(CODE)).toBe(CODE);
  });

  it("single-quotes everything else, including quotes, $, backticks and spaces", () => {
    expect(shellQuote("a b")).toBe("'a b'");
    expect(shellQuote("$(id)")).toBe("'$(id)'");
    expect(shellQuote("`id`")).toBe("'`id`'");
    expect(shellQuote("it's")).toBe("'it'\\''s'");
    expect(shellQuote("https://[::1]:8443")).toBe("'https://[::1]:8443'");
  });
});

describe("installCommand", () => {
  it("never passes the code as an argument of any command", () => {
    for (const replace of [false, true]) {
      const command = installCommand("https://hub.example", CODE, replace)!;
      expect(command).not.toMatch(/--code\b/);
      // The only place the code appears is the argument of the printf builtin.
      expect(command.split(CODE)).toHaveLength(2);
      expect(command).toContain(`printf 'export BITACORA_ENROLL_CODE=%s\\n' ${CODE};`);
    }
  });

  it("starts with the printf builtin and names no path or wrapper that would start a process with the code", () => {
    for (const replace of [false, true]) {
      const command = installCommand("https://hub.example", CODE, replace)!;
      expect(command.startsWith("{ printf ")).toBe(true);
      expect(command).not.toContain("/printf");
      expect(command).not.toContain("\n");
      // Up to the guard, the outer shell runs only the printf that carries the
      // code. The guard itself is text for the receiving bash; its only
      // "env" is the shebang it compares the response with.
      const beforeGuard = command.slice(0, command.indexOf(GUARD_START));
      expect(beforeGuard).toContain(CODE);
      expect(beforeGuard).not.toMatch(/\b(command|env|exec|builtin|xargs)\s/);
      expect(command.replace("#!/usr/bin/env bash", "")).not.toMatch(/\b(command|env|exec|builtin|xargs)\s/);
    }
  });

  it("is one line that sends the code, then the guard, then the installer, into the pipe that feeds bash", () => {
    expect(installCommand("https://hub.example:8443", CODE)).toBe(
      `{ printf 'export BITACORA_ENROLL_CODE=%s\\n' ${CODE}; printf 'IFS= read -rd "" i; case $i in "#!/usr/bin/env bash\\n# bitacora-installer:begin\\n"*"\\n# bitacora-installer:end\\n") eval "$i";; *) echo "bitacora: could not download the installer; nothing was installed" >&2; exit 1;; esac; exit\\n'; curl -fsSL https://hub.example:8443/v1/agent/install.sh || echo x; } | sudo bash -s -- --hub https://hub.example:8443 --require-code`,
    );
  });

  it("adds --replace when the code was issued for an existing server", () => {
    expect(installCommand("https://hub.example", CODE, true)).toBe(
      `{ printf 'export BITACORA_ENROLL_CODE=%s\\n' ${CODE}; printf 'IFS= read -rd "" i; case $i in "#!/usr/bin/env bash\\n# bitacora-installer:begin\\n"*"\\n# bitacora-installer:end\\n") eval "$i";; *) echo "bitacora: could not download the installer; nothing was installed" >&2; exit 1;; esac; exit\\n'; curl -fsSL https://hub.example/v1/agent/install.sh || echo x; } | sudo bash -s -- --hub https://hub.example --require-code --replace`,
    );
  });

  it("puts a constant guard, holding neither the code nor the hub, between the code and the download", () => {
    const command = installCommand("https://hub.example:8443", CODE)!;
    const start = command.indexOf(GUARD_START) + 2;
    const guard = command.slice(start, command.indexOf("; curl "));
    // A second builtin printf with a constant format and no argument at all.
    expect(guard).toMatch(/^printf '[^'%]*'$/);
    expect(guard).not.toContain(CODE);
    expect(guard).not.toContain("hub.example");
    expect(guard).toContain("could not download the installer; nothing was installed");
    // It ends in exit, so bash never reads what curl delivers as script, and
    // it is one command, read before curl writes anything.
    expect(guard.endsWith("; exit\\n'")).toBe(true);
    // Only a response that starts with install.sh's first two lines and ends
    // with its last line is evaluated.
    const installer = readFileSync(resolve(__dirname, "../../packaging/scripts/install.sh"), "utf8");
    const lines = installer.split("\n");
    expect(guard).toContain(`"${lines[0]}\\n${lines[1]}\\n"*`);
    expect(lines.at(-1)).toBe("");
    expect(guard).toContain(`*"\\n${lines.at(-2)}\\n")`);
    // The download comes after the guard.
    expect(command.indexOf("curl ")).toBeGreaterThan(start);
    // echo is allowed only in the guard, in what the receiving bash runs, never
    // before it, where it could start a process with the code.
    expect(command.slice(0, start)).not.toMatch(/\becho\b/);
  });

  // The panel, packaging/README.md, the header of install.sh and ADR-0032 show
  // the same command, and check-agent-install.sh (CI, as root) runs the same
  // guard: none of them may drift from what installCommand renders.
  it("is the command the docs, the installer's header and the CI install check show", () => {
    const root = resolve(__dirname, "../..");
    const read = (path: string) => readFileSync(resolve(root, path), "utf8");
    const documented = installCommand("https://hub.example", "CODE")!.replaceAll("https://hub.example", "https://HUB");
    expect(read("packaging/README.md")).toContain(`\n${documented}\n`);
    expect(read("packaging/scripts/install.sh")).toContain(`\n#   ${documented}\n`);
    expect(read("docs/adr/0032-el-hub-distribuye-el-agente-e-instalador.md")).toContain(`\n${documented}\n`);
    const command = installCommand("https://hub.example", CODE)!;
    const guard = command.slice(command.indexOf(GUARD_START) + 2, command.indexOf("; curl "));
    expect(read("packaging/scripts/check-agent-install.sh")).toContain(`"$code"; ${guard}; curl -fsSL "$source" || echo x; } |`);
  });

  it("is never generated for a hub served over plain HTTP", () => {
    expect(installCommand("http://hub.example", CODE)).toBeNull();
    expect(installCommand("http://127.0.0.1:8080", CODE)).toBeNull();
  });

  it("refuses any code that is not base64url instead of quoting it into a root shell", () => {
    for (const bad of ["abc; rm -rf /", "abc$(id)", "a'b", 'a"b', "a`id`b", "a b", "a\nb", "a\\b", ""]) {
      expect(installCommand("https://hub.example", bad)).toBeNull();
      expect(installCommand("https://hub.example", bad, true)).toBeNull();
    }
  });

  it("quotes a hub URL that is not plain, so it cannot break out of the command", () => {
    const command = installCommand("https://[::1]:8443", CODE)!;
    expect(command).toContain("curl -fsSL 'https://[::1]:8443/v1/agent/install.sh'");
    expect(command).toContain("--hub 'https://[::1]:8443' --require-code");
    // Credentials and a path are not part of an origin, whatever was given.
    const origin = installCommand("https://user:p%24w@hub.example/path'x?q=$(id)", CODE)!;
    expect(origin).not.toContain("user");
    expect(origin).not.toContain("$(id)");
    expect(origin).toContain("--hub https://hub.example --require-code");
  });

  it("refuses an origin that is not a URL", () => {
    expect(installCommand("not a url", CODE)).toBeNull();
  });

  it("drops any path so the routes are the hub's own", () => {
    expect(installCommand("https://hub.example/some/page", CODE)).toContain("https://hub.example/v1/agent/install.sh");
  });
});

describe("kitState", () => {
  it("separates a hub without the kit from a hub older than ADR-0032", () => {
    expect(kitState(true)).toBe("available");
    expect(kitState(false)).toBe("missing");
    expect(kitState(undefined)).toBe("unknown");
  });
});

describe("newServerState", () => {
  const expiresAt = "2026-12-10T10:15:00Z";
  const issuedAt = "2026-12-10T10:00:00Z";
  const zero = "0001-01-01T00:00:00Z";

  const old: Host = { id: "OLD", name: "old", created_at: "2026-11-01T00:00:00Z", last_seen_at: "2026-12-10T10:05:00Z", token_last_seen_at: "2026-12-10T10:05:00Z" };

  it("keeps waiting while only hosts enrolled before the code exist", () => {
    expect(newServerState([old], expiresAt)).toEqual({ kind: "waiting" });
  });

  it("sees a host enrolled by this code that has not reported yet", () => {
    const fresh: Host = { id: "NEW", name: "vps", created_at: "2026-12-10T10:03:00Z", last_seen_at: zero };
    expect(newServerState([old, fresh], expiresAt)).toEqual({ kind: "enrolled", host: fresh });
  });

  it("reports once the new host's manifest or credential reached the hub", () => {
    const byManifest: Host = { id: "NEW", created_at: "2026-12-10T10:03:00Z", last_seen_at: "2026-12-10T10:04:00Z" };
    expect(newServerState([old, byManifest], expiresAt)).toEqual({ kind: "reporting", host: byManifest });
    const byToken: Host = { id: "NEW", created_at: "2026-12-10T10:03:00Z", last_seen_at: zero, token_last_seen_at: "2026-12-10T10:04:00Z" };
    expect(newServerState([old, byToken], expiresAt)).toEqual({ kind: "reporting", host: byToken });
  });

  it("counts a host issued exactly when the code was", () => {
    const fresh: Host = { id: "NEW", created_at: issuedAt };
    expect(newServerState([fresh], expiresAt).kind).toBe("enrolled");
  });

  it("ignores revoked hosts and hosts without a credential", () => {
    const revoked: Host = { id: "R", created_at: "2026-12-10T10:03:00Z", revoked: true, last_seen_at: "2026-12-10T10:04:00Z" };
    const bare: Host = { id: "B", last_seen_at: "2026-12-10T10:04:00Z" };
    expect(newServerState([revoked, bare], expiresAt)).toEqual({ kind: "waiting" });
  });

  it("prefers the host with the name given to the code", () => {
    const other: Host = { id: "OTHER", name: "someone-else", created_at: "2026-12-10T10:02:00Z", last_seen_at: "2026-12-10T10:04:00Z" };
    const mine: Host = { id: "MINE", name: "vps", created_at: "2026-12-10T10:03:00Z" };
    expect(newServerState([other, mine], expiresAt, "vps")).toEqual({ kind: "enrolled", host: mine });
  });

  it("waits on a malformed expiry instead of matching everything", () => {
    expect(newServerState([old], "not a date")).toEqual({ kind: "waiting" });
  });
});

describe("flowTiming", () => {
  const received = Date.parse("2026-12-10T10:00:00Z");
  const waiting = { kind: "waiting" } as const;
  const host: Host = { id: "NEW", name: "vps" };

  it("counts the code down from when it arrived", () => {
    const timing = flowTiming(waiting, received, received + 60_000);
    expect(timing).toMatchObject({ expired: false, overdue: false, polling: true });
    expect(remainingMinutes(timing.remainingMs)).toBe(14);
  });

  it("shows an expired code as expired, never as negative time", () => {
    const timing = flowTiming(waiting, received, received + ENROLLMENT_CODE_TTL_MS);
    expect(timing.expired).toBe(true);
    expect(timing.remainingMs).toBe(0);
  });

  it("says what to check after the bounded wait without a report", () => {
    expect(flowTiming(waiting, received, received + REPORT_WAIT_MS - 1).overdue).toBe(false);
    expect(flowTiming(waiting, received, received + REPORT_WAIT_MS).overdue).toBe(true);
    expect(flowTiming({ kind: "enrolled", host }, received, received + REPORT_WAIT_MS).overdue).toBe(true);
  });

  it("stops polling for an unredeemed code shortly after it expired", () => {
    expect(flowTiming(waiting, received, received + ENROLLMENT_CODE_TTL_MS + 30_000).polling).toBe(true);
    expect(flowTiming(waiting, received, received + ENROLLMENT_CODE_TTL_MS + 60_000).polling).toBe(false);
  });

  it("keeps polling a redeemed code for a bounded grace after expiry", () => {
    const enrolled = { kind: "enrolled", host } as const;
    expect(flowTiming(enrolled, received, received + ENROLLMENT_CODE_TTL_MS + 60_000).polling).toBe(true);
    expect(flowTiming(enrolled, received, received + ENROLLMENT_CODE_TTL_MS + ENROLLED_GRACE_MS).polling).toBe(false);
  });

  it("stops polling and drops the checks once the server reports", () => {
    const timing = flowTiming({ kind: "reporting", host }, received, received + REPORT_WAIT_MS * 2);
    expect(timing.polling).toBe(false);
    expect(timing.overdue).toBe(false);
  });
});

describe("serverLabel", () => {
  it("falls back from name to hostname to id", () => {
    expect(serverLabel({ id: "ID", name: "n", hostname: "h" })).toBe("n");
    expect(serverLabel({ id: "ID", hostname: "h" })).toBe("h");
    expect(serverLabel({ id: "ID" })).toBe("ID");
  });
});
