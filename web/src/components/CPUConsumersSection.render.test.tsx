import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { CPUConsumer, CPUConsumersSummary } from "../api";
import { buildConsumerView } from "../cpuConsumers";
import { LocaleProvider } from "../i18n";
import type { Locale } from "../i18n/dictionaries";
import CPUConsumersSection from "./CPUConsumersSection";

const NOW = Date.parse("2026-12-30T10:00:42Z");

const unit = (name: string, cores: number): CPUConsumer => ({ id: `system.slice/${name}`, kind: "systemd_unit", cores, user_cores: cores * 0.9, system_cores: cores * 0.1 });

const snapshot = (overrides: Partial<CPUConsumersSummary> = {}): CPUConsumersSummary => ({
  state: "current",
  interval_seconds: 30,
  reported_at: "2026-12-30T10:00:30Z",
  window_start: "2026-12-30T10:00:00Z",
  window_end: "2026-12-30T10:00:30Z",
  online_cpus: 32,
  host_busy_cores: 31.6,
  other_cores: 0.8,
  unattributed_cores: 0.3,
  coverage: "full",
  top: [unit("actions.runner.example-org-widgets.runner-01.service", 30.2), unit("example-backup.service", 0.2), unit("example-metrics.service", 0.1)],
  ...overrides,
});

function render(summary: CPUConsumersSummary, { locale = "es", containersCores = null }: { locale?: Locale; containersCores?: number | null } = {}): string {
  const view = buildConsumerView(summary, null)!;
  return renderToStaticMarkup(<LocaleProvider initialLocale={locale}><CPUConsumersSection view={view} containersCores={containersCores} now={NOW} /></LocaleProvider>);
}

// Tags are dropped without a space: a name is drawn as two adjacent spans
// (head and tail, for the middle ellipsis) and must still read as one word.
const text = (html: string) => html.replace(/<[^>]+>/g, "").replace(/\s+/g, " ");

