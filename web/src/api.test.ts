import { afterEach, describe, expect, it, vi } from "vitest";
import { claimPairing, createEnrollment, describeThisDevice, fetchDevices, fetchEventHistory, fetchHosts, fetchInventory, fetchLogHistory, hasInstant, HubRequestError, revokeDevice } from "./api";

describe("fetchHosts", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("normalizes a legacy null response to an empty host list", async () => {
    vi.stubGlobal("localStorage", { getItem: vi.fn().mockReturnValue(null) });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("null", { status: 200 })));

    await expect(fetchHosts()).resolves.toEqual([]);
  });
});

describe("fetchEventHistory", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("sends the device token, explicit range, filters and page", async () => {
    vi.stubGlobal("localStorage", { getItem: vi.fn().mockReturnValue("device-token") });
    const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify({ events: [] }), { status: 200 }));
    vi.stubGlobal("fetch", fetch);

    await fetchEventHistory("host a", { from: "2026-01-01T00:00:00Z", to: "2026-01-02T00:00:00Z", severity: "error", type: "kernel.segfault", limit: 50, offset: 100 });

    expect(fetch).toHaveBeenCalledWith(
      "/v1/events?host_id=host+a&from=2026-01-01T00%3A00%3A00Z&to=2026-01-02T00%3A00%3A00Z&severity=error&type=kernel.segfault&limit=50&offset=100",
      { headers: { Authorization: "Bearer device-token" } },
    );
  });
});

describe("fetchInventory", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("requests a host and kind with the device token", async () => {
    vi.stubGlobal("localStorage", { getItem: vi.fn().mockReturnValue("device-token") });
    const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify({ host_id: "host a", kind: "disk", items: [] }), { status: 200 }));
    vi.stubGlobal("fetch", fetch);

    await expect(fetchInventory("host a", "disk")).resolves.toMatchObject({ kind: "disk", items: [] });
    expect(fetch).toHaveBeenCalledWith("/v1/inventory?host_id=host%20a&kind=disk", {
      headers: { Authorization: "Bearer device-token" },
    });
  });

  it("treats an unreported optional inventory as absent", async () => {
    vi.stubGlobal("localStorage", { getItem: vi.fn().mockReturnValue(null) });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("missing", { status: 404 })));

    await expect(fetchInventory("host-a", "package_update")).resolves.toBeNull();
  });
});

describe("fetchLogHistory", () => {
	afterEach(() => vi.unstubAllGlobals());
	it("sends an explicit range, efficient filters and page", async () => {
		vi.stubGlobal("localStorage", { getItem: vi.fn().mockReturnValue("device-token") });
		const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify({ entries: [] }), { status: 200 }));
		vi.stubGlobal("fetch", fetch);
		await fetchLogHistory("host a", { from: "2026-01-01T00:00:00Z", to: "2026-01-02T00:00:00Z", text: "failed", source: "journald", unit: "nginx.service", limit: 50, offset: 100 });
		expect(fetch).toHaveBeenCalledWith("/v1/logs?host_id=host+a&from=2026-01-01T00%3A00%3A00Z&to=2026-01-02T00%3A00%3A00Z&limit=50&offset=100&text=failed&source=journald&unit=nginx.service", { headers: { Authorization: "Bearer device-token" } });
	});

	it("narrows the page to the single block an event's log_refs names", async () => {
		vi.stubGlobal("localStorage", { getItem: vi.fn().mockReturnValue("device-token") });
		const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify({ entries: [] }), { status: 200 }));
		vi.stubGlobal("fetch", fetch);
		await fetchLogHistory("host-a", { from: "2026-01-01T00:00:00Z", to: "2026-01-02T00:00:00Z", block: "block a", limit: 50, offset: 0 });
		expect(fetch).toHaveBeenCalledWith("/v1/logs?host_id=host-a&from=2026-01-01T00%3A00%3A00Z&to=2026-01-02T00%3A00%3A00Z&limit=50&offset=0&block=block+a", { headers: { Authorization: "Bearer device-token" } });
	});
});

