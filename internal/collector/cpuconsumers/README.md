# internal/collector/cpuconsumers

Who is consuming the CPU (ADR-0033). Every 30 s the collector reads
`/proc/stat` and the cgroup v2 `cpu.stat` files in one pass and publishes
the `cpu_consumers` measurement inventory: the 10 cgroups that used the most
CPU in the window, in cores (fractions of one logical CPU).

## What it reads

- `/proc/stat`: only the `cpu` lines. Host busy time uses the `cpu`
  collector's definition (`user + nice + system + irq + softirq + steal`),
  so the breakdown adds up to the figure the Processor cell shows.
- `cpu.stat` of the cgroups below `/sys/fs/cgroup`, breadth first and in
  name order: every depth-1 cgroup, their children, and one more level only
  inside `system.slice/system-*.slice` (template instances). Never below
  `user-<uid>.slice`. At most 512 cgroups and 4 KiB per file; what does not
  fit stays in its parent's residual and the snapshot says `truncated`.
  Each directory listing keeps at most 513 names, the smallest in name
  order, so a directory with thousands of children costs no more than the
  cap. Files and directories are opened with `O_NOFOLLOW`.
- `/etc/passwd`: only `pw_name`, only for the uids of `user-<uid>.slice`
  rows that are published. Never GECOS.

It never reads `/proc/<pid>/` and never runs a command (ADR-0012).

## Arithmetic (ADR-0033 section 4)

- The first pass only sets the baseline and publishes nothing.
- A pass is stamped at the middle of its reads. A window is published only
  if it is positive, at most `schema.MeasurementMaxWindow` (90 s) long and
  its wall-clock length matches the measured one within 1 s; otherwise
  (suspend, failed cycles under backoff, a clock step such as NTP
  correcting a clock that ran ahead) the pass only becomes the new
  baseline.
- A cgroup with children is reported by its children plus a residual row
  (`residual: "true"`, the parent's id and kind). The residual is clamped
  at 0 per cgroup; a negative over 1 % of `online_cpus` marks the snapshot
  `partial` / `inconsistent_window`.
- A child that vanished, appeared (no baseline yet) or whose counter went
  backwards is not published; its consumption stays in the parent's
  residual. A child is only counted if its parent is.
- `host_busy_cores = Σ items + other_cores + unattributed_cores`, exactly,
  in thousandths of a core. If the rows add up to more than the host total,
  `unattributed_cores` is 0 (never negative) and, past 2 % of
  `online_cpus`, the snapshot is `partial` / `inconsistent_window`.

## Closed field list

Items carry only `kind`, `residual`, `uid`, `user_name`, `container_id`,
`cores`, `user_cores`, `system_cores`; the header only `window_start`,
`window_end`, `online_cpus`, `host_busy_cores`, `listed_cores`,
`other_cores`, `unattributed_cores`, `source`, `coverage`,
`coverage_reason` (`internal/schema/cpuconsumers.go`, pinned by tests).
The item id is the cgroup path with systemd's `\xNN` escape untouched,
sanitised as untrusted input: control characters and terminal escape
sequences removed, at most 255 bytes. A longer path keeps its first bytes
plus `~` and 16 hex digits of its SHA-256, so two long paths sharing a
prefix stay two ids.

## Capability

`Requires() = [cpu.consumers]`: the cgroup v2 unified hierarchy with a
readable root `cpu.stat`. cgroup v1 and hybrid hosts declare it unavailable
with the reason and the collector never starts there.

## Testdata

`testdata/busy-runners` is a real-shaped cgroup v2 host with busy CI runner
services, template instances, a user slice, Docker scopes and a VM scope;
`testdata/cgroup-v1` and `testdata/hybrid` are the hosts without the
capability. All unit, user and host names are invented.
