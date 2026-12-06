# memory collector

Reads `/proc/meminfo` via `procfs`. Requires no capability — always
readable without privilege.

## Metrics

| Name | Labels | Unit |
|---|---|---|
| `bitacora_memory_total_bytes` | none | bytes |
| `bitacora_memory_available_bytes` | none | bytes |
| `bitacora_memory_used_ratio` | none | ratio, 0-1 — `(total - available) / total` |
| `bitacora_memory_swap_total_bytes` | none | bytes |
| `bitacora_memory_swap_free_bytes` | none | bytes |
| `bitacora_memory_cache_bytes` | none | bytes — reclaimable cache, see below |
| `bitacora_memory_shmem_bytes` | none | bytes — `Shmem` (tmpfs and shared memory) |
| `bitacora_memory_zfs_arc_bytes` | none | bytes — ZFS ARC size, only on hosts with ZFS |

### Cache

`cache = Buffers + (Cached - Shmem) + SReclaimable`. Shmem is subtracted
because the kernel counts tmpfs and shared memory inside `Cached` although
those pages cannot be dropped; reclaimable slab (`SReclaimable`) is added
because the kernel frees it under pressure. It is emitted only when `Buffers`
and `Cached` are present; a missing `SReclaimable` or `Shmem` row counts as
zero in the sum. The collector does not attribute memory to Docker, VMs or
any consumer.

### ZFS ARC

`size` from `<procfs>/spl/kstat/zfs/arcstats`. The ARC is outside `Cached`
and the kernel counts it as used. Absent file (no ZFS) or unparsable value:
nothing is emitted and `Collect` does not fail.

Series per host: 3 added (cache, shmem, and the ARC only with ZFS).

## Events

None.

## Testdata

`testdata/procfs-zfs` (with `arcstats` and `SReclaimable`) and
`testdata/procfs-bare` (no breakdown rows) cover the optional paths.

`testdata/procfs/meminfo` is a synthetic fixture in the real
`/proc/meminfo` format, not a capture from a real machine — none was
available while writing this. Swap it for a real capture from iCloudServer
once one exists, per ADR-0007's fixture requirement.
