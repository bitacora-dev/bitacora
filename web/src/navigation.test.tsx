import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { afterEach, describe, expect, it, vi } from "vitest";
import { restoreHostOnPopState, useNavigation } from "./navigation";

describe("URL navigation", () => {
  let renderer: ReactTestRenderer;
  afterEach(() => { if (renderer) act(() => renderer.unmount()); vi.unstubAllGlobals(); });
  function setup(initial: string) {
    const target = new EventTarget();
    let url = new URL(initial, "https://example.test");
    const pushState = vi.fn((_state: unknown, _title: string, next: URL) => { url = new URL(next); });
    const replaceState = vi.fn((_state: unknown, _title: string, next: URL) => { url = new URL(next); });
    const browser = Object.assign(target, { history: { pushState, replaceState } });
    Object.defineProperty(browser, "location", { get: () => url });
    vi.stubGlobal("window", browser);
    let navigation: ReturnType<typeof useNavigation>;
    function Probe() { navigation = useNavigation(); return <span>{`${navigation.view}:${navigation.hostID}`}</span>; }
    act(() => { renderer = create(<Probe />); });
    return {
      read: () => renderer.toJSON(),
      go: (view: "summary" | "events" | "logs") => act(() => navigation.goToView(view)),
      pop: (path: string) => act(() => { url = new URL(path, url); target.dispatchEvent(new Event("popstate")); }),
      url: () => url,
      pushState,
      replaceState,
    };
  }
  for (const view of ["events", "logs"] as const) {
    it(`initializes ${view} from the URL`, () => {
      expect(setup(`/?host_id=one&view=${view}`).read()).toMatchObject({ children: [`${view}:one`] });
    });
    it(`tracks Back and Forward after opening ${view}, including the host`, () => {
      const page = setup("/?host_id=one");
      page.go(view);
      expect(page.read()).toMatchObject({ children: [`${view}:one`] });
      page.pop("/?host_id=two");
      expect(page.read()).toMatchObject({ children: ["summary:two"] });
      page.pop(`/?host_id=one&view=${view}`);
      expect(page.read()).toMatchObject({ children: [`${view}:one`] });
    });
  }
  it("does not add history entries when navigating to the active view", () => {
    const page = setup("/?host_id=one&view=logs");
    page.go("logs"); page.go("logs"); page.go("logs");
    expect(page.pushState).not.toHaveBeenCalled();
    expect(page.replaceState).not.toHaveBeenCalled();
  });
  it("normalizes an unknown view without adding a history entry", () => {
    const page = setup("/?host_id=one&view=unknown");
    page.go("summary");
    expect(page.pushState).not.toHaveBeenCalled();
    expect(page.replaceState).toHaveBeenCalledOnce();
    expect(page.url().searchParams.has("view")).toBe(false);
  });
  it("keeps loaded host data on same-host popstate and resets it for another host", () => {
    const data = { summary: "loaded" as string | null };
    const selectHost = vi.fn(() => { data.summary = null; });
    restoreHostOnPopState("one", "one", selectHost);
    expect(data.summary).toBe("loaded");
    expect(selectHost).not.toHaveBeenCalled();
    restoreHostOnPopState("one", "two", selectHost);
    expect(selectHost).toHaveBeenCalledWith("two");
    expect(data.summary).toBeNull();
  });
});

describe("navigation translations", () => {
  it("defines all navigation labels in English and Spanish", async () => {
    const { en } = await import("./i18n/locales/en");
    const { es } = await import("./i18n/locales/es");
    expect([en.summaryNav, en.historyNav, en.logsNav, en.navigationLabel]).toEqual(["Summary", "History", "Logs", "Main navigation"]);
    expect([es.summaryNav, es.historyNav, es.logsNav, es.navigationLabel]).toEqual(["Resumen", "Historial", "Logs", "Navegación principal"]);
  });
});
