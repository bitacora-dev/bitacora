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
| `started_at` | Docker's `State.StartedAt`, in RFC3339 UTC. Absent when Docker has never started the container or inspection is unavailable. |

Every attr is omitted when its source is absent rather than written as an
empty string, so "not reported" stays distinguishable downstream.

The list is requested with `all=true`, which is what makes a **stopped**
container visible at all: Docker removes a stopped container's cgroup
scope, so it produces no metrics and would otherwise simply disappear
from the dashboard.

### Start time and inspect cost

`GET /containers/json` carries no start instant — only `Created`, which does
not change when a container restarts. The collector therefore follows the list
with read-only `GET /containers/<id>/json` calls and reports
`State.StartedAt`. At most four inspections are in flight at once, bounding
socket and response-memory use; the collector context still bounds total
collection time. An individual inspection failure leaves `started_at` absent
without discarding the list's state, image or status. RSS evidence for this
extra read path is recorded with the change as required by ADR-0024.

### Degraded mode

Two different absences, two different answers:

- **No proxy configured.** No snapshot is emitted at all, so the hub has
  none and the dashboard reports that it was never told. Resource metrics
  keep flowing.
- **Proxy configured but unreachable.** No snapshot is emitted, so the
  last good one stays with its own `reported_at` (the dashboard shows its
  age once it is older than a few collection intervals). Collect still
  returns nil: the proxy is optional, and returning an error would put the
  whole collector, cgroup metrics included, into the runtime's backoff. The
  failure is reported as one `docker.state_source` event (warn) when it
  starts and one (info) when the proxy is back, not once per cycle. The hub
  cannot tell this case from "never configured" in the data it holds, so the
  dashboard wording covers both.

A context that expires while container details are being inspected is
treated the same way: nothing is published rather than a half-enriched list.
An individual failed inspection only leaves that container's start time
absent.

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
