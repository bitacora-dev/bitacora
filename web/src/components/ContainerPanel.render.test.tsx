import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ContainerSeries, Inventory } from "../api";
import { LocaleProvider } from "../i18n";
import { dictionaries } from "../i18n/dictionaries";
import ContainerPanel from "./ContainerPanel";

// Desktop, so the grid is expanded and its cells are in the markup.
beforeEach(() => {
  vi.stubGlobal("window", { matchMedia: () => ({ matches: false, addEventListener() {}, removeEventListener() {} }) });
});
afterEach(() => vi.unstubAllGlobals());

const T = "2026-11-27T09:01:00Z";

const series = (name: string): ContainerSeries => ({
  container_id: name.slice(0, 12).padEnd(12, "0"),
  container_name: name,
  cpu_cores_used: [{ ts: T, value: 0.25 }],
  memory_bytes: [{ ts: T, value: 1024 }],
});

const stateOf = (items: Record<string, string>[], reportedAt = new Date().toISOString()): Inventory => ({
  host_id: "host-1",
  kind: "docker_container",
  reported_at: reportedAt,
  schema: 1,
  items: items.map(({ name, ...attrs }) => ({ id: name.slice(0, 12).padEnd(12, "0"), name, attrs })),
});

const render = (containers: ContainerSeries[], state: Inventory | null = null) =>
  renderToStaticMarkup(<LocaleProvider><ContainerPanel containers={containers} formatBytes={(n) => `${n} B`} state={state} /></LocaleProvider>);

const es = dictionaries.es;

describe("ContainerPanel with reported state", () => {
  it("marks a stopped container with the word, not just a colour", () => {
    const html = render([series("web")], stateOf([
      { name: "web", state: "running" },
      { name: "backup", state: "exited", status: "Exited (0) 2 days ago" },
    ]));

    // The container that has no series at all is on the page.
    expect(html).toContain("backup");
    expect(html).toContain(es.containersStateLabel("exited"));
    expect(html).toContain("container-state--stopped");
    // And it is recessed rather than drawn as a live row.
    expect(html).toContain("container-cell--stopped");
  });

  it("replaces a stopped container's readings with the word and drops its meters", () => {
    const html = render([], stateOf([{ name: "backup", state: "exited" }]));

    expect(html).toContain(es.containersStoppedReading);
    // An empty meter track still reads as a measured zero.
    expect(html).not.toContain("container-meter");
  });

  it("states the running and stopped counts from the reported state", () => {
    const html = render([series("web"), series("db")], stateOf([
      { name: "web", state: "running" },
      { name: "db", state: "running" },
      { name: "backup", state: "exited" },
    ]));

    expect(html).toContain(es.containersActiveCount(2));
    expect(html).toContain(es.containersStoppedCount(1));
  });

  it("counts a paused container as neither running nor stopped", () => {
    const html = render([series("web")], stateOf([
      { name: "web", state: "running" },
      { name: "held", state: "paused" },
    ]));

    expect(html).toContain(es.containersActiveCount(1));
    expect(html).toContain(es.containersPausedCount(1));
    expect(html).not.toContain(es.containersStoppedCount(1));
    expect(html).toContain("container-state--paused");
  });

  it("calls out an unhealthy container in words as well as in gold", () => {
    const html = render([series("web")], stateOf([{ name: "web", state: "running", health: "unhealthy" }]));

    expect(html).toContain(es.containersHealthLabel("unhealthy"));
    expect(html).toContain("container-health--unhealthy");
    // Unhealthy is not a lifecycle state: it is still running.
    expect(html).toContain(es.containersStateLabel("running"));
  });

  it("says nothing about health for an image that defines no healthcheck", () => {
    const html = render([series("web")], stateOf([{ name: "web", state: "running" }]));

    expect(html).not.toContain("container-health");
    expect(html).not.toContain(es.containersHealthLabel("healthy"));
  });

  it("prints a state it does not know rather than reclassifying it", () => {
    const html = render([series("web")], stateOf([{ name: "web", state: "transmogrifying" }]));

    expect(html).toContain("transmogrifying");
    expect(html).toContain("container-state--unreported");
  });
});

