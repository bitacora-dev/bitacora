import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { NarrowCollapseView } from "./NarrowCollapse";

// ADR-0014 makes the phone the primary client, and the dense overview's
// answer does not fit one: read end to end at 390 px it ran to roughly
// fourteen screens. The rule these guard is "fold detail, never status, and
// never drop a fact": collapsed means one tap away, with the status restated
// in words on the summary line.
describe("NarrowCollapseView", () => {
  const children = <p className="detail">per-disk rows</p>;

  it("wraps detail in a closed native disclosure on a phone", () => {
    const html = renderToStaticMarkup(
      <NarrowCollapseView collapsed summary="3 discos · Correcto">{children}</NarrowCollapseView>,
    );

    expect(html).toContain("<details");
    // Closed, not hidden: the detail is in the document and reachable.
    expect(html).not.toContain("open=");
    expect(html).toContain("per-disk rows");
  });

  it("states the status it is hiding in words on the summary line", () => {
    const html = renderToStaticMarkup(
      <NarrowCollapseView collapsed summary="3 discos · Atención requerida">{children}</NarrowCollapseView>,
    );

    expect(html).toContain("<summary>3 discos · Atención requerida</summary>");
  });

  it("adds nothing at all above the breakpoint", () => {
    const html = renderToStaticMarkup(
      <NarrowCollapseView collapsed={false} summary="3 discos · Correcto">{children}</NarrowCollapseView>,
    );

    // The desktop has the room for all three columns, so a disclosure the
    // operator would have to open there would make the page answer less.
    expect(html).toBe('<p class="detail">per-disk rows</p>');
    expect(html).not.toContain("details");
    expect(html).not.toContain("3 discos");
  });
});
