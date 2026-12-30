import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import { en } from "../i18n/locales/en";
import { es } from "../i18n/locales/es";
import ScheduledJobsPanel from "./ScheduledJobsPanel";

const locale = vi.hoisted(() => ({ value: "en" }));
vi.mock("../i18n", async () => {
  const { en } = await import("../i18n/locales/en");
  const { es } = await import("../i18n/locales/es");
  return { useTranslation: () => ({t: locale.value === "en" ? en : es, intlTag: locale.value}) };
});

describe.each([["en", en, "daily at", "running"], ["es", es, "cada día a las", "en ejecución"]] as const)("scheduled jobs in %s", (lang, dict, cadence, running) => {
  it("renders cadence, distinct states and no epoch", () => {
    locale.value = lang;
    const html = renderToStaticMarkup(<ScheduledJobsPanel now={Date.parse("2026-12-01T12:00:00Z")} evaluations={[
      {job:"lunar-long-archive-task", state:"running", schedule:"OnCalendar=*-*-* 21:45:00; OnCalendar=*-*-* 08:45:00", running_since:"2026-12-01T11:00:00Z", next_expected_at:"1970-01-01T00:00:00Z"},
      {job:"solar-task", state:"overdue", overdue_seconds:3600, last_status:"failed"},
      {job:"stellar-task", state:"never_run"},
    ]} />);
    expect(html).toContain(`${cadence} 08:45, 21:45`);
    expect(html).toContain(running);
    expect(html).toContain(dict.scheduleNeverRun);
    expect(html).toContain(dict.scheduleLastResult.failed);
    expect(html).toContain("schedule-state--overdue");
    expect(html).not.toContain("1970");
  });
});
