import { afterEach, describe, expect, it, vi } from "vitest";
import { restoreNavigationOnPopState, viewFromURL } from "./navigation";

describe("browser navigation regression", () => {
  afterEach(() => vi.unstubAllGlobals());
  function setup(path: string) {
    let url = new URL(path, "https://example.test");
    const replaceState = vi.fn((_state: unknown, _title: string, next: URL) => { url = new URL(next); });
    vi.stubGlobal("window", { get location() { return url; }, history: { replaceState } });
    const state = { host: "one", summary: "loaded", severity: "warning", offset: 100, panel: true, view: "events", fleet: "dashboard" };
    const actions = {
      setView: (view: string) => { state.view = view; },
      setHostID: (host: string) => { state.host = host; },
      changeHost: (host: string) => { state.host = host; state.summary = ""; state.severity = ""; state.offset = 0; },
      closeAddServer: () => { state.panel = false; },
      setFleetView: (view: string) => { state.fleet = view; },
    };
    return { state, actions, replaceState, url: () => url };
  }
  it("preserves loaded data and event filters on same-host navigation", () => {
    const p = setup("/?host_id=one&view=logs");
    restoreNavigationOnPopState("one", p.actions);
    expect(p.state).toMatchObject({ summary: "loaded", severity: "warning", offset: 100, view: "logs", panel: false });
  });
  it("resets loaded data and event filters when the host changes", () => {
    const p = setup("/?host_id=two&view=events");
    restoreNavigationOnPopState("one", p.actions);
    expect(p.state).toMatchObject({ host: "two", summary: "", severity: "", offset: 0 });
  });
  it("closes the add-server panel when the URL has no host", () => {
    const p = setup("/");
    restoreNavigationOnPopState("one", p.actions);
    expect(p.state).toMatchObject({ host: "", panel: false, fleet: "open" });
  });
  it("normalizes unknown views both on load and on popstate", () => {
    const first = setup("/?host_id=one&view=unknown");
    expect(viewFromURL()).toBe("summary");
    expect(first.url().searchParams.has("view")).toBe(false);
    const second = setup("/?host_id=one&view=unknown");
    restoreNavigationOnPopState("one", second.actions);
    expect(second.state.view).toBe("summary");
    expect(second.url().searchParams.has("view")).toBe(false);
    expect(second.replaceState).toHaveBeenCalledOnce();
  });
});
