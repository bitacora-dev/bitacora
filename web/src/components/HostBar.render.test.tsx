import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { Host, Inventory, Summary } from "../api";
import { LocaleProvider } from "../i18n";
import HostBar, { freshnessPulseKey, HOST_BAR_STALE_AFTER_SECONDS } from "./HostBar";
import { es } from "../i18n/locales/es";
import { newestSampleAt } from "../overview";
import { formatAge } from "../relativeTime";

const host: Host = {
  id: "01J0000000000000000000HOST",
  name: "garza",
  hostname: "garza.lan",
  last_seen_at: "2026-11-27T10:00:00Z",
  agent_version: "0.4.1",
};

const updates = (items: Inventory["items"]): Inventory => ({
  host_id: host.id,
  kind: "pkgupdates",
  reported_at: "2026-11-27T10:00:00Z",
  schema: 1,
  items,
});

function render(overrides: Partial<Parameters<typeof HostBar>[0]> = {}) {
  return renderToStaticMarkup(
    <LocaleProvider>
      <HostBar
        hostID={host.id}
        host={host}
        hosts={[host]}
        sampleAt="2026-11-27T10:00:00Z"
        windowMinutes={15}
        lastSeenAt={host.last_seen_at ?? null}
        hostStale={false}
        ups={null}
        updates={null}
        uptime={null}
        load={null}
        system={{ os: null, kernel: null }}
        hostIDCopyStatus="idle"
        onCopyHostID={() => {}}
        onAddServer={() => {}}
        onAddDevice={() => {}}
        view="summary"
        onNavigate={() => {}}
        onSelectHost={() => {}}
        {...overrides}
      />
    </LocaleProvider>,
  );
}

describe("HostBar re-enroll action", () => {
  it("offers it only when the caller can handle it", () => {
    expect(render()).not.toContain(es.replaceServerButton);
    expect(render({ onReplaceServer: () => {} })).toContain(es.replaceServerButton);
  });
});

describe("HostBar", () => {
  it.each(["summary", "events", "logs"] as const)("marks only %s as the current navigation destination", (view) => {
    const markup = render({ view });
    expect(markup).toContain('<nav aria-label="Navegación principal"');
    expect(markup).toContain(">Resumen</button>");
    expect(markup).toContain(">Historial</button>");
    expect(markup).toContain(">Logs</button>");
    expect(markup.match(/aria-current="page"/g)).toHaveLength(1);
    expect(markup).toMatch(new RegExp(`aria-current="page"[^>]*>${{ summary: "Resumen", events: "Historial", logs: "Logs" }[view]}</button>`));
  });

  it("shows uptime, load, OS and kernel in words when the host reported them", () => {
    const markup = render({
      uptime: { days: 12, hours: 3, minutes: 4 },
      load: { one: 0.5, five: 1.25, fifteen: 2 },
      system: { os: "Debian GNU/Linux 12 (bookworm)", kernel: "6.1.0-18-amd64" },
    });
    expect(markup).toContain("Encendido 12 d 3 h");
    expect(markup).toContain("Carga 0,50 · 1,25 · 2,00 (1, 5, 15 min)");
    expect(markup).toContain("Debian GNU/Linux 12 (bookworm)");
    expect(markup).toContain("Kernel 6.1.0-18-amd64");
  });

  // Absent is not zero: a host that never reported uptime or load must not
  // read "up 0 min" or "load 0.00".
  it("draws no uptime, load, OS or kernel chip for what the host never reported", () => {
    const markup = render();
    expect(markup).not.toContain("Encendido");
    expect(markup).not.toContain("Carga");
    expect(markup).not.toContain("Kernel");
    expect(markup).not.toContain("host-bar-system");
  });

  it("keeps a measured zero uptime as a measurement", () => {
    expect(render({ uptime: { days: 0, hours: 0, minutes: 0 } })).toContain("Encendido 0 min");
  });

  it("states the averaging window the hub reported", () => {
    expect(render({ windowMinutes: 15 })).toContain(es.windowLabel(15));
  });

  // The regression this guards: windowMinutes used to be coerced to 0 before
  // the first summary arrived, so the one bar that is always on screen opened
  // by stating "Ventana de 0 min" — a window no collector ever reported.
  // Absent is absent, never zero.
  it("omits the window entirely before the first summary instead of saying zero", () => {
    const markup = render({ windowMinutes: null, sampleAt: null });
    expect(markup).not.toContain("Ventana de 0 min");
    expect(markup).not.toContain("host-bar-window");
  });

  // The beat asserts "a sample just landed". With no sample there is nothing
  // to assert, so the dot keeps its place without animating.
  it("does not beat when no sample has ever arrived", () => {
    expect(render({ sampleAt: null })).toContain("host-bar-pulse--idle");
    expect(render({ sampleAt: "2026-11-27T10:00:00Z" })).not.toContain("host-bar-pulse--idle");
  });

  it("says in words that there are no samples yet", () => {
    expect(render({ sampleAt: null })).toContain("Sin muestras todavía");
  });

  // The freshness line names what is being aged: the sample, not the page.
  it("marks an old real sample stale even if the host bar is freshly rendered", () => {
    const markup = render({ sampleAt: new Date(Date.now() - 5 * 60_000).toISOString() });
    expect(markup).toContain("host-bar-freshness--stale");
    expect(markup).toContain(es.hostStale);
  });

  // The blocker this guards is the whole point of the indicator: the hub
  // answering is not the host reporting. `generated_at` is the hub's own
  // clock at response time (internal/hubapi/summary.go), so with the agent
  // dead it still reads "now" on every poll. Ageing it kept the bar saying
  // "muestra de hace 3 s" over a host that had gone silent five minutes
  // earlier, with the dot beating on each poll.
  it("goes stale on a summary the hub stamped now whose newest sample is five minutes old", () => {
    const summary = {
      generated_at: new Date().toISOString(),
      cpu: [{ ts: new Date(Date.now() - 5 * 60_000).toISOString(), value: 0.42 }],
      cpu_cores: [],
      temperatures: [],
      memory: [],
      memory_used_bytes: [],
      network_rx_bytes_per_second: [],
      network_tx_bytes_per_second: [],
      containers: [],
    } as unknown as Summary;

    const markup = render({ sampleAt: newestSampleAt(summary) });

    expect(markup).toContain("host-bar-freshness--stale");
    expect(markup).toContain(es.hostStale);
    // And the age on screen is the sample's, not the hub's: five minutes,
    // not seconds.
    expect(markup).toContain(es.hostBarSampleAge(formatAge(newestSampleAt(summary), "es")!));
  });

  // The dot beats by being remounted, and React remounts on a changed key.
  // So "the dot must beat only when the newest sample advances" is exactly
  // "the key must only change when the newest sample advances".
  it("keeps the pulse key stable across a poll that brought no new sample", () => {
    const silent = (generatedAt: string) => ({
      generated_at: generatedAt,
      cpu: [{ ts: "2026-11-27T09:58:00Z", value: 0.5 }],
      cpu_cores: [],
      temperatures: [],
      memory: [],
      memory_used_bytes: [],
      network_rx_bytes_per_second: [],
      network_tx_bytes_per_second: [],
      containers: [],
    } as unknown as Summary);

    const before = freshnessPulseKey(newestSampleAt(silent("2026-11-27T10:00:00Z")));
    const after = freshnessPulseKey(newestSampleAt(silent("2026-11-27T10:00:10Z")));
    expect(after).toBe(before);

    // A sample that really did arrive does change it, so the beat is not
    // simply switched off.
    const fresh = silent("2026-11-27T10:00:20Z");
    (fresh as unknown as { cpu: { ts: string; value: number }[] }).cpu = [{ ts: "2026-11-27T10:00:18Z", value: 0.6 }];
    expect(freshnessPulseKey(newestSampleAt(fresh))).not.toBe(before);
  });

  // The threshold is six collector cycles, the same one the processor panel
  // uses. A sample one second inside it is still fresh.
  it("does not call a sample stale one second before the threshold", () => {
    const markup = render({ sampleAt: new Date(Date.now() - (HOST_BAR_STALE_AFTER_SECONDS - 1) * 1000).toISOString() });
    expect(markup).not.toContain("host-bar-freshness--stale");
  });

  // An absent inventory is "the collector has not reported", which is not
  // "nothing is pending": no count may appear at all.
  it("shows no update count until an inventory exists", () => {
    expect(render({ updates: null })).not.toContain("host-bar-updates");
    expect(render({ updates: updates([]) })).toContain("Sin actualizaciones pendientes");
  });

  // Asserting the literal would pass even if the component hardcoded it,
  // which is the thing the rule forbids. Comparing against the dictionary
  // entry is what actually checks the string came from i18n.
  it("keeps the brand out of the component and in the dictionary", () => {
    expect(render()).toContain(`<h1>${es.brand}</h1>`);
  });
});

