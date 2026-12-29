# packaging

Privilege model artifacts for ADR-0005 and the agent kit the hub serves
(ADR-0032). There are no `.deb`/`.rpm` packages yet (`nfpm`, a later task).

## Install the agent from the hub

Every hub built from the container image serves the Linux amd64 agent kit and
its installer, built from the same commit as the hub (ADR-0032):

| Route | Content |
|---|---|
| `GET /v1/agent/install.sh` | the installer, `packaging/scripts/install.sh` |
| `GET /v1/agent/linux-amd64.tar.gz` | the kit: `bitacora-agent` (journald, ADR-0020), `bitacora-run`, the helpers `bitacora-smart`, `bitacora-vpn`, `bitacora-dnf` and `bitacora-package-executor`, the unit files of `packaging/systemd/` and `provision-user.sh` unmodified, `SHA256SUMS` and `COMMIT` |
| `GET /v1/agent/linux-amd64.tar.gz.sha256` | the kit's checksum |

The routes need no credentials: they serve public code and no secret. A hub
that was not started from the image (a local build, another deployment) has no
kit, answers 404 on all three, and reports `"agent_kit_available": false` in
the `POST /v1/enrollments` response, so the panel does not offer a command that
cannot work. The hub reads the kit from `-agent-kit-dir`
(default `/usr/share/bitacora/agent-kit`, where the image puts it) and only
serves the files; it never runs them. The routes share a per-client budget
(`BITACORA_AGENT_KIT_RATE_PER_MINUTE`, default 30, and
`BITACORA_AGENT_KIT_RATE_BURST`, default 30).

### Building the hub image on arm64

A plain `docker build .` produces a hub image for the builder's target
platform, including arm64. The pure Go hub is built with CGO disabled, while
its embedded agent kit remains Linux amd64. The kit's AlmaLinux 8 stage and
its Go toolchain run as amd64 to preserve the glibc 2.28 baseline.

An arm64 Linux builder needs amd64 emulation available to BuildKit, for
example QEMU user-mode emulation registered with binfmt; Docker Desktop
normally supplies it. If the build fails with `exec format error` while
starting the amd64 `gotoolchain` or `agentkit` stage, register QEMU/binfmt for
linux/amd64 on the builder host, then retry. `docker buildx inspect --bootstrap`
lists the platforms the builder can run. Every base image is pinned by the
digest of a multi-platform index that lists both linux/amd64 and linux/arm64
(`docker buildx imagetools inspect <image>@<digest>` shows them), so
`--platform=linux/amd64` resolves to the same amd64 images an amd64 builder
uses.

The standalone kit script also requires an amd64 compiler and matching
libraries. Right after validating its arguments, and before checking for its
other tools, `build-agent-kit.sh` fails with an explicit message when the C
compiler does not target linux/amd64, when `CC` is set but blank, or when the
compiler is missing. It inspects only the `CC` environment variable (default
`gcc`): to build outside the container, set `CC` to an amd64 cross compiler,
for example `CC=x86_64-linux-gnu-gcc`, with a matching libsystemd and a sysroot
no newer than glibc 2.28; the script still rejects an agent that needs a newer
glibc. The container stage is the supported path; a native arm64 GCC is
rejected.

### Requirements

Linux on x86_64 (amd64) with systemd as init and **glibc 2.28 or newer**:
RHEL, AlmaLinux and Rocky Linux 8 and later, Debian 10 and later, Ubuntu 18.10
and later. The kit builds the agent on AlmaLinux 8, so an older glibc cannot
run it; the installer checks this before changing anything. arm64, Unraid
(`packaging/unraid`), macOS and musl-based systems are not covered.

### New machine

Create a one-time enrollment code in the panel ("Add server", or
`POST /v1/enrollments`) and run, as root, on the new machine:

```sh
{ printf 'export BITACORA_ENROLL_CODE=%s\n' CODE; printf 'IFS= read -rd "" i; case $i in "#!/usr/bin/env bash\n# bitacora-installer:begin\n"*"\n# bitacora-installer:end\n") eval "$i";; *) echo "bitacora: could not download the installer; nothing was installed" >&2; exit 1;; esac; exit\n'; curl -fsSL https://HUB/v1/agent/install.sh || echo x; } | sudo bash -s -- --hub https://HUB --require-code
```

