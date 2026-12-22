import type { MDAction, MDKind } from "../parity";
import { mdMismatchReading } from "../parity";
import { useTranslation } from "../i18n";

// Inline explanation after the md mismatch count: unit and source first, then
// a reading true for the RAID level. Read-only by design (ADR-0012): it never
// suggests starting a check or a repair.
export default function MDMismatchNote({ kind, count, lastAction, previous }: {
  kind: MDKind;
  count: number | null;
  lastAction: MDAction | null;
  previous: number | null;
}) {
  const { t } = useTranslation();
  const reading = mdMismatchReading(kind, count, lastAction, previous);
  if (reading.kind === "none") return null;
  if (reading.kind === "unverified") return <> {t.parityMDMismatchUnverified}</>;

  const unit = t.parityMDMismatchUnit[lastAction === "repair" ? "repair" : "check"];
  if (reading.kind === "parity") {
    return <> {unit} <span className="disk-usage-warning">{t.parityMDParityReading}</span></>;
  }

  const prev = previous === null ? "" : t.parityMDSectors(String(previous));
  return (
    <>
      {" "}{unit} {t.parityMDMirrorReading}{" "}
      {reading.trend === "unknown" ? t.parityMDTrendUnknown
        : reading.trend === "stable" ? t.parityMDTrendStable(prev)
        : <span className="disk-usage-warning">{t.parityMDTrendGrown(prev)}</span>}
    </>
  );
}
