# internal/collector/vm

Virtual-machine inventory collector (ADR-0015) via libvirt's read-only
UNIX socket, `/var/run/libvirt/libvirt-sock-ro` — the path
`capabilities.Detect` already probes for `vm.libvirt`.

Per domain it reports name, state in libvirt's own vocabulary, declared
vCPU count and memory allocation, and cumulative CPU time. A host without
libvirt never registers the collector at all, so the panel is not drawn.

## How this talks to libvirt without CGO

ADR-0001 requires pure Go. The three ways to reach libvirt are:

1. **`libvirt-go` / `libvirt.so` via CGO.** Rejected outright: it is the
   one thing ADR-0001 forbids, and it would add a second CGO exception
   after journald's (ADR-0020) for data that is nowhere near as central.
2. **Shelling out to `virsh`.** Rejected: ADR-0012 forbids this product
   from executing commands, and `scripts/ci/check-no-exec.sh` enforces it.
   This package is not on the `os/exec` allowlist and must never be.
3. **Speaking libvirt's RPC protocol directly over the socket.** Chosen.

Within option 3 there was a second decision — take
`github.com/digitalocean/go-libvirt` (pure Go, no CGO) or write the subset
by hand. **Hand-written, in `rpc.go`.** The reasoning:

- The protocol defines ~430 procedures. This collector needs **four**:
  `CONNECT_OPEN`, `CONNECT_CLOSE`, `CONNECT_LIST_ALL_DOMAINS` and
  `DOMAIN_GET_INFO`. `go-libvirt` ships generated bindings and XDR
  marshalling for all of them, roughly a megabyte of generated Go, and
  ADR-0024 asks what a dependency costs in binary size and RSS. Paying
  that for 4/430 of a library is the wrong trade.
- A library that wraps every procedure also makes the *write* calls
  reachable from this package. ADR-0012 is easier to hold when
  `DOMAIN_DESTROY` is not a method the agent can call by accident — the
  four constants in `rpc.go` are the whole vocabulary this binary has.
- This is the precedent, not an exception: `internal/collector/ups` speaks
  NUT's wire protocol by hand for the same reason.

So no ADR was opened: ADR-0001 is satisfied rather than contradicted, and
ADR-0015 already names "the libvirt read-only socket, without CGO, without
root" as the intended route. **Zero new dependencies; `go.mod` is
untouched.**

### Where the wire format came from

Every constant in `rpc.go` was read out of libvirt's own sources, not from
a client library or from memory:

| What | Source |
|---|---|
| `REMOTE_PROGRAM` `0x20008086`, version 1, procedure numbers | `src/remote/remote_protocol.x` |
| 4-byte length prefix, 24-byte header, type/status enums | `src/rpc/virnetprotocol.x` |
| `virDomainState`, `virDomainInfo` field units | `include/libvirt/libvirt-domain.h` |

Two details are worth keeping written down, because getting either wrong
produces plausible-looking wrong numbers rather than an error:

- `DOMAIN_GET_INFO` is procedure **16**, not 36.
- XDR pads to 4-byte words, so the protocol's `unsigned char state` and
  `unsigned short nrVirtCpu` each occupy a **full word** on the wire.
  Reading them narrower walks off the field boundary and corrupts every
  field after them. `TestDomainInfoReplyIsWordAligned` pins this.

Memory arrives in KiB and CPU time in nanoseconds; both are converted
once, at the edge, to the bytes and seconds the rest of the project uses
(ADR-0006).

### Privilege and read-only posture

Membership of the `libvirt` group, no root — the same pattern journald
uses (ADR-0005, ADR-0015). Nothing is escalated and no helper is needed.

The read-only socket is not merely a convention here: the daemon forces
`VIR_CONNECT_RO` on any client arriving on it, whatever the client asks
for (`remote_daemon_dispatch.c`). The collector sends the flag anyway, to
state the intent ADR-0012 requires.

No authentication handshake is performed. libvirt's own client sends
`AUTH_LIST` first, but the daemon only gates procedures behind
authentication when the socket's auth method is not `none`
(`virNetServerClientAuthMethodImpliesAuthenticated`), and `none` is the
default for `libvirt-sock-ro`. A host that configured polkit or SASL on
the read-only socket answers `CONNECT_OPEN` with an error, which this
collector degrades into an empty snapshot — see below.

### The connection URI is left empty on purpose

