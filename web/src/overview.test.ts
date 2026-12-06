import { describe, expect, it } from "vitest";
import type { Inventory, InventoryItem, Job, Summary } from "./api";
import { diskIOSnapshot, jobProgressRatio, latestValue, loadAverage, memoryBreakdown, sumSeries, systemIdentity, uptimeParts, memorySnapshot, newestSampleAt, packageVersions, pendingUpdateItems, splitJobs, storageSnapshot } from "./overview";

const point = (ts: string, value: number) => ({ ts, value });

const emptySummary = (): Summary => ({
  host_id: "host-a",
  generated_at: "2026-11-27T10:00:00Z",
  window_secs: 900,
  cpu: [],
  cpu_cores: [],
  temperatures: [],
  memory: [],
  memory_total_bytes: [],
  memory_available_bytes: [],
  memory_used_bytes: [],
  memory_swap_total_bytes: [],
  memory_swap_free_bytes: [],
  network_rx_bytes_per_second: [],
  network_tx_bytes_per_second: [],
  disk_read_bytes_per_second: [],
  disk_written_bytes_per_second: [],
  disk_io: [],
  uptime_seconds: [],
  load_average_1m: [],
  load_average_5m: [],
  load_average_15m: [],
  memory_cache_bytes: [],
  memory_shmem_bytes: [],
  memory_zfs_arc_bytes: [],
  public_surface: {
    ssh_failed_logins_total: [],
    ssh_failed_logins_per_minute: [],
    fail2ban_jails_total: [],
    fail2ban_banned_total: [],
    firewall_rules_total: [],
    ovh_traffic_used_ratio: [],
  },
  containers: [],
  vms: [],
  events: [],
  jobs: [],
});

const diskInventory = (items: InventoryItem[]): Inventory => ({
  host_id: "host-a",
  kind: "disk",
  reported_at: "2026-11-27T10:00:00Z",
  schema: 1,
  items,
});

const job = (overrides: Partial<Job>): Job => ({
  id: "job-1",
  job_name: "backup",
  host_id: "host-a",
  started_at: "2026-11-27T09:00:00Z",
  finished_at: "2026-11-27T09:05:00Z",
  duration_seconds: 300,
  status: "success",
  exit_code: 0,
  ...overrides,
});

describe("latestValue", () => {
  it("reads the newest sample regardless of array order", () => {
    expect(latestValue([point("2026-11-27T10:00:10Z", 2), point("2026-11-27T10:00:00Z", 1)])).toBe(2);
  });

  it("returns null rather than zero for an empty series", () => {
    expect(latestValue([])).toBeNull();
  });

  it("skips a non-finite sample instead of propagating NaN", () => {
    expect(latestValue([point("2026-11-27T10:00:00Z", 1), point("2026-11-27T10:00:10Z", Number.NaN)])).toBe(1);
  });
});

describe("memorySnapshot", () => {
  it("prefers the hub's own used ratio over dividing bytes again", () => {
    const summary = emptySummary();
    summary.memory = [point("2026-11-27T10:00:00Z", 0.42)];
    summary.memory_used_bytes = [point("2026-11-27T10:00:00Z", 900)];
    summary.memory_total_bytes = [point("2026-11-27T10:00:00Z", 1000)];
    expect(memorySnapshot(summary).usedRatio).toBe(0.42);
  });

  it("falls back to the division when no ratio series arrived", () => {
    const summary = emptySummary();
    summary.memory_used_bytes = [point("2026-11-27T10:00:00Z", 250)];
    summary.memory_total_bytes = [point("2026-11-27T10:00:00Z", 1000)];
    expect(memorySnapshot(summary).usedRatio).toBe(0.25);
  });

  it("derives swap in use only when both halves arrived", () => {
    const summary = emptySummary();
    summary.memory_swap_total_bytes = [point("2026-11-27T10:00:00Z", 1000)];
    expect(memorySnapshot(summary).swapUsedBytes).toBeNull();
    summary.memory_swap_free_bytes = [point("2026-11-27T10:00:00Z", 600)];
    expect(memorySnapshot(summary).swapUsedBytes).toBe(400);
  });

  it("reports no memory at all as absent, never as zero", () => {
    const snapshot = memorySnapshot(emptySummary());
    expect(snapshot.usedRatio).toBeNull();
    expect(snapshot.usedBytes).toBeNull();
    expect(snapshot.swapTotalBytes).toBeNull();
  });
});

