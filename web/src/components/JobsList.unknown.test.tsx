import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import type { Job } from "../api";
import { en } from "../i18n/locales/en";
import { es } from "../i18n/locales/es";
import JobsList from "./JobsList";
import ScheduledJobsPanel from "./ScheduledJobsPanel";

const locale = vi.hoisted(() => ({ value: "en" }));
vi.mock("../i18n", async () => {
  const { en } = await import("../i18n/locales/en");
  const { es } = await import("../i18n/locales/es");
  return { useTranslation: () => ({ t: locale.value === "en" ? en : es, intlTag: locale.value }) };
});

// The JSON a hub serves for a run whose result is unknown (ADR-0034): no
// exit_code, and no finished_at or duration when the end was not observed.
const unknownRun = (overrides: Partial<Job> = {}): Job => ({
  id: "run-unknown",
  job_name: "copia-fotos-nocturna",
  host_id: "host-a",
  started_at: "2026-12-30T03:00:00Z",
  status: "unknown",
  trigger: "unraid-user-scripts",
  ...overrides,
});

describe.each([
  ["en", en, "finished, result unknown", "Exit "],
  ["es", es, "terminado, resultado desconocido", "Salida "],
] as const)("a run with an unknown result in %s", (lang, dict, label, exitPrefix) => {
  it("says finished, result unknown, with no exit line and no success or failure styling", () => {
    locale.value = lang;
    const html = renderToStaticMarkup(<JobsList jobs={[unknownRun()]} />);
    expect(dict.jobStatus.unknown).toBe(label);
    expect(html).toContain(label);
    expect(html).toContain("job-status--unknown");
    expect(html).not.toContain("job-status--success");
    expect(html).not.toContain("job-status--failed");
    expect(html).not.toContain(exitPrefix);
    expect(html).not.toContain(">0 s<");
    expect(html).toContain(dict.jobDurationUnknown);
    expect(html).toContain(dict.jobResultUnknownDetail);
    // The run is finished: it is a history row, not the pinned running card.
    expect(html).not.toContain("job-running");
  });

  it("shows the end and the duration when they were observed, still without an exit line", () => {
    locale.value = lang;
    const html = renderToStaticMarkup(<JobsList jobs={[unknownRun({ finished_at: "2026-12-30T03:05:00Z", duration_seconds: 300 })]} />);
    expect(html).toContain('class="job-row-duration">300 s<');
    expect(html).not.toContain(exitPrefix);
  });

  it("marks an approximate end and omits the exit line of a killed run without an exit code", () => {
    locale.value = lang;
    const html = renderToStaticMarkup(<JobsList jobs={[unknownRun({ status: "killed", finished_at: "2026-12-30T03:05:00Z", duration_seconds: 300, finished_at_approximate: true })]} />);
    expect(html).toContain(dict.jobFinishedApproximate);
    expect(html).not.toContain(exitPrefix);
  });

  it("keeps the exit line of a run whose exit code is known, including 0", () => {
    locale.value = lang;
    const html = renderToStaticMarkup(<JobsList jobs={[unknownRun({ status: "success", exit_code: 0, finished_at: "2026-12-30T03:05:00Z", duration_seconds: 300 })]} />);
    expect(html).toContain(`${exitPrefix}0`);
  });

  it("lists an unknown last result in the scheduled jobs panel without counting it as failed", () => {
    locale.value = lang;
    const html = renderToStaticMarkup(<ScheduledJobsPanel now={Date.parse("2026-12-30T12:00:00Z")} evaluations={[
      { job: "copia-fotos-nocturna", state: "on_time", last_status: "unknown", last_started_at: "2026-12-30T03:00:00Z", every_seconds: 86400, grace_seconds: 7200 },
    ]} />);
    expect(html).toContain(dict.scheduleLastResult.unknown);
    expect(html).toContain("job-status--unknown");
    expect(html).toContain(dict.scheduleSummary(1, 0, 0, 0));
  });
});
