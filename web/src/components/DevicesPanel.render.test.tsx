import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { PairedDevice } from "../api";
import { LocaleProvider } from "../i18n";
import { es } from "../i18n/locales/es";
import { DevicesView, type DevicesViewProps } from "./DevicesPanel";

const NOW = Date.parse("2026-12-13T10:00:00Z");
const devices: PairedDevice[] = [
  { id: 1, label: "iPhone · Safari", created_at: "2026-12-01T10:00:00Z", last_used_at: "2026-12-13T09:00:00Z" },
  { id: 2, label: "", created_at: "2026-12-02T10:00:00Z" },
];

function render(overrides: Partial<DevicesViewProps> = {}): string {
  const noop = () => {};
  return renderToStaticMarkup(
    <LocaleProvider>
      <DevicesView devices={devices} error={null} confirmID={null} busyID={null} now={NOW} onAskRevoke={noop} onCancel={noop} onRevoke={noop} {...overrides} />
    </LocaleProvider>,
  );
}

describe("DevicesView", () => {
  it("lists each device with its name and when it was last used", () => {
    const html = render();
    expect(html).toContain("iPhone · Safari");
    expect(html).toContain(es.deviceUnnamed(2));
    expect(html).toContain(es.deviceNeverUsed);
    expect(html).toContain("Último uso");
    expect(html.match(new RegExp(es.deviceRevoke, "g"))).toHaveLength(2);
  });

  it("asks for a second tap before revoking, and says what it does", () => {
    const html = render({ confirmID: 1 });
    expect(html).toContain(es.deviceRevokeConfirm);
    expect(html).toContain(es.deviceRevokeCancel);
    expect(html).toContain(es.deviceRevokeHint);
  });

  it("says when there are no devices, and while loading", () => {
    expect(render({ devices: [] })).toContain(es.devicesEmpty);
    expect(render({ devices: null })).toContain(es.devicesLoading);
  });

  it("surfaces a hub error", () => {
    expect(render({ devices: null, error: "boom" })).toContain("boom");
  });
});