describe("CPUConsumersSection", () => {
  it("says an older agent does not report consumers, with no list and no zero", () => {
    const html = render({ state: "not_declared", interval_seconds: 30, top: [] });
    expect(text(html)).toContain("El agente de este servidor es una versión anterior y todavía no informa de quién usa la CPU");
    expect(html).not.toContain("<li");
    expect(html).not.toMatch(/0,00/);
  });

  it("names the agent's reason when the capability is unavailable", () => {
    const html = render({ state: "unavailable", reason: "cgroup v2 unified hierarchy not mounted", interval_seconds: 30, top: [] }, { locale: "en" });
    expect(text(html)).toContain("Not available on this host: cgroup v2 unified hierarchy not mounted");
    expect(html).not.toContain("<li");
  });

  it("says when the capability is unavailable without a reason", () => {
    expect(text(render({ state: "unavailable", interval_seconds: 30, top: [] }))).toContain("No disponible en este host");
  });

  it("says no data yet before the first snapshot", () => {
    const html = render({ state: "no_data", interval_seconds: 30, top: [] });
    expect(text(html)).toContain("Sin datos todavía");
    expect(html).not.toContain("<li");
  });

  it("says there is no data, not idle, when a snapshot carries no usable figure", () => {
    const html = render(snapshot({ host_busy_cores: undefined, other_cores: undefined, unattributed_cores: undefined, top: [] }));
    expect(text(html)).toContain("Sin datos");
    expect(text(html)).not.toContain("En reposo");
    expect(html).not.toMatch(/0,00/);
    expect(html).not.toContain("<li");
  });

  it("never prints NaN for a malformed extract", () => {
    const html = render(snapshot({ top: [{ ...unit("example-a.service", 1), user_cores: Number.NaN }, unit("example-b.service", Number.NaN)] }), { locale: "en" });
    expect(html).not.toContain("NaN");
    expect(text(html)).toContain("No data");
  });

  it("explains an older agent in plain words, without an ADR number", () => {
    for (const locale of ["en", "es"] as const) {
      expect(text(render({ state: "not_declared", interval_seconds: 30, top: [] }, { locale }))).not.toMatch(/ADR/);
    }
  });

  it("ranks consumers in cores against the host, with the measurement window", () => {
    const html = text(render(snapshot()));
    expect(html).toContain("actions.runner.example-org-widgets.runner-01");
    expect(html).toContain("30,20 núcleos");
    expect(html).toContain("31,60 de 32 núcleos ocupados");
    // Local time, so only the minutes and seconds are fixed across time zones.
    expect(html).toMatch(/Medido de \d{1,2}:00:00 a \d{1,2}:00:30/);
    expect(html).toContain("Resto de consumidores");
    expect(html).toContain("Sin atribuir");
    expect(html).toContain("servicio");
  });

  it("marks a dominant consumer in words, not by colour alone", () => {
    const html = render(snapshot(), { locale: "en" });
    expect(html).toContain("consumer-row--dominant");
    expect(text(html)).toContain("Uses 96% of the busy CPU");
  });

  it("says a spread load is spread", () => {
    const html = text(render(snapshot({ host_busy_cores: 20, other_cores: 18.2, unattributed_cores: 0.6, top: [unit("a.service", 0.5), unit("b.service", 0.4), unit("c.service", 0.3)] }), { locale: "en" }));
    expect(html).toContain("Load is spread: no consumer uses more than 0.50 cores");
  });

  it("collapses an idle host to one line instead of a list of zeros", () => {
    const html = render(snapshot({ host_busy_cores: 0.06, other_cores: 0.01, unattributed_cores: 0.02, top: [unit("a.service", 0.03)] }));
    expect(text(html)).toContain("En reposo: 0,06 de 32 núcleos ocupados");
    expect(html).not.toContain("<li");
  });

  it("shows a stale snapshot with its time, as old data and never as current", () => {
    const html = render(snapshot({ state: "stale", reported_at: "2026-12-30T09:55:30Z", window_start: "2026-12-30T09:55:00Z", window_end: "2026-12-30T09:55:30Z" }));
    expect(html).toContain("cpu-consumers--stale");
    expect(text(html)).toMatch(/Dato antiguo: instantánea de las \d{1,2}:55:30 \(hace 5 min[^)]*\)\. No es el consumo actual/);
  });

  it("says the host clock is ahead when a stale snapshot ends in the future", () => {
    const html = text(render(snapshot({ state: "stale", window_start: "2026-12-30T11:00:00Z", window_end: "2026-12-30T11:00:30Z", reported_at: "2026-12-30T11:00:30Z" }), { locale: "en" }));
    expect(html).toContain("the host clock is ahead");
    expect(html).toContain("This is not the current usage");
  });

  it("cuts a family's names in the middle so their distinguishing tails stay visible", () => {
    const html = render(snapshot());
    expect(html).toContain('<span class="consumer-name-head">actions.runner.example-org-widgets.</span><span class="consumer-name-tail">runner-01</span>');
  });

  it("keeps a long name truncatable with the full id reachable in the row's detail", () => {
    const long = `system.slice/${"very-long-generated-unit-name-".repeat(8)}example.service`;
    const html = render(snapshot({ top: [unit(long.replace("system.slice/", ""), 30.2)] }));
    expect(html).toContain("consumer-row-name");
    expect(html).toContain(`title="${long}"`);
    expect(html).toContain("<details");
    expect(html).toContain(`<code class="consumer-row-id">${long}</code>`);
  });

  it("says when the snapshot was truncated", () => {
    expect(text(render(snapshot({ coverage: "truncated", coverage_reason: "cgroup_limit" }), { locale: "en" }))).toContain("List cut short");
  });

  it("says when coverage is partial", () => {
    expect(text(render(snapshot({ coverage: "partial", coverage_reason: "inconsistent_window" })))).toContain("Cobertura parcial");
  });

  it("says a container has no name instead of leaving a bare id", () => {
    const html = text(render(snapshot({ top: [{ id: "system.slice/docker-3f4e5d6c7b8a99887766554433221100ffeeddccbbaa00998877665544332211.scope", kind: "container", container_id: "3f4e5d6c7b8a", cores: 30.2, user_cores: 30, system_cores: 0.2 }] })));
    expect(html).toContain("Contenedor sin nombre");
    expect(html).toContain("3f4e5d6c7b8a");
  });

  it("renders a hostile id as text, never as markup", () => {
    const html = render(snapshot({ top: [unit("<img src=x onerror=alert(1)>.service", 30.2)] }));
    expect(html).not.toContain("<img");
    expect(html).toContain("&lt;img src=x onerror=alert(1)&gt;.service");
    expect(html).not.toContain("href");
  });

  it("states when containers are not the cause", () => {
    const html = text(render(snapshot(), { containersCores: 0.1 }));
    expect(html).toContain("Los contenedores no explican este uso: suman 0,10 de 31,60 núcleos ocupados");
  });

  it("states the containers' share when they are a real part of the load", () => {
    const html = text(render(snapshot(), { locale: "en", containersCores: 12 }));
    expect(html).toContain("Containers add up to 12.00 of 31.60 busy cores");
  });

  it("gives every meter an accessible reading", () => {
    const html = render(snapshot());
    expect(html).toContain('aria-label="actions.runner.example-org-widgets.runner-01: 30,20 núcleos de 32"');
  });
});
