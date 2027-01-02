import { describe, expect, it } from "vitest";
import { isManualAbortFromDiscovery, UNRAID_USER_SCRIPTS_TRIGGER, type Job } from "./api";
import { summariseFinishedJobs } from "./overview";

const job = (overrides: Partial<Job>): Job => ({
  id: "run",
  job_name: "copia-fotos-nocturna",
  host_id: "host-a",
  started_at: "2026-12-30T03:00:00Z",
  finished_at: "2026-12-30T03:05:00Z",
  duration_seconds: 300,
  status: "success",
  exit_code: 0,
  ...overrides,
});

// ADR-0034: a run whose result is unknown is neither a success nor a
// problem, and a run aborted by hand from the Unraid plugin is killed but not
// a problem (owner answer 8).
describe("unknown results and plugin aborts in the history summary", () => {
  it("never counts an unknown result as a success or a problem", () => {
    const summary = summariseFinishedJobs([
      job({ id: "a", status: "unknown", exit_code: undefined, trigger: UNRAID_USER_SCRIPTS_TRIGGER }),
      job({ id: "b", status: "unknown", exit_code: undefined, finished_at: undefined, duration_seconds: undefined }),
    ]);
    expect(summary).toEqual({ count: 2, problems: 0, successes: 0 });
  });

  it("does not count a manual abort from the Unraid plugin as a problem", () => {
    const summary = summariseFinishedJobs([
      job({ id: "a", status: "killed", exit_code: undefined, trigger: UNRAID_USER_SCRIPTS_TRIGGER, finished_at_approximate: true }),
      job({ id: "b", status: "killed", exit_code: 137, trigger: "systemd-timer" }),
      job({ id: "c", status: "failed", exit_code: undefined, trigger: UNRAID_USER_SCRIPTS_TRIGGER }),
    ]);
    expect(summary).toEqual({ count: 3, problems: 2, successes: 0 });
  });

  it("recognises a manual abort only by status killed and the plugin trigger", () => {
    expect(isManualAbortFromDiscovery(job({ status: "killed", trigger: UNRAID_USER_SCRIPTS_TRIGGER }))).toBe(true);
    expect(isManualAbortFromDiscovery(job({ status: "killed", trigger: "systemd-timer" }))).toBe(false);
    expect(isManualAbortFromDiscovery(job({ status: "killed" }))).toBe(false);
    expect(isManualAbortFromDiscovery(job({ status: "unknown", trigger: UNRAID_USER_SCRIPTS_TRIGGER }))).toBe(false);
  });
});
