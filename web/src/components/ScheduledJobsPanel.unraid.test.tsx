import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import type { ScheduledJobEvaluation, UnraidUserScriptsSummary } from "../api";
import { en } from "../i18n/locales/en";
import { es } from "../i18n/locales/es";
import ScheduledJobsPanel from "./ScheduledJobsPanel";

// ADR-0034: the Unraid User Scripts source in the scheduled-jobs panel.
// Invented names only.

const locale = vi.hoisted(() => ({ value: "en" }));
vi.mock("../i18n", async () => {
  const { en } = await import("../i18n/locales/en");
  const { es } = await import("../i18n/locales/es");
  return { useTranslation: () => ({ t: locale.value === "en" ? en : es, intlTag: locale.value }) };
});

const NOW = Date.parse("2027-01-01T12:00:00Z");

const script = (overrides: Partial<ScheduledJobEvaluation>): ScheduledJobEvaluation => ({
  job: "copia-fotos-nocturna",
  name: "Copia nocturna de fotos",
  source: "unraid_user_scripts",
  schedule_kind: "cron",
  schedule: "0 2 * * *",
  state: "on_time",
  visible: true,
  next_expected_at: "2027-01-02T01:00:00Z",
  ...overrides,
});

const render = (evaluations: ScheduledJobEvaluation[] | undefined, userScripts?: UnraidUserScriptsSummary) =>
  renderToStaticMarkup(<ScheduledJobsPanel evaluations={evaluations} userScripts={userScripts} now={NOW} />);

