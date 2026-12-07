# Package executor on a real systemd host — evidence (2026-12-06)

What the ADR-0022 package executor did on a real host before and after the
fixes in this change, with excerpts of the raw output. Every run below was
started from a hub order (`POST /v1/actions/package-operations/token` +
`/confirm` with a human session and TOTP), unless it says otherwise, and
observed exactly as the dashboard observes it (`GET /v1/jobs/<id>`).

## Environment

- QEMU/KVM VM, Ubuntu 24.04.5 cloud image, systemd 255 (255.4-1ubuntu8.18),
  2 vCPU, 2 GB RAM. A qcow2 overlay was reset before each full run, so "before"
  and "after" start from the same disk.
- 111 real pending updates (systemd, libc6, apt, python3.12, …), including a
  kernel ABI bump (6.8.0-147 → 6.8.0-155).
- Test packages from `packaging/scripts/check-package-executor.sh prepare`:
  `bitacora-check-conffile` 1 → 2 with a locally modified conffile, plus
  `bitacora-check-fail` (postinst exits 1) and `bitacora-check-slow` (postinst
  sleeps 600 s) for the failure and timeout runs.
- Installed exactly as `packaging/` prescribes: `provision-user.sh`, the agent
  unit, the executor at `/usr/libexec/bitacora/`, both executor units in
  `/etc/systemd/system/`, `actions.json` enabling both operations. Hub
  (`bitacora-hub -data-dir /var/lib/bitacora-hub`) and agent on the same VM.

## Before (origin/development c3d56be)

| Run | What happened |
| --- | --- |
| apply, hub order | `bitacora-package-executor.service: Failed to set up mount namespacing: /var/log/dpkg: No such file or directory` → `status=226/NAMESPACE`. No result; the hub job stays `running` forever. |
| refresh, hub order | Same `226/NAMESPACE`. |
| refresh, `/var/log/dpkg` created by hand | apt exits 100: `E: seteuid 42 failed - seteuid (1: Operation not permitted)`, `Failed to set new user ids - setresuid (1: Operation not permitted)`. Result written `-rw-r----- root root`; as `bitacora`: `cannot open … for reading: Permission denied`. |
| apply, `/var/log/dpkg` created by hand | apt computes `107 upgraded … 4 not upgraded`, then fails to download with the same EPERM. Result again `root:root`. |
| result group fixed by hand | The agent imports it but cannot delete it from the `root:bitacora 0750` directory, so it would be imported again. The hub job still says `running` (see defect 6). |
| refresh, hub order with request id `3M0zmbxLO6l_iNNksVcVRxmB` | Agent: `queueing package operation refresh-package-cache: package action: invalid request`. The order is consumed and the hub answers 404 for the job forever (defect 5). |

## The two original hypotheses

- **The sandbox blocks dpkg unpacking — confirmed.** Under the original unit
  settings (`systemd-run` with the same properties), `dpkg -i` of a package
  that installs into `/usr/share`:
  `error creating directory './usr/share/bitacora-probe': Read-only file system`,
  and `dpkg: could not open log '/var/log/dpkg.log': Read-only file system`.
  The same command without `ProtectSystem=strict` succeeds.
- **Results are never cleaned up — confirmed**, in two ways: the agent could not
  read them (`root:root 0640`) and, once readable, could not delete them.

## Defects found and fixed

| # | Defect | Fix |
| --- | --- | --- |
| 1 | `ReadWritePaths=/var/log/dpkg` does not exist on Ubuntu 24.04 → `226/NAMESPACE` before anything runs. | `ProtectSystem=` and its `ReadWritePaths=` are gone (2). |
| 2 | Sandbox: apt EPERM, dpkg read-only `/usr`, kernel install broken. | Bisected below; five settings removed, the rest kept. |
| 3 | Result `root:root 0640`, unreadable by the agent. | The helper gives each result the result directory's group (`root:bitacora 0640`). |
| 4 | Agent cannot remove an imported result → re-import. | The agent stages `<id>.ack` in the request directory; the helper deletes acknowledged results. The agent never imports an acknowledged result and still cannot write results. |
| 5 | Request ids containing `_` rejected (hub ids are base64url) → order silently lost. | `_` accepted; a staging failure is now reported as a failed job. |
| 6 | Hub `InsertJob` used `ON CONFLICT DO NOTHING`: a job first reported `running` never became terminal. | A terminal job finishes the running job of the same host (SQLite and PostgreSQL, conformance test). |
| 7 | Importing a large result (one fsync per output line) outlasted the importer's 1 s timeout; the next cycles imported it again (hub: 1699 package-action lines, 545 distinct) and three timeouts disabled the importer for good, silently. | Cycles never overlap; timeout 4 s. |
| 8 | Each staged file and the helper's cleanup start the unit; one operation plus its ack exceeded the default start limit → path unit `unit-start-limit-hit`, nothing processed again. | `StartLimitIntervalSec=0` on the service. |
| 9 | After a timeout, dpkg (own process group) survived the group SIGTERM/SIGKILL; the state checks saw `Could not get lock /var/lib/dpkg/lock. It is held by process 25543 (dpkg)`. | The helper also stops the rest of its unit's cgroup, waits, then inspects. |

## Sandbox, setting by setting

