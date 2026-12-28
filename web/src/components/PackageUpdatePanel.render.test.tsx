import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { Inventory } from "../api";
import { LocaleProvider } from "../i18n";
import PackageUpdatePanel from "./PackageUpdatePanel";
import { es } from "../i18n/locales/es";

const available = { executor_binary: "available", executor_path_unit: "available", executor_service_unit: "available", helper_allowlist: "available", helper_refresh_package_cache: "true", helper_apply_pending_package_updates: "true" };

const inventory = (items: Inventory["items"]): Inventory => ({
  host_id: "host-a",
  kind: "package_update",
  reported_at: new Date().toISOString(),
  schema: 1,
  items,
});

const render = (inv: Inventory | null, secondFactorAvailable = true) =>
  renderToStaticMarkup(
    <LocaleProvider>
      <PackageUpdatePanel hostID="host-a" inventory={inv} secondFactorAvailable={secondFactorAvailable} onRefreshInventory={async () => null} />
    </LocaleProvider>,
  );

describe("PackageUpdatePanel", () => {
  it("shows one row per package with both versions", () => {
    const html = render(inventory([
      { id: "curl", name: "curl", attrs: { installed_version: "8.5.0", candidate_version: "8.6.0", source: "apt" } },
    ]));
    expect(html.match(/class="package-row"/g)).toHaveLength(1);
    expect(html).toContain("8.5.0");
    expect(html).toContain("8.6.0");
    expect(html).toContain("apt");
  });

  it("says an unreported version in words rather than leaving the cell empty", () => {
    const html = render(inventory([{ id: "curl", name: "curl", attrs: { candidate_version: "8.6.0" } }]));
    expect(html).toContain("sin reportar");
  });

  it("offers one control for the whole plan and no per-package button", () => {
    // ADR-0022 authorises two fixed, argument-free operations: a package name
    // has no path from this screen to the agent, so a per-row "update" button
    // could only ever apply everything while pretending to be specific.
    const html = render(inventory([
      { id: "package-actions", name: "package-actions", attrs: { ...available, apply_pending_package_updates: "true", refresh_package_cache: "true", cache_age_seconds: "600" } },
      { id: "curl", name: "curl", attrs: { installed_version: "8.5.0", candidate_version: "8.6.0" } },
      { id: "nginx", name: "nginx", attrs: { installed_version: "1.26", candidate_version: "1.27" } },
    ]));
    // One control, and it is the apply control: counting buttons alone would
    // also pass for a panel offering nothing but "refresh".
    expect(html.match(/class="primary-button package-action-button"/g)).toHaveLength(1);
    expect(html).toContain(es.applyPackageUpdates);
    expect(html).not.toContain(es.refreshPackageCache);
    expect(html).toContain(es.updatesWholePlanNote);
    // Internal document ids are not end-user copy. The note has to explain
    // what the button does, not cite the ADR that constrains it.
    expect(html).not.toMatch(/ADR-\d{4}/);
  });

  it("does not explain the apply button on the path where no apply button is offered", () => {
    // A stale cache offers "refresh", not "apply". The whole-plan note
    // describes a control that is not on screen here, so printing it made
    // the panel explain a button the operator could not press.
    const html = render(inventory([
      { id: "package-actions", name: "package-actions", attrs: { ...available, apply_pending_package_updates: "true", refresh_package_cache: "true", cache_age_seconds: "9999999", package_cache_max_age_seconds: "86400" } },
      { id: "curl", name: "curl", attrs: { installed_version: "8.5.0", candidate_version: "8.6.0" } },
    ]));

    expect(html).toContain(es.refreshPackageCache);
    expect(html).not.toContain(es.applyPackageUpdates);
    expect(html).not.toContain(es.updatesWholePlanNote);
  });

  it("explains a missing executor without offering an action", () => {
    const html = render(inventory([{ id: "package-actions", name: "package-actions", attrs: { ...available, executor_binary: "unavailable", refresh_package_cache: "true", cache_age_seconds: "999999" } }]));
    expect(html).toContain(es.packageCapability.executor);
    expect(html).not.toContain(es.refreshPackageCache);
    expect(html).not.toContain(es.applyPackageUpdates);
  });

  it("explains a missing service without offering an action", () => {
    const html = render(inventory([{ id: "package-actions", name: "package-actions", attrs: { ...available, executor_service_unit: "unavailable", refresh_package_cache: "true", cache_age_seconds: "999999" } }]));
    expect(html).toContain(es.packageCapability.service);
    expect(html).not.toContain(es.refreshPackageCache);
    expect(html).not.toContain(es.applyPackageUpdates);
  });

  it("keeps a backports candidate out of the pending list and its count", () => {
    const html = render(inventory([
      { id: "curl", name: "curl", attrs: { installed_version: "8.5.0", candidate_version: "8.6.0" } },
      { id: "nginx", name: "nginx", attrs: { candidate_automatic: "false", candidate_version: "1.27" } },
    ]));
    expect(html).toContain("Disponible en backports");
    expect(html).toContain('<span class="inventory-count">1</span>');
  });

  it("shows no count at all until the agent reports the inventory", () => {
    // Absent is not zero. A "0" badge beside "not reported yet" reads as
    // "nothing pending", which is a fact the hub never sent.
    const html = render(null);
    expect(html).not.toContain("inventory-count");
    expect(html).toContain("Este inventario todavía no ha sido reportado");
  });

  it("does show a zero count once the agent reports an empty inventory", () => {
    const html = render(inventory([]));
    expect(html).toContain('<span class="inventory-count">0</span>');
  });
});
