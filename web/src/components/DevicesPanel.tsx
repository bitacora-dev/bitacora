import { useCallback, useEffect, useState } from "react";
import { fetchDevices, revokeDevice, type PairedDevice } from "../api";
import { useTranslation } from "../i18n";
import { formatAge } from "../relativeTime";

export interface DevicesViewProps {
  devices: PairedDevice[] | null;
  error: string | null;
  // The device whose revocation awaits confirmation, and the one in flight.
  confirmID: number | null;
  busyID: number | null;
  now: number;
  onAskRevoke: (id: number) => void;
  onCancel: () => void;
  onRevoke: (id: number) => void;
}

// The list of paired devices (ADR-0014). Revoking is the only action and it
// is irreversible, so it takes a second, explicit tap.
export function DevicesView({ devices, error, confirmID, busyID, now, onAskRevoke, onCancel, onRevoke }: DevicesViewProps) {
  const { t, intlTag } = useTranslation();
  return (
    <section className="devices-panel" aria-label={t.devicesHeading}>
      <h3>{t.devicesHeading}</h3>
      {error && <div className="error-panel">{t.hubUnreachable(error)}</div>}
      {devices === null && !error && <p className="muted-text">{t.devicesLoading}</p>}
      {devices !== null && devices.length === 0 && <p className="muted-text">{t.devicesEmpty}</p>}
      {devices !== null && devices.length > 0 && (
        <ul className="device-list">
          {devices.map((device) => {
            const age = formatAge(device.last_used_at, intlTag, now);
            return (
              <li key={device.id}>
                <div className="device-main">
                  <strong>{device.label || t.deviceUnnamed(device.id)}</strong>
                  <span>{age ? t.deviceLastUsed(age) : t.deviceNeverUsed}</span>
                </div>
                {confirmID === device.id ? (
                  <div className="device-actions">
                    <button type="button" className="link-button device-danger" disabled={busyID === device.id} onClick={() => onRevoke(device.id)}>{t.deviceRevokeConfirm}</button>
                    <button type="button" className="link-button" disabled={busyID === device.id} onClick={onCancel}>{t.deviceRevokeCancel}</button>
                  </div>
                ) : (
                  <button type="button" className="link-button" onClick={() => onAskRevoke(device.id)}>{t.deviceRevoke}</button>
                )}
              </li>
            );
          })}
        </ul>
      )}
      {confirmID !== null && <p className="muted-text">{t.deviceRevokeHint}</p>}
    </section>
  );
}

// Lists the hub's paired devices and revokes one on request. It loads when it
// mounts, so reopening the pairing panel shows a device that just paired.
export default function DevicesPanel() {
  const [devices, setDevices] = useState<PairedDevice[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [confirmID, setConfirmID] = useState<number | null>(null);
  const [busyID, setBusyID] = useState<number | null>(null);

  const load = useCallback(async () => {
    try {
      setDevices(await fetchDevices());
      setError(null);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const revoke = async (id: number) => {
    setBusyID(id);
    try {
      await revokeDevice(id);
      setConfirmID(null);
      await load();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusyID(null);
    }
  };

  return <DevicesView devices={devices} error={error} confirmID={confirmID} busyID={busyID} now={Date.now()} onAskRevoke={setConfirmID} onCancel={() => setConfirmID(null)} onRevoke={(id) => { void revoke(id); }} />;
}
