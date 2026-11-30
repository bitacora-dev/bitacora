import type { ReactNode } from "react";
import { useNarrowViewport } from "../narrowViewport";

// NarrowCollapse folds detail away on a phone and leaves it untouched on a
// desktop.
//
// ADR-0014 makes the phone the primary client, and the dense overview answers
// its question with far more rows than a 390px screen can hold: read end to
// end it was about fourteen phone screens long. The fix is not to drop facts
// but to stop printing all of them at once. Below the one-column breakpoint
// each block of *detail* — per-container cells, per-package versions, the
// per-disk table, the long event list, the board's identity — collapses into
// a native `<details>` whose summary states the status it is hiding in words.
// Everything stays one tap away, and the status itself is never collapsed.
//
// Above the breakpoint nothing is wrapped at all: the desktop DOM is exactly
// what it was, because the three columns have the room and a disclosure the
// operator has to open would make the dense layout answer less than before.
//
// `<details>` is deliberately native. It survives with CSS off, it is
// keyboard reachable and announced without a single ARIA attribute, and it
// does not need the component to own expansion state — which is also why the
// `open` default is applied here rather than in a media query: CSS cannot set
// an attribute.

interface ViewProps {
  // The status line, shown whether the block is open or closed.
  summary: ReactNode;
  children: ReactNode;
  // Pass-through for the panel-specific class the disclosure needs.
  className?: string;
  collapsed: boolean;
}

export function NarrowCollapseView({ summary, children, className, collapsed }: ViewProps) {
  if (!collapsed) return <>{children}</>;
  return (
    <details className={className ? `narrow-collapse ${className}` : "narrow-collapse"}>
      <summary>{summary}</summary>
      <div className="narrow-collapse-body">{children}</div>
    </details>
  );
}

export default function NarrowCollapse({ summary, children, className }: Omit<ViewProps, "collapsed">) {
  const narrow = useNarrowViewport();
  return (
    <NarrowCollapseView summary={summary} className={className} collapsed={narrow}>
      {children}
    </NarrowCollapseView>
  );
}
