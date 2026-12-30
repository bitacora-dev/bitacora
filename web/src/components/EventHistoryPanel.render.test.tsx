import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { BitacoraEvent } from "../api";
import { HubRequestError } from "../api";
import { LocaleProvider } from "../i18n";
import type { Locale } from "../i18n/dictionaries";
import EventHistoryPanel, { historyFailureFrom, historyRangeProblem, type HistoryFailure } from "./EventHistoryPanel";

const noop = () => {};

function render(props: { from: string; to: string; failure?: HistoryFailure | null; events?: BitacoraEvent[] }, locale: Locale = "es"): string {
  return renderToStaticMarkup(
    <LocaleProvider initialLocale={locale}>
      <EventHistoryPanel
        from={props.from}
        to={props.to}
        severity=""
        type=""
        rangeProblem={historyRangeProblem(props.from, props.to)}
        failure={props.failure ?? null}
        events={props.events ?? []}
        total={props.events?.length ?? 0}
        offset={0}
        onFromChange={noop}
        onToChange={noop}
        onSeverityChange={noop}
        onTypeChange={noop}
        onPrevious={noop}
        onNext={noop}
        onShowLogs={noop}
      />
    </LocaleProvider>,
  );
}

describe("historyRangeProblem", () => {
  it("accepts a range whose end is after its start", () => {
    expect(historyRangeProblem("2026-12-29T10:00", "2026-12-30T10:00")).toBeNull();
  });

  it("rejects equal and reversed ranges, and incomplete fields", () => {
    expect(historyRangeProblem("2026-12-30T10:00", "2026-12-30T10:00")).toBe("reversed");
    expect(historyRangeProblem("2026-12-30T10:00", "2026-12-29T10:00")).toBe("reversed");
    expect(historyRangeProblem("", "2026-12-29T10:00")).toBe("invalid");
    expect(historyRangeProblem("2026-12-30T10:00", "not a date")).toBe("invalid");
  });
});

describe("historyFailureFrom", () => {
  it("keeps only the status of a hub answer", () => {
    expect(historyFailureFrom(new HubRequestError(400, "to must be an RFC3339 timestamp after from"))).toEqual({ status: 400 });
  });

  it("treats anything else as an unreachable hub, without its message", () => {
    expect(historyFailureFrom(new TypeError("Failed to fetch /v1/events?host_id=host-quarry-01"))).toEqual({ status: null });
  });
});

describe("EventHistoryPanel", () => {
  it("explains an equal range next to the fields and asks nothing of the hub (es)", () => {
    const html = render({ from: "2026-12-30T10:00", to: "2026-12-30T10:00" });
    expect(html).toContain("«Hasta» debe ser posterior a «Desde».");
    expect(html).toContain('aria-invalid="true"');
    // No result area at all: nothing was requested, so nothing is empty.
    expect(html).not.toContain("No hay eventos en este intervalo");
  });

  it("explains a reversed range in English", () => {
    const html = render({ from: "2026-12-30T10:00", to: "2026-12-29T10:00" }, "en");
    expect(html).toContain("“To” must be later than “From”.");
    expect(html).not.toContain("No events in this range");
  });

  it("explains an incomplete date in both locales", () => {
    expect(render({ from: "", to: "2026-12-29T10:00" }, "en")).toContain("Enter a valid date and time in both fields.");
    expect(render({ from: "", to: "2026-12-29T10:00" }, "es")).toContain("Introduce una fecha y hora válidas en los dos campos.");
  });

  it("shows a failed request as a failure, never as an empty range, and never prints the URL or host id", () => {
    for (const locale of ["en", "es"] as const) {
      const html = render({ from: "2026-12-29T10:00", to: "2026-12-30T10:00", failure: { status: 400 } }, locale);
      expect(html).toContain(locale === "en" ? "Couldn&#x27;t load the events" : "No se pudieron cargar los eventos");
      expect(html).toContain("400");
      expect(html).not.toContain(locale === "en" ? "No events in this range" : "No hay eventos en este intervalo");
      expect(html).not.toContain("/v1/events");
      expect(html).not.toContain("host_id");
    }
  });

  it("says when the hub could not be reached at all", () => {
    const html = render({ from: "2026-12-29T10:00", to: "2026-12-30T10:00", failure: { status: null } }, "en");
    expect(html).toContain("The hub could not be reached");
    expect(html).not.toContain("No events in this range");
  });

  it("shows the empty state only for a request that succeeded with no events", () => {
    const html = render({ from: "2026-12-29T10:00", to: "2026-12-30T10:00" }, "en");
    expect(html).toContain("No events in this range");
  });
});
