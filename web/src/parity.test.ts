import { describe, expect, it } from "vitest";
import type { InventoryItem, Job } from "./api";
import { latestSnapraidParity, mdKind, mdParityLines, mdProgressPercent, snapraidKind } from "./parity";

const job = (name: string, status: Job["status"], stats: Record<string, unknown> | undefined, started = "2026-10-08T10:00:00Z"): Job => ({
  id: name + started, job_name: name, host_id: "h", started_at: started, finished_at: "2026-10-08T11:00:00Z", duration_seconds: 1,
  status, exit_code: 0, stats,
});

describe("mdProgressPercent", () => {
  it("computes a real percentage from the sector pair", () => {
    expect(mdProgressPercent("123 / 456")).toBe(26);
    expect(mdProgressPercent("0 / 100")).toBe(0);
  });
  it("is null for none, garbage, zero totals or done > total", () => {
    for (const raw of ["none", "", undefined, "abc", "5 / 0", "9 / 3", "1/"]) expect(mdProgressPercent(raw)).toBeNull();
  });
});

describe("mdKind", () => {
  it("only names parity for parity levels and omits levels without redundancy", () => {
    expect(mdKind("raid5")).toBe("parity");
    expect(mdKind("raid6")).toBe("parity");
    expect(mdKind("raid1")).toBe("mirror");
    expect(mdKind("raid10")).toBe("mirror");
    expect(mdKind("raid0")).toBeNull();
    expect(mdKind(undefined)).toBeNull();
  });
});

describe("mdParityLines", () => {
  const md = (device: string, attrs: Record<string, string>): InventoryItem => ({ id: device, name: device, attrs: { device, array_type: "storage.mdraid", array_level: "raid5", ...attrs } });
  it("keeps every array, running first, one per device", () => {
    const lines = mdParityLines([
      md("/dev/md0", { parity_action: "idle" }),
      md("/dev/md0", { parity_action: "idle" }),
      md("/dev/md1", { parity_action: "resync", parity_progress: "50 / 100" }),
    ]);
    expect(lines.map((l) => [l.device, l.running, l.percent])).toEqual([["/dev/md1", true, 50], ["/dev/md0", false, null]]);
  });
  it("reports absent mismatches as unknown, not zero", () => {
    expect(mdParityLines([md("/dev/md0", { parity_action: "idle" })])[0].mismatches).toBeNull();
  });
});

describe("snapraid", () => {
  it("recognises only sync and scrub", () => {
    expect(snapraidKind("snapraid sync")).toBe("sync");
    expect(snapraidKind("/usr/bin/snapraid scrub -p 5")).toBe("scrub");
    // job_name is the operator's --job label, not a command line.
    expect(snapraidKind("snapraid-sync")).toBe("sync");
    expect(snapraidKind("nightly_snapraid_scrub")).toBe("scrub");
    expect(snapraidKind("SnapRAID: Sync")).toBe("sync");
    for (const name of ["snapraid status", "snapraid diff", "snapraid smart", "snapraid touch", "snapraid", "snapraid-syncthing", "rsync", "sync"]) expect(snapraidKind(name)).toBeNull();
  });
  it("is verified only with success, zero errors and checked files", () => {
    expect(latestSnapraidParity([job("snapraid sync", "success", { errors: 0, files_checked: 3 })])?.verified).toBe(true);
    expect(latestSnapraidParity([job("snapraid sync", "success", {})])?.verified).toBe(false);
    expect(latestSnapraidParity([job("snapraid sync", "success", undefined)])?.verified).toBe(false);
    expect(latestSnapraidParity([job("snapraid sync", "success", { errors: 2, files_checked: 3 })])?.verified).toBe(false);
    expect(latestSnapraidParity([job("snapraid sync", "failed", { errors: 0, files_checked: 3 })])?.verified).toBe(false);
  });
  it("ignores other snapraid commands when picking the latest run", () => {
    const latest = latestSnapraidParity([
      job("snapraid sync", "success", { errors: 0, files_checked: 3 }, "2026-10-08T10:00:00Z"),
      job("snapraid status", "failed", {}, "2026-10-09T10:00:00Z"),
    ]);
    expect(latest?.kind).toBe("sync");
    expect(latest?.status).toBe("success");
  });
});