describe("hasInstant", () => {
  it("rejects the zero instant Go sends for a timestamp `omitempty` never drops", () => {
    expect(hasInstant("0001-01-01T00:00:00Z")).toBe(false);
    expect(hasInstant("")).toBe(false);
    expect(hasInstant(undefined)).toBe(false);
    expect(hasInstant("2026-09-19T11:31:18Z")).toBe(true);
  });
});

describe("createEnrollment", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("asks for a single-use code with the session, never a device token or a host token", async () => {
    vi.stubGlobal("localStorage", { getItem: vi.fn().mockReturnValue("device-token") });
    const body = { code: "abc", label: "vps", expires_at: "2026-12-10T10:15:00Z", enroll_command: "x", agent_kit_available: true };
    const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify(body), { status: 201 }));
    vi.stubGlobal("fetch", fetch);

    await expect(createEnrollment("vps")).resolves.toEqual(body);
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(fetch).toHaveBeenCalledWith("/v1/enrollments", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name: "vps" }),
    });
  });

  it("issues a code for one existing server when given its host_id", async () => {
    vi.stubGlobal("localStorage", { getItem: vi.fn().mockReturnValue(null) });
    const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify({ code: "abc" }), { status: 201 }));
    vi.stubGlobal("fetch", fetch);

    await createEnrollment("vps", "01JEXISTING");
    expect(fetch).toHaveBeenCalledWith("/v1/enrollments", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name: "vps", host_id: "01JEXISTING" }),
    });
  });

  it("reports the hub's error", async () => {
    vi.stubGlobal("localStorage", { getItem: vi.fn().mockReturnValue(null) });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("forbidden", { status: 403 })));

    await expect(createEnrollment()).rejects.toThrow("POST /v1/enrollments -> 403: forbidden");
  });
});

describe("device pairing and revocation", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("claims a pairing with the code and a label, using the session only", async () => {
    const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify({ token: "t" }), { status: 200 }));
    vi.stubGlobal("fetch", fetch);

    await expect(claimPairing("abcd1234", "iPhone")).resolves.toEqual({ token: "t" });
    expect(fetch).toHaveBeenCalledWith("/v1/devices/claim", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ code: "abcd1234", label: "iPhone" }),
    });
  });

  it("lists devices and treats a null body as none", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("null", { status: 200 })));
    await expect(fetchDevices()).resolves.toEqual([]);
  });

  it("revokes one device by id and reports the hub's refusal", async () => {
    const fetch = vi.fn().mockResolvedValueOnce(new Response("{}", { status: 200 })).mockResolvedValueOnce(new Response("nope", { status: 404 }));
    vi.stubGlobal("fetch", fetch);

    await expect(revokeDevice(7)).resolves.toBeUndefined();
    expect(fetch).toHaveBeenCalledWith("/v1/devices/7/revoke", { method: "POST" });
    await expect(revokeDevice(8)).rejects.toThrow("POST /v1/devices/8/revoke -> 404: nope");
  });

  it("names a browser briefly", () => {
    expect(describeThisDevice("Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1")).toBe("iPhone · Safari");
    expect(describeThisDevice("Mozilla/5.0 (X11; Linux x86_64; rv:120.0) Gecko/20100101 Firefox/120.0")).toBe("Linux · Firefox");
    expect(describeThisDevice("")).toBe("");
  });
});

describe("fetchEventHistory failures", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("rejects with the status only: never the request URL or the host id", async () => {
    vi.stubGlobal("localStorage", { getItem: vi.fn().mockReturnValue(null) });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("to must be an RFC3339 timestamp after from", { status: 400 })));

    const failure = await fetchEventHistory("host-quarry-01", { from: "2026-01-01T00:00:00Z", to: "2026-01-01T00:00:00Z", severity: "", type: "", limit: 50, offset: 0 }).catch((err: unknown) => err);

    expect(failure).toBeInstanceOf(HubRequestError);
    expect((failure as HubRequestError).status).toBe(400);
    const message = (failure as Error).message;
    expect(message).not.toContain("host-quarry-01");
    expect(message).not.toContain("/v1/events");
    expect(message).not.toContain("host_id");
  });
});
