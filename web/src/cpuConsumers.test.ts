import { describe, expect, it } from "vitest";
import type { CPUConsumersSummary, Inventory } from "./api";
import { buildConsumerView, consumerLabel, containersShare, middleEllipsis, unescapeSystemd } from "./cpuConsumers";

const runner = (n: number, cores: number) => ({
  id: `system.slice/actions.runner.example-org-widgets.runner-0${n}.service`,
  kind: "systemd_unit",
  cores,
  user_cores: cores * 0.9,
  system_cores: cores * 0.1,
});

const current = (overrides: Partial<CPUConsumersSummary> = {}): CPUConsumersSummary => ({
  state: "current",
  interval_seconds: 30,
  reported_at: "2026-12-30T10:00:30Z",
  window_start: "2026-12-30T10:00:00Z",
  window_end: "2026-12-30T10:00:30Z",
  online_cpus: 4,
  host_busy_cores: 3.5,
  other_cores: 0.965,
  unattributed_cores: 0.235,
  coverage: "full",
  top: [runner(1, 1), runner(2, 0.8), runner(3, 0.5)],
  ...overrides,
});

const snapshot = (attrs: Record<string, string>, items: Inventory["items"]): Inventory => ({
  host_id: "01J8X0000000000000000000",
  kind: "cpu_consumers",
  reported_at: "2026-12-30T10:00:30Z",
  schema: 1,
  attrs,
  items,
});

const item = (id: string, attrs: Record<string, string>) => ({ id, name: id, attrs });

const fullSnapshot = snapshot(
  { window_start: "2026-12-30T10:00:00Z", window_end: "2026-12-30T10:00:30.000Z", online_cpus: "4", host_busy_cores: "3.500", listed_cores: "3.190", other_cores: "0.075", unattributed_cores: "0.235", source: "cgroup2", coverage: "full" },
  [
    item("system.slice/actions.runner.example-org-widgets.runner-01.service", { kind: "systemd_unit", cores: "1.000", user_cores: "0.900", system_cores: "0.100" }),
    item("system.slice/actions.runner.example-org-widgets.runner-02.service", { kind: "systemd_unit", cores: "0.800", user_cores: "0.720", system_cores: "0.080" }),
    item("system.slice/actions.runner.example-org-widgets.runner-03.service", { kind: "systemd_unit", cores: "0.500", user_cores: "0.450", system_cores: "0.050" }),
    item("user.slice/user-1001.slice", { kind: "user_slice", uid: "1001", user_name: "ci-builder", cores: "0.500", user_cores: "0.450", system_cores: "0.050" }),
    item("system.slice/docker-3f4e5d6c7b8a99887766554433221100ffeeddccbbaa00998877665544332211.scope", { kind: "container", container_id: "3f4e5d6c7b8a", container_name: "build-cache-proxy", cores: "0.300", user_cores: "0.270", system_cores: "0.030" }),
    item("system.slice", { kind: "systemd_slice", residual: "true", cores: "0.090", user_cores: "0.081", system_cores: "0.009" }),
  ],
);

