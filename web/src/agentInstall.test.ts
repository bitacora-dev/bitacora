import { describe, expect, it } from "vitest";
import type { Host } from "./api";
import {
  ENROLLED_GRACE_MS,
  ENROLLMENT_CODE_TTL_MS,
  flowTiming,
  installCommand,
  kitState,
  newServerState,
  remainingMinutes,
  REPORT_WAIT_MS,
  servedOverHTTPS,
  serverLabel,
} from "./agentInstall";

const CODE = "Zm9vYmFyYmF6cXV4LXF1dXg_MDEyMzQ";

describe("servedOverHTTPS", () => {
  it("accepts only https", () => {
    expect(servedOverHTTPS("https:")).toBe(true);
    expect(servedOverHTTPS("http:")).toBe(false);
    expect(servedOverHTTPS("file:")).toBe(false);
  });
});

describe("installCommand", () => {
  it("is the one line of ADR-0032, pointing both downloads at this hub", () => {
    expect(installCommand("https://hub.example:8443", CODE)).toBe(
      `curl -fsSL https://hub.example:8443/v1/agent/install.sh | sudo bash -s -- --hub https://hub.example:8443 --code ${CODE}`,
    );
  });

  it("is never generated for a hub served over plain HTTP", () => {
    expect(installCommand("http://hub.example", CODE)).toBeNull();
    expect(installCommand("http://127.0.0.1:8080", CODE)).toBeNull();
  });

  it("refuses a code that would need shell quoting instead of pasting it into a root shell", () => {
    expect(installCommand("https://hub.example", "abc; rm -rf /")).toBeNull();
    expect(installCommand("https://hub.example", "abc$(id)")).toBeNull();
    expect(installCommand("https://hub.example", "")).toBeNull();
  });

  it("refuses an origin that is not a URL", () => {
    expect(installCommand("not a url", CODE)).toBeNull();
  });

  it("drops any path so the routes are the hub's own", () => {
    expect(installCommand("https://hub.example/some/page", CODE)).toContain("https://hub.example/v1/agent/install.sh");
  });
});

describe("kitState", () => {
  it("separates a hub without the kit from a hub older than ADR-0032", () => {
    expect(kitState(true)).toBe("available");
    expect(kitState(false)).toBe("missing");
    expect(kitState(undefined)).toBe("unknown");
  });
});

describe("newServerState", () => {
  const expiresAt = "2026-12-10T10:15:00Z";
  const issuedAt = "2026-12-10T10:00:00Z";
  const zero = "0001-01-01T00:00:00Z";

  const old: Host = { id: "OLD", name: "old", created_at: "2026-11-01T00:00:00Z", last_seen_at: "2026-12-10T10:05:00Z", token_last_seen_at: "2026-12-10T10:05:00Z" };

  it("keeps waiting while only hosts enrolled before the code exist", () => {
    expect(newServerState([old], expiresAt)).toEqual({ kind: "waiting" });
  });

  it("sees a host enrolled by this code that has not reported yet", () => {
    const fresh: Host = { id: "NEW", name: "vps", created_at: "2026-12-10T10:03:00Z", last_seen_at: zero };
    expect(newServerState([old, fresh], expiresAt)).toEqual({ kind: "enrolled", host: fresh });
  });

  it("reports once the new host's manifest or credential reached the hub", () => {
    const byManifest: Host = { id: "NEW", created_at: "2026-12-10T10:03:00Z", last_seen_at: "2026-12-10T10:04:00Z" };
    expect(newServerState([old, byManifest], expiresAt)).toEqual({ kind: "reporting", host: byManifest });
    const byToken: Host = { id: "NEW", created_at: "2026-12-10T10:03:00Z", last_seen_at: zero, token_last_seen_at: "2026-12-10T10:04:00Z" };
    expect(newServerState([old, byToken], expiresAt)).toEqual({ kind: "reporting", host: byToken });
  });

  it("counts a host issued exactly when the code was", () => {
    const fresh: Host = { id: "NEW", created_at: issuedAt };
    expect(newServerState([fresh], expiresAt).kind).toBe("enrolled");
  });

  it("ignores revoked hosts and hosts without a credential", () => {
    const revoked: Host = { id: "R", created_at: "2026-12-10T10:03:00Z", revoked: true, last_seen_at: "2026-12-10T10:04:00Z" };
    const bare: Host = { id: "B", last_seen_at: "2026-12-10T10:04:00Z" };
    expect(newServerState([revoked, bare], expiresAt)).toEqual({ kind: "waiting" });
  });

  it("prefers the host with the name given to the code", () => {
    const other: Host = { id: "OTHER", name: "someone-else", created_at: "2026-12-10T10:02:00Z", last_seen_at: "2026-12-10T10:04:00Z" };
    const mine: Host = { id: "MINE", name: "vps", created_at: "2026-12-10T10:03:00Z" };
    expect(newServerState([other, mine], expiresAt, "vps")).toEqual({ kind: "enrolled", host: mine });
  });

  it("waits on a malformed expiry instead of matching everything", () => {
    expect(newServerState([old], "not a date")).toEqual({ kind: "waiting" });
  });
});

describe("flowTiming", () => {
  const received = Date.parse("2026-12-10T10:00:00Z");
  const waiting = { kind: "waiting" } as const;
  const host: Host = { id: "NEW", name: "vps" };

  it("counts the code down from when it arrived", () => {
    const timing = flowTiming(waiting, received, received + 60_000);
    expect(timing).toMatchObject({ expired: false, overdue: false, polling: true });
    expect(remainingMinutes(timing.remainingMs)).toBe(14);
  });

  it("shows an expired code as expired, never as negative time", () => {
    const timing = flowTiming(waiting, received, received + ENROLLMENT_CODE_TTL_MS);
    expect(timing.expired).toBe(true);
    expect(timing.remainingMs).toBe(0);
  });

  it("says what to check after the bounded wait without a report", () => {
    expect(flowTiming(waiting, received, received + REPORT_WAIT_MS - 1).overdue).toBe(false);
    expect(flowTiming(waiting, received, received + REPORT_WAIT_MS).overdue).toBe(true);
    expect(flowTiming({ kind: "enrolled", host }, received, received + REPORT_WAIT_MS).overdue).toBe(true);
  });

  it("stops polling for an unredeemed code shortly after it expired", () => {
    expect(flowTiming(waiting, received, received + ENROLLMENT_CODE_TTL_MS + 30_000).polling).toBe(true);
    expect(flowTiming(waiting, received, received + ENROLLMENT_CODE_TTL_MS + 60_000).polling).toBe(false);
  });

  it("keeps polling a redeemed code for a bounded grace after expiry", () => {
    const enrolled = { kind: "enrolled", host } as const;
    expect(flowTiming(enrolled, received, received + ENROLLMENT_CODE_TTL_MS + 60_000).polling).toBe(true);
    expect(flowTiming(enrolled, received, received + ENROLLMENT_CODE_TTL_MS + ENROLLED_GRACE_MS).polling).toBe(false);
  });

  it("stops polling and drops the checks once the server reports", () => {
    const timing = flowTiming({ kind: "reporting", host }, received, received + REPORT_WAIT_MS * 2);
    expect(timing.polling).toBe(false);
    expect(timing.overdue).toBe(false);
  });
});

describe("serverLabel", () => {
  it("falls back from name to hostname to id", () => {
    expect(serverLabel({ id: "ID", name: "n", hostname: "h" })).toBe("n");
    expect(serverLabel({ id: "ID", hostname: "h" })).toBe("h");
    expect(serverLabel({ id: "ID" })).toBe("ID");
  });
});
