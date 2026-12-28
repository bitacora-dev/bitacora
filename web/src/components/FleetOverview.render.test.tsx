import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import type { FleetHost } from "../api";
import { dictionaries, intlTags } from "../i18n/dictionaries";
import FleetOverview from "./FleetOverview";

const selected = vi.hoisted(() => ({ locale: "en" as "en" | "es" }));
vi.mock("../i18n", () => ({ useTranslation: () => ({ t: dictionaries[selected.locale], intlTag: intlTags[selected.locale] }) }));
const base: FleetHost = { id: "sample", name: "Example", reporting: "reporting", updates: 0, jobs_attention: 0, failed_services: 0, disks_attention: 0, events_attention: 0 };
const render = (host: Partial<FleetHost>) => renderToStaticMarkup(<FleetOverview hosts={[{ ...base, ...host }]} onSelect={() => {}} />);

describe.each(["en", "es"] as const)("FleetOverview (%s)", (locale) => {
  const es = locale === "es";
  it("reports no causes without displaying misleading zero counters", () => {
    selected.locale = locale;
    const html = render({ cpu_percent: 0 });
    expect(html).toContain(es ? "Sin incidencias notificadas" : "No reported issues");
    expect(html).toContain("0 %");
    expect(html).not.toMatch(/(?:Services|Servicios) 0/);
    expect(html.match(/<button/g)).toHaveLength(1);
  });
  it("distinguishes a fault from updates alone", () => {
    selected.locale = locale;
    const fault = render({ failed_services: 1 });
    expect(fault).toContain(es ? "1 servicio fallido" : "1 failed service");
    expect(fault).toContain("fleet-card--fault");
    const pending = render({ updates: 2 });
    expect(pending).toContain(es ? "2 actualizaciones pendientes" : "2 pending updates");
    expect(pending).toContain("fleet-card--pending");
    expect(pending).not.toContain("fleet-card--fault");
  });
  it("names every cause with correct singular and plural", () => {
    selected.locale = locale;
    const html = render({ updates: 1, jobs_attention: 2, failed_services: 2, disks_attention: 1, events_attention: 2 });
    for (const text of es ? ["1 actualización pendiente", "2 tareas con avisos", "2 servicios fallidos", "1 disco con avisos", "2 eventos con avisos"] : ["1 pending update", "2 jobs needing attention", "2 failed services", "1 disk with warnings", "2 events needing attention"]) expect(html).toContain(text);
  });
  it("uses singular and plural for every cause", () => {
    selected.locale = locale;
    const singular = render({ jobs_attention: 1, disks_attention: 1, events_attention: 1 });
    const plural = render({ updates: 2, jobs_attention: 2, failed_services: 2, disks_attention: 2, events_attention: 2 });
    for (const text of es ? ["1 tarea con avisos", "1 disco con avisos", "1 evento con avisos"] : ["1 job needing attention", "1 disk with warnings", "1 event needing attention"]) expect(singular).toContain(text);
    for (const text of es ? ["2 actualizaciones pendientes", "2 tareas con avisos", "2 servicios fallidos", "2 discos con avisos", "2 eventos con avisos"] : ["2 pending updates", "2 jobs needing attention", "2 failed services", "2 disks with warnings", "2 events needing attention"]) expect(plural).toContain(text);
  });
  it("identifies unreported counts instead of claiming they are zero", () => {
    selected.locale = locale;
    const html = render({ failed_services: undefined });
    expect(html).toContain(es ? "Servicios —" : "Services —");
    expect(html).toContain(es ? "Sin datos" : "Not reported");
  });
  it("keeps stale, unknown and revoked states distinct", () => {
    selected.locale = locale;
    expect(render({ reporting: "stale" })).toContain(es ? "Sin señal reciente" : "No recent report");
    expect(render({ reporting: "unknown" })).toContain(es ? "Sin informes todavía" : "No reports yet");
    expect(render({ revoked: true })).toMatch(/revok|revoc/i);
  });
});

it("announces stale refresh data", () => {
  const html = renderToStaticMarkup(<FleetOverview hosts={[]} staleSince={1_700_000_000_000} onSelect={() => {}} />);
  expect(html).toContain('role="status"');
});
