// @vitest-environment node
import { spawn } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { randomBytes } from "node:crypto";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { installCommand } from "./agentInstall";

// Runs the command the panel renders with a curl that fails, returns nothing,
// returns something else or is cut half way, and checks the operator is told,
// the exit status is non-zero and the installer never runs. The checks live in
// packaging/scripts so CI and a human can run them without the web toolchain.
const SCRIPTS = resolve(__dirname, "../../packaging/scripts");
const SCRIPT = join(SCRIPTS, "check-install-command-download-failure.sh");
const INSTALLER = join(SCRIPTS, "install.sh");
const CODE = randomBytes(24).toString("base64url");
const SHELLS = ["bash", "dash", "zsh"];
// Only the first test runs everything the script does (three shells, the
// marker, the sweep of the real installer, in parallel); the others ask for
// the one part they need, with BITACORA_TEST_SHELLS, BITACORA_TEST_ONLY,
// BITACORA_TEST_MARKER and BITACORA_TEST_SWEEP.
const SLOW = 60_000;
const NO_SHELLS = { BITACORA_TEST_SHELLS: "" };
const NO_REAL_INSTALLER = { BITACORA_TEST_MARKER: "0", BITACORA_TEST_SWEEP: "0" };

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

describe.skipIf(process.platform === "win32" || !existsSync(SCRIPT))("the rendered install command when the download fails, executed", { concurrent: true }, () => {
  it.each([
    ["add", false],
    ["re-enroll", true],
  ])("reports the failure, exits non-zero and runs nothing (%s)", { timeout: SLOW }, async (_name, replace) => {
    // The marker and the sweep over the real installer do not depend on
    // --replace, and bash is the receiving shell either way: --replace only
    // needs the command to work in one shell.
    const result = await check(
      installCommand("https://hub.example", CODE, replace)!,
      replace ? { ...NO_REAL_INSTALLER, BITACORA_TEST_SHELLS: "bash", BITACORA_TEST_ONLY: "curl fails, no output@HTTP 200 with an empty body@cut right before the final call line" } : {},
    );
    expect(result.stderr).toBe("");
    expect(result.status).toBe(0);
    expect(result.stdout).not.toContain("FAIL");
    if (replace) {
      expect(result.stdout).toContain("[bash: HTTP 200 with an empty body]");
      return;
    }
    expect(result.stdout).toContain("ok   [sweep]");
    // Every child reports what it ran.
    expect(result.stdout).toMatch(/done \[sweep\]: (\d+)\/\1 cuts/);
    expect(result.stdout).toMatch(/done \[bash\]: (\d+)\/\1 checks/);
    // A shell that is not installed is skipped, and the output says so; one
    // that is installed must have run every scenario.
    for (const sh of SHELLS) {
      expect(result.stdout, `shell ${sh} neither ran nor was reported as skipped`).toMatch(new RegExp(`ok +\\[${sh}: |skip \\[${sh}\\]`));
    }
    expect(result.stdout).toContain("[bash: HTTP 200 with an empty body]");
    expect(result.stdout).toContain("[bash: cut right before the final call line]");
    expect(result.stdout).toContain("[bash: complete download, installer fails by itself]");
    expect(result.stdout).toContain("[bash: complete download, installer returns non-zero without exit]");
    expect(result.stdout).toContain("ok   [marker]");
    expect(result.stdout).toContain("[bash: download succeeds, no final newline]");
  });

  it("detects a command that stays silent when curl fails or returns nothing", async () => {
    const silent = `{ printf 'export BITACORA_ENROLL_CODE=%s\\n' ${CODE}; curl -fsSL https://hub.example/v1/agent/install.sh; printf '\\n:\\n'; } | sudo bash -s -- --hub https://hub.example --require-code`;
    const result = await check(silent, { ...NO_REAL_INSTALLER, BITACORA_TEST_SHELLS: "bash", BITACORA_TEST_ONLY: "curl fails, no output@HTTP 200 with an empty body" });
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("FAIL [bash: curl fails, no output]");
    expect(result.stderr).toContain("FAIL [bash: HTTP 200 with an empty body]");
  });

  it("detects a tail that drops the installer's own exit status", async () => {
    const command = installCommand("https://hub.example", CODE)!;
    const dropped = command.replace('; exit "$s"', "");
    expect(dropped).not.toBe(command);
    const result = await check(dropped, { ...NO_REAL_INSTALLER, BITACORA_TEST_SHELLS: "bash", BITACORA_TEST_ONLY: "returns non-zero without exit" });
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("FAIL [bash: complete download, installer returns non-zero without exit]");
  });

  // A check that did not run must not pass: each child reports what it ran, and
  // the sweep passes only if it executed what it planned.
  it("fails when BITACORA_TEST_ONLY names a scenario that does not exist", async () => {
    const result = await check(installCommand("https://hub.example", CODE)!, {
      ...NO_REAL_INSTALLER,
      BITACORA_TEST_SHELLS: "bash",
      BITACORA_TEST_ONLY: "curl fails, no output@no such scenario",
    });
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("names 'no such scenario', which matches no scenario");
  });

  it.each(["kill", "noplan"])("fails when the sweep does not run what it planned (%s)", { timeout: SLOW }, async (selftest) => {
    const result = await check(installCommand("https://hub.example", CODE)!, { ...NO_SHELLS, BITACORA_TEST_SELFTEST: selftest, BITACORA_TEST_JOBS: "2" });
    expect(result.status).not.toBe(0);
    expect(result.stdout).not.toContain("ok   [sweep]");
    expect(result.stderr).toMatch(/FAIL \[sweep[^\]]*\]/);
  });

  it("fails when the plan has no cut before the function", async () => {
    const dir = mkdtempSync(join(tmpdir(), "bitacora-mutant-"));
    try {
      const mutant = join(dir, "install.sh");
      const text = readFileSync(INSTALLER, "utf8");
      writeFileSync(mutant, text.slice(text.indexOf("bitacora_install_main() {")));
      const result = await check(installCommand("https://hub.example", CODE)!, { ...NO_SHELLS, BITACORA_TEST_INSTALLER: mutant, BITACORA_TEST_SWEEP: "1" });
      expect(result.status).not.toBe(0);
      expect(result.stderr).toContain("no cut outside the body before the function");
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  // The tail reads a variable the installer must set first: take the name from
  // the command, so the two cannot drift apart without a test failing.
  describe.each([
    ["deleted", (text: string, name: string) => text.replace(`  ${name}=1\n`, "")],
    ["moved below the hub check", (text: string, name: string) => text.replace(`  ${name}=1\n`, "").replace("  hub=${hub%/}\n", `  hub=\${hub%/}\n  ${name}=1\n`)],
    ["moved below set -Eeuo pipefail", (text: string, name: string) => text.replace(`  ${name}=1\n`, "").replace("  set -Eeuo pipefail\n", `  set -Eeuo pipefail\n  ${name}=1\n`)],
    ["renamed", (text: string, name: string) => text.replace(`${name}=1`, "BITACORA_INSTALL_RENAMED=1")],
  ])("the real installer's marker, when %s", (_name, mutate) => {
    it("fails the check", async () => {
      const command = installCommand("https://hub.example", CODE)!;
      const name = /\$\{([A-Z_]+)-\}/.exec(command)![1];
      const dir = mkdtempSync(join(tmpdir(), "bitacora-mutant-"));
      try {
        const mutant = join(dir, "install.sh");
        const text = readFileSync(INSTALLER, "utf8");
        const mutated = mutate(text, name);
        expect(mutated).not.toBe(text);
        writeFileSync(mutant, mutated);
        const result = await check(command, { ...NO_SHELLS, BITACORA_TEST_INSTALLER: mutant, BITACORA_TEST_SWEEP: "0" });
        expect(result.status).not.toBe(0);
        expect(result.stderr).toContain("FAIL [marker");
      } finally {
        rmSync(dir, { recursive: true, force: true });
      }
    });
  });

  describe.each([
    ["a top-level side effect before the function", (text: string) => text.replace("bitacora_install_main() {", 'echo "==> top-level side effect"\nbitacora_install_main() {')],
    ["the function split and its first half called early", (text: string) => text.replace("  umask 022\n", "  umask 022\n}\nbitacora_install_main --hub https://h --require-code\nbitacora_install_main_rest() {\n")],
    ["a top-level tool call before the function", (text: string) => text.replace("bitacora_install_main() {", "touch /nonexistent/side-effect\nbitacora_install_main() {")],
  ])("the sweep over the real installer catches %s", (_name, mutate) => {
    it("fails on a mutated copy", { timeout: SLOW }, async () => {
      const dir = mkdtempSync(join(tmpdir(), "bitacora-mutant-"));
      try {
        const mutant = join(dir, "install.sh");
        const text = readFileSync(INSTALLER, "utf8");
        const mutated = mutate(text);
        expect(mutated).not.toBe(text);
        writeFileSync(mutant, mutated);
        const result = await check(installCommand("https://hub.example", CODE)!, { ...NO_SHELLS, BITACORA_TEST_INSTALLER: mutant, BITACORA_TEST_JOBS: "2" });
        expect(result.status).not.toBe(0);
        expect(result.stderr).toContain("FAIL [sweep: cut at byte");
      } finally {
        rmSync(dir, { recursive: true, force: true });
      }
    });
  });
});
