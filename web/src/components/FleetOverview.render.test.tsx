import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { LocaleProvider } from "../i18n";
import FleetOverview from "./FleetOverview";

describe("FleetOverview", () => {
  it("shows missing readings as missing and stopped servers clearly", () => {
    const html = renderToStaticMarkup(<LocaleProvider><FleetOverview hosts={[{ id: "one", reporting: "stale", cpu_percent: 0 }]} onSelect={() => {}} /></LocaleProvider>);
    expect(html).toContain("0 %");
    expect(html).toContain("—");
    expect(html).toContain("one");
  });
});