describe("storageSnapshot", () => {
  it("counts a device with no SMART verdict apart from a passing one", () => {
    const snapshot = storageSnapshot(diskInventory([
      { id: "/", name: "/", attrs: { device: "/dev/sda1", smart_status: "passed", capacity_bytes: "1000", used_bytes: "500" } },
      { id: "/srv", name: "/srv", attrs: { device: "/dev/sdb1", capacity_bytes: "1000", used_bytes: "100" } },
    ]));
    expect(snapshot.deviceCount).toBe(2);
    expect(snapshot.smart).toEqual({ passed: 1, failed: 0 });
    expect(snapshot.smartUnreported).toBe(1);
  });

  it("sums capacity once per device, not once per mountpoint", () => {
    const snapshot = storageSnapshot(diskInventory([
      { id: "/", name: "/", attrs: { device: "/dev/sda1", capacity_bytes: "1000", used_bytes: "400" } },
      { id: "/tmp", name: "/tmp", attrs: { device: "/dev/sda1", capacity_bytes: "1000", used_bytes: "400" } },
    ]));
    expect(snapshot.usage?.capacity).toBe(1000);
  });

  it("has no usage and no devices when the inventory never arrived", () => {
    const snapshot = storageSnapshot(null);
    expect(snapshot.usage).toBeNull();
    expect(snapshot.deviceCount).toBe(0);
  });
});

describe("pendingUpdateItems", () => {
  it("excludes the action-capability item and backports candidates", () => {
    const inventory: Inventory = {
      host_id: "host-a",
      kind: "package_update",
      reported_at: "2026-11-27T10:00:00Z",
      schema: 1,
      items: [
        { id: "package-actions", name: "package-actions", attrs: { apply_pending_package_updates: "true" } },
        { id: "curl", name: "curl", attrs: { installed_version: "8.5.0", candidate_version: "8.6.0" } },
        { id: "nginx", name: "nginx", attrs: { candidate_automatic: "false", candidate_version: "1.27" } },
      ],
    };
    expect(pendingUpdateItems(inventory).map((item) => item.id)).toEqual(["curl"]);
  });

  it("reports nothing for an inventory that never arrived", () => {
    expect(pendingUpdateItems(null)).toEqual([]);
  });
});

describe("packageVersions", () => {
  it("rejects a blank version rather than showing an empty cell", () => {
    expect(packageVersions({ id: "curl", name: "curl", attrs: { installed_version: "  ", candidate_version: "8.6.0" } })).toEqual({
      installed: null,
      candidate: "8.6.0",
      source: null,
    });
  });
});

describe("jobProgressRatio", () => {
  it("uses a reported total when the extractor published one", () => {
    expect(jobProgressRatio(job({ stats: { bytes_transferred: 500, bytes_total: 1000 } }))).toBe(0.5);
  });

  it("accepts the figures as strings, the way JSON stats often arrive", () => {
    expect(jobProgressRatio(job({ stats: { files_transferred: "3", files_total: "4" } }))).toBe(0.75);
  });

  it("refuses to guess a ratio from work already done", () => {
    // files_checked counts what was inspected, not what remains.
    expect(jobProgressRatio(job({ stats: { files_transferred: 20, files_checked: 100 } }))).toBeNull();
  });

  it("has no ratio without stats, and none from a zero total", () => {
    expect(jobProgressRatio(job({}))).toBeNull();
    expect(jobProgressRatio(job({ stats: { bytes_transferred: 0, bytes_total: 0 } }))).toBeNull();
  });

  it("clamps a tool that overshoots its own total", () => {
    expect(jobProgressRatio(job({ stats: { bytes_transferred: 1500, bytes_total: 1000 } }))).toBe(1);
  });
});

