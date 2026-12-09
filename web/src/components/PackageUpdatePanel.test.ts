import { describe, expect, it } from "vitest";
import type { JobOutputLine } from "../api";
import { INVENTORY_STALE_AFTER_SECONDS, inProgressPhase, inventoryIsStale, linesForJob, packageCapability, packageActionVisibility, packageAttributeValue, phaseAfterSuccessfulCacheRefresh, pickedPhase, splitPackageItems } from "./PackageUpdatePanel";
import { en } from "../i18n/locales/en";
import { es } from "../i18n/locales/es";

describe("picked order awaiting execution evidence", () => {
  it("keeps an unknown executor state stalled until activity is confirmed", () => {
    expect(inProgressPhase("package-order-stalled", "")).toBe("stalled");
    expect(inProgressPhase("package-order-active", "")).toBe("running");
  });
  it("reports an uncertain delay without allowing a duplicate order", () => {
    expect(pickedPhase("2026-09-19T10:02:00Z", Date.parse("2026-09-19T10:01:00Z"))).toBe("picked");
    const phase = pickedPhase("2026-09-19T10:02:00Z", Date.parse("2026-09-19T10:03:00Z"));
    expect(phase).toBe("stalled");
    expect(packageActionVisibility(true, true, true, phase)).toEqual({ showApply: false, showRefresh: false });
    expect(pickedPhase("invalid", Date.now())).toBe("picked");
  });
});

describe("phaseAfterSuccessfulCacheRefresh", () => {
  it("records an explicit recoverable state when the reported cache is still past the limit", () => {
    const staleInventory = {
      host_id: "host-a",
      kind: "package_update",
      reported_at: "2026-09-19T00:00:00Z",
      schema: 1,
      items: [{ id: "apt:bash", name: "bash", attrs: { cache_age_seconds: "7200" } }],
    };
    expect(phaseAfterSuccessfulCacheRefresh(staleInventory, 3600)).toBe("refresh_still_stale");
  });

  it("keeps the stale-cache reason actionable after an otherwise successful refresh", () => {
    const phase = phaseAfterSuccessfulCacheRefresh({
      host_id: "host-a",
      kind: "package_update",
      reported_at: "2026-09-19T00:00:00Z",
      schema: 1,
      items: [{ id: "apt:bash", name: "bash", attrs: { cache_age_seconds: "7200" } }],
    }, 3600);
    expect(packageActionVisibility(true, true, true, phase)).toEqual({
      showApply: false,
      showRefresh: true,
    });
  });

  it("does not allow applying when the refreshed inventory is unavailable", () => {
    expect(phaseAfterSuccessfulCacheRefresh(null, 3600)).toBe("refresh_still_stale");
  });
});

describe("linesForJob", () => {
  const line = (jobID: string, sequence: number): JobOutputLine => ({ job_id: jobID, sequence, ts: "2026-09-19T10:00:00Z", stream: "stdout", message: `line ${sequence}` });

  it("drops output belonging to a previous run that landed after a new one started", () => {
    expect(linesForJob("job-2", [line("job-1", 1), line("job-2", 1), line("job-2", 2)]).map((entry) => entry.sequence)).toEqual([1, 2]);
    expect(linesForJob("job-2", [line("job-1", 1)])).toEqual([]);
  });

  it("keeps output from a hub that does not send the job id yet", () => {
    expect(linesForJob("job-2", [line("", 1)])).toHaveLength(1);
  });
});

describe("inventoryIsStale", () => {
  const now = Date.parse("2026-09-29T14:00:00Z");
  const reportedSecondsAgo = (seconds: number) => new Date(now - seconds * 1000).toISOString();

  it("leaves an inventory collected within the collection cadence unmarked", () => {
    // The reported case: four hours old. It is not late — pkgupdates runs
    // every six hours — so the panel states the age without raising alarm.
    expect(inventoryIsStale(reportedSecondsAgo(4 * 60 * 60), now)).toBe(false);
  });

  it("does not cry wolf at exactly one collection interval", () => {
    expect(inventoryIsStale(reportedSecondsAgo(6 * 60 * 60), now)).toBe(false);
    expect(inventoryIsStale(reportedSecondsAgo(INVENTORY_STALE_AFTER_SECONDS), now)).toBe(false);
  });

  it("marks an inventory that has missed a whole cycle", () => {
    expect(inventoryIsStale(reportedSecondsAgo(INVENTORY_STALE_AFTER_SECONDS + 1), now)).toBe(true);
    expect(inventoryIsStale(reportedSecondsAgo(4 * 24 * 60 * 60), now)).toBe(true);
  });

  it("treats an absent or unset instant as unknown rather than stale", () => {
    // Go serializes an unset time.Time as year 1; reading that as "very old"
    // would paint a panel gold over a field the producer never filled in.
    expect(inventoryIsStale(undefined, now)).toBe(false);
    expect(inventoryIsStale("", now)).toBe(false);
    expect(inventoryIsStale("0001-01-01T00:00:00Z", now)).toBe(false);
  });
});

describe("splitPackageItems", () => {
  const item = (name: string, attrs: Record<string, string>) => ({ id: `apt:${name}`, name, attrs: { source: "apt", ...attrs } });

  it("keeps NotAutomatic candidates out of the pending updates", () => {
    const { pending, notAutomatic } = splitPackageItems([
      item("bash", { candidate_suite: "noble-updates", candidate_automatic: "true" }),
      item("cockpit", { candidate_suite: "noble-backports", candidate_automatic: "false" }),
      item("legacy", {}),
    ]);

    expect(pending.map((entry) => entry.name)).toEqual(["bash", "legacy"]);
    expect(notAutomatic.map((entry) => entry.name)).toEqual(["cockpit"]);
  });
});

describe("packageAttributeValue", () => {
  it("translates booleans instead of printing true/false", () => {
    expect(packageAttributeValue("true", es)).toBe("Sí");
    expect(packageAttributeValue("false", es)).toBe("No");
    expect(packageAttributeValue("true", en)).toBe("Yes");
    expect(packageAttributeValue("noble-updates", es)).toBe("noble-updates");
  });
});

describe("package capability", () => {
  it("fails closed when the executor or unit is not known to be available", () => {
    expect(packageCapability({ refresh_package_cache: "true", executor_binary: "unavailable", executor_path_unit: "available" }, "refresh_package_cache")).toBe("executor");
    expect(packageCapability({ refresh_package_cache: "true", executor_binary: "available", executor_path_unit: "unknown" }, "refresh_package_cache")).toBe("unknown");
    expect(packageCapability({ refresh_package_cache: "true", executor_binary: "available", executor_path_unit: "available", executor_service_unit: "unavailable" }, "refresh_package_cache")).toBe("service");
    expect(packageCapability({ refresh_package_cache: "true", executor_binary: "available", executor_path_unit: "available", executor_service_unit: "unknown" }, "refresh_package_cache")).toBe("unknown");
    expect(packageCapability({ refresh_package_cache: "false", executor_binary: "available", executor_path_unit: "available", executor_service_unit: "available", helper_allowlist: "available", helper_refresh_package_cache: "true" }, "refresh_package_cache")).toBe("allowlist");
    expect(packageCapability({ refresh_package_cache: "true", executor_binary: "available", executor_path_unit: "available", executor_service_unit: "available", helper_allowlist: "available", helper_refresh_package_cache: "true" }, "refresh_package_cache")).toBe("available");
  });
});
