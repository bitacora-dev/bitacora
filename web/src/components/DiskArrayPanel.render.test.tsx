import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { Inventory } from "../api";
import { LocaleProvider } from "../i18n";
import DiskArrayPanel from "./DiskArrayPanel";

const inventory = (items: Inventory["items"]): Inventory => ({ host_id: "host-a", kind: "disk", reported_at: "2026-10-08T10:00:00Z", schema: 1, items });

describe("DiskArrayPanel", () => {
  it("flags a nearly full disk on its usage while the health light stays on SMART", () => {
    const html = renderToStaticMarkup(<LocaleProvider><DiskArrayPanel inventory={inventory([
      { id: "/", name: "/", attrs: { device: "/dev/sda1", smart_status: "passed", capacity_bytes: "1000", used_bytes: "950", available_bytes: "50" } },
    ])} /></LocaleProvider>);

    expect(html).toContain("disk-status-light--ok");
    expect(html).toContain("Correcto");
    expect(html).toContain('class="disk-usage-warning">Casi lleno<');
    expect(html).toContain("usage-bar--nearly-full");
  });

  it("does not flag usage below the threshold", () => {
    const html = renderToStaticMarkup(<LocaleProvider><DiskArrayPanel inventory={inventory([
      { id: "/", name: "/", attrs: { device: "/dev/sda1", smart_status: "passed", capacity_bytes: "1000", used_bytes: "400", available_bytes: "600" } },
    ])} /></LocaleProvider>);

    expect(html).not.toContain("Casi lleno");
  });

  it("shows no disk count at all until the agent reports the inventory", () => {
    // Absent is not zero: a "0" badge beside "not reported yet" would read as
    // "this machine has no disks", which is a fact the hub never sent.
    const html = renderToStaticMarkup(<LocaleProvider><DiskArrayPanel inventory={null} /></LocaleProvider>);

    expect(html).not.toContain("inventory-count");
    expect(html).toContain("Este inventario todavía no ha sido reportado");
  });

  it("does show a zero count once the agent reports an empty inventory", () => {
    const html = renderToStaticMarkup(<LocaleProvider><DiskArrayPanel inventory={inventory([])} /></LocaleProvider>);

    expect(html).toContain('<span class="inventory-count">0</span>');
  });

  const job = (name: string, status: string, stats: Record<string, unknown>, finished = "2026-10-08T11:00:00Z") => ({
    id: "job-1", job_name: name, host_id: "host-a", started_at: "2026-10-08T10:00:00Z", finished_at: finished, duration_seconds: 0,
    status, exit_code: 0, stats, schema: 1,
  }) as never;
  const render = (items: Inventory["items"], jobs: never[]) =>
    renderToStaticMarkup(<LocaleProvider><DiskArrayPanel inventory={inventory(items)} jobs={jobs} /></LocaleProvider>);

  it("paints no parity line on a host without md arrays or SnapRAID", () => {
    const html = render([{ id: "/", name: "/", attrs: { device: "/dev/sda1", fstype: "ext4" } }], []);
    expect(html).not.toContain("parity-status");
    expect(html).not.toContain("paridad");
  });

  it("says the parity state is unknown when SnapRAID is configured but never ran sync or scrub", () => {
    const html = render([{ id: "/mnt/d1", name: "/mnt/d1", attrs: { device: "/dev/sdb1", array_type: "storage.snapraid", array_role: "data" } }], [job("snapraid status", "success", { errors: 0, files_checked: 9 })]);
    expect(html).toContain("Estado de paridad desconocido");
    expect(html).not.toContain("paridad válida");
  });

  it("ignores non-parity SnapRAID commands and never calls them valid", () => {
    const html = render([], [job("snapraid diff", "success", { errors: 0, files_checked: 9 })]);
    expect(html).not.toContain("parity-status");
  });

  it("claims validity only for a successful sync with zero errors and checked files", () => {
    expect(render([], [job("snapraid sync", "success", { errors: 0, files_checked: 9 })])).toContain("paridad válida");
    const noEvidence = render([], [job("snapraid sync", "success", {})]);
    expect(noEvidence).not.toContain("paridad válida");
    expect(noEvidence).toContain("número de errores no informado");
  });

  it("shows supplied progress for a running SnapRAID scrub", () => {
    const html = render([], [job("snapraid scrub", "running", { files_checked: 25, files_total: 100 }, "0001-01-01T00:00:00Z")]);
    expect(html).toContain("SnapRAID scrub en curso, 25");
  });

  it("lists every md array, with a real percentage and wording true for the level", () => {
    const md = (device: string, level: string, attrs: Record<string, string>) => ({ id: device, name: device, attrs: { device, array_type: "storage.mdraid", array_level: level, ...attrs } });
    const html = render([
      md("/dev/md0", "raid1", { parity_action: "idle", parity_mismatch_count: "0", parity_last_action: "check" }),
      md("/dev/md1", "raid5", { parity_action: "resync", parity_progress: "25 / 100" }),
      md("/dev/md2", "raid0", { parity_action: "idle" }),
    ], []);
    const parity = html.slice(html.indexOf('class="parity-status"'), html.indexOf("</div>", html.indexOf('class="parity-status"')));
    expect(parity).toContain("/dev/md1 · Paridad: resincronización en curso, 25");
    expect(parity).toContain("/dev/md0 · Espejo");
    expect(parity).not.toContain("/dev/md2");
    expect(parity).not.toContain("25 / 100");
  });

  const mdArray = (level: string, attrs: Record<string, string>) => [{ id: "m", name: "m", attrs: { device: "/dev/md0", array_type: "storage.mdraid", array_level: level, parity_action: "idle", ...attrs } }];

  it("keeps a zero mirror count quiet", () => {
    const html = render(mdArray("raid1", { parity_last_action: "check", parity_mismatch_count: "0" }), []);
    expect(html).toContain("discrepancias: 0 sectores");
    expect(html).not.toContain("disk-usage-warning");
    expect(html).not.toContain("intercambio");
  });

  it("explains a mirror count in sectors and says the previous check is unknown", () => {
    // The hub keeps only the latest inventory snapshot, so the panel never
    // has a previous completed check to compare with.
    const html = render(mdArray("raid1", { parity_last_action: "check", parity_mismatch_count: "3328" }), []);
    expect(html).toContain("discrepancias: 3328 sectores");
    expect(html).toContain("última comprobación");
    expect(html).toContain("intercambio");
    expect(html).toContain("Se desconoce la comprobación anterior");
    expect(html).not.toContain("disk-usage-warning");
  });

  it("warns about a parity mismatch after a check, but keeps zero quiet", () => {
    expect(render(mdArray("raid5", { parity_last_action: "check", parity_mismatch_count: "3" }), [])).toContain('class="disk-usage-warning">En una matriz con paridad');
    const zero = render(mdArray("raid5", { parity_last_action: "check", parity_mismatch_count: "0" }), []);
    expect(zero).toContain("discrepancias: 0 sectores");
    expect(zero).not.toContain("disk-usage-warning");
  });

  it("keeps the unknown text when the mismatch count is absent", () => {
    const html = render(mdArray("raid1", { parity_last_action: "check" }), []);
    expect(html).toContain("discrepancias: —");
    expect(html).not.toContain("sectores");
  });

  it("does not attribute a count to a check when the last action is unknown", () => {
    const html = render(mdArray("raid5", { parity_mismatch_count: "3" }), []);
    expect(html).toContain("No se conoce ninguna comprobación completada");
    expect(html).not.toContain("disk-usage-warning");
  });

  it("does not print a number for an md action without usable progress", () => {
    const html = render([{ id: "m", name: "m", attrs: { device: "/dev/md1", array_type: "storage.mdraid", array_level: "raid6", parity_action: "check", parity_progress: "none" } }], []);
    expect(html).toContain("progreso desconocido");
  });

  it("words an unknown ZFS member count instead of printing a raw string", () => {
    const html = render([{ id: "t", name: "t", attrs: { device: "tank/data", array_type: "storage.zfs", array_level: "tank", array_health: "healthy" } }], []);
    expect(html).toContain("número de discos desconocido");
    expect(html).not.toContain("unknown discos");
  });
});