`apt-get update` under the original settings, removing one setting at a time:
only without `NoNewPrivileges` does it succeed (`exit=0, 0 EPERM lines`);
without any other single setting it still exits 100 with EPERM.

Kernel install (`apt-get install linux-image-virtual linux-headers-virtual`,
6.8.0-155) on a fresh overlay:

| Settings | Result |
| --- | --- |
| original minus `NoNewPrivileges`, `ProtectSystem` | `error creating directory './lib/modules/6.8.0-155-generic': Read-only file system`; seccomp kills `dmesg` (`syscall=103`, syslog): `Bad system call (core dumped)`; preinst fails. |
| … minus `ProtectKernelModules`, `SystemCallFilter` | modules unpack; postinst fails: `/usr/sbin/grub-probe: error: failed to get canonical path of '/dev/vda1'`. |
| … minus `PrivateDevices` (final set) | `exit=0`, `dpkg --audit` clean, `/boot/vmlinuz-6.8.0-155-generic`, grub.cfg updated. |
| final set plus `SystemCallFilter=@system-service` | exits 0 but seccomp killed `ldconfig.real` (`syscall=161`, chroot); success depended on the script ignoring it. |

Kept: `ProtectHome`, `PrivateTmp`, `ProtectKernelTunables`,
`ProtectControlGroups`, `RestrictNamespaces`, `LockPersonality`,
`MemoryDenyWriteExecute`, `SystemCallArchitectures=native`.

## After (this change), fresh overlay, hub orders

| Run | Hub job | Notes |
| --- | --- | --- |
| refresh | `success`, 3.1 s | Result `root:bitacora 0640`, read by the agent, acknowledged and deleted: `requests/` and `results/` empty afterwards. |
| apply | `success`, 75.7 s | `108 upgraded, 0 newly installed, 0 to remove and 4 not upgraded` (the 4 kernel meta-packages, kept back by `upgrade`). Conffile: `setting=local` kept, `bitacora-check-conffile.conf.dpkg-dist` beside it. `dpkg --audit` and `apt-get check` clean. |
| failing upgrade | `failed`, exit 100, 1.7 s | Output below. |
| timed-out upgrade (`-operation-timeout=20s` drop-in) | `failed`, 20.0 s | Output below. No process of the upgrade left afterwards. |
| refresh + apply back to back (final unit) | both `success` | Path unit stays `active`; the scripted check started the unit 33 times without hitting a limit. |

Failing upgrade, as reported:

```
Setting up bitacora-check-fail (2) ...
bitacora-check-fail: simulated configure failure
dpkg: error processing package bitacora-check-fail (--configure):
 installed bitacora-check-fail package post-installation script subprocess returned error exit status 1
needrestart is being skipped since dpkg has failed
E: Sub-process /usr/bin/dpkg returned an error code (1)
--- package system state observed after the failure (read-only checks; no repair was attempted, the package system may need a manual repair) ---
$ /usr/bin/dpkg --audit
The following packages are only half configured, probably due to problems
configuring them the first time. […]
 bitacora-check-fail  Bitacora package executor check package
(exit 0)
$ /usr/bin/apt-get check
[…]
(exit 0)
```

Timed-out upgrade, as reported:

```
Setting up bitacora-check-slow (2) ...
bitacora-check-slow: configuring
bitacora-package-executor: stopped 5 remaining process(es) of the operation (dpkg runs outside apt-get's process group)
bitacora-package-executor: the operation timed out after 20s and was terminated
--- package system state observed after the failure (read-only checks; no repair was attempted, the package system may need a manual repair) ---
$ /usr/bin/dpkg --audit
[…]
 bitacora-check-slow  Bitacora package executor check package
(exit 0)
$ /usr/bin/apt-get check
E: dpkg was interrupted, you must manually run 'dpkg --configure -a' to correct the problem.
(exit 100)
```

In both cases the operator then purged the broken test package by hand;
`dpkg --audit` was clean afterwards. The helper repaired nothing.

**Imported exactly once.** The 555-line apply output reached the hub once:
`Setting up libc6:amd64` and `Setting up systemd (255.4-1ubuntu8.19)` occur
once each in the hub log store (before the defect 7 fix, the same output was
stored about three times).

**No service restarted by the helper.** needrestart listed `cron`, `ssh`,
`polkit`, `multipathd` … under "Services to be restarted"; their
`ActiveEnterTimestamp` stayed at boot time. The only restart during the apply
was `systemd-journald`, done by the upgraded `systemd` package's own
maintainer script.

**Scripted check on the VM.** `check-package-executor.sh success failure
timeout` (agent stopped, real apt sources): all three scenarios passed.

## Not changed here

- `GET /v1/jobs/<id>` returns `"lines": []`: nothing in the ingest path calls
  `AppendJobOutput`, so the dashboard's job view shows status and duration but
  not the apt output. The output is in the hub log store (`/v1/logs`, source
  `package-action`), where the unit is per block, not per line, so lines of
  consecutive jobs can be attributed to the first job of a block.
- Collector runtime errors and disables are not reported anywhere
  (`Runtime.Events` is unset in the agent), which hid defect 7.
- A file staged in the last moments of a helper run, after its final scan, is
  only picked up by the next trigger.
