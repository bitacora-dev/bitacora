import { describe, expect, it } from "vitest";
import { showFleetOverview, fleetRefreshIsStale } from "./fleetView";

describe("fleet view", () => {
  it("opens the dashboard for one host and the overview for several", () => {
    expect(showFleetOverview("auto", 1)).toBe(false);
    expect(showFleetOverview("auto", 4)).toBe(true);
    expect(showFleetOverview("dashboard", 4)).toBe(false);
    expect(showFleetOverview("open", 1)).toBe(true);
  });
  it("flags a failed refresh after the bounded interval", () => {
    expect(fleetRefreshIsStale(1000, 30001)).toBe(false);
    expect(fleetRefreshIsStale(1000, 31001)).toBe(true);
  });
});
