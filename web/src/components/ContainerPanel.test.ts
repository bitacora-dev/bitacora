import { describe, expect, it } from "vitest";
import type { ContainerSeries, Inventory } from "../api";
import { containerStateIsStale, defaultContainerPanelPreferences, livenessOf, readContainerPanelChoice, readContainerPanelPreferences, readContainerStates, summariseContainers } from "./ContainerPanel";

function container(name: string, cpu: [string, number][], memory: [string, number][]): ContainerSeries {
  return {
    container_id: name.slice(0, 12).padEnd(12, "0"),
    container_name: name,
    cpu_cores_used: cpu.map(([ts, value]) => ({ ts, value })),
    memory_bytes: memory.map(([ts, value]) => ({ ts, value })),
  };
}

const T1 = "2026-09-21T10:00:30.000Z";
const T2 = "2026-09-21T10:01:00.000Z";

describe("summariseContainers", () => {
  it("keeps one row per container instead of merging them into a single reading", () => {
    const { rows } = summariseContainers([
      container("postgres", [[T1, 0.5], [T2, 0.6]], [[T1, 500], [T2, 520]]),
      container("traefik", [[T1, 0.1], [T2, 0.05]], [[T1, 60], [T2, 61]]),
    ]);

    expect(rows).toHaveLength(2);
    expect(rows.map((row) => row.container.container_name)).toEqual(["postgres", "traefik"]);
    expect(rows.map((row) => row.cpuCoresUsed)).toEqual([0.6, 0.05]);
    expect(rows.map((row) => row.memoryBytes)).toEqual([520, 61]);
  });

  it("puts the busiest container first, because that is the question the panel answers", () => {
    const { rows } = summariseContainers([
      container("idle", [[T2, 0.01]], [[T2, 10]]),
      container("hungry", [[T2, 2.5]], [[T2, 4000]]),
      container("middling", [[T2, 0.4]], [[T2, 300]]),
    ]);

    expect(rows.map((row) => row.container.container_name)).toEqual(["hungry", "middling", "idle"]);
  });

  it("totals the header from the per-container rates the hub already derived", () => {
    const { activeCount, totalCPUCoresUsed, totalMemoryBytes } = summariseContainers([
      container("a", [[T2, 0.5]], [[T2, 100]]),
      container("b", [[T2, 0.25]], [[T2, 200]]),
    ]);

    expect(activeCount).toBe(2);
    expect(totalCPUCoresUsed).toBe(0.75);
    expect(totalMemoryBytes).toBe(300);
  });

  it("excludes a container that stopped reporting from the totals rather than counting it as zero", () => {
    const summary = summariseContainers([
      container("running", [[T1, 0.2], [T2, 0.3]], [[T1, 100], [T2, 110]]),
      // Stopped after T1: it has no sample in the most recent cycle at all.
      container("stopped", [[T1, 1.5]], [[T1, 900]]),
    ]);

    const [running, stopped] = summary.rows;
    expect(running.container.container_name).toBe("running");
    expect(running.active).toBe(true);
    expect(stopped.container.container_name).toBe("stopped");
    expect(stopped.active).toBe(false);

    expect(summary.activeCount).toBe(1);
    // 0.3, not 1.8: the stopped container's last known rate is history, and it
    // is not zero either — it is simply no longer part of "now".
    expect(summary.totalCPUCoresUsed).toBe(0.3);
    expect(summary.totalMemoryBytes).toBe(110);
  });

  it("sorts a stopped container below every running one whatever its last rate was", () => {
    const { rows } = summariseContainers([
      container("stopped-but-was-busy", [[T1, 9]], [[T1, 9000]]),
      container("running-and-quiet", [[T2, 0.01]], [[T2, 10]]),
    ]);

    expect(rows.map((row) => row.container.container_name)).toEqual(["running-and-quiet", "stopped-but-was-busy"]);
  });

  it("reports a just-started container as active with no rate yet, not as idle at zero", () => {
    // One counter sample cannot be differentiated, so the hub sends no rate
    // point; memory, a gauge, arrives immediately.
    const { rows, activeCount, totalCPUCoresUsed } = summariseContainers([
      container("running", [[T1, 0.2], [T2, 0.3]], [[T1, 100], [T2, 110]]),
      container("just-started", [], [[T2, 50]]),
    ]);

    const started = rows.find((row) => row.container.container_name === "just-started");
    expect(started?.active).toBe(true);
    expect(started?.cpuCoresUsed).toBeNull();
    expect(activeCount).toBe(2);
    expect(totalCPUCoresUsed).toBe(0.3);
  });

  it("answers a host with no containers with nothing to show, not with zeroes", () => {
    const summary = summariseContainers([]);

    expect(summary.rows).toEqual([]);
    expect(summary.activeCount).toBe(0);
    expect(summary.totalCPUCoresUsed).toBeNull();
    expect(summary.totalMemoryBytes).toBeNull();
  });

  it("scales the meters against a full core and the largest container in view", () => {
    const quiet = summariseContainers([container("a", [[T2, 0.25]], [[T2, 100]])]);
    // Nothing reaches a core, so the meter still reads against one whole core
    // rather than making a quarter-core container look saturated.
    expect(quiet.cpuMeterCeiling).toBe(1);
    expect(quiet.memoryMeterCeiling).toBe(100);

    const busy = summariseContainers([
      container("a", [[T2, 3.5]], [[T2, 100]]),
      container("b", [[T2, 0.25]], [[T2, 900]]),
    ]);
    expect(busy.cpuMeterCeiling).toBe(3.5);
    expect(busy.memoryMeterCeiling).toBe(900);
  });

  it("ignores malformed samples instead of rendering NaN", () => {
    const { rows, totalCPUCoresUsed } = summariseContainers([
      container("broken", [[T2, Number.NaN]], [["not-a-date", 10]]),
      container("fine", [[T2, 0.5]], [[T2, 20]]),
    ]);

    const broken = rows.find((row) => row.container.container_name === "broken");
    expect(broken?.cpuCoresUsed).toBeNull();
    expect(broken?.memoryBytes).toBeNull();
    expect(totalCPUCoresUsed).toBe(0.5);
  });
});