describe("splitJobs", () => {
  it("separates the run in progress from the finished history", () => {
    const running = job({ id: "job-running", status: "running", finished_at: "0001-01-01T00:00:00Z" });
    const done = job({ id: "job-done" });
    const { running: live, finished } = splitJobs([done, running]);
    expect(live.map((entry) => entry.id)).toEqual(["job-running"]);
    expect(finished.map((entry) => entry.id)).toEqual(["job-done"]);
  });
});

// The liveness indicator's whole value is that it cannot be faked by a hub
// that is still answering. These tests are the contract behind that claim.
describe("newestSampleAt", () => {
  it("ignores generated_at and ages a real sample instead", () => {
    const summary = emptySummary();
    summary.generated_at = new Date().toISOString();
    summary.cpu = [point("2026-11-27T09:55:00Z", 0.4), point("2026-11-27T09:58:00Z", 0.5)];

    // The hub stamped the response "now"; the newest thing the agent
    // actually reported is three minutes older than that. Returning
    // generated_at here is what let a dead agent read as fresh.
    expect(newestSampleAt(summary)).toBe("2026-11-27T09:58:00Z");
  });

  it("takes the newest point across every polled series, not only CPU", () => {
    const summary = emptySummary();
    summary.cpu = [point("2026-11-27T09:50:00Z", 0.4)];
    summary.memory_used_bytes = [point("2026-11-27T09:52:00Z", 1024)];
    summary.temperatures = [{ chip: "coretemp", sensor: "Package id 0", points: [point("2026-11-27T09:59:00Z", 41)] }];
    summary.network_rx_bytes_per_second = [point("2026-11-27T09:51:00Z", 10)];

    // Which series exist depends on the collectors enabled on that host, so
    // a CPU-only rule would call a host with temperatures but no CPU series
    // silent.
    expect(newestSampleAt(summary)).toBe("2026-11-27T09:59:00Z");
  });

  it("reports no sample at all rather than a sample of zero age", () => {
    const summary = emptySummary();
    summary.generated_at = new Date().toISOString();

    // A summary the hub built but the agent never filled. Null is what the
    // host bar renders as "no samples yet"; any string here would be an age.
    expect(newestSampleAt(summary)).toBeNull();
    expect(newestSampleAt(null)).toBeNull();
  });

  it("is stable across polls that bring no new sample", () => {
    const first = emptySummary();
    first.generated_at = "2026-11-27T10:00:00Z";
    first.cpu = [point("2026-11-27T09:58:00Z", 0.5)];

    const second = emptySummary();
    second.generated_at = "2026-11-27T10:00:10Z";
    second.cpu = [point("2026-11-27T09:58:00Z", 0.5)];

    // Two consecutive polls of a silent host. The value has to be identical,
    // because it is the pulse dot's React key: a key that moved here would
    // remount the dot and beat over a host that reported nothing.
    expect(newestSampleAt(second)).toBe(newestSampleAt(first));
  });

  it("discards an unparseable timestamp instead of aging it", () => {
    const summary = emptySummary();
    summary.cpu = [point("not-a-date", 0.5), point("2026-11-27T09:58:00Z", 0.6)];

    expect(newestSampleAt(summary)).toBe("2026-11-27T09:58:00Z");
  });
});