describe("buildConsumerView", () => {
  it("renders nothing for a hub older than ADR-0033", () => {
    expect(buildConsumerView(undefined, null)).toBeNull();
  });

  it.each(["not_declared", "unavailable", "no_data"] as const)("carries no rows and no invented figures in state %s", (state) => {
    const view = buildConsumerView({ state, interval_seconds: 30, top: [], ...(state === "unavailable" ? { reason: "cgroup v2 unified hierarchy not mounted" } : {}) }, null);
    expect(view?.state).toBe(state);
    expect(view?.rows).toEqual([]);
    expect(view?.hostBusyCores).toBeNull();
    expect(view?.onlineCPUs).toBeNull();
    expect(view?.reason).toBe(state === "unavailable" ? "cgroup v2 unified hierarchy not mounted" : null);
  });

  it("falls back to the summary extract, with other and unattributed rows that add up to the host", () => {
    const view = buildConsumerView(current(), null)!;
    expect(view.source).toBe("extract");
    expect(view.rows.map((row) => row.type)).toEqual(["consumer", "consumer", "consumer", "other", "unattributed"]);
    const sum = view.rows.reduce((total, row) => total + row.cores, 0);
    expect(sum).toBeCloseTo(3.5, 6);
    expect(view.hostBusyCores).toBe(3.5);
  });

  it("uses the full snapshot (up to ten rows) when it is the same window as the summary", () => {
    const view = buildConsumerView(current(), fullSnapshot)!;
    expect(view.source).toBe("snapshot");
    expect(view.rows.filter((row) => row.type === "consumer")).toHaveLength(6);
    const sum = view.rows.reduce((total, row) => total + row.cores, 0);
    expect(sum).toBeCloseTo(3.5, 6);
    const user = view.rows.find((row) => row.consumer?.kind === "user_slice")!.consumer!;
    expect(user.user_name).toBe("ci-builder");
    expect(user.uid).toBe("1001");
    const residual = view.rows.find((row) => row.consumer?.residual)!;
    expect(residual.consumer!.id).toBe("system.slice");
  });

  it("never mixes two snapshots: an inventory from another window is ignored", () => {
    const older = snapshot({ ...fullSnapshot.attrs, window_end: "2026-12-30T09:59:30Z" }, fullSnapshot.items);
    expect(buildConsumerView(current(), older)!.source).toBe("extract");
  });

  it("does not read the snapshot without a snapshot state", () => {
    const view = buildConsumerView({ state: "unavailable", reason: "x", interval_seconds: 30, top: [] }, fullSnapshot)!;
    expect(view.rows).toEqual([]);
  });

  it("falls back to the extract when a snapshot figure is not a number", () => {
    const broken = snapshot(fullSnapshot.attrs!, [item("system.slice/a.service", { kind: "systemd_unit", cores: "" })]);
    expect(buildConsumerView(current(), broken)!.source).toBe("extract");
  });

  it("keeps at most ten consumer rows", () => {
    const many = snapshot(fullSnapshot.attrs!, Array.from({ length: 14 }, (_, i) => item(`system.slice/u${i}.service`, { kind: "systemd_unit", cores: "0.100" })));
    expect(buildConsumerView(current(), many)!.rows.filter((row) => row.type === "consumer")).toHaveLength(10);
  });

  it("drops a zero remainder instead of drawing an empty row", () => {
    const view = buildConsumerView(current({ other_cores: 0, unattributed_cores: 0, host_busy_cores: 2.3 }), null)!;
    expect(view.rows.map((row) => row.type)).toEqual(["consumer", "consumer", "consumer"]);
  });

  it("omits a remainder the hub did not send rather than printing zero", () => {
    const view = buildConsumerView(current({ other_cores: undefined }), null)!;
    expect(view.rows.some((row) => row.type === "other")).toBe(false);
  });

  it("classifies an idle host, a dominant consumer and a spread load", () => {
    expect(buildConsumerView(current({ host_busy_cores: 0.06, other_cores: 0.01, unattributed_cores: 0.02, top: [runner(1, 0.03)] }), null)!.distribution).toBe("idle");
    expect(buildConsumerView(current({ online_cpus: 32, host_busy_cores: 31.6, other_cores: 0.8, unattributed_cores: 0.3, top: [runner(1, 30.2), runner(2, 0.2), runner(3, 0.1)] }), null)!.distribution).toBe("dominant");
    expect(buildConsumerView(current({ online_cpus: 32, host_busy_cores: 20, other_cores: 17.5, unattributed_cores: 0.5, top: [runner(1, 0.8), runner(2, 0.7), runner(3, 0.5)] }), null)!.distribution).toBe("spread");
    // A family of runners each under a fifth of the load is not "spread":
    // the list names where the CPU goes.
    const family = snapshot(
      { ...fullSnapshot.attrs, online_cpus: "32", host_busy_cores: "31.600", other_cores: "0.100", unattributed_cores: "0.300" },
      Array.from({ length: 8 }, (_, i) => item(`system.slice/actions.runner.example-org-widgets.runner-0${i + 1}.service`, { kind: "systemd_unit", cores: (3.9).toFixed(3) })),
    );
    expect(buildConsumerView(current({ online_cpus: 32, host_busy_cores: 31.6 }), family)!.distribution).toBe("mixed");
  });

  it("exposes the hub's stale verdict and never upgrades it", () => {
    const view = buildConsumerView(current({ state: "stale" }), null)!;
    expect(view.state).toBe("stale");
    expect(view.windowEnd).toBe("2026-12-30T10:00:30Z");
  });

  it("invents no idle zero when the host total is missing and no row is usable", () => {
    const view = buildConsumerView(current({ host_busy_cores: undefined, other_cores: undefined, unattributed_cores: undefined, top: [] }), null)!;
    expect(view.rows).toEqual([]);
    expect(view.hostBusyCores).toBeNull();
    expect(view.distribution).toBeNull();
  });

  it("rejects a malformed extract as a whole instead of dropping rows that then stop adding up", () => {
    for (const cores of [Number.NaN, -1, Number.POSITIVE_INFINITY]) {
      const view = buildConsumerView(current({ top: [runner(1, 1), { ...runner(2, 0.8), cores }, runner(3, 0.5)] }), null)!;
      expect(view.rows).toEqual([]);
      expect(view.hostBusyCores).toBeNull();
      expect(view.distribution).toBeNull();
    }
    const badRemainder = buildConsumerView(current({ other_cores: Number.NaN }), null)!;
    expect(badRemainder.rows).toEqual([]);
    expect(badRemainder.hostBusyCores).toBeNull();
  });

  it("sanitises the user and system split of the extract like the inventory path", () => {
    const view = buildConsumerView(current({ top: [{ ...runner(1, 1), user_cores: Number.NaN, system_cores: -0.5 }, runner(2, 0.8), runner(3, 0.5)] }), null)!;
    const top = view.rows[0].consumer!;
    expect(top.user_cores).toBe(0);
    expect(top.system_cores).toBe(0);
  });

  it("carries coverage and its reason", () => {
    const view = buildConsumerView(current({ coverage: "truncated", coverage_reason: "cgroup_limit" }), null)!;
    expect(view.coverage).toBe("truncated");
    expect(view.coverageReason).toBe("cgroup_limit");
  });
});