describe("readContainerPanelPreferences", () => {
  it("starts expanded, because the dense overview must answer before a click", () => {
    const storage = { getItem: () => null } as unknown as Storage;
    expect(readContainerPanelPreferences(storage)).toEqual({ expanded: true });
  });

  it("falls back to expanded when stored preferences are malformed", () => {
    const storage = { getItem: () => "not-json" } as unknown as Storage;
    expect(readContainerPanelPreferences(storage)).toEqual({ expanded: true });
  });

  it("restores an operator's collapsed choice", () => {
    const storage = { getItem: () => JSON.stringify({ expanded: false }) } as unknown as Storage;
    expect(readContainerPanelPreferences(storage)).toEqual({ expanded: false });
  });

  // ADR-0014's consequence: on a phone the per-container breakdown is detail,
  // and printing it by default is several screens of a page meant to be read
  // on one. The header totals stay, so the folded panel still answers.
  it("starts collapsed on a phone and expanded on a desktop", () => {
    expect(defaultContainerPanelPreferences(true)).toEqual({ expanded: false });
    expect(defaultContainerPanelPreferences(false)).toEqual({ expanded: true });

    const storage = { getItem: () => null } as unknown as Storage;
    expect(readContainerPanelPreferences(storage, true)).toEqual({ expanded: false });
    expect(readContainerPanelPreferences(storage, false)).toEqual({ expanded: true });
  });

  // The viewport default must never be written to storage as if the operator
  // had chosen it: one visit on a phone would then fold the desktop forever.
  it("separates an operator's own choice from the viewport default", () => {
    expect(readContainerPanelChoice({ getItem: () => null } as unknown as Storage)).toBeNull();
    expect(readContainerPanelChoice({ getItem: () => "not-json" } as unknown as Storage)).toBeNull();
    expect(readContainerPanelChoice({ getItem: () => JSON.stringify({}) } as unknown as Storage)).toBeNull();
    expect(readContainerPanelChoice({ getItem: () => JSON.stringify({ expanded: false }) } as unknown as Storage)).toBe(false);
    expect(readContainerPanelChoice({ getItem: () => JSON.stringify({ expanded: true }) } as unknown as Storage)).toBe(true);
  });
});

// --- container state, from the "docker_container" inventory -------------

function stateInventory(items: [string, Record<string, string>][]): Inventory {
  return {
    host_id: "host-1",
    kind: "docker_container",
    reported_at: T2,
    schema: 1,
    // Mirrors the real agent (docker.go inventoryItem): the Docker name
    // travels in InventoryItem.Name, never in attrs.
    items: items.map(([id, { name, ...attrs }]) => ({ id, name: name ?? id, attrs })),
  };
}

const shortID = (name: string) => name.slice(0, 12).padEnd(12, "0");

