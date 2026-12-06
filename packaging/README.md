# packaging

Privilege model artifacts for ADR-0005: not a full installer yet (that's
`nfpm`/`.deb`/`.rpm` packaging, a later task), just the pieces that
implement the model itself.

## Install the systemd agent

The agent always runs as the unprivileged `bitacora` user. Run these commands
as root after placing the Linux journald artifact at
`/usr/bin/bitacora-agent`.

### Build and retrieve the Linux journald artifact

CI is the supported build location for Linux hosts that collect journald. The
`Build Linux amd64 agent with journald` job compiles
`bitacora-agent-linux-amd64-journald` with `CGO_ENABLED=1` and
`libsystemd-dev`, then publishes it as the
`bitacora-agent-linux-amd64-journald` workflow artifact. Download that
artifact from the successful workflow run that contains the commit being
deployed; do not build on each monitored host.

Before replacing the installed binary, verify that the fallback reader was not
compiled into it. `ldd` is not a valid check because sdjournal loads
libsystemd with `dlopen`:

```sh
if strings bitacora-agent-linux-amd64-journald | grep -Fq 'requires cgo and libsystemd'; then
  echo 'invalid journald artifact' >&2
  exit 1
fi
install -o root -g root -m 0755 bitacora-agent-linux-amd64-journald /usr/bin/bitacora-agent
```

For a pre-existing installation, migrate the token directory and token before
starting the service:

```sh
install -d -o root -g bitacora -m 0750 /etc/bitacora
chown root:bitacora /etc/bitacora/token
chmod 0640 /etc/bitacora/token
```

Then install and start the service:

1. Run `packaging/scripts/provision-user.sh`. It creates the `bitacora` system
   user, its persistent state directory, and both spool directions.
2. Copy `packaging/systemd/bitacora-agent.service` to
   `/etc/systemd/system/bitacora-agent.service`.
3. Create `/etc/bitacora` as `root:bitacora` with mode `0750`. Copy
   `packaging/systemd/bitacora-agent.env.example` to
   `/etc/bitacora/agent.env`, set `BITACORA_HUB_URL` and
   `BITACORA_TOKEN_FILE`, then set the environment file mode to `0640`. On a
   host reachable from the internet, also uncomment
   `BITACORA_PUBLIC_EXPOSED=1`: the public-surface collector is gated on it
   and stays off otherwise, so the dashboard's public surface panel will
   report that nothing was measured rather than a reassuring zero. If a
   read-only docker-socket-proxy is deployed, also set
   `BITACORA_DOCKER_SOCKET_PROXY_URL`: without it the docker collector
   still reports per-container CPU and memory from cgroup v2, but the
   dashboard has no container names, images or lifecycle states, so it
   cannot say which containers are stopped.

   Setting this URL also turns on the `pkgupdates` collector's Docker image
   check, because both collectors read the same key. That check makes
   outbound HTTPS requests to container registries (see "Outbound registry
   checks" below). Leave the URL unset if the host must not contact them.
4. Write the enrollment token to the configured token path, owned by
   `root:bitacora` with mode `0640`. The enrollment command displayed by the
   hub creates those permissions automatically.
5. Run `systemctl daemon-reload` and
   `systemctl enable --now bitacora-agent.service`.
6. Verify the startup line with
   `journalctl -u bitacora-agent.service -b`. It names the hub, host ID, and
   number of enabled collectors; all agent log lines include timestamps.

Do not put `BITACORA_TOKEN` directly in the environment file. Keep the token
in the configured root-owned file so the service reads it without exposing it
in process environment inspection.

## Outbound registry checks

Setting `BITACORA_DOCKER_SOCKET_PROXY_URL` is the only switch for two
behaviours: the docker collector's container state, and the `pkgupdates`
collector's pending-image-update check (ADR-0017). There is no separate
opt-out for the second one.

What the image check does, every 6 hours (the first run happens one interval
after the agent starts, not at startup):

- One `GET /images/json` to the proxy, then, for each local image that has a
  real tag and a registry digest (running or not), one `HEAD` of the image's
  manifest on its registry (`registry-1.docker.io` for Docker Hub images,
  the image's own host otherwise).
- If the registry answers `401`, one `GET` to the token endpoint named in
  its `WWW-Authenticate` header (`auth.docker.io` for Docker Hub) and a
  second `HEAD`. Anonymous only: no credentials are ever sent.
- Requests are sequential, each capped at 10 seconds; the whole collection
  is capped at 2 minutes. Nothing is cached between runs.

Before the docker proxy URL was passed to the collectors, these checks could
not run in production at all. An operator who sets the URL now will see this
new outbound traffic from the host.

## Spool directions

The spool has two independently owned paths so the unprivileged agent can
persist its own telemetry without gaining write access to helper output.

| Path | Direction | Owner and mode | Purpose |
| --- | --- | --- | --- |
| `/var/lib/bitacora` | Agent state | `bitacora:bitacora 0750` | Persists `host_id`, the journald cursor, and collector cursors. |
| `/var/lib/bitacora/spool` | Inbound: privileged helpers → agent | `root:bitacora 0750` | Root helpers atomically publish data; the agent can read it. |
| `/var/lib/bitacora/spool/outbound` | Outbound: agent → hub | `bitacora:bitacora 0750` | The agent creates and appends its durable WAL segments. |
| `/var/lib/bitacora/spool/jobs` | `bitacora-run` → agent | `root:bitacora 2770` (setgid) | Root wrappers spool finished jobs (one `0640` file each) while the agent socket is not served; the agent imports, deletes and, if malformed, moves them to `jobs/rejected/` (at most 100 kept). |
| `/var/lib/bitacora/package-actions/requests` | Agent → systemd path helper | `root:bitacora 0770` | The agent atomically stages a validated, closed operation request. |
| `/var/lib/bitacora/package-actions/results` | Privileged helper → agent | `root:bitacora 0750` | Root publishes terminal job state and output; the agent cannot forge it. |

- `scripts/provision-user.sh` — creates the non-root `bitacora` system user,
  grants it `systemd-journal` membership, and provisions its persistent state,
  inbound helper spool, and outbound WAL with the ownership above. Idempotent,
  run as root.
- `systemd/bitacora-agent.service` — the main daemon's sandboxed unit,
  exactly as specified in ADR-0005. Never relax any of these settings
  without a matching ADR.
- `systemd/bitacora-smart.service` + `systemd/bitacora-smart.timer` — the
  first privileged helper: root, no network, dies within
  `RuntimeMaxSec=60`, runs every 15 minutes.
- `systemd/bitacora-vpn.service` + `systemd/bitacora-vpn.timer` — the
  second privileged helper (ADR-0016): root, `CAP_NET_ADMIN` for `wg`'s
  netlink queries, runs every 5 minutes. Unlike `bitacora-smart`, it does
  **not** set `PrivateNetwork=yes` — WireGuard interfaces are
  network-namespace scoped, so an isolated netns would see none of them.
- `rpm/` — AlmaLinux/RPM notes and the SELinux policy module source.
- `unraid/` — UnRaid plugin skeleton and rc.d service wrapper for hosts without
  systemd.

Check the result with `bita doctor`.
