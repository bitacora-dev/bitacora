import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { MDAction, MDKind } from "../parity";
import { LocaleProvider } from "../i18n";
import { en } from "../i18n/locales/en";
import { es } from "../i18n/locales/es";
import MDMismatchNote from "./MDMismatchNote";

const render = (kind: MDKind, count: number | null, lastAction: MDAction | null, previous: number | null) =>
  renderToStaticMarkup(<LocaleProvider><MDMismatchNote kind={kind} count={count} lastAction={lastAction} previous={previous} /></LocaleProvider>);

describe("MDMismatchNote", () => {
  it("stays quiet for a zero or absent count", () => {
    expect(render("mirror", 0, "check", null)).toBe("");
    expect(render("parity", 0, "check", null)).toBe("");
    expect(render("mirror", null, "check", null)).toBe("");
  });

  it("explains a stable mirror count as informational", () => {
    const html = render("mirror", 3328, "check", 3328);
    expect(html).toContain(es.parityMDMismatchUnit.check);
    expect(html).toContain(es.parityMDMirrorReading);
    expect(html).toContain(es.parityMDTrendStable(es.parityMDSectors("3328")));
    expect(html).not.toContain("disk-usage-warning");
  });

  it("marks a grown mirror count as a warning", () => {
    const html = render("mirror", 4096, "check", 3328);
    expect(html).toContain(es.parityMDMirrorReading);
    expect(html).toContain(`class="disk-usage-warning">${es.parityMDTrendGrown(es.parityMDSectors("3328"))}<`);
  });

  it("says the previous value is unknown instead of guessing a trend", () => {
    const html = render("mirror", 3328, "check", null);
    expect(html).toContain(es.parityMDTrendUnknown);
    expect(html).not.toMatch(/estable|inocua/i);
    expect(html).not.toContain("disk-usage-warning");
  });

  it("warns about any parity mismatch after a check", () => {
    const html = render("parity", 3, "check", null);
    expect(html).toContain(es.parityMDMismatchUnit.check);
    expect(html).toContain(`class="disk-usage-warning">${es.parityMDParityReading}<`);
    expect(html).not.toContain(es.parityMDMirrorReading);
    expect(html).not.toContain(es.parityMDTrendUnknown);
  });

  it("does not interpret a count no completed check produced", () => {
    const html = render("parity", 3, null, null);
    expect(html).toContain(es.parityMDMismatchUnverified);
    expect(html).not.toContain("disk-usage-warning");
    expect(html).not.toContain(es.parityMDParityReading);
  });

  it("describes mirror mismatches without assuming corruption or a trend", () => {
    expect(en.parityMDMirrorReading).toContain("does not necessarily mean");
    expect(en.parityMDMirrorReading).toContain("most common cause");
    expect(es.parityMDMirrorReading).toContain("no implica necesariamente");
    expect(es.parityMDMirrorReading).toContain("causa más común");
    expect(en.parityMDMirrorReading).not.toMatch(/stable|harmless/i);
    expect(es.parityMDMirrorReading).not.toMatch(/estable|inocua/i);
  });

  it("never recommends a repair or calls the disk failed in either locale", () => {
    for (const dict of [en, es]) {
      const copy = [dict.parityMDMismatchUnit.check, dict.parityMDMismatchUnit.repair, dict.parityMDMismatchUnverified, dict.parityMDMirrorReading,
        dict.parityMDParityReading, dict.parityMDTrendUnknown, dict.parityMDTrendStable("1"), dict.parityMDTrendGrown("1")].join(" ");
      expect(copy).not.toMatch(/run a repair|ejecut[ae] una reparación|failed|fallad|averiad/i);
    }
  });
});
