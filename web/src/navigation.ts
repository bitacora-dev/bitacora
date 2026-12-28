import { useEffect, useState, type MutableRefObject } from "react";

export type View = "summary" | "events" | "logs";
export function hostIDFromURL(): string {
  return new URLSearchParams(window.location.search).get("host_id") ?? "";
}
export function viewFromURL(): View {
  const url = new URL(window.location.href);
  const value = url.searchParams.get("view");
  if (value !== null && value !== "events" && value !== "logs") {
    url.searchParams.delete("view");
    window.history.replaceState(null, "", url);
  }
  return value === "events" || value === "logs" ? value : "summary";
}

interface NavigationActions {
  setView: (view: View) => void;
  setHostID: (host: string) => void;
  changeHost: (host: string) => void;
  closeAddServer: () => void;
  setFleetView: (view: "dashboard" | "open") => void;
}

export function restoreNavigationOnPopState(currentHost: string, actions: NavigationActions) {
  const host = hostIDFromURL();
  actions.setView(viewFromURL());
  actions.closeAddServer();
  if (host !== currentHost) actions.changeHost(host);
  else actions.setHostID(host);
  actions.setFleetView(host ? "dashboard" : "open");
}
export function useNavigation(popStateHandler?: MutableRefObject<(() => void) | null>) {
  const [hostID, setHostID] = useState(hostIDFromURL);
  const [view, setView] = useState<View>(viewFromURL);
  useEffect(() => {
    const onPopState = () => {
      if (popStateHandler?.current) popStateHandler.current();
      else { setHostID(hostIDFromURL()); setView(viewFromURL()); }
    };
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
  return { hostID, setHostID, view, setView, goToView };
}
