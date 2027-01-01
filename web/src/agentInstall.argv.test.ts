// @vitest-environment node
import { spawnSync } from "node:child_process";
import { existsSync } from "node:fs";
import { randomBytes } from "node:crypto";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { installCommand } from "./agentInstall";

// Runs the command the panel renders, with stubs for curl and sudo, and fails
// if the one-time code shows in the command line of any process or does not
// reach the installer. The checks are in packaging/scripts so CI and a human
// can run them without the web toolchain.
const SCRIPT = resolve(__dirname, "../../packaging/scripts/check-install-command-argv.sh");
// Random on every run, so a match in a process list is this run's code and
// not a string that happens to be somewhere else on the machine.
const CODE = randomBytes(24).toString("base64url");
// Each run snapshots every process's command line several times; on a busy
// machine (or next to the download sweep) that takes longer than vitest's 5 s.
const SLOW = { timeout: 30_000 };

function check(command: string, code: string) {
  return spawnSync("bash", [SCRIPT], {
    // The values travel in the environment so the checker's own command
    // line does not hold the code.
    env: { PATH: process.env.PATH ?? "", BITACORA_TEST_COMMAND: command, BITACORA_TEST_CODE: code },
    encoding: "utf8",
  });
}

describe.skipIf(process.platform === "win32" || !existsSync(SCRIPT))("the rendered install command, executed", SLOW, () => {
  it.each([
    ["add", false],
    ["re-enroll", true],
  ])("keeps the code out of every process command line and delivers it (%s)", (_name, replace) => {
    const result = check(installCommand("https://hub.example", CODE, replace)!, CODE);
    expect(result.stderr).toBe("");
    expect(result.status).toBe(0);
    expect(result.stdout).toContain("[as shown, through sudo]");
    expect(result.stdout).toContain("[as root, without sudo]");
  });

  it("detects the code leaking as an argument", () => {
    // Passes the static shape checks: the leak is a line the receiving bash
    // runs, which starts env (a recording stub) with the code as argument.
    const command = installCommand("https://hub.example", CODE)!;
    const leaky = command.replace("; printf 'IFS=", `; printf 'env echo "$BITACORA_ENROLL_CODE" >/dev/null\\n'; printf 'IFS=`);
    expect(leaky).not.toBe(command);
    const result = check(leaky, CODE);
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("the code appears in the command line");
  });

  it("refuses the code passed a second time, as an argument", () => {
    const command = installCommand("https://hub.example", CODE)!;
    const result = check(`${command} --code ${CODE}`, CODE);
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("the code appears more than once");
  });

  it.each([
    ["the old argument form", `curl -fsSL https://hub.example/v1/agent/install.sh | sudo bash -s -- --hub https://hub.example --code ${CODE}`],
    ["an external printf by path", `{ /usr/bin/printf 'export BITACORA_ENROLL_CODE=%s\\n' ${CODE}; curl -fsSL https://hub.example/v1/agent/install.sh; } | sudo bash -s -- --hub https://hub.example`],
    ["env printf", `{ env printf 'export BITACORA_ENROLL_CODE=%s\\n' ${CODE}; curl -fsSL https://hub.example/v1/agent/install.sh; } | sudo bash -s -- --hub https://hub.example`],
    ["command printf", `{ command printf 'export BITACORA_ENROLL_CODE=%s\\n' ${CODE}; curl -fsSL https://hub.example/v1/agent/install.sh; } | sudo bash -s -- --hub https://hub.example`],
  ])("refuses %s", (_name, command) => {
    const result = check(command, CODE);
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("FAIL");
  });
});
