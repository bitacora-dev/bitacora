# diskio collector

Cumulative disk I/O per physical block device, from `/proc/diskstats`
(procfs and sysfs only, no exec: ADR-0012). Requires no capability.

## Metrics

| Name | Labels | Unit |
|---|---|---|
| `bitacora_disk_read_bytes_total` | `device` | bytes read since boot (sectors x 512) |
| `bitacora_disk_written_bytes_total` | `device` | bytes written since boot (sectors x 512) |

Raw counters, never rates: the hub derives the per-second rate from
consecutive samples exactly as it does for `bitacora_net_*_bytes_total`.

Series per host: 2 per device, capped at 32 devices (64 series, ADR-0006).

## Which devices count

Physical, whole devices only, so one byte is never counted twice:

1. **sysfs first.** A name in `/diskstats` counts if `/sys/block/<name>/device`
   exists. `/sys/block` lists whole devices only (partitions live under their
   parent), and md, dm (LVM, crypt), loop, ram, zram and nbd devices have no
   `device` link. Optical (`sr*`) and floppy (`fd*`) drives are dropped by name.
2. **Name fallback** when sysfs yields no physical device (absent, or a
   container): `sdX`, `vdX`, `xvdX`, `hdX`, `nvmeXnY`, `mmcblkX`.

On an Unraid or md host the member disks are reported, not `md*`: the array
device would double count the same I/O.

## Events

None.

## Degradation

A missing `/proc/diskstats` reports nothing and is not an error. Malformed
lines are skipped, never reported as zero.

## Testdata

`testdata/proc/diskstats` is synthetic, in the real format (partitions, loop,
md, dm, zram, sr, a malformed line).