describe("HostBar host selector labels", () => {
  const named: Host = { ...host, id: "01J0000000000000000000AAAAAA", name: "garza", hostname: "garza.lan" };
  const reported: Host = { ...host, id: "01J0000000000000000000BBBBBB", name: "", hostname: "web-01.example.net" };
  const twin: Host = { ...host, id: "01J0000000000000000000CCCCCC", name: "", hostname: "web-01.example.net" };
  const bare: Host = { ...host, id: "01J0000000000000000000DDDDDD", name: "", hostname: "" };

  it("keeps the operator's name and tells apart hosts labelled by their agent", () => {
    const html = render({ hostID: named.id, host: named, hosts: [named, reported, twin, bare] });
    expect(html).toContain(`<option value="${named.id}" selected="">garza</option>`);
    // The hostname comes from the agent's manifest: the short id beside it
    // keeps two agents from showing the same label.
    expect(html).toContain(`<option value="${reported.id}">web-01.example.net · BBBBBB</option>`);
    expect(html).toContain(`<option value="${twin.id}">web-01.example.net · CCCCCC</option>`);
    expect(html).toContain(`<option value="${bare.id}">${bare.id}</option>`);
  });
});

describe("HostBar host name", () => {
  it("shows the short id beside an agent-reported hostname and the id for a blank one", () => {
    const reported: Host = { ...host, id: "01J0000000000000000000BBBBBB", name: "", hostname: "web-01.example.net" };
    expect(render({ hostID: reported.id, host: reported })).toContain(`<strong class="host-bar-name">web-01.example.net · BBBBBB</strong>`);
    const blank: Host = { ...host, id: "01J0000000000000000000DDDDDD", name: "", hostname: "   " };
    const html = render({ hostID: blank.id, host: blank, hosts: [blank, reported] });
    expect(html).toContain(`<strong class="host-bar-name">${blank.id}</strong>`);
    expect(html).toContain(`<option value="${blank.id}" selected="">${blank.id}</option>`);
  });
});
