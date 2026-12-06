# internal/collector/systemd

Discovers the host's systemd timers and services over the system D-Bus and
publishes them without any configuration (ADR-0031).

## What it publishes

Two `Inventory` snapshots with **every** timer and service systemd has
loaded. The agent does not filter: deciding what is visible by default is the
hub's job.

The units are polled every 30 seconds. A snapshot is sent the cycle it
differs from the last one sent, and otherwise re-sent every 5 minutes (the
cadence of the other inventory collectors). On a host with 221 services the
service snapshot is ~88 KB of JSON; sending it unchanged every 30 s made it
more than half of everything the agent buffered and, while the hub was
unreachable, doubled the agent's RSS (~22 → ~44 MB) until the buffer's
segment sealed.

| Kind              | Item ID / Name | Attributes |
|-------------------|----------------|------------|
| `systemd_timer`   | unit name      | common + `unit` (the unit it triggers), `calendar`, `monotonic`, `last_trigger`, `next_elapse`, `persistent` |
| `systemd_service` | unit name      | common + `type`, `result`, `exec_main_start`, `exec_main_exit`, `exec_main_status`, `invocation_id`, `control_group` |

Common attributes: `description`, `load_state`, `active_state`, `sub_state`,
`fragment_path` and `origin`, derived from `fragment_path`:

- `operator` — `/etc/systemd/system/…`
- `vendor` — `/usr/lib/systemd/system/…` or `/lib/systemd/system/…`
- `other` — anything else (generated, transient, `/run`, `/usr/local`…)

Instants are RFC 3339 in UTC. An attribute systemd did not report, or an
instant that never happened (a timer that never fired), is absent rather than
empty; `exec_main_status` is only present once the main process has exited. `fragment_path` and `origin` are absent until the unit's properties
have been read at least once.

## Jobs

For every service triggered by a timer, when the collector sees that its
current `InvocationID` has finished, it emits one `schema.Job` (ADR-0010):

- `job_name`: the service name without `.service` — the same name the
  `operations` collector uses, so history continues.
- `id`: `systemd-` + the first 128 bits of SHA-256(host, unit, InvocationID).
  Deterministic, so a re-emission is absorbed by the hub's insert-if-absent.
- `started_at` / `finished_at`: `ExecMainStartTimestamp` /
  `ExecMainExitTimestamp`; when the invocation failed before its main
  process started (an `ExecStartPre=` failure), the unit's own
  `InactiveExitTimestamp` / `InactiveEnterTimestamp` instead, because the
  `ExecMain*` values then still belong to the previous run.
- `status`: from systemd's `Result` (`success`, `timeout`; `signal`,
  `core-dump`, `oom-kill`, `watchdog` → `killed`; anything else → `failed`).
  `exit_code` and `signal` from `ExecMainCode`/`ExecMainStatus`, with
  bitacora-run's convention for signals (name, and 128+N).
- `trigger`: `systemd-timer`; `next_expected`: the timer's
  `NextElapseUSecRealtime`.

A unit that never ran has no `InvocationID` and produces nothing. A running
invocation produces nothing until it ends. On the very first start (no
cursor yet) each timer-triggered service's latest finished invocation is
reported once: it is a real run, and history starts there.

The last emitted `InvocationID` per service is kept in
`/var/lib/bitacora/cursors/systemd-jobs.json` (`-systemd-cursor-file`), so a
restart never re-emits an invocation. The cursor only advances once the Job
reached the durable buffer.

Only the latest invocation is visible on the bus: a timer that fires more
than once between two cycles (an interval under 30 seconds) is reported once
per cycle, not once per run.

**Do not run this collector and `operations` on the same unit.** Their Job
IDs differ, so each run would be stored twice. Retiring `operations` is a
separate task (ADR-0031).

## Read-only by construction (ADR-0012)

The package talks to the bus with `github.com/godbus/dbus/v5` directly — not
the `go-systemd` wrapper, which exposes `StartUnit` and friends — behind the
`Bus` interface in `bus.go`. The only calls are:

- `org.freedesktop.systemd1.Manager.ListUnitsByPatterns`
- `org.freedesktop.DBus.Properties.GetAll` (on the `Unit`, `Timer` and
  `Service` interfaces)

`allowlist_test.go` fails if any other `org.freedesktop` name, any systemd
method that changes state, or any bus call naming a method other than those
two constants appears in the package. Extending that list needs an ADR.

No command is run and no privilege is needed (ADR-0005): the system bus
lets any local user read unit state. Verified inside the exact sandbox of
`packaging/systemd/bitacora-agent.service` on systemd 255.

## Capability

Requires `init.systemd` and `init.systemd_bus` (the system bus socket at
`/run/dbus/system_bus_socket`). On a host without them the collector is
reported unavailable and the rest of the agent runs normally. The bus is
dialled lazily and re-dialled after a failure, so a bus that is briefly down
only delays a snapshot.

## Cost (ADR-0024)

One cycle is one `ListUnitsByPatterns` call plus one `GetAll` of the small
`Timer` interface per timer (its `LastTriggerUSec` reveals a run that started
and ended between two cycles, which the list row cannot show). The `Unit` and
`Service` interfaces are read only for units whose list row changed or whose
timer fired. A full refresh every 5 minutes re-reads the `Unit` interface of
every unit, and the `Service` interface only where the `InvocationID` turned
over: a `Service` `GetAll` costs about four times a `Unit` one (~250 KiB of
decoding on systemd 255). Only the fields above are kept between cycles; the
property maps are dropped after parsing.

The first cycle after the agent starts reads everything once.

A cycle that fails or is cancelled publishes nothing: the hub replaces each
snapshot wholesale, so a partial list would erase units.
