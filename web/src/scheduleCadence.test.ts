import { describe, expect, it } from "vitest";
import { parseCadence } from "./scheduleCadence";

describe("systemd calendar cadence", () => {
  it("sorts daily entries and keeps the timezone and nonzero seconds", () => {
    expect(parseCadence("OnCalendar=*-*-* 21:45:00 UTC; OnCalendar=*-*-* 08:45:20 UTC"))
      .toEqual({kind: "daily", value: "08:45:20, 21:45 UTC"});
  });
  it.each(["OnCalendar=Mon *-*-* 08:45:00", "OnCalendar=*-*-* *:00,15,30,45:00", "OnBootUSec=1h", "OnCalendar=*-*-* 08:45:00 UTC; OnCalendar=*-*-* 09:00:00 Europe/Madrid", "OnCalendar=*-*-* 24:00:00", "OnCalendar=*-*-* 08:45:00 OnBootUSec=5min", "OnCalendar=*-*-* 08:45:00; OnCalendar=*-*-* 09:00:00 OnBootUSec=5min", "OnCalendar=*-*-* 08:45:00 mystery"])("passes through %s", value => {
    expect(parseCadence(value)).toEqual({kind:"raw", value});
  });
});
