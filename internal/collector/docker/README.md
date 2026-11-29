# docker collector

Per-container CPU and memory from cgroup v2. Container names, lifecycle
state, healthcheck verdict and image from docker-socket-proxy,
best-effort (ADR-0005).

## Metrics

| Name | Labels | Unit |
|---|---|---|
| `bitacora_container_cpu_seconds_total` | `container_id` (12 chars), `container_name` | seconds, counter |
| `bitacora_container_memory_bytes` | `container_id`, `container_name` | bytes |

Without `docker_socket_proxy_url` configured, `container_name` falls back
to the truncated `container_id` — schema validation requires the pair
together, and metrics still flow (ADR-0005's degraded mode), just without
a human-readable name.

The operator sets that key through the agent's
`-docker-socket-proxy-url` flag or `BITACORA_DOCKER_SOCKET_PROXY_URL`.
`Registry.Resolve` hands one flat `collector.Config` to every collector,
so the key is global and `internal/collector/pkgupdates` reads the same
one for its Docker image checks.

## Inventory

Kind `docker_container`, one item per container, replaced in full every
cycle (ADR-0015). The item id is the 12-character container id and the
name is the container's primary Docker name.

| Attr | Meaning |
|---|---|
| `state` | Docker's own word: `created`, `running`, `paused`, `restarting`, `removing`, `exited`, `dead`. Passed through unmapped, so a newer Docker's state arrives intact. |
| `health` | `starting`, `healthy` or `unhealthy`. **Absent when the image defines no healthcheck** — which is not the same as healthy. |
| `image` | e.g. `nginx:1.25`. |
| `status` | Docker's human-readable line: `Up 3 hours`, `Exited (0) 2 days ago`. |
| `created_at` | RFC3339 UTC. |

Every attr is omitted when its source is absent rather than written as an
empty string, so "not reported" stays distinguishable downstream.

The list is requested with `all=true`, which is what makes a **stopped**
container visible at all: Docker removes a stopped container's cgroup
scope, so it produces no metrics and would otherwise simply disappear
from the dashboard.

### Why there is no `started_at`

`GET /containers/json` carries no start instant — only `Created`, which
does not change when a container restarts. The exact start instant and
the authoritative `State.Health.Status` would need one
`GET /containers/<id>/json` **per container per cycle**, and ADR-0024
measures the agent already above ADR-0001's 60 MiB RSS budget. So this
collector makes exactly one request per cycle, reports `created_at` and
Docker's own `status` line (which carries "Up 3 hours"), and reads the
health verdict from the suffix Docker appends to that line. A per-restart
start instant is a deliberate omission, not an oversight.

### Degraded mode

Two different absences, two different answers:

- **No proxy configured.** No snapshot is emitted at all, so the hub has
  none and the dashboard reports that it was never told. Resource metrics
  keep flowing.
- **Proxy configured but unreachable.** An *empty* snapshot is emitted,
  which replaces the stored one. A container that was running at the last
  successful poll may have stopped since, so keeping the old snapshot
  would have the dashboard assert a state nobody confirmed.

Either way the dashboard says "no state reported" instead of showing a
state. Guessing "still running" from a stale snapshot is exactly the
invented reassurance ADR-0012's read-only posture rules out.

## Capability

`container.cgroupv2` (hard requirement). `container.docker` (the
socket-proxy) is not gated on — its absence degrades labels, never
disables the collector.

## Events

None.

## Testdata

`testdata/cgroup/docker-<id>.scope/{cpu.stat,memory.current}` are
synthetic, in the real cgroup v2 file format, not captures from a real
Docker host (none was available while writing this).
