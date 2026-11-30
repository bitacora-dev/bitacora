import type { InventoryItem } from "./api";

// Pure derivation of the disks panel's model out of a `disk` Inventory
// (ADR-0016). The collector reports one item per mounted filesystem, which
// is the right thing to collect and the wrong thing to show: on a host
// whose root device carries `/`, `/tmp`, `/var/tmp` and
// `/var/lib/bitacora`, four items are one disk, and listing them as four
// disks also counted that disk's capacity four times in the totals.
//
// So the view groups items by device and shows the mountpoints inside the
// row. Everything here is deliberately free of React so the grouping and
// the totals are testable on their own.

export interface DiskUsage {
  capacity: number;
  used: number;
  available: number | null;
  ratio: number;
}

export function diskUsage(attrs: Record<string, string>): DiskUsage | null {
  const capacity = Number(attrs.capacity_bytes);
  const used = Number(attrs.used_bytes);
  if (!Number.isFinite(capacity) || !Number.isFinite(used) || capacity <= 0 || used < 0) return null;

  const available = Number(attrs.available_bytes);
  return {
    capacity,
    used,
    available: Number.isFinite(available) && available >= 0 ? available : null,
    ratio: Math.min(used / capacity, 1),
  };
}

// 85 %, not 90 %. The threshold is a warning, and a warning that fires at
// 90 % leaves a 2 TB filesystem about one large backup run from full with
// nothing on screen having changed yet. Both the disk table's gold usage bar
// and its spelled-out "nearly full" label read this one constant, so the
// colour and the words can never disagree.
export const NEARLY_FULL_RATIO = 0.85;

export function isNearlyFull(usage: DiskUsage) {
  return usage.ratio >= NEARLY_FULL_RATIO;
}

// How many disks in a group have a filesystem at or past NEARLY_FULL_RATIO,
// so a folded table can say so beside its worst health state.
export function nearlyFullDiskCount(disks: Disk[]): number {
  return disks.filter((disk) => disk.usage !== null && isNearlyFull(disk.usage)).length;
}

export type SmartStatus = "passed" | "failed";
export type ArrayHealth = "healthy" | "degraded" | "unknown";
export type DiskSpinState = "active" | "standby" | "unknown";

// The state behind the row's status light. `unknown` is not a failure: it
// means no collector reported a health verdict for this device, which is
// exactly what a host without bitacora-smart looks like. Nothing here
// claims whether a disk is spinning or parked — `smartctl --json` does not
// report a power mode, so that part of UnRaid's light has no honest source
// yet and the light reports health instead.
//
// Usage is deliberately not part of it: a nearly full disk whose SMART
// verdict passed is a healthy disk that is full, and the usage bar already
// says so in its own colour. Turning the health light amber for it would
// make "full" and "failing" read alike.
export type DiskState = "ok" | "critical" | "unknown";

export interface DiskMount {
  mountpoint: string;
  fstype: string | null;
  usage: DiskUsage | null;
}

export interface Disk {
  key: string;
  device: string | null;
  // fsID is the statfs filesystem id the collector reports (fs_id), when it
  // reported one. It is what tells two filesystems behind one device string
  // apart from one filesystem mounted twice.
  fsID: string | null;
  model: string | null;
  serial: string | null;
  temperatureCelsius: number | null;
  smartStatus: SmartStatus | null;
  spinState: DiskSpinState;
  arrayType: string | null;
  arrayLevel: string | null;
  arrayMemberCount: string | null;
  arrayHealth: ArrayHealth | null;
  arrayRole: string | null;
  mounts: DiskMount[];
  usage: DiskUsage | null;
  state: DiskState;
}

export interface DiskGroup {
  key: string;
  arrayType: string | null;
  arrayLevel: string | null;
  arrayMemberCount: string | null;
  arrayHealth: ArrayHealth | null;
  disks: Disk[];
  total: DiskUsage | null;
}

export const STANDALONE_GROUP = "standalone";

// Parity before data mirrors how UnRaid's array panel reads: the disks
// that protect the array, then the disks that hold it, then whatever else
// the host mounts. Any array type not listed here still groups on its own,
// ordered after the known ones and before the standalone disks.
const GROUP_ORDER = ["storage.snapraid:parity", "storage.snapraid:data", "storage.mdraid", "storage.zfs", "storage.unraid_array", "storage.mergerfs"];

function groupKey(attrs: Record<string, string>): string {
  const arrayType = attrs.array_type;
  if (!arrayType) return STANDALONE_GROUP;
  return attrs.array_role ? `${arrayType}:${attrs.array_role}` : arrayType;
}

function groupRank(key: string): number {
  if (key === STANDALONE_GROUP) return GROUP_ORDER.length + 1;
  const known = GROUP_ORDER.indexOf(key);
  return known === -1 ? GROUP_ORDER.length : known;
}

function optional(value: string | undefined): string | null {
  return value ? value : null;
}

