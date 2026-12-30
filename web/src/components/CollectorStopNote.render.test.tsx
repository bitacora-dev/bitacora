import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { CollectorStop } from "../api";
import { LocaleProvider } from "../i18n";
import type { Locale } from "../i18n/dictionaries";
import CollectorStopNote from "./CollectorStopNote";

// ADR-0036: the agent retries a collector it stopped at runtime, so the note
// says when, and that a restart still resumes it at once.
const minutes = (n: number) => new Date(Date.now() + n * 60 * 1000).toISOString();

const render = (stop: CollectorStop, locale: Locale) =>
  renderToStaticMarkup(<LocaleProvider initialLocale={locale}><CollectorStopNote stop={stop} /></LocaleProvider>);

describe("CollectorStopNote", () => {
  const retrying = (): CollectorStop => ({ collector: "cpu", since: minutes(-3), reason: "exceeded its 8s timeout 3 times in a row", retry_at: minutes(12) });

  it("says when the agent retries the reading and that a restart resumes it now (en)", () => {
    const html = render(retrying(), "en");
    expect(html).toContain("3 minutes ago");
    expect(html).toContain("the agent retries it in 12 minutes");
    expect(html).toContain("restarting the agent resumes it now");
    expect(html).toMatch(/title="Next retry at [^"]+"/);
  });

  it("says the same in Spanish", () => {
    const html = render(retrying(), "es");
    expect(html).toContain("desde hace 3 minutos");
    expect(html).toContain("el agente la reintenta dentro de 12 minutos");
    expect(html).toContain("reiniciar el agente la reanuda ya");
    expect(html).toMatch(/title="Próximo reintento: [^"]+"/);
  });

  it("does not promise a retry time that has already passed", () => {
    const stop = { ...retrying(), since: minutes(-180), retry_at: minutes(-115) };
    const en = render(stop, "en");
    expect(en).toContain("the agent retries it at least once an hour");
    expect(en).not.toContain("ago · the agent retries it in");
    const es = render(stop, "es");
    expect(es).toContain("el agente la reintenta al menos una vez por hora");
  });

  it("keeps the restart-only wording for an agent that does not retry", () => {
    const stop: CollectorStop = { collector: "cpu", since: minutes(-3) };
    const en = render(stop, "en");
    expect(en).toContain("restarting the agent resumes it");
    expect(en).not.toContain("retries");
    expect(render(stop, "es")).toContain("reiniciar el agente la reanuda");
  });
});
