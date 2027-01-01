import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { ScheduledJobEvaluation } from "../api";
import { LocaleProvider } from "../i18n";
import { en } from "../i18n/locales/en";
import ScheduledJobsPanel from "./ScheduledJobsPanel";

const NOW = Date.parse("2026-12-01T12:00:00Z");
const HOUR = 3600;

const evaluation = (overrides: Partial<ScheduledJobEvaluation>): ScheduledJobEvaluation => ({
  job: "nightly-backup",
  state: "on_time",
  every_seconds: 24 * HOUR,
  grace_seconds: 6 * HOUR,
  last_started_at: "2026-12-01T02:00:00Z",
  last_status: "success",
  next_expected_at: "2026-12-02T02:00:00Z",
  ...overrides,
});

const render = (evaluations: ScheduledJobEvaluation[] | undefined) =>
  renderToStaticMarkup(<LocaleProvider><ScheduledJobsPanel evaluations={evaluations} now={NOW} /></LocaleProvider>);

describe("ScheduledJobsPanel", () => {
  it("is absent when the host declares no scheduled job", () => {
    expect(render([])).toBe("");
    expect(render(undefined)).toBe("");
    // Runs without a declaration alone do not make a panel either.
    expect(render([evaluation({ state: "undeclared", every_seconds: undefined, next_expected_at: undefined })])).toBe("");
  });

  it("renders an on-time job with its expected run labelled as expected", () => {
    const html = render([evaluation({})]);
    expect(html).toContain("Trabajos programados");
    expect(html).toContain("1 programada · 0 atrasadas");
    expect(html).toContain("cada 1 día");
    expect(html).toMatch(/esperada dentro de 14 horas/);
    expect(html).toContain("última correcta");
    expect(html).toContain("title=\"Ejecución esperada:");
    expect(html).not.toContain("schedule-state--overdue");
    expect(html).not.toContain("schedule-summary--attention");
  });

  it("says an overdue job in words and in red, never by colour alone", () => {
    const html = render([evaluation({ state: "overdue", overdue_seconds: 5 * 24 * HOUR, last_started_at: "2026-11-25T02:00:00Z", next_expected_at: "2026-11-26T02:00:00Z" })]);
    expect(html).toContain("atrasada 5 días");
    expect(html).toContain("schedule-state--overdue");
    expect(html).toContain("1 programada · 1 atrasada");
    expect(html).toContain("schedule-summary--attention");
  });

  it("counts a never-run job as needing attention, in words", () => {
    const html = render([evaluation({ job: "offsite", state: "never_run", last_started_at: undefined, last_status: undefined, next_expected_at: undefined })]);
    expect(html).toContain("nunca ejecutada");
    expect(html).toContain("1 programada · 0 atrasadas · 1 nunca ejecutada");
    expect(html).toContain("schedule-summary--attention");
    expect(html).toContain("sin ejecuciones conocidas");
    expect(html).not.toContain("schedule-state--overdue");
  });

  it("shows a failed last run on an on-time job without calling it overdue", () => {
    const html = render([evaluation({ last_status: "failed" })]);
    expect(html).toContain("falló la última");
    expect(html).toContain("job-status--failed");
    expect(html).toContain("0 atrasadas");
    expect(html).not.toContain("schedule-state--overdue");
  });

  it("lists runs without a declaration as such, claiming neither punctuality nor lateness", () => {
    const html = render([
      evaluation({}),
      evaluation({ job: "adhoc", state: "undeclared", every_seconds: undefined, next_expected_at: undefined }),
    ]);
    expect(html).toContain("sin programación declarada");
    expect(html).toContain("1 programada · 0 atrasadas");
  });

  it("labels a running systemd job as running, never as undeclared", () => {
    const html = render([evaluation({ source: "systemd", state: "running", every_seconds: undefined, schedule: "daily", running_since: "2026-12-01T11:50:00Z", last_status: undefined, last_started_at: "2026-12-01T11:50:00Z" })]);
    expect(html).toContain("en ejecución, inicio hace 10 minutos");
    expect(html).toContain("daily");
    expect(html).toContain("inicio hace 10 minutos");
    expect(html).not.toContain("sin programación declarada");
    expect(html).not.toContain("sin ejecuciones conocidas");
  });

  it("labels an inactive systemd timer as such, never as undeclared", () => {
    const html = render([evaluation({ source: "systemd", state: "timer_inactive", every_seconds: undefined, schedule: "weekly", next_expected_at: undefined, last_status: undefined, last_started_at: undefined })]);
    expect(html).toContain("temporizador inactivo");
    expect(html).toContain("weekly");
    expect(html).not.toContain("sin programación declarada");
  });

  it("has English labels for the systemd states", () => {
    expect(en.scheduleRunning).toBe("running");
    expect(en.scheduleRunningSince("10 minutes ago")).toBe("running, started 10 minutes ago");
    expect(en.scheduleTimerInactive).toBe("timer inactive");
  });

  it("counts and describes a failed discovered run", () => {
    const html = render([evaluation({source: "systemd", last_status: "failed", last_result: "exit-code", last_started_at: "2026-12-01T09:00:00Z"})]);
    expect(html).toContain("1 fallida");
    expect(html).toContain("hace 3 horas");
    expect(html).toContain("exit-code");
    expect(html).toContain("schedule-summary--attention");
  });

  it("says a run failed before it started, with the raw result and no invented start", () => {
    const html = render([evaluation({ source: "systemd", last_status: "failed", last_result: "start-limit-hit", last_started_at: undefined })]);
    expect(html).toContain("falló la última");
    expect(html).toContain("start-limit-hit");
    expect(html).toContain("1 fallida");
    expect(html).toContain("schedule-summary--attention");
    expect(html).not.toContain("hace");
    expect(html).not.toContain("schedule-last-age");
    expect(html).not.toContain("sin ejecuciones conocidas");
  });

  it("counts a job that is both overdue and failed once, as overdue", () => {
    const html = render([evaluation({ state: "overdue", overdue_seconds: 2 * 24 * HOUR, last_status: "failed", last_started_at: "2026-11-28T02:00:00Z", next_expected_at: "2026-11-29T02:00:00Z" })]);
    expect(html).toContain("1 programada · 1 atrasada");
    expect(html).not.toContain("fallida");
    expect(html).toContain("falló la última");
  });

  it("marks stale discovered jobs and includes next run while running", () => {
    const html = render([evaluation({source: "systemd", state: "running", schedule: "daily", stale: true, running_since: "2026-12-01T11:50:00Z"})]);
    expect(html).toContain("desactualizado");
    expect(html).not.toContain(" · 11:50");
    expect(html).toContain("esperada dentro de 14 horas");
  });

  it("keeps the cadence in a column the phone layout can hide", () => {
    expect(render([evaluation({})])).toContain("schedule-col-cadence");
  });
});

