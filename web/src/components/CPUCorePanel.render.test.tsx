import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { CPUSeries, Inventory } from "../api";
import { LocaleProvider } from "../i18n";
import type { Locale } from "../i18n/dictionaries";
import CPUCorePanel from "./CPUCorePanel";

const topology = (attrs: Record<string, Record<string, string>>): Inventory => ({
  host_id: "host-a", kind: "cpu_topology", reported_at: "2026-10-08T10:00:00Z", schema: 1,
  items: Object.entries(attrs).map(([cpu, values]) => ({ id: `cpu${cpu}`, name: `cpu${cpu}`, attrs: values })),
});
const sampled = (values: Record<string, number>): CPUSeries[] => Object.entries(values).map(([cpu, value]) => ({ cpu, points: [{ ts: "2026-10-08T10:00:00Z", value }] }));

function render(cores: CPUSeries[], inventory: Inventory): string {
  return renderToStaticMarkup(<LocaleProvider><CPUCorePanel cores={cores} topology={inventory} identity={null} total={[]} temperatures={[]} generatedAt="2026-10-08T10:00:00Z" /></LocaleProvider>);
}

// One chunk per core row, starting right after `<li class="cpu-core-row`, so
// each chunk begins with its own modifier classes (or the closing quote).
const rows = (html: string) => html.split('<li class="cpu-core-row').slice(1);

describe("CPUCorePanel", () => {
  it("dims a switched-off core and says each of its threads is off, even without samples", () => {
    const html = render(sampled({ 0: 0.25, 1: 0.1 }), topology({
      0: { core_id: "0", core_type: "p-core", online: "true" },
      1: { core_id: "0", core_type: "p-core", online: "true" },
      8: { core_id: "16", core_type: "p-core", online: "false", core_id_inferred: "true" },
      9: { core_id: "16", core_type: "p-core", online: "false", core_id_inferred: "true" },
    }));

    const [running, offline] = rows(html);
    expect(running.startsWith('"')).toBe(true);
    expect(offline.startsWith(' cpu-core-row--offline"')).toBe(true);
    // Labelled by its lowest CPU, never by the reconstructed core id 16.
    expect(offline).toContain("<strong>CPU 8</strong>");
    expect(offline).not.toContain("CPU 16");
    expect(offline).toContain("Apagada");
    expect(offline.match(/cpu-thread-row--offline/g)).toHaveLength(2);
    expect(offline).toContain("La CPU 8 está apagada");
    expect(offline).toContain("La CPU 9 está apagada");
    expect(offline).not.toContain("sin muestras");
    expect(html).toContain("2 CPU apagadas");
  });

  it("shows hyperthread siblings on the core's row and a downed sibling only on its thread", () => {
    const html = render(sampled({ 4: 0.156, 5: 0.06 }), topology({
      4: { core_id: "8", core_type: "p-core", online: "true" },
      5: { core_id: "8", core_type: "p-core", online: "false" },
    }));

    const [row] = rows(html);
    expect(row.startsWith('"')).toBe(true);
    expect(row).toContain("<strong>CPU 4</strong>");
    expect(row).toContain("HT 5");
    expect(row.match(/cpu-thread-row--offline/g)).toHaveLength(1);
    expect(row).toContain("La CPU 5 está apagada");
    expect(row).toContain("15,6");
  });

  it("still says there is no per-core load when no CPU reports any", () => {
    const html = render([], topology({ 0: { core_id: "0", online: "false" } }));
    expect(rows(html)).toHaveLength(0);
    expect(html).toContain("El agente todavía no ha reportado carga por núcleo.");
  });

  describe("a reading the agent stopped", () => {
    const since = () => new Date(Date.now() - 3 * 24 * 60 * 60 * 1000).toISOString();
    const renderStopped = (locale: Locale, cores: CPUSeries[] = []) => renderToStaticMarkup(
      <LocaleProvider initialLocale={locale}>
        <CPUCorePanel cores={cores} topology={null} identity={null} total={[]} temperatures={[]} generatedAt="2026-10-08T10:00:00Z" stop={{ collector: "cpu", since: since() }} />
      </LocaleProvider>,
    );

    it("tells no samples yet apart from a reading the agent stopped", () => {
      const pending = renderToStaticMarkup(<LocaleProvider initialLocale="en"><CPUCorePanel cores={[]} topology={null} identity={null} total={[]} temperatures={[]} generatedAt={null} stop={null} /></LocaleProvider>);
      expect(pending).toContain("No samples yet");
      expect(pending).toContain("The agent has not reported per-core usage yet.");
      expect(pending).not.toContain("Reading stopped by the agent");

      const html = renderStopped("en");
      expect(html).toContain("Reading stopped by the agent");
      expect(html).toContain("3 days ago");
      expect(html).toContain("restarting the agent resumes it");
      expect(html).not.toContain("The agent has not reported per-core usage yet.");
    });

    it("says it in Spanish", () => {
      const html = renderStopped("es");
      expect(html).toContain("Lectura detenida por el agente");
      expect(html).toContain("desde hace 3 días");
      expect(html).toContain("reiniciar el agente la reanuda");
      expect(html).not.toContain("El agente todavía no ha reportado carga por núcleo.");
    });

    it("labels the age of the last sample as such, next to the stopped line", () => {
      const lastSample = new Date(Date.now() - 4 * 24 * 60 * 60 * 1000).toISOString();
      const cores: CPUSeries[] = [{ cpu: "0", points: [{ ts: lastSample, value: 0.61 }] }];

      const en = renderStopped("en", cores);
      expect(en).toContain("Reading stopped by the agent");
      expect(en).toContain("Last sample 4 days ago");
      expect(en).not.toContain("Updated");

      const es = renderStopped("es", cores);
      expect(es).toContain("Lectura detenida por el agente");
      expect(es).toContain("Última muestra hace 4 días");
      expect(es).not.toContain("Actualizado");
    });

    it("does not draw per-core values read before the stop as live", () => {
      const html = renderStopped("en", sampled({ 0: 0.61, 1: 0.12 }));
      expect(html).not.toContain("61%");
      expect(html).not.toContain('class="cpu-core-rows');
    });
  });
});

it("shows no refresh age when no CPU sample is available", () => {
  const html = render([], topology({}));
  expect(html).toContain("Sin muestras");
  expect(html).not.toContain("cpu-core-refresh");
});