describe("ContainerPanel folded header", () => {
  // The grid is folded on a phone, so the header alone has to state the
  // worst thing it hides, in words.
  const header = (html: string) => html.slice(html.indexOf("container-panel-totals"), html.indexOf("<ul"));

  it("states unhealthy and restarting containers in words", () => {
    const html = render([series("web"), series("loop")], stateOf([
      { name: "web", state: "running", health: "unhealthy" },
      { name: "loop", state: "restarting" },
    ]));
    const head = header(html);

    expect(head).toContain(es.containersUnhealthyCount(1));
    expect(head).toContain(es.containersRestartingCount(1));
    // The restarting one is not counted as running.
    expect(head).toContain(es.containersActiveCount(1));
    expect(head).not.toContain(es.containersActiveCount(2));
    expect(html).toContain("container-state--restarting");
  });

  it("states containers without a reported state", () => {
    const html = render([series("web"), series("mystery")], stateOf([
      { name: "web", state: "running" },
      { name: "mystery", state: "transmogrifying" },
    ]));

    expect(header(html)).toContain(es.containersUnreportedCount(1));
  });

  it("adds no extra clause when everything is healthy", () => {
    const html = render([series("web"), series("db")], stateOf([
      { name: "web", state: "running", health: "healthy" },
      { name: "db", state: "running" },
    ]));
    const head = header(html);

    expect(head).toContain(es.containersActiveCount(2));
    expect(head).not.toContain("container-panel-alert");
    expect(head).not.toContain(es.containersUnhealthyCount(0));
    expect(head).not.toContain(es.containersRestartingCount(0));
    expect(head).not.toContain(es.containersUnreportedCount(0));
    expect(head).not.toContain("sin estado");
  });

  it("names the age of a kept snapshot once it is older than a few cycles", () => {
    const old = new Date(Date.now() - 12 * 60_000).toISOString();
    const html = render([series("web")], stateOf([{ name: "web", state: "running" }], old));

    expect(header(html)).toContain("inventory-reported--stale");
    expect(header(html)).toContain(es.containersStateAge("hace 12 minutos"));
  });

  it("says nothing about age for a fresh snapshot", () => {
    const html = render([series("web")], stateOf([{ name: "web", state: "running" }]));

    expect(header(html)).not.toContain("inventory-reported--stale");
    expect(header(html)).not.toContain("Estado de");
  });

  it("never turns an unknown health word into a class name", () => {
    const html = render([series("web")], stateOf([{ name: "web", state: "running", health: "x\" onmouseover=\"1" }]));

    expect(html).toContain("container-health--other");
    expect(html).not.toContain("container-health--x");
  });
});

describe("ContainerPanel without reported state", () => {
  // The acceptance line for this change: with no docker-socket-proxy the
  // panel must not assert any container state at all.
  it("asserts no state and says so in words", () => {
    const html = render([series("web")]);

    expect(html).not.toContain("container-state");
    expect(html).not.toContain(es.containersStateLabel("running"));
    expect(html).not.toContain(es.containersStateLabel("exited"));
    // Asserted on the markup, not on the word: the note below explains
    // the silence in a sentence that legitimately contains "detenidos".
    expect(html).not.toContain("container-cell-reading--stopped");
    // And it explains the silence instead of leaving it to be guessed.
    expect(html).toContain(es.containersStateUnavailable);
  });

  it("does not infer lifecycle counts from telemetry", () => {
    const html = render([
      series("web"),
      { container_id: "quiet0000000", container_name: "quiet", cpu_cores_used: [{ ts: "2026-11-27T09:00:00Z", value: 1 }], memory_bytes: [] },
    ]);

    expect(html).not.toContain(es.containersStopped);
    expect(html).not.toContain(es.containersActiveCount(1));
    expect(html).not.toContain(es.containersStoppedCount(1));
  });

  it("does not print the proxy note on a host with no containers at all", () => {
    const html = render([]);
    expect(html).not.toContain(es.containersStateUnavailable);
  });
});

describe("ContainerPanel and the host's CPU consumers", () => {
  const renderWithHost = (hostBusyCores: number | null) =>
    renderToStaticMarkup(<LocaleProvider><ContainerPanel containers={[series("web")]} formatBytes={(n) => `${n} B`} hostBusyCores={hostBusyCores} /></LocaleProvider>);

  it("says in words when containers are not where the host's CPU goes", () => {
    const html = renderWithHost(31.6);
    expect(html).toContain("La CPU ocupada del host no está en los contenedores");
    expect(html).toContain("0,25 de 31,60 núcleos");
  });

  it("says nothing when containers are a real part of the load", () => {
    expect(renderWithHost(0.4)).not.toContain("no está en los contenedores");
  });

  it("says nothing without a current host figure", () => {
    expect(renderWithHost(null)).not.toContain("no está en los contenedores");
  });
});
