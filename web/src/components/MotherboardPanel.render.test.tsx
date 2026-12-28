import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { SensorSeries, TemperatureSeries } from "../api";
import { LocaleProvider } from "../i18n";
import MotherboardPanel, { latestSensorReadings } from "./MotherboardPanel";

const at = "2026-12-06T10:00:10Z";
const sensor = (chip: string, device: string, name: string, values: number[]): SensorSeries => ({
  chip,
  device,
  sensor: name,
  points: values.map((value) => ({ ts: at, value })),
});
const cpu: TemperatureSeries[] = [{ chip: "coretemp", sensor: "package_id_0", points: [{ ts: at, value: 41 }] }];

const render = (props: { temperatures?: TemperatureSeries[]; sensorTemperatures?: SensorSeries[]; fans?: SensorSeries[] }) =>
  renderToStaticMarkup(
    <LocaleProvider>
      <MotherboardPanel identity={null} temperatures={props.temperatures ?? []} sensorTemperatures={props.sensorTemperatures} fans={props.fans} />
    </LocaleProvider>,
  );

describe("latestSensorReadings", () => {
  it("keeps a stopped fan and drops a sensor without points", () => {
    const readings = latestSensorReadings([sensor("nct6798", "nct6775.656", "fan2", [0]), sensor("nct6798", "nct6775.656", "fan3", [])]);
    expect(readings.map((reading) => [reading.series.sensor, reading.value])).toEqual([["fan2", 0]]);
  });

  it("uses the newest point of each series", () => {
    const readings = latestSensorReadings([sensor("nvme", "nvme0", "composite", [48, 50])]);
    expect(readings[0].value).toBe(50);
  });
});

describe("MotherboardPanel sensors and fans", () => {
  it("shows board temperatures and a fan row in rpm when the host reports them", () => {
    const html = render({
      temperatures: cpu,
      sensorTemperatures: [sensor("nvme", "nvme0", "composite", [49.85]), sensor("acpitz", "", "temp1", [27.8])],
      fans: [sensor("nct6798", "nct6775.656", "cpu_fan", [1180]), sensor("nct6798", "nct6775.656", "fan2", [0])],
    });
    expect(html).toContain("Temperaturas de placa y dispositivos");
    expect(html).toContain("nvme (nvme0): composite");
    expect(html).toContain("acpitz: temp1");
    expect(html).toContain("Ventiladores");
    expect(html).toContain("nct6798 (nct6775.656): cpu_fan");
    expect(html).toMatch(/1[.  ]?180 rpm/);
    expect(html).toContain("0 rpm");
  });

  it("paints no fan row and no board row on a host without those sensors", () => {
    const html = render({ temperatures: cpu, sensorTemperatures: [], fans: [] });
    expect(html).toContain("Temperaturas de CPU");
    expect(html).not.toContain("Ventiladores");
    expect(html).not.toContain("rpm");
    expect(html).not.toContain("Temperaturas de placa");
  });

  it("does not paint a fan whose series has no reading", () => {
    const html = render({ temperatures: cpu, fans: [sensor("nct6798", "nct6775.656", "fan3", [])] });
    expect(html).not.toContain("Ventiladores");
  });

  it("renders the panel from sensors alone when there is no identity or CPU temperature", () => {
    expect(render({})).toBe("");
    const html = render({ fans: [sensor("it8792", "it87.2608", "fan1", [760])] });
    expect(html).toContain("motherboard-panel");
    expect(html).toContain("760 rpm");
  });
});
