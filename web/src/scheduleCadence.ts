// Only render daily calendar entries when every entry has an unambiguous time
// and all entries use the same time zone. Other systemd syntax remains raw.
export function parseCadence(schedule: string): { kind: "daily" | "raw"; value: string } {
  const entries = schedule.split(/;\s*/);
  const matches = entries.map(entry => /^OnCalendar=\*-\*-\* (\d{2}):(\d{2}):(\d{2})(?:\s+(UTC|[A-Za-z0-9_+-]+(?:\/[A-Za-z0-9_+-]+)+))?$/.exec(entry));
  if (matches.every(match => match && Number(match[1]) < 24 && Number(match[2]) < 60 && Number(match[3]) < 60) &&
      matches.every(match => match?.[4] === matches[0]?.[4])) {
    const times = matches.map(match => `${match![1]}:${match![2]}${match![3] === "00" ? "" : `:${match![3]}`}`).sort();
    const zone = matches[0]?.[4];
    return { kind: "daily", value: times.join(", ") + (zone ? ` ${zone}` : "") };
  }
  return { kind: "raw", value: schedule };
}
