// @vitest-environment node
import { spawn } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { randomBytes } from "node:crypto";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { installCommand } from "./agentInstall";

// Runs the command the panel renders with a curl that fails, or answers 200
// with something that is not the whole installer (an HTML page, nothing, JSON,
// another script, the installer cut short or followed by something else), and
// checks that not one byte of it is interpreted by a shell: one message, a
// non-zero exit, no side effect. The checks live in packaging/scripts so CI and
// a human can run them without the web toolchain.
const SCRIPTS = resolve(__dirname, "../../packaging/scripts");
const SCRIPT = join(SCRIPTS, "check-install-command-download-failure.sh");
const INSTALLER = join(SCRIPTS, "install.sh");
const CODE = randomBytes(24).toString("base64url");
const SHELLS = ["bash", "dash", "zsh"];
// Only the first test runs everything the script does (three shells and the
// sweep of the real installer, in parallel); the others ask for the one part
// they need, with BITACORA_TEST_SHELLS, BITACORA_TEST_ONLY and
// BITACORA_TEST_SWEEP.
const SLOW = 60_000;
const NO_SHELLS = { BITACORA_TEST_SHELLS: "" };
const BASH_ONLY = { BITACORA_TEST_SHELLS: "bash", BITACORA_TEST_SWEEP: "0" };

// Every body that is not the whole installer.
const REFUSED = [
  "curl fails, no output",
  "curl fails after the whole installer",
  "HTTP 200 with an empty body",
  "HTTP 200 with an HTML page from a proxy",
  "HTTP 200 with JSON",
  "HTTP 200 with a different shell script",
  "HTTP 200 with the start marker only",
  "HTTP 200 with the end marker only",
  "cut right after the start marker",
  "cut inside the function",
  "cut right before the call line",
  "cut right after the call line, curl exit 0",
  "cut inside the end marker",
  "cut before the final newline",
  "the installer followed by trailing garbage",
];

// The command the panel rendered before the guard: whatever curl delivered was
// piped straight into the root shell, and a tail reported afterwards. Kept here
// to show the checks catch what it did.
const UNGUARDED = `{ printf 'export BITACORA_ENROLL_CODE=%s\\n' ${CODE}; curl -fsSL https://hub.example/v1/agent/install.sh; printf '\\ns=$?; [ "\${BITACORA_INSTALL_STARTED-}" = 1 ] || { echo "bitacora: could not download the installer; nothing was installed" >&2; exit 1; }; exit "$s"\\n'; } | sudo bash -s -- --hub https://hub.example --require-code`;

// Asynchronous, so the tests of a file (all of them concurrent) overlap: each
// one is a process tree that mostly waits on the machine, not on this thread.
function check(command: string, extraEnv: Record<string, string> = {}) {
  return new Promise<{ status: number | null; stdout: string; stderr: string }>((resolveRun, reject) => {
    const child = spawn("bash", [SCRIPT], {
      env: { PATH: process.env.PATH ?? "", BITACORA_TEST_COMMAND: command, BITACORA_TEST_CODE: CODE, ...extraEnv },
      stdio: ["ignore", "pipe", "pipe"],
    });
    let stdout = "";
    let stderr = "";
    child.stdout.setEncoding("utf8").on("data", (chunk: string) => (stdout += chunk));
    child.stderr.setEncoding("utf8").on("data", (chunk: string) => (stderr += chunk));
    child.on("error", reject);
    child.on("close", (status) => resolveRun({ status, stdout, stderr }));
  });
}

function withMutant<T>(mutate: (text: string) => string, run: (path: string) => Promise<T>): Promise<T> {
  const dir = mkdtempSync(join(tmpdir(), "bitacora-mutant-"));
  const mutant = join(dir, "install.sh");
  const text = readFileSync(INSTALLER, "utf8");
  const mutated = mutate(text);
  expect(mutated).not.toBe(text);
  writeFileSync(mutant, mutated);
  return run(mutant).finally(() => rmSync(dir, { recursive: true, force: true }));
}

