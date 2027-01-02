import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { FleetHost } from "../api";
import { dictionaries, intlTags } from "../i18n/dictionaries";
import FleetOverview from "./FleetOverview";

const selected = vi.hoisted(() => ({ locale: "en" as "en" | "es" }));
vi.mock("../i18n", () => ({ useTranslation: () => ({ t: dictionaries[selected.locale], intlTag: intlTags[selected.locale] }) }));
const base: FleetHost = { id: "sample", name: "Example", reporting: "reporting", updates: 0, jobs_attention: 0, failed_services: 0, disks_attention: 0, events_attention: 0 };
const render = (host: Partial<FleetHost>) => renderToStaticMarkup(<FleetOverview hosts={[{ ...base, ...host }]} onSelect={() => {}} />);

afterEach(() => { vi.useRealTimers(); });

describe.each(["en", "es"] as const)("FleetOverview (%s)", (locale) => {
  const es = locale === "es";
  it("reports no causes without displaying misleading zero counters", () => {
    selected.locale = locale;
    const html = render({ cpu_percent: 0 });
    expect(html).toContain(es ? "Sin incidencias notificadas" : "No reported issues");
    expect(html).toContain("0\u00a0%");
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
    for (const text of es ? ["1 actualización pendiente", "2 tareas programadas fallidas, retrasadas o sin ejecutar", "2 servicios fallidos", "1 disco con fallo o en un array degradado", "2 eventos de aviso o críticos en 24 horas"] : ["1 pending update", "2 scheduled jobs failed, overdue or never run", "2 failed services", "1 disk failing or in a degraded array", "2 warning or critical events in 24 hours"]) expect(html).toContain(text);
  });
  it("uses singular and plural for every cause", () => {
    selected.locale = locale;
    const singular = render({ jobs_attention: 1, disks_attention: 1, events_attention: 1 });
    const plural = render({ updates: 2, jobs_attention: 2, failed_services: 2, disks_attention: 2, events_attention: 2 });
    for (const text of es ? ["1 tarea programada fallida, retrasada o sin ejecutar", "1 disco con fallo o en un array degradado", "1 evento de aviso o crítico en 24 horas"] : ["1 scheduled job failed, overdue or never run", "1 disk failing or in a degraded array", "1 warning or critical event in 24 hours"]) expect(singular).toContain(text);
    for (const text of es ? ["2 actualizaciones pendientes", "2 tareas programadas fallidas, retrasadas o sin ejecutar", "2 servicios fallidos", "2 discos con fallo o en un array degradado", "2 eventos de aviso o críticos en 24 horas"] : ["2 pending updates", "2 scheduled jobs failed, overdue or never run", "2 failed services", "2 disks failing or in a degraded array", "2 warning or critical events in 24 hours"]) expect(plural).toContain(text);
  });
  it("identifies unreported counts instead of claiming they are zero", () => {
    selected.locale = locale;
    const html = render({ failed_services: undefined });
    expect(html).not.toContain(es ? "Servicios —" : "Services —");
    expect(html).not.toContain(es ? "Sin incidencias notificadas" : "No reported issues");
    expect(html).toContain(es ? "Sin datos" : "Not reported");
  });
  it("does not claim healthy when all counts are missing or a fault is mixed with missing data", () => {
    selected.locale = locale;
    const missing = { updates: undefined, jobs_attention: undefined, failed_services: undefined, disks_attention: undefined, events_attention: undefined };
    expect(render(missing)).toContain(es ? "No se notifican datos de incidencias" : "Issue data not reported");
    expect(render(missing)).not.toContain(es ? "Sin incidencias notificadas" : "No reported issues");
    const mixed = render({ ...missing, failed_services: 2 });
    expect(mixed).toContain(es ? "2 servicios fallidos" : "2 failed services");
    expect(mixed).toContain(es ? "Sin datos" : "Not reported");
  });
  it("does not present old data as current for stale, unknown or revoked hosts", () => {
    selected.locale = locale;
    for (const host of [{ reporting: "stale" as const }, { reporting: "unknown" as const }, { revoked: true }]) {
      for (const count of [0, 2]) {
        const html = render({ ...host, failed_services: count });
        expect(html).not.toContain(es ? "Sin incidencias notificadas" : "No reported issues");
        expect(html).not.toContain(es ? "2 servicios fallidos" : "2 failed services");
      }
    }
  });
  it("gives the card a concise accessible name containing host, state and causes", () => {
    selected.locale = locale;
    const html = render({ failed_services: 2, cpu_percent: 10 });
    expect(html).toContain(es ? 'aria-label="Example. Requiere atención. 2 servicios fallidos"' : 'aria-label="Example. Needs attention. 2 failed services"');
  });
  it("lists each cause on its own line, faults first and pending updates last", () => {
    selected.locale = locale;
    const html = render({ updates: 3, failed_services: 1, events_attention: 2 });
    const lines = [...html.matchAll(/class="fleet-cause fleet-cause--(fault|pending)"/g)].map((m) => m[1]);
    expect(lines).toEqual(["fault", "fault", "pending"]);
    expect(html.indexOf(es ? "1 servicio fallido" : "1 failed service")).toBeLessThan(html.indexOf(es ? "3 actualizaciones pendientes" : "3 pending updates"));
    expect(html).not.toContain(";");
  });
  it("puts unreported categories on their own muted line", () => {
    selected.locale = locale;
    const html = render({ failed_services: 1, disks_attention: undefined, jobs_attention: undefined, events_attention: undefined });
    expect(html).toContain(`<span class="fleet-unreported">${es ? "Sin datos: Discos, Tareas, Eventos" : "Not reported: Disks, Jobs, Events"}</span>`);
    expect(html).toContain(es ? "1 servicio fallido" : "1 failed service");
    expect(html).not.toMatch(/(?:Discos|Disks) 0/);
    const clear = render({ events_attention: undefined });
    expect(clear).toContain(es ? "Sin incidencias en las categorías notificadas" : "No issues in reported categories");
    expect(clear).toContain(es ? "Sin datos: Eventos" : "Not reported: Events");
  });
  it("labels stale and revoked readings as last known with the sample age", () => {
    selected.locale = locale;
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-30T12:00:00Z"));
    const sample = { sample_at: "2026-12-29T12:00:00Z", cpu_percent: 41, failed_services: 2 };
    for (const host of [{ reporting: "stale" as const }, { revoked: true }]) {
      const html = render({ ...sample, ...host });
      expect(html).toContain("fleet-readings--last-known");
      expect(html).toContain(es ? "Últimos datos conocidos · ayer" : "Last known · yesterday");
      expect(html).toContain("41\u00a0%");
    }
    const live = render({ ...sample });
    expect(live).not.toContain("fleet-readings--last-known");
    expect(live).not.toContain(es ? "Últimos datos conocidos" : "Last known");
  });
  it("shows no readings block for a host that never reported", () => {
    selected.locale = locale;
    const html = render({ reporting: "unknown", os: "Debian 13", updates: undefined, jobs_attention: undefined, failed_services: undefined, disks_attention: undefined, events_attention: undefined });
    expect(html).not.toContain("fleet-readings");
    expect(html).not.toContain("—");
    expect(html).toContain(es ? "Sin informes todavía" : "No reports yet");
    expect(render({ reporting: "unknown" })).not.toContain("fleet-card-meta");
  });
  it("never breaks a reading between its number and unit", () => {
    selected.locale = locale;
    const html = render({ cpu_percent: 12.5, network_in: 1234, network_out: 34_000 });
    expect(html).toMatch(/12[.,]5\u00a0%/);
    expect(html.match(/class="fleet-nowrap"/g)).toHaveLength(2);
  });
  it("marks severity with a glyph as well as colour", () => {
    selected.locale = locale;
    expect(render({ failed_services: 1 })).toContain('<span class="fleet-mark" aria-hidden="true">!</span>');
    expect(render({ updates: 1 })).toContain('<span class="fleet-mark" aria-hidden="true">↑</span>');
    expect(render({})).toContain('<span class="fleet-mark" aria-hidden="true">✓</span>');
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

describe("FleetOverview card labels", () => {
  const renderAll = (hosts: FleetHost[]) => renderToStaticMarkup(<FleetOverview hosts={hosts} onSelect={() => {}} />);
  it("tells apart agents that report the same hostname and falls back to the id for a blank one", () => {
    selected.locale = "en";
    const html = renderAll([
      { ...base, id: "01J0000000000000000000BBBBBB", name: "", hostname: "web-01.example.net" },
      { ...base, id: "01J0000000000000000000CCCCCC", name: "", hostname: "web-01.example.net" },
      { ...base, id: "01J0000000000000000000DDDDDD", name: "", hostname: "\u00a0" },
      { ...base, id: "01J0000000000000000000EEEEEE", name: "garza", hostname: "web-01.example.net" },
    ]);
    expect(html).toContain("<strong>web-01.example.net · BBBBBB</strong>");
    expect(html).toContain("<strong>web-01.example.net · CCCCCC</strong>");
    expect(html).toContain("<strong>01J0000000000000000000DDDDDD</strong>");
    expect(html).toContain("<strong>garza</strong>");
  });
});

