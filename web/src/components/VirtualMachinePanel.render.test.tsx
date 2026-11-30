import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { Inventory, VMSeries } from "../api";
import { formatBytes } from "../bytes";
import { LocaleProvider } from "../i18n";
import VirtualMachinePanel from "./VirtualMachinePanel";

const BUILDER = "4dea22b3-1fa6-4d52-a36f-331ed7bbea3c";
const ARCHIVE = "9f1c0a77-2b3d-4e55-8a01-77c2d5e4f6b8";

const inventory = (items: Inventory["items"]): Inventory => ({
  host_id: "host-a",
  kind: "vm",
  reported_at: "2026-11-29T12:00:00Z",
  schema: 1,
  items,
});

const bytes = (value: number) => formatBytes(value, "es-ES");

function render(inv: Inventory | null, vms: VMSeries[] = []) {
  return renderToStaticMarkup(
    <LocaleProvider>
      <VirtualMachinePanel inventory={inv} vms={vms} formatBytes={bytes} />
    </LocaleProvider>,
  );
}

describe("VirtualMachinePanel", () => {
  it("is not drawn at all on a host without libvirt", () => {
    // The collector only registers when the vm.libvirt capability is
    // detected, so a missing inventory means "no libvirt here". Spending a
    // row of a dense overview on the absence of a feature is the thing this
    // guards against.
    expect(render(null)).toBe("");
  });

  it("is not drawn when libvirt is present but has no domains", () => {
    // web/DESIGN.md: an optional inventory with no items renders nothing
    // rather than an empty panel.
    expect(render(inventory([]))).toBe("");
    expect(render(inventory(null as unknown as Inventory["items"]))).toBe("");
  });

  it("ignores a leftover series on a row that is not running", () => {
    // The hub's window keeps a VM's last points after it stops. Next to
    // "Paused", an 80 % reading would claim the VM is still working.
    const html = render(
      inventory([
        { id: ARCHIVE, name: "archive", attrs: { state: "paused", running: "false", vcpu_count: "1", memory_bytes: "2147483648" } },
      ]),
      [{ uuid: ARCHIVE, name: "archive", cpu_cores_used: [{ ts: "2026-11-29T12:00:00Z", value: 0.8 }] }],
    );
    expect(html).toContain("En pausa");
    expect(html).toContain("Sin lectura");
    expect(html).not.toMatch(/80\s?%/);
  });

  it("shows a running and a shut-off VM with its state in words", () => {
    const html = render(
      inventory([
        {
          id: BUILDER,
          name: "builder",
          attrs: { state: "running", running: "true", vcpu_count: "4", memory_bytes: "4294967296", max_memory_bytes: "8589934592" },
        },
        {
          id: ARCHIVE,
          name: "archive",
          attrs: { state: "shutoff", running: "false", vcpu_count: "2", memory_bytes: "2147483648", max_memory_bytes: "2147483648" },
        },
      ]),
      [{ uuid: BUILDER, name: "builder", cpu_cores_used: [{ ts: "2026-11-29T12:00:00Z", value: 1 }] }],
    );

    expect(html).toContain("builder");
    expect(html).toContain("archive");
    // State in words, not a colour and not a raw libvirt key.
    expect(html).toContain("En marcha");
    expect(html).toContain("Apagada");
    // The header counts only what is actually running.
    expect(html).toContain("1 en marcha");
    expect(html).toContain("1 detenida");
    // 1 core of 4 vCPUs.
    expect(html).toContain("25");
    expect(html).toContain("4 vCPU");
    expect(html).toContain("2 vCPU");
  });

  it("draws no CPU meter for a VM that reports no load", () => {
    const html = render(
      inventory([{ id: ARCHIVE, name: "archive", attrs: { state: "shutoff", running: "false", vcpu_count: "2", memory_bytes: "2147483648" } }]),
    );
    // A stopped VM must not get a bar at 0 %: that reads as running and idle.
    expect(html).not.toContain("vm-meter");
    expect(html).toContain("vm-cpu-unknown");
    expect(html).toContain("vm-row--idle");
  });

  it("only shows the memory ceiling when it differs from the current allocation", () => {
    const growable = render(
      inventory([{ id: BUILDER, name: "builder", attrs: { running: "true", vcpu_count: "1", memory_bytes: "4294967296", max_memory_bytes: "8589934592" } }]),
    );
    expect(growable).toContain("vm-memory-max");

    const fixed = render(
      inventory([{ id: BUILDER, name: "builder", attrs: { running: "true", vcpu_count: "1", memory_bytes: "4294967296", max_memory_bytes: "4294967296" } }]),
    );
    // Restating the same number in a denser second line earns nothing.
    expect(fixed).not.toContain("vm-memory-max");
  });

  it("renders a state libvirt added after this build rather than a blank cell", () => {
    const html = render(inventory([{ id: BUILDER, name: "builder", attrs: { state: "unknown_99", running: "false" } }]));
    expect(html).toContain("Estado no reconocido");
  });

  it("keeps the uuid out of the scanned text and in the row's title", () => {
    const html = render(inventory([{ id: BUILDER, name: "builder", attrs: { state: "running", running: "true", vcpu_count: "1" } }]));
    expect(html).toContain(`title="builder · ${BUILDER}"`);
  });

  it("gives every row a screen-reader sentence for its CPU reading", () => {
    const html = render(
      inventory([{ id: BUILDER, name: "builder", attrs: { state: "running", running: "true", vcpu_count: "2" } }]),
      [{ uuid: BUILDER, name: "builder", cpu_cores_used: [{ ts: "2026-11-29T12:00:00Z", value: 1 }] }],
    );
    expect(html).toContain("de sus vCPU asignadas");
  });
});
