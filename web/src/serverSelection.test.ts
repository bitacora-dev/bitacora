import { describe, expect, it } from "vitest";
import { selectAccessibleHost, hostReporting } from "./serverSelection";
const hosts = [{ id: "a", name: "Alpha" }, { id: "b", hostname: "beta" }];
describe("server selection", () => {
  it("opens the only accessible server", () => expect(selectAccessibleHost("", hosts.slice(0, 1))).toBe("a"));
  it("keeps an accessible deep link", () => expect(selectAccessibleHost("b", hosts)).toBe("b"));
  it("rejects inaccessible deep links without probing", () => expect(selectAccessibleHost("secret", hosts)).toBe(""));
  it("shows a list for multiple or no servers", () => { expect(selectAccessibleHost("", hosts)).toBe(""); expect(selectAccessibleHost("", [])).toBe(""); });
  it("classifies recent, stale and missing reports", () => { const now = Date.parse("2026-01-01T00:10:00Z"); expect(hostReporting("2026-01-01T00:09:00Z", now)).toBe("reporting"); expect(hostReporting("2026-01-01T00:00:00Z", now)).toBe("stale"); expect(hostReporting(undefined, now)).toBe("unknown"); });
});
