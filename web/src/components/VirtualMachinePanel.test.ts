import { describe, expect, it } from "vitest";
import type { Inventory, InventoryItem, VMSeries } from "../api";
import { cpuRatio, readVMRow, summariseVMs, wholeNumber } from "./VirtualMachinePanel";

const BUILDER = "4dea22b3-1fa6-4d52-a36f-331ed7bbea3c";
const ARCHIVE = "9f1c0a77-2b3d-4e55-8a01-77c2d5e4f6b8";

function item(id: string, name: string, attrs: Record<string, string>): InventoryItem {
  return { id, name, attrs };
}

function inventory(items: InventoryItem[] | null): Inventory {
  return {
    host_id: "host-a",
    kind: "vm",
    reported_at: "2026-11-29T12:00:00Z",
    schema: 1,
    // The agent builds an empty snapshot with a nil slice, which reaches the
    // browser as `"items": null` rather than an empty array.
    items: items as InventoryItem[],
  };
}

function series(uuid: string, name: string, value: number): VMSeries {
  return { uuid, name, cpu_cores_used: [{ ts: "2026-11-29T12:00:00Z", value }] };
}

describe("wholeNumber", () => {
  it("rejects absent and unusable readings instead of collapsing them to zero", () => {
    // "0 vCPU" and "no reading" are different claims; only one can be true.
    expect(wholeNumber(undefined)).toBeNull();
    expect(wholeNumber("")).toBeNull();
    expect(wholeNumber("   ")).toBeNull();
    expect(wholeNumber("not-a-number")).toBeNull();
    expect(wholeNumber("-4")).toBeNull();
  });

  it("reads a plain count", () => {
    expect(wholeNumber("0")).toBe(0);
    expect(wholeNumber("4")).toBe(4);
    expect(wholeNumber("4294967296")).toBe(4294967296);
  });
});

describe("cpuRatio", () => {
  it("reads usage against the VM's own vCPU allocation, not the host's cores", () => {
    // 1 core of 4 vCPUs is 25 % of this VM, whatever the host has.
    expect(cpuRatio(1, 4)).toBe(0.25);
    expect(cpuRatio(2, 2)).toBe(1);
  });

  it("has no answer when either side is missing", () => {
    expect(cpuRatio(null, 4)).toBeNull();
    expect(cpuRatio(1, null)).toBeNull();
  });

  it("refuses to divide by an unknown allocation", () => {
    // Zero vCPUs means "not reported", not "this VM has no processor".
    expect(cpuRatio(1, 0)).toBeNull();
  });

  it("clamps a reading that measures over the allocation", () => {
    // Hypervisor accounting and the sampling interval do not line up
    // exactly, so a brief over-reading is normal and must not overflow the
    // meter's track.
    expect(cpuRatio(5, 4)).toBe(1);
  });
});

describe("readVMRow", () => {
  it("reads state, allocation and load from one domain", () => {
    const row = readVMRow(
      item(BUILDER, "builder", {
        state: "running",
        running: "true",
        vcpu_count: "4",
        memory_bytes: "4294967296",
        max_memory_bytes: "8589934592",
      }),
      series(BUILDER, "builder", 1),
    );

    expect(row.uuid).toBe(BUILDER);
    expect(row.name).toBe("builder");
    expect(row.state).toBe("running");
    expect(row.running).toBe(true);
    expect(row.vcpuCount).toBe(4);
    expect(row.memoryBytes).toBe(4294967296);
    expect(row.maxMemoryBytes).toBe(8589934592);
    expect(row.cpuCoresUsed).toBe(1);
    expect(row.cpuRatio).toBe(0.25);
  });

  it("leaves a stopped VM's load unread rather than reporting zero", () => {
    // A shut-off domain has no series at all. Reading that as 0 % would
    // claim it is running and idle.
    const row = readVMRow(
      item(ARCHIVE, "archive", { state: "shutoff", running: "false", vcpu_count: "2", memory_bytes: "2147483648" }),
      undefined,
    );

    expect(row.running).toBe(false);
    expect(row.state).toBe("shutoff");
    expect(row.cpuCoresUsed).toBeNull();
    expect(row.cpuRatio).toBeNull();
  });

  it("ignores the series of a row that is not running", () => {
    // Paused or shut off, the domain's last points can still be in the
    // window. They describe a VM that was running, not the state shown.
    for (const state of ["paused", "shutoff", "crashed"]) {
      const row = readVMRow(
        item(BUILDER, "builder", { state, running: "false", vcpu_count: "1" }),
        series(BUILDER, "builder", 0.8),
      );
      expect(row.cpuCoresUsed).toBeNull();
      expect(row.cpuRatio).toBeNull();
    }
  });

  it("treats anything but an explicit true as not running", () => {
    const row = readVMRow(item(BUILDER, "builder", { state: "paused" }), undefined);
    expect(row.running).toBe(false);
    // An attr the agent never sent must not become a blank cell.
    expect(row.state).toBe("paused");
  });

  it("falls back to the uuid when a domain has no name", () => {
    const row = readVMRow(item(BUILDER, "", {}), undefined);
    expect(row.name).toBe(BUILDER);
    expect(row.state).toBe("nostate");
  });

  it("uses the newest point of the series", () => {
    const row = readVMRow(
      item(BUILDER, "builder", { running: "true", vcpu_count: "1" }),
      {
        uuid: BUILDER,
        name: "builder",
        cpu_cores_used: [
          { ts: "2026-11-29T12:00:00Z", value: 0.1 },
          { ts: "2026-11-29T12:00:30Z", value: 0.8 },
          { ts: "2026-11-29T11:59:30Z", value: 0.4 },
        ],
      },
    );
    expect(row.cpuCoresUsed).toBe(0.8);
  });
});