describe.each([["en", en], ["es", es]] as const)("Unraid User Scripts in %s", (lang, t) => {
  it("tells the capability states apart, and shows nothing off Unraid", () => {
    locale.value = lang;
    expect(render([], { state: "not_applicable" })).toBe("");
    expect(render(undefined, undefined)).toBe("");

    const texts = new Set<string>();
    for (const state of ["plugin_not_installed", "no_scripts", "degraded", "not_reported"] as const) {
      const html = render([], { state, degraded: state === "degraded" ? ["scripts_dir_unreadable"] : undefined, stale: state === "degraded" });
      expect(html).toContain(t.userScriptsState[state]);
      expect(html).toContain("schedule-source-status");
      texts.add(t.userScriptsState[state]);
    }
    expect(texts.size).toBe(4);
  });

  it("explains a degradation in words", () => {
    locale.value = lang;
    const stale = render([script({ state: "not_evaluated", stale: true })], { state: "degraded", degraded: ["scripts_dir_missing"], stale: true });
    expect(stale).toContain(t.userScriptsDegradedReason.scripts_dir_missing);
    expect(stale).toContain(t.userScriptsStaleNote);
    const collision = render([script({})], { state: "degraded", degraded: ["id_collision"] });
    expect(collision).toContain(t.userScriptsDegradedReason.id_collision);
    expect(collision).not.toContain(t.userScriptsStaleNote);
  });

  it("renders a script by its visible name, with its description as plain text", () => {
    locale.value = lang;
    const html = render([script({ description: "Copia <b>fotos</b><br> al disco externo" })], { state: "current" });
    expect(html).toContain("Copia nocturna de fotos");
    expect(html).toContain("Copia &lt;b&gt;fotos&lt;/b&gt;&lt;br&gt; al disco externo");
    expect(html).not.toContain("<b>fotos</b>");
    expect(html).toContain("0 2 * * *");
    expect(html).toContain(t.userScriptsSourceLabel);
  });

  it("names every schedule kind", () => {
    locale.value = lang;
    const kinds = ["hourly", "daily", "weekly", "monthly", "array_start", "array_stop", "first_array_start", "disabled", "manual_only"] as const;
    const html = render(kinds.map((kind) => script({ job: kind, name: kind, schedule_kind: kind, schedule: undefined, state: "timer_inactive" })), { state: "current" });
    for (const kind of kinds) expect(html).toContain(t.userScriptsScheduleKind[kind]);
  });

  it("says why lateness is not evaluated, never on time nor late", () => {
    locale.value = lang;
    const html = render([
      script({ job: "a", state: "not_evaluated", schedule: "0 0 L * *", next_expected_at: undefined }),
      script({ job: "b", state: "not_evaluated", schedule: undefined, schedule_unreadable: true, next_expected_at: undefined }),
      script({ job: "c", state: "not_evaluated", unreadable: true, schedule_kind: undefined, schedule: undefined, next_expected_at: undefined }),
      script({ job: "d", state: "not_evaluated", stale: true }),
    ], { state: "current" });
    expect(html).toContain(t.userScriptsNotUnderstood);
    expect(html).toContain(t.userScriptsScheduleUnknown);
    expect(html).toContain(t.userScriptsUnreadable);
    expect(html).toContain(t.userScriptsNotEvaluatedStale);
    expect(html).not.toContain("schedule-state--overdue");
    expect(html).not.toContain("schedule-summary--attention");
  });

  it("shows array-event scripts as never late and the plugin's skip rules", () => {
    locale.value = lang;
    const html = render([script({ schedule_kind: "array_start", schedule: undefined, state: "event_triggered", requires_array_started: true, skips_during_parity: true, running_unverified: true })], { state: "current" });
    expect(html).toContain(t.userScriptsEventTriggered);
    expect(html).toContain(t.userScriptsRequiresArrayStarted);
    expect(html).toContain(t.userScriptsSkipsDuringParity);
    expect(html).toContain(t.userScriptsRunningUnverified);
  });

  it("does not count a script with no record since boot nor a manual abort as needing attention", () => {
    locale.value = lang;
    const html = render([
      script({ job: "a", state: "never_run", next_expected_at: "2027-01-02T01:00:00Z" }),
      script({ job: "b", state: "on_time", last_status: "killed", last_trigger: "unraid-user-scripts", last_started_at: "2027-01-01T11:00:00Z" }),
      script({ job: "c", state: "on_time", last_status: "unknown", last_started_at: "2027-01-01T11:00:00Z" }),
    ], { state: "current" });
    expect(html).toContain(t.userScriptsNoRecordSinceBoot);
    expect(html).not.toContain(`>${t.scheduleNeverRun}<`);
    expect(html).toContain(t.userScriptsAbortedByHand);
    expect(html).not.toContain("job-status--killed");
    expect(html).toContain(t.scheduleLastResult.unknown);
    expect(html).not.toContain("schedule-summary--attention");
    expect(html).toContain(t.scheduleSummary(3, 0, 0, 0));
  });

  it("flags an overdue script like any other job", () => {
    locale.value = lang;
    const html = render([script({ state: "overdue", overdue_seconds: 7200, next_expected_at: "2027-01-01T10:00:00Z" })], { state: "current" });
    expect(html).toContain("schedule-state--overdue");
    expect(html).toContain("schedule-summary--attention");
  });

  // A declared job's killed run keeps its killed result even when its
  // trigger claims the plugin: owner answer 8 is bound to the discovery
  // source, not to the trigger alone (review of PR #206, S1).
  it("shows a declared job's killed run as killed whatever its trigger", () => {
    locale.value = lang;
    const html = render([
      { job: "backup-db", state: "on_time", source: "declared", every_seconds: 86400, grace_seconds: 3600, next_expected_at: "2027-01-02T01:00:00Z", last_status: "killed", last_trigger: "unraid-user-scripts", last_started_at: "2027-01-01T11:00:00Z" },
    ], { state: "current" });
    expect(html).not.toContain(t.userScriptsAbortedByHand);
    expect(html).toContain("job-status--killed");
    expect(html).toContain(t.scheduleLastResult.killed);
  });

  it("keeps a declared job and a script of the same name apart", () => {
    locale.value = lang;
    const html = render([
      { job: "copia-fotos-nocturna", state: "on_time", source: "declared", every_seconds: 86400, grace_seconds: 3600, next_expected_at: "2027-01-02T01:00:00Z" },
      script({}),
    ], { state: "current" });
    expect(html.match(/<tr class="schedule-row/g)?.length).toBe(2);
  });
});
