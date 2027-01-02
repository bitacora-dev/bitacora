# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/) once
it ships a first tagged release.

## [Unreleased]

### Added

- Who is consuming the CPU (ADR-0033, agent and hub side). A new
  `cpuconsumers` collector reads `/proc/stat` and cgroup v2 `cpu.stat` every
  30 s and publishes the `cpu_consumers` measurement inventory: the top 10
  cgroups (systemd units and slices, user slices, Docker containers, VMs) in
  cores, with the parent residuals, `other_cores` and `unattributed_cores`
  adding up exactly to the host's busy cores. Bounded to 512 cgroups and
  4 KiB per read; it never reads `/proc/<pid>` and only a closed list of
  fields leaves the host. New capability `cpu.consumers` (unavailable, with
  the reason, on cgroup v1 and hybrid hosts). `/v1/summary` gains a fixed
  `cpu_consumers` extract (at most three consumers) with a state that tells
  apart "not declared", "unavailable", "no data yet", "stale" and "current";
  the full list is `GET /v1/inventory?kind=cpu_consumers`, with container
  names joined from the `docker_container` inventory. The panel is not part
  of this change.
- Measurement inventories (ADR-0033, amending ADR-0015 and ADR-0008): an
  inventory may carry a header (`attrs`, protobuf field 6); a measurement
  kind must declare `window_start` and `window_end`. The agent buffer keeps
  at most one pending snapshot per measurement kind, and the hub ignores a
  snapshot whose window ends before the stored one (SQLite and PostgreSQL).
  The hub rejects at ingest a measurement window that ends more than 30 s
  after its own clock or lasts more than 90 s, and a `cpu_consumers`
  snapshot over 512 items, with an id over 255 bytes or with a core figure
  that is not finite or exceeds twice `online_cpus`; a stored window in the
  hub's future never blocks a newer snapshot, and `/v1/summary` never calls
  such a snapshot current.
  The hub now also keeps each host's latest capability object from its
  manifest.
- Job status `unknown` (ADR-0034, part 1 of 2): a run that finished without a
  recorded result is terminal, may lack `finished_at`, never has an exit code,
  and may mark an estimated end with `finished_at_approximate`. It is carried
  agent → buffer → wire → hub → SQLite/PostgreSQL → API → panel without ever
  becoming a success or exit code 0; the panel shows "finished, result
  unknown" / "terminado, resultado desconocido". `Job.exit_code` is now absent
  when no exit code was observed instead of 0 (the systemd collector no longer
  reports 0 for a run whose main process it did not see). The ingest protocol
  makes `finished_at_ms` and `exit_code` optional and adds `explicit_presence`
  so the hub can tell an absent field from an older agent's zero; an older hub
  drops an `unknown` job at validation. A run killed from the Unraid user
  scripts plugin (trigger `unraid-user-scripts`) stays `killed` but no longer
  counts as a problem in the fleet attention counter or the history summary.
