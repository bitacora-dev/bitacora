export function showFleetOverview(view: "auto" | "open" | "dashboard", hostCount: number): boolean {
  return view === "open" || (view === "auto" && hostCount > 1);
}

export function fleetRefreshIsStale(lastSuccess: number, now: number): boolean {
  return now - lastSuccess > 30_000;
}
