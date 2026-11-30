# internal/collector/diskarray

Per-disk storage breakdown collector (ADR-0016): one `disk` Inventory item
per real mounted filesystem, instead of a single global usage percentage —
matching the "which physical disk is which, and how full is it"
information UnRaid-style panels show.

- `readRealMounts` parses `/proc/mounts` (device, mountpoint, fstype),
  decoding the kernel's octal `\NNN` escapes (e.g. `\040` for a space in a
  mountpoint) and filtering out pseudo/virtual filesystems (`proc`,
  `tmpfs`, `overlay`, ...) and anything not under `/dev/`.
- `statfsUsage` reads real capacity/used/available bytes via `statfs(2)`
  (`golang.org/x/sys/unix.Statfs_t`) against each mountpoint directly, and
  the same call's `f_fsid` as `fs_id` (omitted when the filesystem reports
  none). One filesystem mounted twice (bind mounts) shares it; two
  filesystems behind one generic device string (`/dev/root`) do not, which
  is what lets the panel fold the first and keep the second apart.
- `readSMARTIdentities` reads bitacora-smart's spool entry (ADR-0005) and
  joins each mount's `model`, `serial`, `temperature_celsius` and
  `smart_status` by matching `baseDeviceName` (e.g. `/dev/sdc1` and
  `/dev/nvme0n1p1` both resolve to the whole-disk name `/sys/block` and
  bitacora-smart's `DeviceLister` use) — leniently parsing only the few
  fields this needs out of smartctl's much larger real JSON schema.
  `smart_status` is `passed` or `failed`, straight from smartctl's overall
  verdict. Both attributes are omitted when the device reports no
  temperature sensor or no overall verdict: ADR-0016 wants the real value
  or nothing, never a 0 °C that reads like a cold disk.
- Array membership is read from `/proc/mdstat` for mdraid and from
  `snapraid.conf` for SnapRAID. Matching disk items gain `array_type`,
  `array_level`, `array_member_count`, and `array_health`; disks outside an
  array gain none of these attributes. mdraid health is `healthy` or
  `degraded` from the kernel status. SnapRAID health is `unknown`, because
  determining it would require running SnapRAID, which ADR-0012 forbids.
  SnapRAID members also gain `array_role` (`parity` or `data`) from the
  keyword their location was declared with, which is what lets a panel
  group parity and data disks apart.

`Requires()` returns nil: every real host has at least a root filesystem
to report, so no capability gate is needed.

## What's NOT here

- ZFS pools and UnRaid's own array concept. UnRaid remains out of scope until
  its read-only `/proc/mdcmd` format is documented and can be mapped to the
  mounted devices without invoking `mdcmd`; its capability is still detected
  by `internal/capabilities`.
- Collecting SMART data. This collector never runs `smartctl`; it only
  reads the spool entry bitacora-smart already wrote (ADR-0005), so a host
  without that helper reports mounts, usage and array topology with no
  identity, temperature or health at all.
- Spin state (UnRaid's "active" / "standby" light). `smartctl --json -a`
  does not report a power mode. The existing `bitacora-smart` helper now
  calls `smartctl --json -n standby -a`: its closed command list and a device
  name enumerated from `/sys/block` keep this within ADR-0005/0012, while
  `-n standby` prevents waking a parked drive. It writes `spin_states` into
  the SMART spool entry, decided only from structured fields (ATA `power_mode.name` on smartctl >= 7.5, else the "Device is in STANDBY mode" message, else ATA replies carrying SMART data)
  (never a substring of the reply, which echoes its own `argv`; NVMe/SCSI
  replies carry none and stay unknown) and this collector emits `spin_state=active|standby`.
  A missing helper result remains absent; the web UI spells that state as
  unknown rather than active.

## Array-status sources and deliberate limits

| Source | Read here | Reported | Deliberately not claimed |
| --- | --- | --- | --- |
| `/proc/mdstat` | Yes | mdraid membership and degraded/healthy state | Unraid-specific counters are not inferred from this format. |
| `/sys/block/md*/md/{sync_action,sync_completed,mismatch_cnt,last_sync_action}` | Yes | Current action, kernel completion fraction, mismatch count, and last action for mounted md arrays | Arrays without a mount still have no inventory row; those require a schema extension rather than a fabricated disk. |
| Unraid `/proc/mdstat` and `/var/local/emhttp/*.ini` | `/proc/mdstat` only | Standard md membership and degraded state from the same parser (covered by an Unraid-shaped fixture) | The `.ini` files are Unraid-private and have no versioned schema contract yet; no guessed `mdNumInvalid`, `mdResync*`, `sbSynced`, or `sbSyncErrs` field is shown as valid parity. |
| ZFS `/proc/spl/kstat/zfs/<pool>/state` and kstats | Pool `state` for mounted ZFS datasets | ZFS group, pool name, and ONLINE/degraded state | Scrub progress needs `zpool status`, which is intentionally not run and would require a helper. |
| SnapRAID `sync`/`scrub` runstats | Yes, at the web boundary | The parity panel reads finished/running `snapraid sync`/`snapraid scrub` jobs produced by `bitacora-run` (other subcommands are ignored), including status, time, errors, and supplied progress. | The disk collector never runs SnapRAID or turns an absent run into “valid”; “valid” is worded only for a successful run with zero errors and checked files. Progress is only a percentage when the job reports both `files_checked` and `files_total`; otherwise it is explicitly unknown. |
| Generic spin state | Yes, from the SMART helper spool | `active` or `standby` only when the helper observed it without waking the device. | No `smartctl` result means unknown; no status is inferred from temperature, I/O, or SMART health. |