describe("readContainerStates", () => {
  it("indexes by the same short id the metrics are labelled with", () => {
    const states = readContainerStates(stateInventory([
      [shortID("web"), { name: "web", state: "running", health: "healthy", image: "nginx:1.25", status: "Up 3 hours", started_at: T1 }],
    ]));

    const web = states.get(shortID("web"));
    expect(web?.state).toBe("running");
    expect(web?.health).toBe("healthy");
    expect(web?.image).toBe("nginx:1.25");
    expect(web?.status).toBe("Up 3 hours");
    expect(web?.startedAt).toBe(T1);
  });

  // The hub answers 404 for a kind nobody reported, which api.ts turns
  // into null. That is "no proxy deployed", and it must not become a
  // claim about anything.
  it("turns a missing inventory into an empty map, not into a default state", () => {
    expect(readContainerStates(null).size).toBe(0);
  });

  it("reports an absent attr as null rather than as an empty string", () => {
    const states = readContainerStates(stateInventory([[shortID("web"), { name: "web", state: "running" }]]));
    const web = states.get(shortID("web"));
    expect(web?.health).toBeNull();
    expect(web?.image).toBeNull();
    expect(web?.startedAt).toBeNull();
  });
});

describe("livenessOf", () => {
  it("separates serving, held and finished", () => {
    expect(livenessOf("running")).toBe("running");
    expect(livenessOf("restarting")).toBe("running");
    expect(livenessOf("paused")).toBe("paused");
    expect(livenessOf("exited")).toBe("stopped");
    expect(livenessOf("dead")).toBe("stopped");
    expect(livenessOf("created")).toBe("stopped");
    expect(livenessOf("removing")).toBe("stopped");
  });

  // Nobody said, and a newer Docker's word we do not know, are both
  // "unreported": guessing either way would be the panel inventing an
  // answer it does not have.
  it("treats silence and an unknown word as unreported, never as running", () => {
    expect(livenessOf(null)).toBe("unreported");
    expect(livenessOf("")).toBe("unreported");
    expect(livenessOf("something_a_future_docker_reports")).toBe("unreported");
  });
});

describe("summariseContainers with reported state", () => {
  // The whole point of the change. A stopped container has no cgroup
  // scope, so it has no series at all — before this it was simply absent.
  it("lists a stopped container that has no series whatsoever", () => {
    const summary = summariseContainers(
      [container("web", [[T2, 0.3]], [[T2, 110]])],
      readContainerStates(stateInventory([
        [shortID("web"), { name: "web", state: "running" }],
        [shortID("backup"), { name: "backup", state: "exited", status: "Exited (0) 2 days ago" }],
      ])),
    );

    expect(summary.rows).toHaveLength(2);
    const backup = summary.rows.find((row) => row.container.container_id === shortID("backup"));
    expect(backup).toBeDefined();
    // A stopped container has no series to name it: the inventory name wins
    // over the 12-character id.
    expect(backup?.container.container_name).toBe("backup");
    expect(backup?.liveness).toBe("stopped");
    expect(backup?.cpuCoresUsed).toBeNull();
    expect(backup?.memoryBytes).toBeNull();
  });

  it("counts restarting and unhealthy apart from running", () => {
    const summary = summariseContainers(
      [],
      readContainerStates(stateInventory([
        [shortID("ok"), { name: "ok", state: "running", health: "healthy" }],
        [shortID("sick"), { name: "sick", state: "running", health: "unhealthy" }],
        [shortID("loop"), { name: "loop", state: "restarting" }],
        [shortID("plain"), { name: "plain", state: "running" }],
      ])),
    );

    expect(summary.runningCount).toBe(3);
    expect(summary.restartingCount).toBe(1);
    expect(summary.unhealthyCount).toBe(1);
    // No healthcheck is neither healthy nor unhealthy.
    expect(summary.rows.find((row) => row.container.container_name === "plain")?.report?.health).toBeNull();
  });

  it("counts the header from the same liveness the cells render", () => {
    const summary = summariseContainers(
      [container("web", [[T2, 0.3]], [[T2, 110]]), container("db", [[T2, 0.1]], [[T2, 50]])],
      readContainerStates(stateInventory([
        [shortID("web"), { name: "web", state: "running" }],
        [shortID("db"), { name: "db", state: "paused" }],
        [shortID("backup"), { name: "backup", state: "exited" }],
        [shortID("old"), { name: "old", state: "dead" }],
      ])),
    );

    expect(summary.stateReported).toBe(true);
    expect(summary.runningCount).toBe(1);
    expect(summary.pausedCount).toBe(1);
    expect(summary.stoppedCount).toBe(2);
    expect(summary.unreportedCount).toBe(0);
    // The counts must account for every row, or the header is telling a
    // different story from the grid under it.
    expect(summary.runningCount + summary.restartingCount + summary.pausedCount + summary.stoppedCount + summary.unreportedCount).toBe(summary.rows.length);
  });

  // A stopped container's last known numbers are history. They must not
  // reappear in a total that claims to describe right now.
  it("keeps a stopped container out of the totals", () => {
    const summary = summariseContainers(
      [container("web", [[T2, 0.3]], [[T2, 110]]), container("backup", [[T1, 9]], [[T1, 9000]])],
      readContainerStates(stateInventory([
        [shortID("web"), { name: "web", state: "running" }],
        [shortID("backup"), { name: "backup", state: "exited" }],
      ])),
    );

    expect(summary.totalCPUCoresUsed).toBe(0.3);
    expect(summary.totalMemoryBytes).toBe(110);
  });

  it("puts running above paused and both above stopped", () => {
    const summary = summariseContainers(
      [container("busy-but-stopped", [[T2, 9]], [[T2, 9000]]), container("quiet", [[T2, 0.01]], [[T2, 10]])],
      readContainerStates(stateInventory([
        [shortID("busy-but-stopped"), { name: "busy-but-stopped", state: "exited" }],
        [shortID("quiet"), { name: "quiet", state: "running" }],
        [shortID("held"), { name: "held", state: "paused" }],
      ])),
    );

    expect(summary.rows.map((row) => row.liveness)).toEqual(["running", "paused", "stopped"]);
  });

  // Docker says it is running; the agent has not sampled it yet. The
  // state is the stronger answer and the row belongs with the running.
  it("trusts the reported state over the absence of a sample", () => {
    const summary = summariseContainers(
      [],
      readContainerStates(stateInventory([[shortID("web"), { name: "web", state: "running" }]])),
    );

    expect(summary.rows[0].liveness).toBe("running");
    expect(summary.rows[0].active).toBe(false);
    expect(summary.runningCount).toBe(1);
    expect(summary.totalCPUCoresUsed).toBeNull();
  });

  it("carries unhealthy through as its own answer, separate from the state", () => {
    const summary = summariseContainers(
      [container("web", [[T2, 0.3]], [[T2, 110]])],
      readContainerStates(stateInventory([[shortID("web"), { name: "web", state: "running", health: "unhealthy" }]])),
    );

    expect(summary.rows[0].liveness).toBe("running");
    expect(summary.rows[0].report?.health).toBe("unhealthy");
  });
});

