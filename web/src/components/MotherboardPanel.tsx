import type { Inventory, SensorSeries, TemperatureSeries } from "../api";
import { useTranslation } from "../i18n";
import NarrowCollapse from "./NarrowCollapse";

const STALE_BIOS_YEARS = 5;

function latestValue(series: { points: TemperatureSeries["points"] }): number | null {
  const point = series.points[series.points.length - 1];
  return point && Number.isFinite(point.value) ? point.value : null;
}

export interface SensorReading {
  series: SensorSeries;
  value: number;
}

// latestSensorReadings keeps only the sensors that reported a finite value.
// A fan the sensor reads as 0 rpm stays: a stopped fan is data. A sensor
// with no points is dropped, so a host without fans paints no fan row.
export function latestSensorReadings(series: SensorSeries[]): SensorReading[] {
  return series.flatMap((entry) => {
    const value = latestValue(entry);
    return value === null ? [] : [{ series: entry, value }];
  });
}

export function parseBIOSDate(value: string | undefined): Date | null {
  if (!value) return null;
  const match = value.trim().match(/^(\d{1,2})\/(\d{1,2})\/(\d{4})$/);
  if (!match) return null;
  const [, month, day, year] = match;
  const date = new Date(Number(year), Number(month) - 1, Number(day));
  return date.getFullYear() === Number(year) && date.getMonth() === Number(month) - 1 && date.getDate() === Number(day) ? date : null;
}

export function isStaleBIOS(date: Date, now = new Date()): boolean {
  const threshold = new Date(now);
  threshold.setFullYear(threshold.getFullYear() - STALE_BIOS_YEARS);
  return date < threshold;
}

interface Props {
  identity: Inventory | null;
  temperatures: TemperatureSeries[];
  sensorTemperatures?: SensorSeries[];
  fans?: SensorSeries[];
}

export default function MotherboardPanel({ identity, temperatures, sensorTemperatures = [], fans = [] }: Props) {
  const { t, intlTag } = useTranslation();
  const system = identity?.items.find((item) => item.id === "system");
  const attrs = system?.attrs;
  const board = [attrs?.board_vendor, attrs?.board_name].filter(Boolean).join(" ");
  const biosDate = parseBIOSDate(attrs?.bios_date);
  const readings = temperatures.map((series) => ({ series, value: latestValue(series) })).filter((reading): reading is { series: TemperatureSeries; value: number } => reading.value !== null);
  const sensorReadings = latestSensorReadings(sensorTemperatures);
  const fanReadings = latestSensorReadings(fans);
  const hasHardware = Boolean(board || attrs?.board_version || attrs?.bios_vendor || attrs?.bios_version || biosDate);

  if (!hasHardware && readings.length === 0 && sensorReadings.length === 0 && fanReadings.length === 0) return null;

  const dateFormat = new Intl.DateTimeFormat(intlTag, { dateStyle: "long" });
  const identityName = board || attrs?.board_name || attrs?.bios_vendor || t.diskValueUnknown;
  const identitySummary = biosDate && isStaleBIOS(biosDate)
    ? `${t.narrowMotherboardSummary(identityName)} · ${t.biosStale}`
    : t.narrowMotherboardSummary(identityName);
  const temperatureFormat = new Intl.NumberFormat(intlTag, { maximumFractionDigits: 1 });
  const rpmFormat = new Intl.NumberFormat(intlTag, { maximumFractionDigits: 0 });
  const sensorKey = ({ series }: SensorReading) => `${series.chip}:${series.device}:${series.sensor}`;

  return <article className="control-panel motherboard-panel">
    <div className="panel-title-row"><h2>{t.motherboardTitle}</h2></div>
    {/* Board and BIOS strings are identity, not status: they answer "which
        machine is this" once and never change again. On a phone they fold
        behind a disclosure, with the one status fact they can carry — a BIOS
        older than five years — stated in the summary line. */}
    {hasHardware && <NarrowCollapse className="motherboard-collapse" summary={identitySummary}>
    <dl className="motherboard-details">
      {board && <div><dt>{t.motherboardLabel}</dt><dd>{board}</dd></div>}
      {attrs?.board_version && <div><dt>{t.motherboardVersionLabel}</dt><dd>{attrs.board_version}</dd></div>}
      {attrs?.bios_vendor && <div><dt>{t.biosVendorLabel}</dt><dd>{attrs.bios_vendor}</dd></div>}
      {attrs?.bios_version && <div><dt>{t.biosVersionLabel}</dt><dd>{attrs.bios_version}</dd></div>}
      {biosDate && <div><dt>{t.biosDateLabel}</dt><dd>{dateFormat.format(biosDate)}{isStaleBIOS(biosDate) && <span className="bios-stale">{t.biosStale}</span>}</dd></div>}
    </dl>
    </NarrowCollapse>}
    {readings.length > 0 && <div className="motherboard-temperatures" aria-label={t.cpuTemperaturesLabel}>
      <h3>{t.cpuTemperaturesLabel}</h3>
      <ul>{readings.map(({ series, value }) => <li key={`${series.chip}:${series.sensor}`}><span>{t.cpuTemperatureLabel(series.chip, series.sensor)}</span><strong>{t.temperatureCelsius(temperatureFormat.format(value))}</strong></li>)}</ul>
    </div>}
    {sensorReadings.length > 0 && <div className="motherboard-temperatures motherboard-sensors" aria-label={t.boardTemperaturesLabel}>
      <h3>{t.boardTemperaturesLabel}</h3>
      <ul>{sensorReadings.map((reading) => <li key={sensorKey(reading)}><span>{t.sensorLabel(reading.series.chip, reading.series.device, reading.series.sensor)}</span><strong>{t.temperatureCelsius(temperatureFormat.format(reading.value))}</strong></li>)}</ul>
    </div>}
    {fanReadings.length > 0 && <div className="motherboard-temperatures motherboard-fans" aria-label={t.fansLabel}>
      <h3>{t.fansLabel}</h3>
      <ul>{fanReadings.map((reading) => <li key={sensorKey(reading)}><span>{t.sensorLabel(reading.series.chip, reading.series.device, reading.series.sensor)}</span><strong>{t.fanSpeedRPM(rpmFormat.format(reading.value))}</strong></li>)}</ul>
    </div>}
  </article>;
}
