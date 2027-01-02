import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { Inventory, Summary } from "../api";
import { LocaleProvider } from "../i18n";
import type { Locale } from "../i18n/dictionaries";
import { buildConsumerView } from "../cpuConsumers";
import ConstantsBand from "./ConstantsBand";

const point = (ts: string, value: number) => ({ ts, value });

const summary = (overrides: Partial<Summary> = {}): Summary => ({
  host_id: "host-a",
  generated_at: "2026-11-27T10:00:00Z",
  window_secs: 900,
  cpu: [],
  cpu_cores: [],
  temperatures: [],
  memory: [],
  memory_total_bytes: [],
  memory_available_bytes: [],
  memory_used_bytes: [],
  memory_swap_total_bytes: [],
  memory_swap_free_bytes: [],
  network_rx_bytes_per_second: [],
  network_tx_bytes_per_second: [],
  disk_read_bytes_per_second: [],
  disk_written_bytes_per_second: [],
  disk_io: [],
  uptime_seconds: [],
  load_average_1m: [],
  load_average_5m: [],
  load_average_15m: [],
  memory_cache_bytes: [],
  memory_shmem_bytes: [],
  memory_zfs_arc_bytes: [],
  public_surface: {
    ssh_failed_logins_total: [],
    ssh_failed_logins_per_minute: [],
    fail2ban_jails_total: [],
    fail2ban_banned_total: [],
    firewall_rules_total: [],
    ovh_traffic_used_ratio: [],
  },
  containers: [],
  vms: [],
  events: [],
  jobs: [],
  ...overrides,
});

const disks = (items: Inventory["items"]): Inventory => ({
  host_id: "host-a",
  kind: "disk",
  reported_at: "2026-11-27T10:00:00Z",
  schema: 1,
  items,
});

function render(node: Parameters<typeof renderToStaticMarkup>[0], locale: Locale = "es"): string {
  return renderToStaticMarkup(<LocaleProvider initialLocale={locale}>{node}</LocaleProvider>);
}