describe("summariseContainers without reported state", () => {
  // No proxy: the panel must behave exactly as it did before states
  // existed, and must not report a state for anything.
  it("reports no state and keeps the sample-based ordering", () => {
    const summary = summariseContainers([
      container("running", [[T1, 0.2], [T2, 0.3]], [[T1, 100], [T2, 110]]),
      container("quiet", [[T1, 1.5]], [[T1, 900]]),
    ]);

    expect(summary.stateReported).toBe(false);
    expect(summary.runningCount).toBe(0);
    expect(summary.stoppedCount).toBe(0);
    expect(summary.unreportedCount).toBe(2);
    expect(summary.rows.every((row) => row.report === null)).toBe(true);
    expect(summary.rows.map((row) => row.container.container_name)).toEqual(["running", "quiet"]);
    expect(summary.activeCount).toBe(1);
  });

  // A container the proxy did not mention while mentioning others is
  // still an absence of an answer, not a stopped container.
  it("marks a container missing from a reported snapshot as unreported", () => {
    const summary = summariseContainers(
      [container("web", [[T2, 0.3]], [[T2, 110]]), container("ghost", [[T2, 0.1]], [[T2, 20]])],
      readContainerStates(stateInventory([[shortID("web"), { name: "web", state: "running" }]])),
    );

    const ghost = summary.rows.find((row) => row.container.container_name === "ghost");
    expect(ghost?.liveness).toBe("unreported");
    expect(ghost?.report).toBeNull();
    expect(summary.stoppedCount).toBe(0);
  });
});

describe("containerStateIsStale", () => {
  const now = Date.parse("2026-11-27T10:00:00Z");

  it("is fresh within a few 30 s cycles and stale beyond", () => {
    expect(containerStateIsStale("2026-11-27T09:59:00Z", now)).toBe(false);
    expect(containerStateIsStale("2026-11-27T09:57:00Z", now)).toBe(true);
  });

  it("does not guess when there is no timestamp", () => {
    expect(containerStateIsStale(undefined, now)).toBe(false);
    expect(containerStateIsStale("0001-01-01T00:00:00Z", now)).toBe(false);
  });
});
