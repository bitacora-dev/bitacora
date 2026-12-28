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

it("shows stale refresh and revoked credentials", () => {
  const html = renderToStaticMarkup(<LocaleProvider><FleetOverview hosts={[{ id: "revoked", reporting: "stale", revoked: true }]} staleSince={1_700_000_000_000} onSelect={() => {}} /></LocaleProvider>);
  expect(html).toContain('role="status"');
  expect(html).toMatch(/actualizar|updating/i);
  expect(html).toMatch(/revoc/i);
});
