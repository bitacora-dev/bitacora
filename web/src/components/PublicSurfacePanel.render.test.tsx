import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { PublicSurface } from "../api";
import { LocaleProvider } from "../i18n";
import { dictionaries } from "../i18n/dictionaries";
import PublicSurfacePanel from "./PublicSurfacePanel";

const surface: PublicSurface = {
  ssh_failed_logins_total: [{ ts: "2026-11-27T09:00:00Z", value: 10 }, { ts: "2026-11-27T09:05:00Z", value: 40 }],
  ssh_failed_logins_per_minute: [{ ts: "2026-11-27T09:05:00Z", value: 6 }],
  fail2ban_jails_total: [],
  fail2ban_banned_total: [],
  firewall_rules_total: [],
  ovh_traffic_used_ratio: [],
};

describe("PublicSurfacePanel disclosure", () => {
  it("labels the disclosure with what it opens, not a generic sample label", () => {
    const html = renderToStaticMarkup(<LocaleProvider><PublicSurfacePanel surface={surface} windowMinutes={60} compact /></LocaleProvider>);
    expect(html).toContain(`<summary>${dictionaries.es.publicSurfaceDetailsLabel}</summary>`);
    expect(html).not.toContain(`<summary>${dictionaries.es.inspectedValueLabel}</summary>`);
    expect(dictionaries.en.publicSurfaceDetailsLabel).not.toBe(dictionaries.en.inspectedValueLabel);
  });
});