- Unraid User Scripts as scheduled jobs (ADR-0034, part 2 of 2). A new
  `unraid_user_scripts` agent collector discovers the scripts of the Unraid
  "User Scripts" plugin read-only, without running anything: every 60 s it
  stats the plugin's folders under `/boot/config/plugins/user.scripts/` and
  `/tmp/user.scripts/`, re-reading a file only when its size or mtime
  changed. It reads at most the script's header plus the first byte that
  proves a non-header line (no script body leaves the host), the last 64 KiB
  of each log keeping only the exact `Script Starting` / `Script Finished` /
  abort marker lines, and never follows a symlinked path component; every
  directory under `/tmp/user.scripts` must be root-owned and not group- or
  world-writable. It publishes the `unraid_user_script` inventory (a closed
  list of fields: sanitised name and description, schedule kind and
  expression, next expected run, the plugin's skip flags, running state,
  last start/finish) for at most 200 scripts, and each logged run becomes a
  Job with trigger `unraid-user-scripts`: a finished run is `unknown` (the
  plugin records no exit code), an aborted one `killed` with an approximate
  end. A new in-agent cron evaluator understands only the standard five
  fields with lists, ranges, steps and names; anything else (`@…`, `L`, `W`,
  `#`, `?`, day-of-week 7, …) is "not understood" and never judged late.
  New capability `jobs.unraid_user_scripts` ("not running on Unraid" /
  "User Scripts plugin not installed" when unavailable). The hub evaluates
  the scripts with the existing lateness rules plus the new states
  `event_triggered` (array start/stop scripts, never late) and
  `not_evaluated` (schedule not understood or unreadable, folder unreadable,
  stale snapshot), and `/v1/summary` gains `unraid_user_scripts` with a state
  that tells apart "plugin not installed", "no scripts", "degraded" (with the
  reason) and "not reported". The scheduled-jobs panel shows the scripts by
  their visible name (EN/ES); a script with no known run reads "no record
  since boot" and is not counted as needing attention. The hub validates an
  `unraid_user_script` snapshot at ingest against the ADR's bounds (at most
  200 items; id and name at most 128 runes, description 256; a schedule of at
  most 64 bytes of `[0-9A-Za-z*,/ -]`; closed attribute keys and enumerated
  values; a header whose only key is `degraded`) and rejects it whole when
  one fails; what it serves is clamped to the same bounds. A run of this
  source that starts more than 5 minutes after the clock is dropped by the
  agent and rejected by the hub, and never anchors a script's lateness. The
  agent re-reads the host zone from `/etc/localtime` when it changes (UTC
  with one warning when it is missing).
- Secrets no longer need to be process arguments: `bitacora-hub -add-token=-`
  (stdin) and `-add-token-file=PATH`, and the installer's `--code-file PATH`
  and `BITACORA_ENROLL_CODE`. `-add-token=<host_id>:<token>` and `--code` keep
  working and print a deprecation warning. The panel's generated install
  command no longer uses `--code`: it sends the code on the pipe, ahead of the
  installer, and passes `--require-code` (see packaging/README.md).
- First-run web setup (ADR-0025): on a start without any login source the hub
  prints a single-use, expiring install token to its console/journal, and
  `/auth/setup` redeems it to create the local operator credential (username,
  Argon2id password, TOTP enrolment by QR or manual secret, ten recovery codes
  shown once). `bitacora-hub auth local recover` issues a recovery token for
  total loss; redeeming it replaces the whole credential and revokes every
  local session.
- Build and publish a deployable `bitacora-hub` container image, including
  immutable development image tags keyed by commit SHA.
- Persist hub ingest tokens in SQLite, so configured agent credentials
  survive hub restarts.
- Deliver agent telemetry to the hub end to end: the agent can send batches
  over HTTP/2 to `/v1/ingest`, and the hub stores their metrics, events and
  logs instead of accepting them only in memory.
- Enroll hosts securely through `POST /v1/hosts` and the dashboard's "Añadir
  servidor" flow. It creates a host identity and one-time ingest credential,
  then gives the operator the command needed to connect the new machine.
- Display names for hosts throughout the ingest manifest, API and dashboard,
  so operators can identify machines by a meaningful name instead of an ID.
- Spanish and English dashboard localization, with Spanish as the default.
- A redesigned dashboard with a clearer hierarchy for server summaries and
  events.
- Register the production CPU, memory, Docker and journald collectors with
  the agent so their data is collected in normal deployments.
- Enforce the Apache-licensed `bitacora-run` boundary with its own license
  material and CI validation.
- Navigate from an event or a scheduled operation to the exact log lines it
  came from. `GET /v1/logs` accepts a `block` filter, and the dashboard opens
  the log viewer on that block with the referenced lines marked.
- Show what the dashboard already received but never drew: CPUs the kernel
  reserves through `isolcpus`, an operation's trigger, next expected run,
  signal, peer host and result statistics, and the selected host's agent
  version and last-seen time.

### Changed