describe("host vitals readouts", () => {
  const at = "2026-11-27T10:00:10Z";

  it("reads disk I/O as null until reported and keeps a measured zero", () => {
    expect(diskIOSnapshot(emptySummary())).toEqual({
      readBytesPerSecond: null,
      writtenBytesPerSecond: null,
      totalBytesPerSecond: null,
      busiest: null,
      deviceCount: 0,
    });
    const idle = emptySummary();
    idle.disk_read_bytes_per_second = [point(at, 0)];
    idle.disk_written_bytes_per_second = [point(at, 0)];
    expect(diskIOSnapshot(idle).totalBytesPerSecond).toBe(0);
    const half = emptySummary();
    half.disk_read_bytes_per_second = [point(at, 5)];
    expect(diskIOSnapshot(half).totalBytesPerSecond).toBeNull();
  });

  it("sums the two series only where both have a point", () => {
    expect(sumSeries([point("a", 1), point("b", 2)], [point("b", 10), point("c", 3)])).toEqual([point("b", 12)]);
  });

  it("splits uptime and keeps zero distinct from absent", () => {
    expect(uptimeParts(emptySummary())).toBeNull();
    const s = emptySummary();
    s.uptime_seconds = [point(at, 12 * 86400 + 3 * 3600 + 4 * 60 + 9)];
    expect(uptimeParts(s)).toEqual({ days: 12, hours: 3, minutes: 4 });
    s.uptime_seconds = [point(at, 0)];
    expect(uptimeParts(s)).toEqual({ days: 0, hours: 0, minutes: 0 });
  });

  it("needs all three load windows", () => {
    const s = emptySummary();
    s.load_average_1m = [point(at, 1)];
    s.load_average_5m = [point(at, 2)];
    expect(loadAverage(s)).toBeNull();
    s.load_average_15m = [point(at, 3)];
    expect(loadAverage(s)).toEqual({ one: 1, five: 2, fifteen: 3 });
  });

  it("builds the OS label from the inventory with the right fallbacks", () => {
    const inv = (attrs: Record<string, string>): Inventory => ({
      host_id: "host-a",
      kind: "hardware_identity",
      reported_at: at,
      schema: 1,
      items: [{ id: "system", name: "system", attrs }],
    });
    expect(systemIdentity(null)).toEqual({ os: null, kernel: null });
    expect(systemIdentity(inv({ os_pretty_name: "Debian GNU/Linux 12 (bookworm)", kernel_release: "6.1.0" }))).toEqual({
      os: "Debian GNU/Linux 12 (bookworm)",
      kernel: "6.1.0",
    });
    expect(systemIdentity(inv({ os_name: "Unraid", os_version: "7.0.1" })).os).toBe("Unraid 7.0.1");
    expect(systemIdentity(inv({ os_name: "Alpine Linux" })).os).toBe("Alpine Linux");
    expect(systemIdentity(inv({ os_name: "  " }))).toEqual({ os: null, kernel: null });
  });

  describe("memoryBreakdown", () => {
    const withMemory = (total: number, available: number) => {
      const s = emptySummary();
      s.memory_total_bytes = [point(at, total)];
      s.memory_available_bytes = [point(at, available)];
      return s;
    };

    it("is null when total or available is unreported", () => {
      expect(memoryBreakdown(emptySummary())).toBeNull();
    });

    it("falls back to used and available when no cache split is reported", () => {
      expect(memoryBreakdown(withMemory(1000, 600))).toEqual({
        totalBytes: 1000,
        usedBytes: 400,
        zfsArcBytes: null,
        cacheBytes: null,
        freeBytes: 600,
        cacheReported: false,
      });
    });

    it("carves cache out of available so the segments add up to the total", () => {
      const s = withMemory(1000, 600);
      s.memory_cache_bytes = [point(at, 250)];
      const b = memoryBreakdown(s)!;
      expect(b.usedBytes + b.cacheBytes! + b.freeBytes).toBe(1000);
      expect(b).toMatchObject({ usedBytes: 400, cacheBytes: 250, freeBytes: 350, cacheReported: true });
    });

    it("carves the ZFS ARC out of used and clamps both carves", () => {
      const s = withMemory(1000, 600);
      s.memory_zfs_arc_bytes = [point(at, 100)];
      s.memory_cache_bytes = [point(at, 9999)];
      const b = memoryBreakdown(s)!;
      expect(b.usedBytes).toBe(300);
      expect(b.zfsArcBytes).toBe(100);
      expect(b.cacheBytes).toBe(600);
      expect(b.freeBytes).toBe(0);
      s.memory_zfs_arc_bytes = [point(at, 5000)];
      expect(memoryBreakdown(s)!.usedBytes).toBe(0);
    });

    it("keeps a measured zero cache distinct from an absent one", () => {
      const s = withMemory(1000, 600);
      s.memory_cache_bytes = [point(at, 0)];
      expect(memoryBreakdown(s)).toMatchObject({ cacheBytes: 0, cacheReported: true });
    });
  });
});
