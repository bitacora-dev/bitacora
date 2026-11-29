import { useEffect, useState } from "react";

// The one-column breakpoint, kept in one place so the layout rule and the
// code that collapses detail at that width cannot drift apart. It is the
// same `<= 760px` web/DESIGN.md records in "Grid And Responsive Behavior".
export const NARROW_VIEWPORT_QUERY = "(max-width: 760px)";

// matchesNarrowViewport answers the question without a React render, so the
// first client paint already knows which side of the breakpoint it is on
// instead of expanding every disclosure and folding it a tick later.
//
// Absent `matchMedia` means "not a browser": server rendering and the test
// renderer both land here, and both get the desktop answer. The narrow
// layout is a browser fact, so a non-browser must not claim it.
export function matchesNarrowViewport(): boolean {
  if (typeof window === "undefined" || typeof window.matchMedia !== "function") return false;
  return window.matchMedia(NARROW_VIEWPORT_QUERY).matches;
}

// useNarrowViewport tracks the breakpoint for the components that have to
// change their *structure* across it, not only their style. Anything CSS can
// express belongs in a media query in index.css; this exists for the one
// thing CSS cannot do, which is set `open` on a `<details>`.
export function useNarrowViewport(): boolean {
  const [narrow, setNarrow] = useState(matchesNarrowViewport);

  useEffect(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
    const query = window.matchMedia(NARROW_VIEWPORT_QUERY);
    const update = () => setNarrow(query.matches);
    update();
    query.addEventListener("change", update);
    return () => query.removeEventListener("change", update);
  }, []);

  return narrow;
}