- The manual-abort exception of ADR-0034 part 1 is now bound to the
  discovery source: the hub only exempts a `killed` run with trigger
  `unraid-user-scripts` when it belongs to a script of the
  `unraid_user_script` inventory, so a declared job cannot hide a kill by
  sending that trigger. The panel applies the same binding: "aborted by
  hand" only on a discovered script's row, and the folded job history only
  spares the killed runs of the host's discovered scripts. Storage keeps the header of declarative inventories
  that carry one (`unraid_user_script`) instead of dropping it.
- Jobs whose main process was not observed no longer show an invented exit
  status (ADR-0034). On existing hosts, a systemd timer run whose main
  process systemd did not report for that invocation (for example, one that
  failed in `ExecStartPre=`) used to be stored and shown with an "exit 0"
  line; it now has no exit code and the panel shows no exit-status line. Its
  status is unchanged: it still comes from systemd's `Result`. Upgrade the
  hub before the agents: a hub older than this change reads a missing exit
  code as 0, so a `killed` or `failed` job without an observed exit code
  from a newer agent would be shown as "exit 0" there (its status stays
  right), and a hub older than this change drops an `unknown` job at
  validation.
- **Breaking:** OIDC sign-in now requires an allowlist. With OIDC enabled the
  hub refuses to start unless `BITACORA_OIDC_ALLOWED_SUBJECTS` and/or
  `BITACORA_OIDC_ALLOWED_EMAILS` (comma-separated) name at least one identity;
  there is no allow-everyone default. Previously any account the provider
  authenticated became a full operator. Subjects match exactly; emails match
  case-insensitively and only when the id_token has `email_verified: true`.
  Domains, wildcards and empty or malformed entries are rejected at startup.
  A denied sign-in gets a generic 403 and no session, is logged with issuer and
  subject, and an identity removed from the list loses its session on its next
  request. Local password login is unchanged. Before upgrading, add your own
  `sub` to the environment (see docs/setup/autenticacion-humana-oidc.md).
- **Breaking:** device pairing and host administration now need a signed-in
  person (ADR-0014). `POST /v1/devices/pair` and `POST /v1/devices/claim` no
  longer accept an anonymous first pairing, and device tokens are read-only:
  creating hosts, issuing enrollment codes, rotating or revoking host
  credentials and writing unit visibility require a session. Scripts that
  called those routes with a device token must use a session instead. Device
  tokens now carry a label and last use, can be listed (`GET /v1/devices`) and
  revoked (`POST /v1/devices/{id}/revoke`) from the pairing panel, and a
  pairing that is never claimed no longer leaves a token behind.
- **Breaking:** the hub fails closed. With neither OIDC nor a local
  credential it no longer serves the dashboard or any data, pairing or
  control route (device tokens included); it serves only the setup screen.
  Agent ingest is unaffected. Existing open installations must finish the
  web setup, run `bitacora-hub auth local init`, or configure OIDC once after
  upgrading. There is no opt-out. See `docs/setup/autenticacion-local.md`.