describe("unescapeSystemd", () => {
  it("unescapes printable \\xNN sequences and leaves control bytes escaped", () => {
    expect(unescapeSystemd("machine-qemu\\x2d1\\x2dexample\\x2dvm.scope")).toBe("machine-qemu-1-example-vm.scope");
    expect(unescapeSystemd("a\\x1bb")).toBe("a\\x1bb");
  });
});

describe("consumerLabel", () => {
  it("names a unit by its last path segment with its parent as context", () => {
    expect(consumerLabel(runner(1, 1))).toEqual({ name: "actions.runner.example-org-widgets.runner-01", parent: "system.slice", unnamed: false });
  });

  it("keeps the suffix of a residual row, whose name is the parent slice", () => {
    expect(consumerLabel({ id: "system.slice", kind: "systemd_slice", residual: true, cores: 1, user_cores: 1, system_cores: 0 }).name).toBe("system.slice");
  });

  it("names a user slice by its user, or its uid when it does not resolve", () => {
    expect(consumerLabel({ id: "user.slice/user-1001.slice", kind: "user_slice", uid: "1001", user_name: "ci-builder", cores: 1, user_cores: 1, system_cores: 0 }).name).toBe("ci-builder");
    expect(consumerLabel({ id: "user.slice/user-1002.slice", kind: "user_slice", uid: "1002", cores: 1, user_cores: 1, system_cores: 0 }).name).toBe("UID 1002");
  });

  it("names a container by its Docker name, and says when it has none", () => {
    expect(consumerLabel({ id: "system.slice/docker-3f4e.scope", kind: "container", container_id: "3f4e5d6c7b8a", container_name: "build-cache-proxy", cores: 1, user_cores: 1, system_cores: 0 })).toMatchObject({ name: "build-cache-proxy", unnamed: false });
    expect(consumerLabel({ id: "system.slice/docker-3f4e.scope", kind: "container", container_id: "3f4e5d6c7b8a", cores: 1, user_cores: 1, system_cores: 0 })).toMatchObject({ name: "3f4e5d6c7b8a", unnamed: true });
  });
});

describe("containersShare", () => {
  it("is the containers' share of the busy cores, or null without both figures", () => {
    expect(containersShare(0.1, 31.5)).toBeCloseTo(0.1 / 31.5, 6);
    expect(containersShare(null, 31.5)).toBeNull();
    expect(containersShare(0.1, null)).toBeNull();
    expect(containersShare(0.1, 0)).toBeNull();
  });
});

describe("middleEllipsis", () => {
  it("keeps the distinguishing tail of a family of units", () => {
    expect(middleEllipsis("actions.runner.example-org-widgets.runner-01")).toEqual(["actions.runner.example-org-widgets.", "runner-01"]);
  });

  it("does not split a short name", () => {
    expect(middleEllipsis("example-backup")).toEqual(["example-backup", ""]);
  });

  it("falls back to the last twelve characters without a separator", () => {
    const id = "4c3b2a1f0e9d88776655443322110000ffeeddccbbaa99887766554433221100";
    expect(middleEllipsis(id)).toEqual([id.slice(0, -12), id.slice(-12)]);
  });

  it("always joins back to the whole name", () => {
    for (const name of ["a".repeat(40), "x-".repeat(30), "example-very-long-generated-unit-name@stage-42.suffix"]) {
      expect(middleEllipsis(name).join("")).toBe(name);
    }
  });
});
