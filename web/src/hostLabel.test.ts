import { readdirSync, readFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { hostLabel, shortHostID } from "./hostLabel";

const ID = "01J0000000000000000000BBBBBB";

describe("hostLabel", () => {
  it("shows the operator's name alone", () => {
    expect(hostLabel({ id: ID, name: "garza", hostname: "web-01.example.net" })).toBe("garza");
  });

  it("puts the short id beside a hostname the agent reported", () => {
    expect(hostLabel({ id: ID, hostname: "web-01.example.net" })).toBe("web-01.example.net · BBBBBB");
    expect(hostLabel({ id: ID, name: "", hostname: "web-01.example.net" })).toBe("web-01.example.net · BBBBBB");
  });

  it("tells apart two agents that report the same hostname", () => {
    const twin = "01J0000000000000000000CCCCCC";
    expect(hostLabel({ id: ID, hostname: "web-01" })).not.toBe(hostLabel({ id: twin, hostname: "web-01" }));
  });

  it("falls back to the id for a hostname that is blank after trimming", () => {
    // Stored before the hub refused blank hostnames.
    for (const hostname of ["", "   ", "\u00a0", "\u3000\t"]) {
      expect(hostLabel({ id: ID, hostname })).toBe(ID);
    }
    expect(hostLabel({ id: ID })).toBe(ID);
  });

  it("treats a blank operator name as absent", () => {
    expect(hostLabel({ id: ID, name: "  ", hostname: "web-01" })).toBe("web-01 · BBBBBB");
    expect(hostLabel({ id: ID, name: " " })).toBe(ID);
  });

  it("keeps the short id at the last six characters of the id", () => {
    expect(shortHostID(ID)).toBe("BBBBBB");
    expect(shortHostID("abc")).toBe("abc");
  });
});

// The label rule lives in one place: no component builds its own fallback
// from name and hostname.
describe("host label fallback", () => {
  const SRC = resolve(__dirname);
  const files = (dir: string): string[] => readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) return files(path);
    return /\.tsx?$/.test(entry.name) && !/\.test\.tsx?$/.test(entry.name) ? [path] : [];
  });

  it("is only built by hostLabel", () => {
    const offenders = files(SRC)
      .filter((path) => !path.endsWith("hostLabel.ts"))
      .filter((path) => /\bhostname\s*(\|\||\?\?)/.test(readFileSync(path, "utf8")));
    expect(offenders).toEqual([]);
  });
});
