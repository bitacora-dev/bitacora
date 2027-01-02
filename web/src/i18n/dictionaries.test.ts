import { describe, expect, it } from "vitest";
import { dictionaries, locales } from "./dictionaries";

function keyPaths(value: unknown, prefix = ""): string[] {
  if (typeof value !== "object" || value === null) {
    return [prefix];
  }
  return Object.entries(value).flatMap(([key, v]) => keyPaths(v, prefix ? `${prefix}.${key}` : key));
}

describe("i18n dictionaries", () => {
  it("expose the exact same set of keys in every locale", () => {
    const [first, ...rest] = locales.map((locale) => keyPaths(dictionaries[locale]).sort());
    for (const other of rest) {
      expect(other).toEqual(first);
    }
  });
});

describe("cpu consumer copy", () => {
  it("translates every consumer kind ADR-0033 defines, in every locale", () => {
    for (const locale of locales) {
      const t = dictionaries[locale];
      for (const kind of ["systemd_unit", "systemd_slice", "user_slice", "container", "vm"]) {
        // A reader's word, not the wire token: no underscores, never blank.
        expect(t.cpuConsumerKind(kind), `${locale}:${kind}`).not.toContain("_");
        expect(t.cpuConsumerKind(kind).trim()).not.toBe("");
        if (locale === "es") expect(t.cpuConsumerKind(kind)).not.toBe(kind);
      }
      expect(t.cpuConsumerKind("something_new")).toBe("something_new");
    }
  });

  it("names every coverage reason the collector sends, in every locale", () => {
    for (const locale of locales) {
      const t = dictionaries[locale];
      for (const reason of ["inconsistent_window", "unreadable_cgroup", "cgroup_limit"]) {
        expect(t.cpuConsumersCoverageReason(reason), `${locale}:${reason}`).not.toBe(reason);
      }
      expect(t.cpuConsumersCoverageReason("future_reason")).toBe("future_reason");
    }
  });
});