describe("ConstantsBand", () => {
  it("says an unreported signal in words and never draws it as zero", () => {
    const html = render(<ConstantsBand summary={summary()} disks={null} temperature={null} powerWatts={null} />);
    expect(html).toContain("Sin muestras todavía");
    expect(html).toContain("El agente todavía no ha reportado discos");
    // No trace at all when there is nothing to trace.
    expect(html).not.toContain("sparkline");
    // A "0 %" here would assert an idle processor the hub never measured.
    expect(html).not.toContain(">0 %<");
  });

  it("draws the six cells with their window traces once data arrives", () => {
    const html = render(
      <ConstantsBand
        summary={summary({
          cpu: [point("2026-11-27T10:00:00Z", 0.2), point("2026-11-27T10:00:10Z", 0.25)],
          memory: [point("2026-11-27T10:00:10Z", 0.5)],
          memory_used_bytes: [point("2026-11-27T10:00:10Z", 500)],
          memory_total_bytes: [point("2026-11-27T10:00:10Z", 1000)],
          network_rx_bytes_per_second: [point("2026-11-27T10:00:10Z", 2048)],
          network_tx_bytes_per_second: [point("2026-11-27T10:00:10Z", 1024)],
        })}
        disks={disks([{ id: "/", name: "/", attrs: { device: "/dev/sda1", smart_status: "passed", capacity_bytes: "1000", used_bytes: "600" } }])}
        temperature={{ chip: "coretemp-isa-0000", sensor: "package_id_0", value: 46.5, package: true }}
        powerWatts={31.2}
      />,
    );
    expect(html.match(/class="band-cell"/g)).toHaveLength(6);
    expect(html).toContain("46,5 °C");
    expect(html).toContain("31,2 W");
    expect(html).toContain("1 disco");
    expect(html).toContain("1 con SMART correcto");
    expect(html).toContain("sparkline--cyan");
    expect(html).toContain("sparkline--green");
  });

  it("counts a disk with no SMART verdict as unreported, not as healthy", () => {
    const html = render(
      <ConstantsBand
        summary={summary()}
        disks={disks([{ id: "/", name: "/", attrs: { device: "/dev/sda1", capacity_bytes: "1000", used_bytes: "100" } }])}
        temperature={null}
        powerWatts={null}
      />,
    );
    expect(html).toContain("1 sin veredicto SMART");
    expect(html).not.toContain("con SMART correcto");
  });

  it("never passes a hottest-core reading off as the package temperature", () => {
    // web/DESIGN.md: a host with no package sensor shows its hottest core and
    // says so. The band sits right above the processor panel, which tags the
    // same number; a bare "46,5 °C" here would contradict it.
    const html = render(
      <ConstantsBand
        summary={summary()}
        disks={null}
        temperature={{ chip: "coretemp-isa-0000", sensor: "core_3", value: 46.5, package: false }}
        powerWatts={null}
      />,
    );
    expect(html).toContain("46,5 °C en el núcleo más caliente");
  });

  it("says disk I/O is not reported, in words, and never as 0 B/s", () => {
    const html = render(<ConstantsBand summary={summary()} disks={null} temperature={null} powerWatts={null} />);
    expect(html).toContain("E/S de disco no reportada");
    expect(html).not.toContain("0 B/s");
  });

  it("shows read and write rates, total and the busiest device", () => {
    const at = "2026-11-27T10:00:10Z";
    const html = render(
      <ConstantsBand
        summary={summary({
          disk_read_bytes_per_second: [point(at, 2048)],
          disk_written_bytes_per_second: [point(at, 1024)],
          disk_io: [
            { device: "sda", read_bytes_per_second: [point(at, 2048)], written_bytes_per_second: [point(at, 0)] },
            { device: "sdb", read_bytes_per_second: [point(at, 0)], written_bytes_per_second: [point(at, 1024)] },
          ],
        })}
        disks={null}
        temperature={null}
        powerWatts={null}
      />,
    );
    expect(html).toContain("Disco · E/S");
    expect(html).toContain("Lectura 2 kB/s");
    expect(html).toContain("Escritura 1 kB/s");
    expect(html).toContain("Más activo: sda");
  });

  it("keeps a measured idle disk as zero but names a missing direction", () => {
    const at = "2026-11-27T10:00:10Z";
    const idle = render(
      <ConstantsBand
        summary={summary({ disk_read_bytes_per_second: [point(at, 0)], disk_written_bytes_per_second: [point(at, 0)] })}
        disks={null}
        temperature={null}
        powerWatts={null}
      />,
    );
    expect(idle).toContain("Lectura 0 B/s");
    const partial = render(
      <ConstantsBand summary={summary({ disk_read_bytes_per_second: [point(at, 10)] })} disks={null} temperature={null} powerWatts={null} />,
    );
    expect(partial).toContain("Escritura no reportada");
    expect(partial).not.toContain("Escritura 0");
  });

  describe("a reading the agent stopped", () => {
    const threeDaysAgo = () => new Date(Date.now() - 3 * 24 * 60 * 60 * 1000).toISOString();
    const stopped = (collectors: string[]) => summary({
      collector_stops: collectors.map((collector) => ({ collector, since: threeDaysAgo(), reason: "exceeded its 5s timeout 3 times in a row" })),
    });

    it("says no samples yet when nothing explains the silence", () => {
      const html = render(<ConstantsBand summary={summary({ collector_stops: [] })} disks={null} temperature={null} powerWatts={null} />, "en");
      expect(html).toContain("No samples yet");
      expect(html).toContain("Disk I/O not reported");
      expect(html).not.toContain("Reading stopped by the agent");
    });

    it("says the agent stopped CPU and disk I/O, since when, and how to resume them (en)", () => {
      const html = render(<ConstantsBand summary={stopped(["cpu", "diskio"])} disks={null} temperature={null} powerWatts={null} />, "en");
      expect(html.match(/Reading stopped by the agent/g)).toHaveLength(2);
      expect(html).toContain("3 days ago");
      expect(html).toContain("restarting the agent resumes it");
      expect(html).toContain('Processor</span><strong class="band-cell-value">Reading stopped by the agent<');
      expect(html).toContain('Disk · I/O</span><strong class="band-cell-value">Reading stopped by the agent<');
      expect(html).not.toContain("Disk I/O not reported");
    });

    it("says the same in Spanish", () => {
      const html = render(<ConstantsBand summary={stopped(["cpu", "diskio"])} disks={null} temperature={null} powerWatts={null} />, "es");
      expect(html.match(/Lectura detenida por el agente/g)).toHaveLength(2);
      expect(html).toContain("desde hace 3 días");
      expect(html).toContain("reiniciar el agente la reanuda");
      expect(html).not.toContain("E/S de disco no reportada");
    });

    it("says when the agent retries the reading, in both languages (ADR-0036)", () => {
      const inTwentyMinutes = new Date(Date.now() + 20 * 60 * 1000).toISOString();
      const retrying = summary({
        collector_stops: [{ collector: "cpu", since: threeDaysAgo(), reason: "retry failed", retry_at: inTwentyMinutes }],
      });
      const en = render(<ConstantsBand summary={retrying} disks={null} temperature={null} powerWatts={null} />, "en");
      expect(en).toContain("Reading stopped by the agent");
      expect(en).toContain("the agent retries it in 20 minutes");
      expect(en).toContain("restarting the agent resumes it now");
      const es = render(<ConstantsBand summary={retrying} disks={null} temperature={null} powerWatts={null} />, "es");
      expect(es).toContain("el agente la reintenta dentro de 20 minutos");
      expect(es).toContain("reiniciar el agente la reanuda ya");
    });

    it("never shows a value read before the stop as the live one", () => {
      const before = new Date(Date.now() - 3 * 24 * 60 * 60 * 1000 - 10_000).toISOString();
      const html = render(<ConstantsBand
        summary={summary({ cpu: [point(before, 0.37)], collector_stops: [{ collector: "cpu", since: threeDaysAgo() }] })}
        disks={null}
        temperature={null}
        powerWatts={null}
      />, "en");
      expect(html).toContain("Reading stopped by the agent");
      expect(html).not.toContain("37%");
    });

    it("only marks the tile of the collector that stopped", () => {
      const html = render(<ConstantsBand summary={stopped(["diskio"])} disks={null} temperature={null} powerWatts={null} />, "en");
      expect(html.match(/Reading stopped by the agent/g)).toHaveLength(1);
      expect(html).toContain("No samples yet");
    });

    it("tolerates a hub that predates collector_stops", () => {
      const legacy = summary();
      delete (legacy as Partial<Summary>).collector_stops;
      const html = render(<ConstantsBand summary={legacy} disks={null} temperature={null} powerWatts={null} />, "en");
      expect(html).toContain("No samples yet");
    });
  });
});