describe.skipIf(process.platform === "win32" || !existsSync(SCRIPT))("the rendered install command when the response is not the installer, executed", { concurrent: true }, () => {
  it.each([
    ["add", false],
    ["re-enroll", true],
  ])("runs nothing that is not the whole installer, says so and exits non-zero (%s)", { timeout: SLOW }, async (_name, replace) => {
    // The sweep over the real installer does not depend on --replace, and
    // bash is the receiving shell either way: --replace only needs the
    // command to work in one shell.
    const result = await check(installCommand("https://hub.example", CODE, replace)!, replace ? BASH_ONLY : {});
    expect(result.stderr).toBe("");
    expect(result.status).toBe(0);
    expect(result.stdout).not.toContain("FAIL");
    expect(result.stdout).toMatch(/done \[bash\]: (\d+)\/\1 checks/);
    for (const name of REFUSED) {
      expect(result.stdout).toContain(`ok   [bash: ${name}]: exit 1, the message alone, nothing executed`);
    }
    expect(result.stdout).toContain("ok   [bash: whole download, installer succeeds]");
    expect(result.stdout).toContain("ok   [bash: whole download, installer fails by itself]");
    expect(result.stdout).toContain("ok   [bash: whole download, installer returns non-zero without exit]");
    if (replace) return;
    // A shell that is not installed is skipped, and the output says so; one
    // that is installed must have run every scenario.
    for (const sh of SHELLS) {
      expect(result.stdout, `shell ${sh} neither ran nor was reported as skipped`).toMatch(new RegExp(`ok +\\[${sh}: |skip \\[${sh}\\]`));
    }
    expect(result.stdout).toContain("ok   [sweep: the whole real installer]");
    expect(result.stdout).toContain("ok   [sweep: the real installer followed by trailing garbage]");
    expect(result.stdout).toContain("ok   [sweep]");
    expect(result.stdout).toMatch(/done \[sweep\]: (\d+)\/\1 cuts/);
  });

  // The command before the guard, run through the same checks: each of these
  // bodies reached the root shell.
  it("catches the unguarded command running what is not the installer", async () => {
    const result = await check(UNGUARDED, BASH_ONLY);
    expect(result.status).not.toBe(0);
    for (const name of [
      "HTTP 200 with an HTML page from a proxy",
      "HTTP 200 with JSON",
      "HTTP 200 with a different shell script",
      "HTTP 200 with the start marker only",
      "cut right after the call line, curl exit 0",
      "the installer followed by trailing garbage",
    ]) {
      expect(result.stderr).toContain(`FAIL [bash: ${name}]`);
    }
    expect(result.stderr).toContain("a line of the body was executed (side effect)");
  });

  describe.each([
    ["ignores a curl failure", (guard: string) => guard.replace(" || echo x; }", "; }"), ["curl fails after the whole installer"]],
    ["does not check the start", (guard: string) => guard.replace('"#!/usr/bin/env bash\\n# bitacora-installer:begin\\n"*', "*"), ["HTTP 200 with the end marker only"]],
    ["does not check the end", (guard: string) => guard.replace('*"\\n# bitacora-installer:end\\n")', "*)"), ["HTTP 200 with the start marker only", "cut inside the function", "cut before the final newline"]],
    ["accepts anything after the end marker", (guard: string) => guard.replace('# bitacora-installer:end\\n")', '# bitacora-installer:end\\n"*)'), ["the installer followed by trailing garbage"]],
    ["drops the installer's own exit status", (guard: string) => guard.replace("esac; exit\\n'", "esac; exit 0\\n'"), ["whole download, installer returns non-zero without exit"]],
  ])("a guard that %s", (_name, mutate, failing) => {
    it("fails the check", async () => {
      const command = installCommand("https://hub.example", CODE)!;
      const mutated = mutate(command);
      expect(mutated).not.toBe(command);
      const result = await check(mutated, BASH_ONLY);
      expect(result.status).not.toBe(0);
      for (const name of failing) {
        expect(result.stderr).toContain(`FAIL [bash: ${name}]`);
      }
    });
  });

  // A check that did not run must not pass: each child reports what it ran, and
  // the sweep passes only if it executed what it planned.
  it("fails when BITACORA_TEST_ONLY names a scenario that does not exist", async () => {
    const result = await check(installCommand("https://hub.example", CODE)!, {
      ...BASH_ONLY,
      BITACORA_TEST_ONLY: "curl fails, no output@no such scenario",
    });
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("names 'no such scenario', which matches no scenario");
  });

  it.each(["kill", "noplan"])("fails when the sweep does not run what it planned (%s)", { timeout: SLOW }, async (selftest) => {
    const result = await check(installCommand("https://hub.example", CODE)!, { ...NO_SHELLS, BITACORA_TEST_SELFTEST: selftest, BITACORA_TEST_JOBS: "2" });
    expect(result.status).not.toBe(0);
    expect(result.stdout).not.toContain("ok   [sweep]:");
    expect(result.stderr).toMatch(/FAIL \[sweep[^\]]*\]/);
  });

  // The guard matches install.sh's first two lines and its last line byte for
  // byte: an installer that changes them is refused whole, and the check says
  // so before any machine sees it.
  describe.each([
    ["without its start marker", (text: string) => text.replace("# bitacora-installer:begin\n", "")],
    ["with its start marker below the header", (text: string) => text.replace("# bitacora-installer:begin\n", "").replace("\nbitacora_install_main() {", "\n# bitacora-installer:begin\nbitacora_install_main() {")],
    ["without its end marker", (text: string) => text.replace(/# bitacora-installer:end\n$/, "")],
    ["with something after its end marker", (text: string) => `${text}\n`],
  ])("the real installer %s", (_name, mutate) => {
    it("fails the check", { timeout: SLOW }, () =>
      withMutant(mutate, async (mutant) => {
        const result = await check(installCommand("https://hub.example", CODE)!, { ...NO_SHELLS, BITACORA_TEST_INSTALLER: mutant, BITACORA_TEST_JOBS: "2" });
        expect(result.status).not.toBe(0);
        expect(result.stderr).toContain("FAIL [sweep: the whole real installer]");
      }));
  });
});