An empty URI encodes as an absent XDR optional, which makes the daemon
probe its own default connection. Hardcoding `qemu:///system` would be
wrong on a host running Xen, LXC or bhyve. An operator whose daemon cannot
probe can still set `libvirt_uri` in the collector's config block;
`libvirt_socket` overrides the path.

## Degraded modes

All of these yield an **empty snapshot, never an error** — the
degrade-gracefully posture every ADR-0015 collector shares:

- no socket (libvirt removed since capability detection);
- socket present but nothing listening;
- `CONNECT_OPEN` refused (polkit/SASL on the read-only socket);
- a malformed or truncated reply;
- a reply whose serial does not match the call.

One domain is treated separately: if `DOMAIN_GET_INFO` fails for it — the
routine case of a VM destroyed between the list call and the info call — it
is skipped and the others are still reported.

A **cancelled or expired cycle** is the one case that publishes *nothing*,
not even an empty snapshot. `UpsertInventory` replaces the stored snapshot
for `(host, kind)` wholesale, so a domain list cut short halfway would not
arrive at the hub as "partial" — it would arrive as a deletion of every
domain the collector had not reached yet, and the panel would drop VMs that
are perfectly healthy. Returning the error instead leaves the previous full
snapshot in place, and the runtime already counts the error against this
collector. `TestCollectDiscardsPartialSnapshotWhenCancelledMidRead` pins it.

An empty snapshot is not the same fact as a missing one. Without the
`vm.libvirt` capability the runtime never registers this collector, so the
hub has no `vm` inventory at all and the panel is not drawn. An empty
snapshot that *did* arrive means libvirt is present, answered, and has no
domains.

## Resource cost (ADR-0024)

Measured on this change's branch against its merge base, `CGO_ENABLED=0
go build -trimpath ./cmd/bitacora-agent`:

| | before | after | delta |
|---|---|---|---|
| `bitacora-agent` binary | 14 129 393 B | 14 187 994 B | **+58 601 B (+0.41 %)** |
| dependencies | — | — | **none added; `go.mod` untouched** |

Agent RSS, from the project's own authoritative measurement
(`TestResourceBudget`, which reads `VmRSS` out of `/proc/<pid>/status`),
three runs each:

| | runs | mean |
|---|---|---|
| before | 17 424 384 / 17 211 392 / 17 231 872 B | 16.49 MiB |
| after | 17 346 560 / 17 842 176 / 17 473 536 B | 16.74 MiB |

The ~0.25 MiB difference sits inside the run-to-run spread of either column,
so there is no RSS change this measurement can resolve — and both are far
under ADR-0001's 60 MiB ceiling. **Read that figure for what it is:** the
machine it was taken on has no `libvirt-sock-ro`, so the capability is not
detected, this collector never registers, and no cycle of it ran. It bounds
the cost of *carrying* the code, not of running it.

For the cost of actually running it, `BenchmarkCollect` drives a full cycle
against the fake daemon with 16 running domains: **~32 KB and 638
allocations per cycle, ~0.26 ms**, all of it per-cycle garbage rather than
retained state — the collector holds no cache between cycles and closes its
connection at the end of each one. At the registered 30 s cadence that is
not a figure the 60 MiB budget can notice.

## Testing

Against an in-process fake `libvirtd` speaking the **real wire format over
a real UNIX socket** (`fakedaemon_test.go`), not a mocked client. The only
risk in this package is the hand-written framing and XDR, and a mock would
assert the code agrees with itself rather than with the protocol. The fake
decodes the arguments the client actually sent, so argument encoding is
covered too.

`TestCollectOnlySpeaksReadProcedures` asserts the collector never sends
anything outside the four read procedures — ADR-0012 as a test, not as a
comment.

## What's NOT here

- **Disk and network I/O per domain.** `DOMAIN_BLOCK_STATS` and
  `DOMAIN_INTERFACE_STATS` exist and would fit the same client, but each
  needs a per-device enumeration pass (the domain XML) on every cycle. Out
  of scope for ADR-0015, which asks for state and declared allocation.
- **Guest-reported memory usage.** `virDomainInfo.memory` is the
  allocation the host has given the domain, not what the guest is using
  inside it. The latter needs the balloon driver via
  `DOMAIN_MEMORY_STATS` and is absent on guests without guest tools, so
  reporting it would be a column that is blank on an arbitrary subset of
  rows.
- **Snapshots, storage pools, networks.** Separate libvirt object types,
  and separate `Inventory` kinds if they are ever wanted.
