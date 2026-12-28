import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { afterEach, expect, it, vi } from "vitest";
import App from "./App";
import { LocaleProvider } from "./i18n";
import * as api from "./api";

vi.mock("./api", async (original) => ({
  ...(await original<typeof import("./api")>()),
  fetchFleet: vi.fn(), fetchSummary: vi.fn(), fetchInventory: vi.fn(),
  fetchEventHistory: vi.fn(), fetchLogHistory: vi.fn(), fetchActionAvailability: vi.fn(),
  getDeviceToken: vi.fn(() => null),
}));
vi.mock("./components/HostBar", () => ({ default: (props: { windowMinutes: number | null; onAddServer: () => void }) => <button onClick={props.onAddServer}>{String(props.windowMinutes)}</button> }));
vi.mock("./components/EventsList", () => ({ default: ({ events }: { events: { title?: string }[] }) => <div data-events>{events.map((event) => event.title).join(",")}</div>, FoldedEventsList: () => null }));
vi.mock("./components/AddServerPanel", () => ({ default: () => <div data-panel="add-server" /> }));

let renderer: ReactTestRenderer;
afterEach(() => { if (renderer) act(() => renderer.unmount()); vi.unstubAllGlobals(); vi.clearAllMocks(); });

it("retains host data and event filters on Back, and resets them when the host changes", async () => {
  const target = new EventTarget();
  let url = new URL("https://example.test/?host_id=one&view=events");
  const browser = Object.assign(target, {
    history: { replaceState: (_: unknown, __: string, next: URL) => { url = new URL(next); }, pushState: (_: unknown, __: string, next: URL) => { url = new URL(next); } },
    setInterval, clearInterval,
  });
  Object.defineProperty(browser, "location", { get: () => url });
  vi.stubGlobal("window", browser);
  vi.stubGlobal("document", { hidden: false, documentElement: { lang: "" } });
  vi.stubGlobal("localStorage", { getItem: () => null });
  vi.stubGlobal("fetch", vi.fn());
  const hosts = [{ id: "one" }, { id: "two" }];
  vi.mocked(api.fetchFleet).mockResolvedValue(hosts as never);
  const summary = { window_secs: 900, cpu: [], memory: [], memory_used_bytes: [], network_rx_bytes_per_second: [], network_tx_bytes_per_second: [], cpu_cores: [], temperatures: [], containers: [], uptime_seconds: [], load_average_1m: [], load_average_5m: [], load_average_15m: [] };
  vi.mocked(api.fetchSummary).mockImplementation((host) => host === "one" ? Promise.resolve(summary as never) : new Promise(() => {}));
  vi.mocked(api.fetchInventory).mockResolvedValue(null);
  vi.mocked(api.fetchActionAvailability).mockResolvedValue(false);
  vi.mocked(api.fetchEventHistory).mockResolvedValue({ events: Array.from({ length: 50 }, () => ({})), total: 150 } as never);
  vi.mocked(api.fetchLogHistory).mockResolvedValue({ entries: [], total: 0 } as never);
  await act(async () => { renderer = create(<LocaleProvider><App /></LocaleProvider>); });
  expect(renderer.root.findAllByType("button").some((button) => button.children.includes("15"))).toBe(true);
  await act(async () => renderer.root.findByType("select").props.onChange({ target: { value: "warn" } }));
  const next = () => renderer.root.findAllByType("button").find((button) => button.children.includes("Siguiente"))!;
  await act(async () => next().props.onClick());
  await act(async () => next().props.onClick());
  act(() => { url = new URL("/?host_id=one&view=logs", url); target.dispatchEvent(new Event("popstate")); });
  act(() => { url = new URL("/?host_id=one&view=events", url); target.dispatchEvent(new Event("popstate")); });
  expect(renderer.root.findByType("select").props.value).toBe("warn");
  await act(async () => {});
  expect(vi.mocked(api.fetchEventHistory).mock.calls.at(-1)?.[1]).toMatchObject({ severity: "warn", offset: 100 });
  expect(renderer.root.findAllByType("button").some((button) => button.children.includes("15"))).toBe(true);
  act(() => { url = new URL("/?host_id=two&view=events", url); target.dispatchEvent(new Event("popstate")); });
  expect(renderer.root.findByType("select").props.value).toBe("");
  await act(async () => {});
  expect(vi.mocked(api.fetchEventHistory).mock.calls.at(-1)?.[1]).toMatchObject({ severity: "", offset: 0 });
  expect(renderer.root.findAllByType("button").some((button) => button.children.includes("15"))).toBe(false);

  let resolveOld!: (page: never) => void;
  vi.mocked(api.fetchEventHistory).mockImplementationOnce(() => new Promise((resolve) => { resolveOld = resolve; }));
  await act(async () => { url = new URL("/?host_id=one&view=events", url); target.dispatchEvent(new Event("popstate")); });
  await act(async () => { url = new URL("/?host_id=two&view=events", url); target.dispatchEvent(new Event("popstate")); });
  await act(async () => resolveOld({ events: [{ title: "stale host one" }], total: 1 } as never));
  expect(renderer.root.findByProps({ "data-events": true }).children.join("")).not.toContain("stale host one");
});