it("renders seven daily times in order and leaves complex cadence raw", () => {
  const times = ["20", "18", "16", "14", "12", "10", "08"].map(h => `OnCalendar=*-*-* ${h}:45:00`).join("; ");
  const html = render([evaluation({job: "lunar-data-archive-job-with-several-parts", schedule: times}), evaluation({job: "solar-collector", schedule: "OnCalendar=Mon *-*-* 08:00:00"})]);
  expect(html).toContain("cada día a las 08:45, 10:45, 12:45, 14:45, 16:45, 18:45, 20:45");
  expect(html).toContain('<code class="schedule-cadence-raw"><span>Mon *-*-* 08:00:00</span></code>');
  expect(html).toContain("lunar-data-archive-job-with-several-parts");
});

it.each(["1970-01-01T00:00:00Z", "2026-11-30T12:00:00Z"])("does not show past expected time for a running job: %s", next => {
  const html = render([evaluation({state:"running", running_since:"2026-12-01T11:00:00Z", next_expected_at:next})]);
  expect(html).toContain("en ejecución");
  expect(html).not.toContain("esperada hace");
  expect(html).not.toContain("1970");
});

 it("renders complex calendar entries on separate lines while retaining monotonic keys", () => {
  const html = render([evaluation({schedule: "OnCalendar=Mon *-*-* 08:00:00; OnCalendar=Tue *-*-* 09:00:00; OnBootUSec=5min"})]);
  expect(html).toContain("<span>Mon *-*-* 08:00:00</span><span>Tue *-*-* 09:00:00</span><span>OnBootUSec=5min</span>");
 });