describe("ConstantsBand top CPU consumer", () => {
  const NOW = Date.parse("2026-12-30T10:00:42Z");
  const consumers = (overrides: Partial<NonNullable<Summary["cpu_consumers"]>> = {}) => buildConsumerView({
    state: "current",
    interval_seconds: 30,
    reported_at: "2026-12-30T10:00:30Z",
    window_start: "2026-12-30T10:00:00Z",
    window_end: "2026-12-30T10:00:30Z",
    online_cpus: 32,
    host_busy_cores: 31.6,
    other_cores: 1.1,
    unattributed_cores: 0.3,
    coverage: "full",
    top: [{ id: "system.slice/actions.runner.example-org-widgets.runner-01.service", kind: "systemd_unit", cores: 30.2, user_cores: 29, system_cores: 1.2 }],
    ...overrides,
  }, null);

  it("names the top consumer and its figure in cores", () => {
    const html = render(<ConstantsBand summary={summary()} disks={null} temperature={null} powerWatts={null} consumers={consumers()} now={NOW} />);
    expect(html).toContain("band-consumer");
    expect(html).toContain('title="system.slice/actions.runner.example-org-widgets.runner-01.service"');
    expect(html).toContain('<span class="consumer-name-tail">runner-01</span>');
    expect(html).toContain("30,20 de 32 núcleos");
    expect(html).toContain("Mayor consumidor:");
  });

  it("keeps the temperature beside the consumer", () => {
    const html = render(<ConstantsBand summary={summary()} disks={null} temperature={{ chip: "coretemp-isa-0000", sensor: "package_id_0", value: 46.5, package: true }} powerWatts={null} consumers={consumers()} now={NOW} />);
    expect(html).toContain("46,5 °C");
    expect(html).toContain("runner-01");
  });

  it("dates a stale top consumer instead of presenting it as current", () => {
    const html = render(<ConstantsBand summary={summary()} disks={null} temperature={null} powerWatts={null} consumers={consumers({ state: "stale", window_end: "2026-12-30T09:55:30Z", window_start: "2026-12-30T09:55:00Z" })} now={NOW} />);
    expect(html).toContain("band-consumer--stale");
    expect(html).toContain("hace 5 min");
  });

  it("says the host clock is ahead instead of dating a future snapshot as now", () => {
    const html = render(<ConstantsBand summary={summary()} disks={null} temperature={null} powerWatts={null} consumers={consumers({ state: "stale", window_end: "2026-12-30T12:00:30Z", window_start: "2026-12-30T12:00:00Z" })} now={NOW} />);
    expect(html).toContain("Reloj del host adelantado");
    expect(html).not.toContain("ahora");
  });

  it("says an idle host is idle rather than naming a consumer of nothing", () => {
    const html = render(<ConstantsBand summary={summary()} disks={null} temperature={null} powerWatts={null} consumers={consumers({ host_busy_cores: 0.05, other_cores: 0.01, unattributed_cores: 0.01, top: [{ id: "system.slice/a.service", kind: "systemd_unit", cores: 0.03, user_cores: 0.03, system_cores: 0 }] })} now={NOW} />, "en");
    expect(html).toContain("Idle: nothing stands out");
    expect(html).not.toContain("a.service");
  });

  it("says there is no data, not idle, when the snapshot carries no usable figure", () => {
    const html = render(<ConstantsBand summary={summary()} disks={null} temperature={null} powerWatts={null} consumers={consumers({ host_busy_cores: undefined, other_cores: undefined, unattributed_cores: undefined, top: [] })} now={NOW} />);
    expect(html).toContain("Consumidores: sin datos");
    expect(html).not.toContain("En reposo");
  });

  it("says why there is no consumer instead of the generic no-context line", () => {
    const notDeclared = render(<ConstantsBand summary={summary()} disks={null} temperature={null} powerWatts={null} consumers={buildConsumerView({ state: "not_declared", interval_seconds: 30, top: [] }, null)} now={NOW} />);
    // Only the Processor cell: the other cells keep their own generic line.
    const processorCell = notDeclared.split('class="band-cell"')[1];
    expect(processorCell).toContain("El agente no informa de quién usa la CPU");
    expect(processorCell).not.toContain("Sin datos de contexto reportados");
    const unavailable = render(<ConstantsBand summary={summary()} disks={null} temperature={null} powerWatts={null} consumers={buildConsumerView({ state: "unavailable", reason: "cgroup v2 unified hierarchy not mounted", interval_seconds: 30, top: [] }, null)} now={NOW} />, "en");
    expect(unavailable).toContain("Consumers unavailable: cgroup v2 unified hierarchy not mounted");
    const noData = render(<ConstantsBand summary={summary()} disks={null} temperature={null} powerWatts={null} consumers={buildConsumerView({ state: "no_data", interval_seconds: 30, top: [] }, null)} now={NOW} />);
    expect(noData).toContain("Consumidores: sin datos todavía");
  });

  it("keeps the generic line on a hub that predates consumers", () => {
    const html = render(<ConstantsBand summary={summary()} disks={null} temperature={null} powerWatts={null} consumers={null} now={NOW} />);
    expect(html.split('class="band-cell"')[1]).toContain("Sin datos de contexto reportados");
  });
});