The code is single-use and expires after 15 minutes. It is not an argument of
any process, so it does not show in `ps` or `/proc/PID/cmdline`: `printf` is a
shell builtin, and its output is the first line of the script that `bash`
reads from the pipe.

What `curl` downloads is never read by `bash` as script directly. The second
`printf` (also a builtin, with a constant text that holds neither the code nor
the hub) is the next thing `bash` reads: a guard that takes the whole response
into a variable with the `read` builtin and runs it only if it is the complete
installer, that is, if it starts with the installer's first two lines (its
shebang and `# bitacora-installer:begin`) and ends with its last line
(`# bitacora-installer:end`). Anything else gets "could not download the
installer; nothing was installed" on stderr and exit 1, before a single byte of
it is interpreted: `curl` failing (hub unreachable, DNS, TLS, an HTTP error;
`curl` prints its own error first), an empty answer, a page from a captive
portal, a proxy, a login gateway or a CDN answering 200, any other file, or the
installer cut short or followed by something else. If the installer ran, the
line exits with its own status and the guard adds nothing, so a failed install
keeps its own message. Either way the line does not look like a silent success.

The guard protects against accidents, not against an attacker: a response
forged by someone who can impersonate the hub over TLS would simply carry the
markers. Only HTTPS stands against that (the panel offers no command for an
`http://` hub, and the installer refuses one); neither the installer nor the
kit is signed, and the kit's checksums come from the same hub.

The installer reads `BITACORA_ENROLL_CODE` once and removes it from the
environment before it starts anything (the agent service never inherits it). It does not depend on
what `sudo` preserves, so `env_reset` and the default sudoers of
Debian, Ubuntu and RHEL-family systems do not matter. The pasted command stays
in your shell history with the code; what expires is the code (single use,
15 minutes), not the history entry.

- As root without `sudo`, drop `sudo ` from the command.
- Paste it into an interactive shell on the server itself. Wrapped in
  `ssh host '<cmd>'` or `bash -c '<cmd>'`, the code is back in that wrapper's
  command line.
- With sudo I/O logging (`log_input`) enabled, sudo records the pipe contents,
  code included. The ordinary sudo log holds only sudo's own command line,
  which carries no code.
- It needs a POSIX shell (bash, dash, zsh). csh/tcsh and fish are not
  supported by the pasted command (`{ ...; }` is not valid there).
- `--require-code` makes the installer stop, before changing anything, when no
  code arrived, instead of running as an update.
- `--replace` is added to the end for a server that already exists.

Other ways to give the code, which keep it out of the history too:
`--code-file PATH` (a file that contains only the code, mode 0600) and
`BITACORA_ENROLL_CODE` in the environment (`sudo -E` or `--preserve-env=` need a
sudoers rule that allows it). `--code CODE` still works but is deprecated: an
argument shows in the process list of every local user while the installer runs.

The installer, in this order:

1. checks root, systemd, x86_64, glibc and the tools it needs, and stops
   before changing anything if one is missing;
2. stops if the machine already has a `host_id` or a token (see below);
3. downloads the kit from the same hub, verifies the archive against the
   served checksum and every file against `SHA256SUMS`, and repeats the
   ADR-0020 check on the agent;
4. runs the kit's `provision-user.sh`, installs the binaries where the unit
   files' `ExecStart=` expects them and the units in `/etc/systemd/system`;
5. writes `/etc/bitacora/agent.env` from `bitacora-agent.env.example` with the
   hub URL, and redeems the code with `bitacora-agent enroll` (the code goes
   through a pipe, not an argument);
6. leaves the token `root:bitacora 0640` and `/etc/bitacora` `root:bitacora 0750`;
7. enables and starts the units below, and prints what is active.