function temperature(attrs: Record<string, string>): number | null {
  if (!attrs.temperature_celsius) return null;
  const celsius = Number(attrs.temperature_celsius);
  return Number.isFinite(celsius) ? celsius : null;
}

function smartStatus(attrs: Record<string, string>): SmartStatus | null {
  return attrs.smart_status === "passed" || attrs.smart_status === "failed" ? attrs.smart_status : null;
}

function spinState(attrs: Record<string, string>): DiskSpinState {
  return attrs.spin_state === "active" || attrs.spin_state === "standby" ? attrs.spin_state : "unknown";
}

function arrayHealth(attrs: Record<string, string>): ArrayHealth | null {
  const health = attrs.array_health;
  return health === "healthy" || health === "degraded" || health === "unknown" ? health : null;
}

// Several mountpoints on one device report the same filesystem, so their
// usages must not be added up — that was the bug. The widest capacity is
// the closest thing to the device itself; the shortest mountpoint breaks a
// tie towards the mount nearest the filesystem root.
function representativeUsage(mounts: DiskMount[]): DiskUsage | null {
  let best: DiskMount | null = null;
  for (const mount of mounts) {
    if (!mount.usage) continue;
    if (
      !best?.usage ||
      mount.usage.capacity > best.usage.capacity ||
      (mount.usage.capacity === best.usage.capacity && mount.mountpoint.length < best.mountpoint.length)
    ) {
      best = mount;
    }
  }
  return best?.usage ?? null;
}

// One degraded member degrades the array, so the worst verdict in the
// group wins. A group whose members report no verdict at all stays
// `unknown` rather than borrowing the health of the ones that did.
function groupHealth(disks: Disk[]): ArrayHealth | null {
  let health: ArrayHealth | null = null;
  for (const disk of disks) {
    if (disk.arrayHealth === "degraded") return "degraded";
    if (disk.arrayHealth === "healthy") health = "healthy";
    else if (disk.arrayHealth === "unknown" && health === null) health = "unknown";
  }
  return health;
}

function diskState(disk: Omit<Disk, "state">): DiskState {
  if (disk.smartStatus === "failed" || disk.arrayHealth === "degraded") return "critical";
  if (disk.smartStatus === "passed") return "ok";
  return "unknown";
}

// When the mounts of one device disagree — two spool reads straddling a
// SMART change, or one mount carrying a reading the other lacks — the row
// shows the worst verdict and the hottest temperature. Health is reported
// pessimistically on purpose: hiding a failed verdict behind a passed one
// is the only mistake here that costs a disk.
function worstSmart(left: SmartStatus | null, right: SmartStatus | null): SmartStatus | null {
  if (left === "failed" || right === "failed") return "failed";
  return left ?? right;
}

function hottest(left: number | null, right: number | null): number | null {
  if (left === null) return right;
  if (right === null) return left;
  return Math.max(left, right);
}

// sameFilesystem decides whether a mount belongs to a disk already seen on
// the same device string. A generic device name (/dev/root, a reused
// /dev/mapper name, a bind mount source) can stand for more than one
// filesystem, and merging those would hide one and count the other's
// capacity for both.
//
//   - Both report a filesystem id: equal ids are one filesystem (bind mounts
//     and repeated mounts share it). Different ids are different
//     filesystems — except btrfs subvolumes, which each get their own id but
//     share one pool, so same-capacity btrfs mounts still fold together.
//   - Otherwise, a different capacity is proof of a different filesystem;
//     an equal or unknown one keeps the previous one-row-per-device fold.
function sameFilesystem(disk: Disk, fsID: string | null, fstype: string | null, usage: DiskUsage | null): boolean {
  const known = representativeUsage(disk.mounts);
  const sameCapacity = known !== null && usage !== null && known.capacity === usage.capacity;
  if (disk.fsID !== null && fsID !== null) {
    if (disk.fsID === fsID) return true;
    return fstype === "btrfs" && disk.mounts.every((mount) => mount.fstype === "btrfs") && sameCapacity;
  }
  if (known !== null && usage !== null) return sameCapacity;
  return true;
}

