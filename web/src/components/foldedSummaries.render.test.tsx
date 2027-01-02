import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { BitacoraEvent, ContainerSeries, Job } from "../api";
import { LocaleProvider } from "../i18n";
import { dictionaries } from "../i18n/dictionaries";
import ContainerPanel from "./ContainerPanel";
import { FoldedEventsList } from "./EventsList";
import JobsList from "./JobsList";

// The phone folds detail behind a <details>. These render with a matching
// media query so the fold is present, then check what the closed summary says.
function phone() {
  vi.stubGlobal("window", { matchMedia: () => ({ matches: true, addEventListener() {}, removeEventListener() {} }) });
}
afterEach(() => vi.unstubAllGlobals());

const summaryOf = (html: string) => /<summary>(.*?)<\/summary>/.exec(html)?.[1] ?? null;

const job = (id: string, status: Job["status"], minute: number): Job => ({
  id,
  job_name: `job-${id}`,
  host_id: "host-a",
  started_at: `2026-11-27T09:0${minute}:00Z`,
  finished_at: `2026-11-27T09:0${minute}:30Z`,
  duration_seconds: 30,
  status,
  exit_code: status === "success" ? 0 : 1,
});

const renderJobs = (jobs: Job[]) => renderToStaticMarkup(<LocaleProvider><JobsList jobs={jobs} /></LocaleProvider>);

describe("folded jobs summary", () => {
  it("surfaces a failed run hidden behind a newer success", () => {
    phone();
    const summary = summaryOf(renderJobs([job("3", "success", 3), job("2", "failed", 2), job("1", "success", 1)]));
    expect(summary).toBe(dictionaries.es.narrowJobsHistorySummary(3, 1, 2));
    expect(summary).toContain("1 sin éxito");
  });

  it("says everything succeeded only when it did", () => {
    phone();
    expect(summaryOf(renderJobs([job("2", "success", 2), job("1", "success", 1)]))).toBe(dictionaries.es.narrowJobsHistorySummary(2, 0, 2));
    expect(dictionaries.es.narrowJobsHistorySummary(2, 0, 2)).toContain("todas correctas");
    expect(dictionaries.en.narrowJobsHistorySummary(2, 0, 2)).toContain("all succeeded");
    // A status the summary cannot classify is neither success nor failure.
    expect(dictionaries.en.narrowJobsHistorySummary(2, 0, 1)).not.toContain("all succeeded");
  });

  // Owner answer 8 of ADR-0034 only spares a run of a discovered script
  // (review of PR #206, S1): the fold is told which jobs those are.
  it("spares a manual abort only for a discovered script", () => {
    phone();
    const aborted = { ...job("2", "killed", 2), trigger: "unraid-user-scripts" };
    const jobs = [job("3", "success", 3), aborted, job("1", "success", 1)];
    const discovered = renderToStaticMarkup(<LocaleProvider><JobsList jobs={jobs} discoveredScripts={new Set(["job-2"])} /></LocaleProvider>);
    expect(summaryOf(discovered)).toBe(dictionaries.es.narrowJobsHistorySummary(3, 0, 2));
    expect(summaryOf(renderJobs(jobs))).toBe(dictionaries.es.narrowJobsHistorySummary(3, 1, 2));
  });

  it("states the problem count in both locales", () => {
    expect(dictionaries.en.narrowJobsHistorySummary(5, 1, 4)).toBe("5 earlier runs · 1 unsuccessful");
  });
});

const event = (id: string, severity: BitacoraEvent["severity"], minute: number): BitacoraEvent => ({
  id,
  ts: `2026-11-27T09:${String(minute).padStart(2, "0")}:00Z`,
  host_id: "host-a",
  source: "journald",
  type: "t",
  severity,
  title: `title-${id}`,
});

const renderEvents = (events: BitacoraEvent[], maxRows?: number) =>
  renderToStaticMarkup(<LocaleProvider><FoldedEventsList events={events} maxRows={maxRows} /></LocaleProvider>);

describe("folded events summary", () => {
  it("surfaces an older error when the newest event is info", () => {
    phone();
    const summary = summaryOf(renderEvents([event("1", "error", 1), event("2", "warn", 2), event("3", "info", 3)]));
    expect(summary).toBe(dictionaries.es.narrowEventsListSummary(3, 1, 1));
    expect(summary).toContain("1 error");
    expect(summary).toContain("1 advertencia");
  });

  it("counts only the events the overview lists", () => {
    phone();
    const summary = summaryOf(renderEvents([event("1", "error", 1), event("2", "info", 2), event("3", "info", 3)], 2));
    expect(summary).toBe(dictionaries.es.narrowEventsListSummary(2, 0, 0));
  });

  it("adds no error or warning clause when there are none", () => {
    expect(dictionaries.en.narrowEventsListSummary(12, 0, 0)).toBe("12 events");
    expect(dictionaries.en.narrowEventsListSummary(12, 2, 1)).toBe("12 events · 2 errors · 1 warning");
  });

  it("renders the empty state, not a fold, for zero events", () => {
    phone();
    const html = renderEvents([]);
    expect(html).not.toContain("<details");
    expect(html).not.toContain("<summary");
    expect(html).toContain("events-empty");
  });
});

const series = (name: string, ts: string): ContainerSeries => ({
  container_id: name.padEnd(12, "0"),
  container_name: name,
  cpu_cores_used: [{ ts, value: 0.1 }],
  memory_bytes: [{ ts, value: 100 }],
});

const renderContainers = (containers: ContainerSeries[]) =>
  renderToStaticMarkup(<LocaleProvider><ContainerPanel containers={containers} formatBytes={(n) => `${n} B`} /></LocaleProvider>);

describe("containers header", () => {
  it("does not infer lifecycle counts from telemetry alone", () => {
    phone();
    const html = renderContainers([
      series("a", "2026-11-27T09:01:00Z"),
      series("b", "2026-11-27T09:01:00Z"),
      series("old", "2026-11-27T09:00:00Z"),
    ]);
    expect(html).not.toContain(dictionaries.es.containersActiveCount(2));
    expect(html).not.toContain(dictionaries.es.containersStoppedCount(1));
    expect(html).toContain(dictionaries.es.containersStateUnavailable);
  });

  it("never prints a zero stopped count", () => {
    phone();
    const html = renderContainers([series("a", "2026-11-27T09:01:00Z")]);
    expect(html).not.toContain("0 parados");
    expect(html).not.toContain("container-panel-stopped");
    expect(dictionaries.en.containersStoppedCount(2)).toBe("2 stopped");
  });
});