| Unit | Enabled by the installer |
|---|---|
| `bitacora-agent.service` | always; it runs as `bitacora` (ADR-0005) |
| `bitacora-smart.timer` | always; without `smartctl` it warns, and the helper reports the error |
| `bitacora-dnf.timer` | only if the machine has `dnf` |
| `bitacora-vpn.timer` | only with `--with-vpn` (it runs with `CAP_NET_ADMIN`) |
| `bitacora-package-executor.path` | **never**; the installer neither creates nor reads `/etc/bitacora/actions.json`. Enabling it remains the manual procedure in "Install the package executor" below |

The installer prints neither the code nor the token, and only accepts an
`https://` hub URL. `--allow-insecure-http-on-loopback-for-testing` accepts
`http://` on `127.0.0.1`, `::1` or `localhost`; it exists for the CI check and
must not be used on a real machine.

### Machine with an existing installation

- **Update** (no `--code`): run the same command without `--code`. It replaces
  binaries and unit files and does not touch `host_id`, the token,
  `agent.env`, `*.service.d/` drop-ins or `actions.json`. It keeps the
  enablement it finds (a helper the operator turned off stays off, one they
  turned on stays on); only units that did not exist yet follow the table
  above.
- **With `--code` and without `--replace`** it stops and explains, without
  using the code.
