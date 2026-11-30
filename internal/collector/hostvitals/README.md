# hostvitals collector

Uptime and load average from procfs (ADR-0012: no exec). Requires no
capability.

## Metrics

| Name | Labels | Unit |
|---|---|---|
| `bitacora_host_uptime_seconds` | none | seconds since boot (`/proc/uptime`, first field) |
| `bitacora_load_average_tasks` | `window` = `1m`, `5m`, `15m` | average runnable tasks (`/proc/loadavg`) |

`_tasks` is a count of tasks, not a ratio: load routinely exceeds 1, so
`_ratio` (0-1) would be wrong. It was added to the ADR-0006 unit suffixes for
this metric.

Series per host: 4.

## Events

None.

## Degradation

Each file degrades alone. A missing or malformed `/proc/uptime` or
`/proc/loadavg` leaves its metrics out (never a zero) and never fails the
cycle. A partial load triple is not published.

OS name, version and kernel are not here: they change rarely and are
published as attributes of the `hardware_identity` inventory
(see `hwidentity`).