// sumUsage adds up already-deduplicated disks, so a device mounted four
// times contributes its capacity once. Disks without usage data are left
// out of the sum instead of counted as empty.
//
// ZFS is the exception to "a disk's capacity is its own": every dataset of a
// pool reports used + the pool's whole free space as its capacity, so adding
// datasets counts that free space once per dataset. Datasets of one pool are
// therefore folded into used = sum of the datasets' used, capacity = that +
// the pool's free space counted once (the largest available any dataset
// reports, since quotas can only lower it). A pool where no dataset reports
// available space is left out rather than guessed.
export function sumUsage(disks: Disk[]): DiskUsage | null {
  let capacity = 0;
  let used = 0;
  let counted = 0;
  const pools = new Map<string, { used: number; available: number | null }>();
  for (const disk of disks) {
    if (!disk.usage) continue;
    if (disk.arrayType === "storage.zfs") {
      const pool = pools.get(disk.arrayLevel ?? "") ?? { used: 0, available: null };
      pool.used += disk.usage.used;
      if (disk.usage.available !== null) pool.available = Math.max(pool.available ?? 0, disk.usage.available);
      pools.set(disk.arrayLevel ?? "", pool);
      continue;
    }
    capacity += disk.usage.capacity;
    used += disk.usage.used;
    counted += 1;
  }
  for (const pool of pools.values()) {
    if (pool.available === null) continue;
    capacity += pool.used + pool.available;
    used += pool.used;
    counted += 1;
  }
  if (counted === 0 || capacity <= 0) return null;
  return diskUsage({ capacity_bytes: String(capacity), used_bytes: String(used), available_bytes: String(Math.max(capacity - used, 0)) });
}

// worstDiskState is the state a group reports when its per-disk rows are
// folded away on a phone: the least reassuring one present, so a collapsed
// group can never read better than the worst disk inside it.
//
// `critical` outranks `unknown` because an observed failure outranks a
// missing reading, and `unknown` outranks `ok` because "one of these never
// reported" is not "all of these are fine". An empty group has no state.
export function worstDiskState(disks: Disk[]): DiskState | null {
  if (disks.length === 0) return null;
  if (disks.some((disk) => disk.state === "critical")) return "critical";
  if (disks.some((disk) => disk.state === "unknown")) return "unknown";
  return "ok";
}

// groupDisks collapses the mount-level inventory into one entry per
// filesystem — in practice one per device — and buckets those by array
// function. An item with no `device` attribute keeps its own entry keyed by
// name rather than merging with every other nameless one.
export function groupDisks(items: InventoryItem[]): DiskGroup[] {
  const byGroup = new Map<string, Map<string, Disk>>();

  for (const item of items) {
    const attrs = item.attrs ?? {};
    const device = optional(attrs.device);
    const fsID = optional(attrs.fs_id);
    const fstype = optional(attrs.fstype);
    const group = groupKey(attrs);

    let disks = byGroup.get(group);
    if (!disks) {
      disks = new Map<string, Disk>();
      byGroup.set(group, disks);
    }

    const mount: DiskMount = {
      mountpoint: item.name || item.id,
      fstype,
      usage: diskUsage(attrs),
    };

    const candidates = device === null ? [] : [...disks.values()].filter((disk) => disk.device === device);
    const existing = candidates.find((disk) => sameFilesystem(disk, fsID, fstype, mount.usage));
    if (existing) {
      existing.mounts.push(mount);
      // Identity comes from the device, so any mount of it carries it; keep
      // the first non-empty value seen. Health and temperature take the
      // worst reading (see worstSmart).
      existing.model ??= optional(attrs.model);
      existing.serial ??= optional(attrs.serial);
      existing.fsID ??= fsID;
      existing.temperatureCelsius = hottest(existing.temperatureCelsius, temperature(attrs));
      existing.smartStatus = worstSmart(existing.smartStatus, smartStatus(attrs));
      continue;
    }

    // The first filesystem seen on a device keeps the device as its key, so
    // the common case reads exactly as before; any further one is suffixed.
    const base = device ?? `mount:${item.id || item.name}`;
    const key = candidates.length === 0 ? base : `${base}#${fsID ?? candidates.length + 1}`;
    disks.set(key, {
      key,
      device,
      fsID,
      model: optional(attrs.model),
      serial: optional(attrs.serial),
      temperatureCelsius: temperature(attrs),
      smartStatus: smartStatus(attrs),
      spinState: spinState(attrs),
      arrayType: optional(attrs.array_type),
      arrayLevel: optional(attrs.array_level),
      arrayMemberCount: optional(attrs.array_member_count),
      arrayHealth: arrayHealth(attrs),
      arrayRole: optional(attrs.array_role),
      mounts: [mount],
      usage: null,
      state: "unknown",
    });
  }

  const groups: DiskGroup[] = [];
  for (const [key, disks] of byGroup) {
    const resolved = [...disks.values()].map((disk) => {
      disk.mounts.sort((a, b) => a.mountpoint.localeCompare(b.mountpoint));
      disk.usage = representativeUsage(disk.mounts);
      disk.state = diskState(disk);
      return disk;
    });
    resolved.sort((a, b) => a.key.localeCompare(b.key, undefined, { numeric: true }));
    const first = resolved[0];
    groups.push({
      key,
      arrayType: first?.arrayType ?? null,
      arrayLevel: first?.arrayLevel ?? null,
      arrayMemberCount: first?.arrayMemberCount ?? null,
      arrayHealth: groupHealth(resolved),
      disks: resolved,
      total: sumUsage(resolved),
    });
  }

  groups.sort((a, b) => groupRank(a.key) - groupRank(b.key) || a.key.localeCompare(b.key));
  return groups;
}