- **Replace** (`--code CODE --replace`, for example to move the machine to
  another hub): it stops the agent, backs up `host_id`, the token and
  `agent.env`, and sets the outbound queue aside, because its batches belong to
  the previous enrollment and the new hub would reject them forever. Then it
  enrolls the machine again. A code issued for this server (from its page in the
  panel, "Re-enroll this server") keeps its `host_id` and revokes its previous
  credentials; a general code gives it a new `host_id`, because the installer
  removes the local one first and the hub no longer lets a general code take
  over an existing host.
  If the enrollment ends with an unknown outcome (timeout, network, or a local
  write failing after the hub answered), the installer restores the previous
  files but warns that the hub may already have revoked that token; issue a new
  code for this server from its page in the panel.
  If the hub itself stays busy for the whole retry budget (HTTP 429 or 503
  carrying the hub's `enroll_rate_limited` / `enroll_verifier_busy` code),
  `bitacora-agent enroll` exits with status 5: nothing was enrolled, the code
  was not used and is still valid, and the installer says to run the same
  command again in a few seconds (in replace mode it has put the previous files
  back first, and the previous token is still valid). A 429 or 503 without
  those codes (a proxy's page, an older hub) may have been emitted after the hub
  committed, so it is status 4, the unknown outcome: in replace mode the
  installer restores the previous files but warns that the hub may have revoked
  that token. Exit statuses of `bitacora-agent enroll`: 1 nothing was sent, 3
  the hub said no, 4 unknown outcome, 5 hub busy.

In both update and replace it refuses to run while
`bitacora-package-executor.service` is running, moves staged but unexecuted
package requests next to the backup instead of letting the new executor run
them, and saves everything it replaces under
`/var/backups/bitacora/<UTC timestamp>/` with a `restore.sh` that puts it back.
Staged package requests are not put back by `restore.sh` on purpose.

### Verifying the kit against CI

The kit build is reproducible: the same commit yields the same archive. CI
publishes its checksum as the `agent-kit-linux-amd64-sha256` artifact, both on
every pull request run and in the run that publishes the development image. To
check what a hub serves without trusting that hub:

```sh
curl -fsSL https://HUB/v1/agent/linux-amd64.tar.gz | sha256sum
curl -fsSL https://HUB/v1/agent/linux-amd64.tar.gz | tar -xzOf - COMMIT
```

and compare with the artifact of the run for that commit. The installer
ends by printing the link to the source of the commit it installed: serving
AGPL binaries obliges the hub to offer the corresponding source (ADR-0032).

CI proves all of the above on a real systemd runner with the real image:
`packaging/scripts/check-agent-install.sh` (job `agent-install-systemd`).

## Install the systemd agent manually

This is the fallback when the hub cannot serve the kit. The agent always runs
as the unprivileged `bitacora` user. Run these commands as root after placing
the Linux journald artifact at `/usr/bin/bitacora-agent`.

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

## Install the package executor (ADR-0022)

Only on hosts where an operator has decided to allow package operations from
the dashboard. Without this helper, and with both operations disabled in
`/etc/bitacora/actions.json` (the default), the agent stays read-only. Run as
root, after the agent itself is installed:

1. Run `packaging/scripts/provision-user.sh` (idempotent). It creates
   `/var/lib/bitacora/package-actions/requests` (`root:bitacora 0770`, the
   agent stages requests and acknowledgements there) and
   `/var/lib/bitacora/package-actions/results` (`root:bitacora 0750`, the
   helper publishes results there; the agent can only read them).
2. Build the helper with `CGO_ENABLED=0 go build ./cmd/bitacora-package-executor`
   and install it where the unit expects it:
   `install -d -m 0755 /usr/libexec/bitacora` and
   `install -o root -g root -m 0755 bitacora-package-executor /usr/libexec/bitacora/`.
3. Copy `packaging/systemd/bitacora-package-executor.service` and
   `packaging/systemd/bitacora-package-executor.path` to `/etc/systemd/system/`.
4. Enable each operation explicitly in `/etc/bitacora/actions.json`
   (`root:bitacora 0640`), for example
   `{"refresh_package_cache":true,"apply_pending_package_updates":true}`. The
   agent and the helper read this file independently; the hub cannot change it.
5. Run `systemctl daemon-reload`,
   `systemctl enable --now bitacora-package-executor.path`, and restart the
   agent so it reads the new action configuration.
6. Check it on a disposable host first (see "Checking the executor" below), and
   on the real host with a cache refresh from the dashboard: the job must end
   `success`, and `/var/lib/bitacora/package-actions/results` must be empty a
   few seconds later.

### What the helper runs

Exactly these commands, with `DEBIAN_FRONTEND=noninteractive`,
`NEEDRESTART_MODE=l` and `APT_LISTCHANGES_FRONTEND=none` added to the
environment and stdin on `/dev/null`:

| Operation | Command |
| --- | --- |
| `refresh-package-cache` | `apt-get update` |
| `apply-pending-package-updates` | `apt-get -y -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold upgrade` |
| after a failed or timed-out apply | `dpkg --audit` and `apt-get check` (read-only) |

- **Conffiles: the installed version is kept.** `--force-confdef` takes the
  maintainer's default when the operator never touched the file;
  `--force-confold` keeps a locally modified file and leaves the new version
  next to it as `*.dpkg-dist`. dpkg never asks, so the upgrade cannot hang on a
  prompt, and an unattended remote upgrade never overwrites local
  configuration. Review `*.dpkg-dist` files afterwards.
- **needrestart only lists.** Ubuntu's needrestart switches to restarting
  services automatically when it has no terminal; `NEEDRESTART_MODE=l` keeps it
  to a list in the job output. The helper never restarts services or reboots.
  Package maintainer scripts still restart their own daemon when that package
  is upgraded, exactly as a manual `apt-get upgrade` does.
- **`upgrade`, not `full-upgrade`.** Updates that need new packages or removals
  are kept back; on Ubuntu that includes every kernel ABI bump
  (`linux-image-virtual` and friends appear as "kept back" in the output).
- **Failures are reported, never repaired.** A failed or timed-out upgrade is
  reported as failed with apt's output followed by the `dpkg --audit` and
  `apt-get check` output. The helper does not run `dpkg --configure -a` or
  anything else: if the state shows half-configured packages, an operator has
  to repair them by hand.

### Timeouts

The helper bounds each operation with `-operation-timeout` (25 minutes by
default, and at most). When it expires, apt-get's process group gets SIGTERM
and, 30 seconds later, SIGKILL. apt-get starts dpkg in a process group of its
own, so the helper then does the same to every other process left in its unit's
cgroup (dpkg and the maintainer script it was running) and waits for them to
exit. Only then does it run the two read-only checks, so they see the package
system at rest instead of a dpkg lock about to be released, and it reports the
operation as failed and timed out. The helper also never lets an operation run
past 28 minutes after it started, so it always finishes before the unit's
`TimeoutStartSec=30min`. That limit is only a backstop: if systemd has to kill
the helper, no result is written and the job stays running in the dashboard.
To shorten the limit, override `ExecStart=` in a drop-in with
`-operation-timeout=10m`, for example.

### Result lifecycle

1. The agent writes `requests/<id>.json` (a closed operation name, never
   arguments); systemd-path starts the helper.
2. The helper writes `results/<id>.json` as `root:bitacora 0640`, readable by
   the agent and not writable by it.
3. The agent imports the result once (job + output lines) and writes
   `requests/<id>.ack`. It never imports a result that has an acknowledgement.
4. The acknowledgement starts the helper again, which deletes the result and
   then the acknowledgement. Requests or acknowledgements staged while the
   helper is running are handled by that same run.

Every one of those files, and the helper's own cleanup, starts the unit, so it
sets `StartLimitIntervalSec=0`: with systemd's default limit (5 starts in 10
seconds) a single refresh and its acknowledgement failed the path unit with
`unit-start-limit-hit`, after which nothing was processed until an operator ran
`systemctl reset-failed`. A start with nothing to do exits immediately. One gap
remains: a file staged in the last moments of a run, after the helper's final
scan, starts no new run, because systemd folds that start into the one
finishing. It is picked up by the next request or acknowledgement.

The agent cannot write or delete results, so it cannot forge or erase one; the
only effect of an acknowledgement is that the helper removes that result.

### Package executor sandbox

The unit keeps every hardening setting that a package upgrade does not need and
drops the ones that broke apt or dpkg on Ubuntu 24.04 (systemd 255), each with
the failure it caused:

| Setting | Why it is not set |
| --- | --- |
| `NoNewPrivileges=yes` | `apt-get update` fails with exit 100: `seteuid 42 failed - seteuid (1: Operation not permitted)` when apt drops to its `_apt` download user. Removing it alone fixes this; removing any other setting alone does not. |
| `ProtectSystem=strict` | dpkg cannot unpack: `error creating directory './usr/share/…': Read-only file system`, and cannot write `/var/log/dpkg.log`. `=full` and `=yes` keep `/usr` read-only as well. Its `ReadWritePaths=` listed `/var/log/dpkg`, which does not exist (dpkg logs to the file `/var/log/dpkg.log`), and that alone made the unit fail with `226/NAMESPACE` before running anything. |
| `ProtectKernelModules=yes` | kernel packages cannot unpack into `/lib/modules` (read-only). |
| `PrivateDevices=yes` | the kernel postinst runs update-grub, whose `grub-probe` fails: `failed to get canonical path of /dev/vda1`. |
| `SystemCallFilter=@system-service` | maintainer scripts run tools outside that set and they are killed with SIGSYS: `dmesg` (`syslog`) during a kernel install, `ldconfig` (`chroot`). An upgrade that happens to tolerate it today breaks on the next package that does not. |
| `MemoryDenyWriteExecute=yes` | The Java maintainer script failed with `Failed to mark memory page as executable` in CI run [48291977236](https://github.com/bitacora-dev/bitacora/actions/runs/48291977236); see the [sandbox compatibility evidence](evidence/package-executor-sandbox-compatibility.md). |

Kept: `ProtectHome`, `PrivateTmp`, `ProtectKernelTunables`,
`ProtectControlGroups`, `RestrictNamespaces`, `LockPersonality`, and
`SystemCallArchitectures=native`. A real upgrade of 110 packages (systemd,
libc6, apt and python3.12 among them) and a kernel install succeeded with them.
`RestrictNamespaces` remains enabled but has not been exercised by a maintainer
script that creates namespaces. If a future package's maintainer script needs
one of these settings removed, the upgrade is reported as failed with the dpkg
state, like any other failure.

### Checking the executor

`scripts/check-package-executor.sh` installs the helper as above
(`--install <repo> <binary>`) and drives it through the real units with local
test packages: a refresh, an upgrade with a locally modified conffile, an
upgrade whose postinst fails and one whose postinst hangs (with a 20 second
timeout). It plays the agent's part as the `bitacora` user. It is
**destructive** — it installs, upgrades and purges packages and, with
`--isolate-sources`, disables every other apt source — so run it only on a
disposable VM. CI runs it on a GitHub-hosted runner in the
`package-executor-systemd` job.

`evidence/package-executor-ubuntu-24.04.md` records what the executor did on a
real Ubuntu 24.04 host before and after the fixes that shaped this unit.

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
| `/var/lib/bitacora/package-actions/requests` | Agent → systemd path helper | `root:bitacora 0770` | The agent atomically stages a validated, closed operation request, and an empty `<id>.ack` once it has imported that result. |
| `/var/lib/bitacora/package-actions/results` | Privileged helper → agent | `root:bitacora 0750` | Root publishes terminal job state and output as `root:bitacora 0640`; the agent can read it but not forge or delete it. The helper deletes acknowledged results. |

- `scripts/provision-user.sh` — creates the non-root `bitacora` system user,
  grants it `systemd-journal` membership, and provisions its persistent state,
  inbound helper spool, and outbound WAL with the ownership above. Idempotent,
  run as root.
- `systemd/bitacora-agent.service` — the main daemon's sandboxed unit,
  exactly as specified in ADR-0005. Never relax any of these settings
  without a matching ADR.
- `systemd/bitacora-smart.service` + `systemd/bitacora-smart.timer` — the
  first privileged helper: root, no network, dies within
  `TimeoutStartSec=60`, runs every 15 minutes.
- `systemd/bitacora-vpn.service` + `systemd/bitacora-vpn.timer` — the
  second privileged helper (ADR-0016): root, `CAP_NET_ADMIN` for `wg`'s
  netlink queries, runs every 5 minutes. Unlike `bitacora-smart`, it does
  **not** set `PrivateNetwork=yes` — WireGuard interfaces are
  network-namespace scoped, so an isolated netns would see none of them.
- `systemd/bitacora-dnf.service` + `systemd/bitacora-dnf.timer` — the
  ADR-0017 update check for dnf hosts: root, network egress to the configured
  mirrors, runs every 6 hours.

  The three spool helpers run as `User=root` with `Group=bitacora`. Their
  capability sets do not include `CAP_DAC_OVERRIDE`, so root reaches
  `/var/lib/bitacora` (`bitacora:bitacora 0750`) only through that group, and
  the group also makes every entry they publish `root:bitacora 0640`, readable
  by the agent. They are `Type=oneshot`, so `TimeoutStartSec=` bounds them
  (systemd ignores `RuntimeMaxSec=` for oneshot units). Hosts that worked
  around a failing helper with a `SupplementaryGroups=bitacora` drop-in can
  remove it once these units are installed.
- `systemd/bitacora-package-executor.service` + `.path` — the ADR-0022
  package helper: root, started by systemd-path when the agent stages a
  request or an acknowledgement, runs one fixed apt operation and exits. See
  "Install the package executor" for why its sandbox is looser than the
  other helpers'.
- `scripts/check-package-executor.sh` — destructive end-to-end check of that
  helper through its real units; disposable hosts and CI only.
- `scripts/check-helper-units.sh` — end-to-end check of the three spool
  helpers through their real units on a tree created by `provision-user.sh`:
  each exits 0 and publishes an entry the `bitacora` user can read but not
  forge; disposable hosts and CI only.
- `rpm/` — AlmaLinux/RPM notes and the SELinux policy module source.
- `unraid/` — UnRaid plugin skeleton and rc.d service wrapper for hosts without
  systemd.

Check the result with `bita doctor`.

## Enable package operations

1. Install the `bitacora-package-executor` binary at
   `/usr/libexec/bitacora/bitacora-package-executor` and install
   `systemd/bitacora-package-executor.service` and
   `systemd/bitacora-package-executor.path` under `/etc/systemd/system/`.
2. Create `/etc/bitacora/actions.json` with the operations this host permits,
   for example `{"refresh_package_cache":true,"apply_pending_package_updates":true}`.
   Make the file readable by the `bitacora` user. The helper always reads this
   file; set `BITACORA_ACTIONS_FILE=/etc/bitacora/actions.json` for the agent
   (or pass `-actions-file` with that path) so its independent allowlist agrees.
3. Run `systemctl daemon-reload` and
   `systemctl enable --now bitacora-package-executor.path`. Restart the agent
   after changing its configuration. The service is started by the path unit;
   operators confirm each operation separately in the UI.