describe("summariseVMs", () => {
  it("joins the inventory with the hub's per-domain series by uuid", () => {
    const overview = summariseVMs(
      inventory([
        item(ARCHIVE, "archive", { state: "shutoff", running: "false", vcpu_count: "2" }),
        item(BUILDER, "builder", { state: "running", running: "true", vcpu_count: "4" }),
      ]),
      [series(BUILDER, "builder", 2)],
    );

    expect(overview.totalCount).toBe(2);
    expect(overview.runningCount).toBe(1);
    // Running first: a VM that is merely present must not push a busy one
    // down the list.
    expect(overview.rows.map((row) => row.name)).toEqual(["builder", "archive"]);
    expect(overview.rows[0].cpuRatio).toBe(0.5);
    expect(overview.rows[1].cpuRatio).toBeNull();
  });

  it("joins by uuid even when the series carries an older name", () => {
    // The hub keeps the newest name it saw, but a rename between the
    // inventory and the metric window must still match.
    const overview = summariseVMs(
      inventory([item(BUILDER, "new-name", { running: "true", vcpu_count: "2" })]),
      [series(BUILDER, "old-name", 1)],
    );
    expect(overview.rows[0].name).toBe("new-name");
    expect(overview.rows[0].cpuRatio).toBe(0.5);
  });

  it("orders running VMs by load and breaks ties by name", () => {
    const overview = summariseVMs(
      inventory([
        item("uuid-b", "beta", { running: "true", vcpu_count: "2" }),
        item("uuid-a", "alpha", { running: "true", vcpu_count: "2" }),
        item("uuid-c", "gamma", { running: "true", vcpu_count: "2" }),
      ]),
      [series("uuid-c", "gamma", 1.8), series("uuid-a", "alpha", 0.2), series("uuid-b", "beta", 0.2)],
    );
    // gamma is busiest; alpha and beta tie on load and sort by name, so the
    // order is stable between polls instead of reshuffling.
    expect(overview.rows.map((row) => row.name)).toEqual(["gamma", "alpha", "beta"]);
  });

  it("counts blocked domains as running, because libvirt means waiting on I/O", () => {
    const overview = summariseVMs(
      inventory([item(BUILDER, "builder", { state: "blocked", running: "true", vcpu_count: "1" })]),
      [],
    );
    expect(overview.runningCount).toBe(1);
    expect(overview.rows[0].state).toBe("blocked");
  });

  it("does not count a paused domain as running", () => {
    const overview = summariseVMs(
      inventory([item(BUILDER, "builder", { state: "paused", running: "false", vcpu_count: "1" })]),
      [],
    );
    expect(overview.runningCount).toBe(0);
    expect(overview.totalCount).toBe(1);
  });

  it("survives an empty snapshot that arrived as a JSON null", () => {
    const overview = summariseVMs(inventory(null), []);
    expect(overview.rows).toEqual([]);
    expect(overview.runningCount).toBe(0);
    expect(overview.totalCount).toBe(0);
  });

  it("reports nothing for a host that never sent a vm inventory", () => {
    // The panel itself renders null in this case; the summary must not
    // invent rows out of the metric series alone, because a series without
    // an inventory has no state, vCPU count or memory to show.
    const overview = summariseVMs(null, [series(BUILDER, "builder", 1)]);
    expect(overview.rows).toEqual([]);
    expect(overview.totalCount).toBe(0);
  });
});
