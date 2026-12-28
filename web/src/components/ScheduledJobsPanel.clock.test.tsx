import { act, create } from "react-test-renderer";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LocaleProvider } from "../i18n";
import ScheduledJobsPanel from "./ScheduledJobsPanel";
import type { ScheduledJobEvaluation } from "../api";

const start = Date.parse("2026-12-01T12:00:00Z");
const job: ScheduledJobEvaluation = {
  job: "backup", state: "on_time", last_started_at: "2026-12-01T11:00:00Z",
};
const panel = (evaluations: ScheduledJobEvaluation[]) =>
  <LocaleProvider><ScheduledJobsPanel evaluations={evaluations} /></LocaleProvider>;

afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });

describe("scheduled job clock", () => {
  it("advances ages when a summary refreshes with no running job", () => {
    vi.useFakeTimers();
    vi.setSystemTime(start);
    vi.stubGlobal("window", globalThis);
    vi.stubGlobal("document", { documentElement: { lang: "" } });
    let tree: ReturnType<typeof create>;
    act(() => { tree = create(panel([job])); });
    expect(JSON.stringify(tree!.toJSON())).toContain("hace 1 hora");
    act(() => { vi.advanceTimersByTime(3_600_000); tree!.update(panel([{ ...job }])); });
    expect(JSON.stringify(tree!.toJSON())).toContain("hace 2 horas");
    act(() => tree!.unmount());
  });

  it("ticks each second while a non-stale job is running", () => {
    vi.useFakeTimers();
    vi.setSystemTime(start);
    vi.stubGlobal("window", globalThis);
    vi.stubGlobal("document", { documentElement: { lang: "" } });
    let tree: ReturnType<typeof create>;
    act(() => { tree = create(panel([{ ...job, state: "running", running_since: "2026-12-01T11:59:50Z" }])); });
    expect(JSON.stringify(tree!.toJSON())).toContain("hace 10 segundos");
    act(() => { vi.advanceTimersByTime(1000); });
    expect(JSON.stringify(tree!.toJSON())).toContain("hace 11 segundos");
    act(() => tree!.unmount());
  });

  it("does not present a stale running duration as live", () => {
    vi.useFakeTimers();
    vi.setSystemTime(start);
    vi.stubGlobal("window", globalThis);
    vi.stubGlobal("document", { documentElement: { lang: "" } });
    let tree: ReturnType<typeof create>;
    act(() => { tree = create(panel([{ ...job, state: "running", stale: true, running_since: "2026-12-01T11:59:50Z" }])); });
    const before = JSON.stringify(tree!.toJSON());
    expect(before).toContain("desactualizado");
    expect(before).toContain("schedule-state--none");
    expect(before).not.toContain("hace 10 segundos");
    act(() => { vi.advanceTimersByTime(1000); });
    expect(JSON.stringify(tree!.toJSON())).toBe(before);
    act(() => tree!.unmount());
  });
});
