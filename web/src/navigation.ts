import { useEffect, useState } from "react";

export type View = "summary" | "events" | "logs";
export function hostIDFromURL(): string {
  return new URLSearchParams(window.location.search).get("host_id") ?? "";
}
function viewFromURL(): View {
  const value = new URLSearchParams(window.location.search).get("view");
  return value === "events" || value === "logs" ? value : "summary";
}
export function restoreHostOnPopState(currentHost: string, nextHost: string, selectHost: (host: string) => void) {
  if (nextHost && nextHost !== currentHost) selectHost(nextHost);
}
export function useNavigation() {
  const [hostID, setHostID] = useState(hostIDFromURL);
  const [view, setView] = useState<View>(viewFromURL);
  useEffect(() => {
    const onPopState = () => { setHostID(hostIDFromURL()); setView(viewFromURL()); };
    window.addEventListener("popstate", onPopState);
    return () => window.removeEventListener("popstate", onPopState);
  }, []);
  const goToView = (next: View) => {
    const url = new URL(window.location.href);
    const rawView = url.searchParams.get("view");
    const unknownView = rawView !== null && rawView !== "events" && rawView !== "logs";
    if (next === "summary") url.searchParams.delete("view"); else url.searchParams.set("view", next);
    if (url.href === window.location.href) return;
    if (unknownView) window.history.replaceState(null, "", url);
    else window.history.pushState(null, "", url);
    setView(next);
  };
  return { hostID, setHostID, view, goToView };
}
