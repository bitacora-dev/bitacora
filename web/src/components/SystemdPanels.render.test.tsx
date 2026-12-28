import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { LocaleProvider } from "../i18n";
import { RunnersPanel, ServicesPanel } from "./SystemdPanels";

const render = (node: React.ReactNode) => renderToStaticMarkup(<LocaleProvider>{node}</LocaleProvider>);
const runner = {unit: "runner.service", id: "org.runner", name: "runner", scope: "org", service_state: "active", sub_state: "running", status: "busy" as const, origin: "operator", visible: true, stale: true, busy_since: "2026-12-01T11:50:00Z"};
const service = {unit: "backup.service", active_state: "failed", sub_state: "failed", last_result: "exit-code", origin: "operator", visible: true, stale: true};

describe("systemd panels", () => {
  it("does not render absent inventory", () => {
    expect(render(<RunnersPanel runners={[]} />)).toBe("");
    expect(render(<ServicesPanel services={[]} />)).toBe("");
  });
  it("shows busy runners and marks stale data", () => {
    const html = render(<RunnersPanel runners={[runner]} />);
    expect(html).toContain("runner");
    expect(html).toContain("1 de 1");
    expect(html).toContain("ocupado");
    expect(html).toContain("desactualizado");
  });
  it("highlights failures and marks stale service data", () => {
    const html = render(<ServicesPanel services={[service]} />);
    expect(html).toContain("backup.service");
    expect(html).toContain("exit-code");
    expect(html).toContain("desactualizado");
    expect(html).toContain("schedule-state--overdue");
  });
});
