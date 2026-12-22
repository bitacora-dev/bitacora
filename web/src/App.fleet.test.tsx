import { act, create, type ReactTestInstance, type ReactTestRenderer } from "react-test-renderer";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import App from "./App";
import { LocaleProvider } from "./i18n";
import { es } from "./i18n/locales/es";
import * as api from "./api";

vi.mock("./api", async (original) => ({
  ...(await original<typeof import("./api")>()),
  fetchFleet: vi.fn(), fetchSummary: vi.fn(), fetchInventory: vi.fn(),
  fetchEventHistory: vi.fn(), fetchLogHistory: vi.fn(), fetchActionAvailability: vi.fn(),
  getDeviceToken: vi.fn(() => null),
}));
vi.mock("./components/HostBar", () => ({
  default: (props: { onFleet?: () => void; onReplaceServer?: () => void }) => <div data-host-bar>
    <button data-go-fleet onClick={props.onFleet} />
    <button data-replace onClick={props.onReplaceServer} />
  </div>,
}));
vi.mock("./components/EventsList", () => ({ default: () => null, FoldedEventsList: () => null }));
vi.mock("./components/AddServerPanel", () => ({
  default: (props: { onClose: () => void; replaceHost?: { id: string } | null }) => <div data-panel="add-server" data-replace-host={props.replaceHost?.id ?? ""}>
    <button data-close-panel onClick={props.onClose} />
  </div>,
}));

let renderer: ReactTestRenderer;
let url: URL;

beforeEach(() => {
  const target = new EventTarget();
  url = new URL("https://example.test/");
  const browser = Object.assign(target, {
    history: { replaceState: (_: unknown, __: string, next: URL) => { url = new URL(next); }, pushState: (_: unknown, __: string, next: URL) => { url = new URL(next); } },
    setInterval, clearInterval,
  });
  Object.defineProperty(browser, "location", { get: () => url });
  vi.stubGlobal("window", browser);
  vi.stubGlobal("document", { hidden: false, documentElement: { lang: "" } });
  vi.stubGlobal("localStorage", { getItem: () => null });
  vi.stubGlobal("fetch", vi.fn());
  vi.mocked(api.fetchFleet).mockResolvedValue([{ id: "one", reporting: "reporting" }, { id: "two", reporting: "reporting" }] as never);
  // The host dashboard is not under test here: its summary never arrives.
  vi.mocked(api.fetchSummary).mockImplementation(() => new Promise(() => {}));
  vi.mocked(api.fetchInventory).mockResolvedValue(null);
  vi.mocked(api.fetchActionAvailability).mockResolvedValue(false);
  vi.mocked(api.fetchEventHistory).mockResolvedValue({ events: [], total: 0 } as never);
  vi.mocked(api.fetchLogHistory).mockResolvedValue({ entries: [], total: 0 } as never);
});


afterEach(() => { if (renderer) act(() => renderer.unmount()); vi.unstubAllGlobals(); vi.clearAllMocks(); });

const buttons = (label: string) => renderer.root.findAllByType("button").filter((button) => button.children.includes(label));
const panels = () => renderer.root.findAll((node: ReactTestInstance) => node.props["data-panel"] === "add-server");
const fleetOverview = () => renderer.root.findAll((node: ReactTestInstance) => node.type === "section" && node.props.className === "fleet-overview");
const hostBar = () => renderer.root.findAll((node: ReactTestInstance) => node.props["data-host-bar"] === true);

it("offers add server from the fleet overview and returns to it on close", async () => {
  await act(async () => { renderer = create(<LocaleProvider><App /></LocaleProvider>); });
  expect(fleetOverview()).toHaveLength(1);
  expect(panels()).toHaveLength(0);
  const add = buttons(es.addServerButton);
  expect(add).toHaveLength(1);
  expect(add[0].props.type).toBe("button");
  expect(add[0].props.className).toContain("link-button");

  await act(async () => add[0].props.onClick());
  expect(panels()).toHaveLength(1);
  expect(panels()[0].props["data-replace-host"]).toBe("");
  expect(fleetOverview()).toHaveLength(1);
  expect(hostBar()).toHaveLength(0);
  expect(url.searchParams.has("host_id")).toBe(false);

  await act(async () => renderer.root.find((node: ReactTestInstance) => node.props["data-close-panel"] === true).props.onClick());
  expect(panels()).toHaveLength(0);
  expect(fleetOverview()).toHaveLength(1);
  expect(buttons(es.addServerButton)).toHaveLength(1);
});

it("never offers re-enrollment from the fleet overview", async () => {
  await act(async () => { renderer = create(<LocaleProvider><App /></LocaleProvider>); });
  expect(buttons(es.replaceServerButton)).toHaveLength(0);
  expect(buttons(es.addDeviceButton)).toHaveLength(0);

  // A re-enrollment opened inside a host must not follow the owner back to the fleet.
  await act(async () => fleetOverview()[0].findAllByType("button")[0].props.onClick());
  expect(hostBar()).toHaveLength(1);
  await act(async () => renderer.root.find((node: ReactTestInstance) => node.props["data-replace"] === true).props.onClick());
  expect(panels()).toHaveLength(1);
  expect(panels()[0].props["data-replace-host"]).toBe("one");
  await act(async () => renderer.root.find((node: ReactTestInstance) => node.props["data-go-fleet"] === true).props.onClick());
  expect(fleetOverview()).toHaveLength(1);
  expect(panels()).toHaveLength(0);
});

it("keeps add server out of the single-host view, where the host bar offers it", async () => {
  vi.mocked(api.fetchFleet).mockResolvedValue([{ id: "one", reporting: "reporting" }] as never);
  await act(async () => { renderer = create(<LocaleProvider><App /></LocaleProvider>); });
  expect(fleetOverview()).toHaveLength(0);
  expect(hostBar()).toHaveLength(1);
  expect(buttons(es.addServerButton)).toHaveLength(0);
});