- The hub container no longer runs the hub as root. The image creates the
  `bitacora` user with the fixed uid/gid 10001; its entrypoint starts as root
  only to hand `/var/lib/bitacora` and `/etc/bitacora` to that account (a
  read-only scan on every start, a no-dereference `chown` limited to the
  volume's own filesystem only for entries with a different owner) and then
  drops privileges with `su-exec` before running the hub. Upgrading needs no
  manual step: existing root-owned volumes, including the local credential,
  are migrated on the first start, and the previous image can still be
  deployed over the same volumes (root reads files owned by 10001). A
  container started with `--user`/`runAsUser` is not touched and must already
  own its volumes. The hub now checks at start-up that it can read the
  credential files and write its data directory and exits with a message
  naming the path, the uid and the `chown` fix, never falling back to
  first-run setup. Volumes, port, flags and environment variables are
  unchanged. A container that starts as root needs the CHOWN, SETUID and
  SETGID capabilities (it fails closed with a message naming them under
  `cap_drop: ALL`; `--user 10001:10001` is the alternative). See
  `docs/setup/autenticacion-local.md`.
- The container image declares `/etc/bitacora` as a volume; mount it (or the
  configured credential paths) persistently.
- Document the dashboard design system and contributor-facing UI rules so
  future interface changes remain coherent.

### Fixed

- The agent's capability manifest (ADR-0004) now reaches the hub. The hub
  binary mounted only `/v1/ingest` and `/v1/package-claim` of the agent
  handler, so every `POST /v1/manifest` fell through to the read API and got
  a 404 (the agent logs "hub rejected manifest: status 404 Not Found" at
  start). The hub now mounts every agent route from one list,
  `transport.AgentRoutes`, with a guard test that fails if a served or
  agent-used path is left unmounted. The manifest route keeps the ingest
  protections: the host's own token, the host_id match, the per-token rate
  limit and the body limit (an oversized body gets 413, as on ingest).
  The hub now refuses, with 400, a `hostname` over 253 bytes, an
  `agent_version` over 64 bytes, invalid UTF-8, control characters, line
  separators and invisible or bidirectional formatting characters, and a
  capability object over 32 KiB or 64 entries.
  Effect, display only: `GET /v1/hosts` and `GET /v1/fleet` carry the
  agent-reported `hostname` and `agent_version`, so the host bar shows the
  agent version and a host without an operator-set name is labelled by its
  hostname instead of its host_id (the host selector adds the last six
  characters of the host id to such a label). `GET /v1/summary`
  `cpu_consumers.state` (ADR-0033) reads the stored capabilities: with no
  manifest it was `not_declared` whenever the host had no CPU consumers
  data; now it is `no_data` for a host that declared the capability
  available, or `unavailable` with the agent's `reason` for one that
  declared it unavailable. No action depends on the manifest: package
  actions (ADR-0022) and collector states come from ingest and are
  unchanged.
  The hostname is chosen by the agent: an operator-set name still wins,
  but until a host is named, any agent with a valid token picks the label
  the panel shows for its own host, and two hosts can send the same one.
- The agent no longer sends its manifest only once at start. It retries in
  the background with a capped backoff (5 s doubling to 5 min) until the
  hub accepts it, then re-sends it every hour, so a hub that was down
  during a rollout, or whose data was reset, gets hostname, version and
  capabilities without an agent restart. A 404 from a hub older than the
  manifest route is asked again hourly; one log line per change of
  delivery state.
- A collector disabled at runtime (third consecutive hard timeout,
  ADR-0007) now comes back on its own (ADR-0036): the agent retries it with
  a single `Collect` 5 minutes after the disable, doubling the wait after
  each failed retry up to 1 hour (±10 % jitter, no cap on the number of
  retries). A successful retry emits `agent.collector_recovered` once and
  puts the collector on probation for 3 clean cycles; a timeout on probation
  disables it again and keeps the doubled wait. A retry never starts while
  the abandoned call is still running. `agent.collector_disabled` events and
  journal lines now say when the next retry is (`next_retry`) and are sent at
  most once an hour while a reading keeps failing; if it repeatedly stops and
  recovers, at most two notices per hour (one stop and one recovery) once the
  wait reaches one hour. Start-up
  disables (missing capability, failed Init) are still not retried.
- The 10 s collectors (cpu, memory, diskio, hostvitals, network, journald,
  hwmon) get ADR-0007's hard-timeout cap, 8 s (interval × 0.8), instead of
  the 5 s the agent hardcoded. More headroom on a loaded host; not a fix for
  the unproven cause of the production timeouts. Intervals are unchanged.
- The panel says when the agent retries a stopped reading ("the agent
  retries it in 12 minutes · restarting the agent resumes it now", EN/ES),
  and `/v1/summary` `collector_stops` carries `retry_at`. A recovery event
  newer than the stop clears it.
- A collector that failed, timed out, was disabled or recovered while the
  agent was running was reported nowhere: the agent never wired the
  runtime's lifecycle reporter, so a collector disabled after its third
  consecutive timeout (ADR-0007) stopped silently for the life of the
  process. The agent now writes one journal line and sends one event per
  state change (`agent.collector_failing`, `agent.collector_recovered`, and
  `agent.collector_disabled` with `stage=runtime` at `warn`), with at most
  one reminder per hour for a collector that keeps failing and no user home
  paths or credentials in the reasons. Start-up disable events now carry
  `stage=startup`.
- The collector runtime no longer starts a new `Collect` next to one it
  abandoned at its deadline: it waits for the abandoned call (within the new
  cycle's deadline, which otherwise counts as another timeout). Waiting consumes
  part of the next cycle's deadline, so that cycle may time out sooner; the
  eventual result is logged once. This means two calls
  never share a collector's state and a stuck collector holds at most one
  goroutine. The disable-at-the-third-timeout rule is unchanged.
- The panel no longer says "No samples yet" / "Disk I/O not reported" for a
  host whose agent stopped the CPU or disk I/O reading: `/v1/summary` has a
  new `collector_stops` list (collector, since, reason) and the CPU tile, the
  processor card and the disk I/O tile say "Reading stopped by the agent",
  since when, and that restarting the agent resumes it. A value read before
  the stop is not shown as live. Stops are looked up in the last 31 days of
  event history; an older stop is no longer reported.
- Event history: a range whose "to" is not after "from" is explained next to
  the fields and not requested, a failed request shows a failure state
  instead of "No events in this range", and errors no longer print the
  request URL or the host id.

- A TOTP code can no longer be used twice (ADR-0035, step 1). The local
  credential file remembers the time step of the last accepted code
  (`last_totp_step`) and the hub accepts a code only for a later step, in
  login and in the web setup/recovery confirmation; the state survives a
  restart and concurrent submissions of one code succeed once. A reused code
  fails exactly like a wrong one and counts toward the lockout and the global
  delay. `rotate-totp` clears the remembered step; recovery codes are
  unchanged; a credential file without the field loads as before.
- Every human session (local password login, OIDC callback, setup/recovery
  redemption) is now minted by one function that applies the lifetime of the
  source, binds local sessions to the credential generation, records the
  scope and writes the audit line; a test fails if a session is created
  anywhere else. Cookies, lifetimes, revocation and audit lines are unchanged
  (ADR-0035, step 1).
- Bounded hub memory: per-client login/pairing limiters are an LRU keyed by
  IPv6 /64, the validation-rejection limiter has a per-host budget (one
  aggregated line when exceeded), and alert and event-rule state is pruned
  and capped. Events whose timestamp is more than 7 days old or 1 hour ahead of hub time
  are kept but stored at the hub's receive time, with the agent's original
  timestamp in `attrs.ts_original` (a client-supplied `ts_original` is always
  dropped, so its presence means the hub clamped the event) and a rate-limited per-host
  `ingest.clock_out_of_range` diagnostic, so a host with a wrong clock loses
  nothing and cannot create an events database per arbitrary month. The same
  applies to events extracted from log lines (the host gets the same
  diagnostic), and a clamped event retried across a month boundary is stored
  once.
- `bita blackbox dump` validates the file header (record size, capacity,
  file size) before decoding, so a crafted file yields an error instead of a
  panic or a huge allocation. A ring above 16384 samples (the agent writes
  900) is refused, which bounds the worst case to roughly 70 MB.
- Package-update checks (registry digests, token realms, Unraid plugin
  manifests) now bound redirects to 3, require https unless the registry was
  configured as http, cap token responses, never forward the bearer token to
  another host, and refuse, at dial time, token realms and redirects that
  point to loopback, link-local, private, CGNAT or cloud-metadata addresses
  unless the registry itself is in that same single address class (private
  registries keep working). The registry itself is never a cloud-metadata or
  link-local address. HTTP(S)_PROXY is honoured: the proxy is dialed
  unrestricted and the destination policy is applied to the URL (literal
  IPs, `localhost`, scheme, redirects); with a proxy, DNS-rebinding protection
  is the proxy's job beyond the URL checks: non-canonical numeric hosts
  (`2130706433`, `0x7f000001`, `127.1`) are refused in every mode, and through a
  proxy untrusted hops are also refused by name (metadata names, single-label
  names, special-use suffixes unless the registry shares the suffix) and by a
  best-effort local resolution. Refused destinations leave a rate-limited
  warning.
- Require an existing device token when pairing an additional device, while
  preserving the authenticated first-device setup flow.
- Persist device tokens across hub restarts, preventing previously paired
  clients from losing access.
- Calculate CPU summary values from the total CPU series only, rather than
  mixing per-core series into a misleading aggregate.
- Stop discarding hub fields the dashboard's TypeScript types never declared:
  an event's reception time, fingerprint and log references, an operation's
  signal, peer, trigger, next run and log references, and a job output line's
  job identity.

## [0.1.0] - 2026-08-30

First usable release: a read-only agent/hub pair that can be pointed at a
Debian/Ubuntu, AlmaLinux, UnRaid or generic Linux host and produce a
correlated timeline of metrics, events, logs and inventory — every ADR
through [ADR-0017](docs/adr/0017-actualizaciones-pendientes.md) is
implemented.

### Added

- Repository scaffolding: dual license (AGPL-3.0 core, Apache-2.0
  `bitacora-run`), architecture decision records, Go module layout for
  `bitacora-agent`, `bitacora-hub` and `bita`.
- Governance files required from day one per
  [ADR-0013](docs/adr/0013-nombre-licencia-y-gobernanza.md): this file,
  `CONTRIBUTING.md`, `SECURITY.md`, `CODE_OF_CONDUCT.md`, `.gitleaks.toml`,
  issue and PR templates.
- Canonical data model: `Metric`, `Event`, `LogLine` and `Inventory` (the
  fourth, declarative-list shape added in ADR-0015), the `Collector`
  interface and its runtime lifecycle.
- Capability manifest and detection (ADR-0004), covering Debian/Ubuntu,
  AlmaLinux, UnRaid and a generic-VPS host.
- Storage: SQLite and PostgreSQL relational backends, a metrics TSDB,
  compressed log blocks, and an Inventory store — all green against a real
  PostgreSQL instance from day one (ADR-0003).
- Transport: HTTP/2 + Protobuf + zstd ingestion, with a local WAL buffer
  and backfill so a hub outage never loses data (ADR-0008).
- Privilege model (ADR-0005): short-lived, root, sandboxed helpers
  (`bitacora-smart` for S.M.A.R.T., `bitacora-vpn` for WireGuard/Tailscale,
  `bitacora-dnf` for `dnf check-update`) handing data to the unprivileged
  agent through a shared spool.
- Collectors: CPU, memory, journald, Docker (cgroup v2 + container names),
  public-surface exposure, SMB/NFS shares and their usage, system users,
  network traffic and VPN tunnels, UPS/SAI (NUT), hardware identity and
  CPU topology, per-disk storage breakdown, and pending
  package/plugin/image updates (apt, dnf, UnRaid plugins, Docker images).
- Regex-based extraction engine turning raw log lines into events
  (ADR-0006), an alerting engine with ntfy/webhook/Telegram/SMTP
  notifiers (ADR-0009).
- `bitacora-run` wrapper and the canonical `Job` model for backups, syncs
  and other scheduled operations (ADR-0010).
- In-memory 1 Hz black box, `pstore` crash diagnosis after an unclean
  boot, and segfault correlation against CPU fault-cluster topology
  (ADR-0011).
- Read-only hub API, a minimal web UI, native clients, a PWA, and QR-code
  device pairing (ADR-0014).
- CI pipeline: build/test, the `os/exec` allowlist check enforcing
  ADR-0012's read-only boundary, and secret scanning.

### Known gaps

- No `.deb`/`.rpm` packages yet — `packaging/` documents a manual install;
  real OS packaging is planned for a later release.
- No published container images yet, despite ADR documentation already
  naming `ghcr.io/bitacora-dev/` as the intended registry.
