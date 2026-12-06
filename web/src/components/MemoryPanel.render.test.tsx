import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { Summary } from "../api";
import { LocaleProvider } from "../i18n";
import MemoryPanel from "./MemoryPanel";

const at = "2026-11-27T10:00:10Z";
const point = (value: number) => ({ ts: at, value });
const GB = 1024 ** 3;

const summary = (overrides: Partial<Summary> = {}): Summary =>
  ({
    memory: [point(0.4)],
    memory_total_bytes: [point(10 * GB)],
    memory_available_bytes: [point(6 * GB)],
    memory_used_bytes: [point(4 * GB)],
    memory_swap_total_bytes: [],
    memory_swap_free_bytes: [],
    memory_cache_bytes: [],
    memory_zfs_arc_bytes: [],
    ...overrides,
  }) as unknown as Summary;

const render = (s: Summary) =>
  renderToStaticMarkup(
    <LocaleProvider>
      <MemoryPanel summary={s} />
    </LocaleProvider>,
  );

describe("MemoryPanel breakdown", () => {
  it("names used, cache and free in a legend, not by colour alone", () => {
    const html = render(summary({ memory_cache_bytes: [point(2 * GB)] }));
    expect(html).toContain("memory-segments");
    expect(html).toContain("En uso");
    expect(html).toContain("Caché");
    expect(html).toContain("Libre");
    expect(html).toContain("memory-segment--cache");
    expect(html).not.toContain("Caché ZFS");
    expect(html).not.toContain("Este agente no reporta el desglose de caché");
  });

  it("adds the ZFS ARC segment only when the host reports one", () => {
    const html = render(summary({ memory_cache_bytes: [point(2 * GB)], memory_zfs_arc_bytes: [point(1 * GB)] }));
    expect(html).toContain("Caché ZFS (ARC)");
    expect(html).toContain("En uso, sin caché ZFS");
    expect(html).toContain("memory-segment--arc");
  });

  it("says the split is missing instead of drawing a cache of zero", () => {
    const html = render(summary());
    expect(html).toContain("Disponible");
    expect(html).toContain("Este agente no reporta el desglose de caché.");
    expect(html).not.toContain("memory-segment--cache");
  });

  it("falls back to the plain bar before total and available arrive", () => {
    const html = render(summary({ memory_total_bytes: [], memory_available_bytes: [] }));
    expect(html).not.toContain("memory-segments");
    expect(html).toContain("usage-bar--memory");
  });
});
