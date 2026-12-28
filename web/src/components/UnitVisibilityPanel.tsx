import { useState } from "react";
import { fetchInventory, fetchUnitVisibility, setUnitVisibility, type InventoryItem } from "../api";
import { useTranslation } from "../i18n";
import { saveVisibilityOptimistically } from "../systemdVisibility";

export default function UnitVisibilityPanel({ hostID }: { hostID: string }) {
  const { t } = useTranslation();
  const [units, setUnits] = useState<(InventoryItem & { stale: boolean })[] | null>(null);
  const [overrides, setOverrides] = useState<Record<string, boolean>>({});
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  async function load() {
    setLoading(true); setError("");
    try {
      const [timers, services, prefs] = await Promise.all([fetchInventory(hostID, "systemd_timer"), fetchInventory(hostID, "systemd_service"), fetchUnitVisibility(hostID)]);
      const withAge = (inventory: typeof timers) => {
        const reported = Date.parse(inventory?.reported_at ?? "");
        return (inventory?.items ?? []).map(item => ({ ...item, stale: !Number.isFinite(reported) || Date.now() - reported > 15 * 60_000 }));
      };
      setUnits([...withAge(timers), ...withAge(services)].sort((a,b) => a.id.localeCompare(b.id)));
      setOverrides(prefs ?? {});
    } catch { setError(t.unitsLoadError); }
    finally { setLoading(false); }
  }
  async function change(unit: string, value: boolean | null) {
    setSaving(true); setError("");
    try { await saveVisibilityOptimistically(overrides, unit, value, setOverrides, () => setUnitVisibility(hostID, unit, value)); }
    catch { setError(t.unitsSaveError); }
    finally { setSaving(false); }
  }
  return <article className="control-panel inventory-panel systemd-panel">
    <details onToggle={e => { if (e.currentTarget.open && units === null && !loading) void load(); }}>
      <summary>{t.unitsHeading}</summary>
      <p>{t.unitsDeclaredNote}</p>
      {loading && <p role="status">{t.loading}</p>}
      {error && <p role="alert" className="schedule-state--overdue">{error}</p>}
      {error && units === null && <button type="button" className="link-button" onClick={() => void load()}>{t.unitsReload}</button>}
      {units?.length === 0 && <p>{t.unitsEmpty}</p>}
      <ul className="systemd-list">{units?.map(unit => {
        const visible = overrides[unit.id] ?? (unit.attrs.origin === "operator");
        return <li key={unit.id}><strong>{unit.id}</strong><span>{visible ? t.unitsVisible : t.unitsHidden}</span>{unit.stale && <span className="schedule-state--never">{t.systemdStale}</span>}
          <button type="button" className="link-button" aria-label={t.unitsAction(visible ? t.unitsHide : t.unitsShow, unit.id)} disabled={saving} onClick={() => void change(unit.id, !visible)}>{visible ? t.unitsHide : t.unitsShow}</button>
          <button type="button" className="link-button" aria-label={t.unitsAction(t.unitsDefault, unit.id)} disabled={saving || !(unit.id in overrides)} onClick={() => void change(unit.id, null)}>{t.unitsDefault}</button>
        </li>;
      })}</ul>
    </details>
  </article>;
}
