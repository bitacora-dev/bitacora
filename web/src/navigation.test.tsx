import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { afterEach, describe, expect, it, vi } from "vitest";
import { useNavigation } from "./navigation";

describe("URL navigation", () => {
  let renderer: ReactTestRenderer;
  afterEach(() => { if (renderer) act(() => renderer.unmount()); vi.unstubAllGlobals(); });
  function setup(initial: string) {
    const target = new EventTarget();
    let url = new URL(initial, "https://example.test");
    const browser = Object.assign(target, { history: { pushState: (_state: unknown, _title: string, next: URL) => { url = new URL(next); } } });
    Object.defineProperty(browser, "location", { get: () => url });
    vi.stubGlobal("window", browser);
    let navigation: ReturnType<typeof useNavigation>;
    function Probe() { navigation = useNavigation(); return <span>{`${navigation.view}:${navigation.hostID}`}</span>; }
    act(() => { renderer = create(<Probe />); });
    return {
      read: () => renderer.toJSON(),
      go: (view: "events" | "logs") => act(() => navigation.goToView(view)),
      pop: (path: string) => act(() => { url = new URL(path, url); target.dispatchEvent(new Event("popstate")); }),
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
});

describe("navigation translations", () => {
  it("defines all navigation labels in English and Spanish", async () => {
    const { en } = await import("./i18n/locales/en");
    const { es } = await import("./i18n/locales/es");
    expect([en.summaryNav, en.historyNav, en.logsNav, en.navigationLabel]).toEqual(["Summary", "History", "Logs", "Main navigation"]);
    expect([es.summaryNav, es.historyNav, es.logsNav, es.navigationLabel]).toEqual(["Resumen", "Historial", "Logs", "Navegación principal"]);
  });
});
