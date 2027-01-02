# unraid_user_scripts collector

Discovers the scripts of the Unraid "User Scripts" plugin and publishes them
as the `unraid_user_script` inventory, and each logged run as a Job with
trigger `unraid-user-scripts` (ADR-0034). It runs only where the capability
`jobs.unraid_user_scripts` is available: an Unraid host with
`/usr/local/emhttp/plugins/user.scripts/` present.

It is read-only: it never runs a command (no `os/exec`, ADR-0012), never
writes to the plugin's files and never starts, stops or edits a script.

## What it reads, and only that

Every 60 s (timeout 10 s) it stats the files below and re-reads one only
when its size or mtime changed.

| Path | What is kept | Bound |
|---|---|---|
| `/boot/config/plugins/user.scripts/scripts/` listing | folders with a `script` file | 200 scripts, 800 names read |
| `<folder>/script` | the header keys `name`, `description`, `foregroundOnly`, `arrayStarted`, `noParity` | stops at the first byte proving a non-header line; 64 lines / 8 KiB |
| `<folder>/name`, `<folder>/description` | visible name and description | 1 KiB / 4 KiB |
| `/boot/config/plugins/user.scripts/schedule.json` | `frequency` and `custom` per script | 256 KiB |
| `/tmp/user.scripts/running/<folder>` | the PID of `startBackground.php` | 32 bytes |
| `/proc/<pid>/cmdline` | whether that PID is still `startBackground.php` | 4 KiB |
| `/tmp/user.scripts/tmpScripts/<folder>/log.txt` | the exact `Script Starting` / `Script Finished` / abort marker lines | last 64 KiB, one reused buffer cleared after each read |

No script body, log output, `argumentDefault` or any other header key ever
leaves the host; only the fields of `schema.UserScriptItemAttrs` do (pinned
by tests with canary strings). Name and description are sanitised as
untrusted text: control characters and terminal escapes removed, line breaks
turned into spaces, 128 and 256 runes at most. An HTML fragment stays text.

## Path safety

- Every path is walked one component at a time from its anchor (`/boot`,
  `/tmp`) with `openat(O_NOFOLLOW|O_DIRECTORY)`: a symlinked component, a
  non-regular file or a directory that cannot be opened makes that entry
  "unreadable", never followed.
- Under `/tmp/user.scripts` every directory must be owned by root and not
  writable by group or others. `/boot` is vfat and has no permissions to
  check.
- A failure to read the scripts directory publishes no inventory (the hub
  keeps the last one as stale) and a `unraid_user_scripts.read_failed`
  event with a closed reason, on the transition and then every 5 minutes.

## Results

- A run closed by `Script Finished` is `unknown`: the plugin records no exit
  code. An aborted run is `killed` with an approximate end (the log's mtime
  or the next start). An open run with no live plugin process is emitted as
  `unknown` with no end only after two consecutive cycles.
- Job IDs are derived from the host, the folder and the start, so re-reading
  a log never duplicates a run. The cursor (`/var/lib/bitacora/cursors/`)
  keeps the last start published per folder.
- Marker times carry no zone; they are read in the host's zone. The PHP CLI
  default zone (UTC) is not used. Go reads `/etc/localtime` once per
  process, so the collector stats it every cycle and reads it again when its
  size, mtime or link target changed, re-parsing the logs it already holds
  in the new zone. With the file missing or unreadable it reads in UTC (as
  Go does) and logs one warning per episode. With `TZ` set, Go's local zone
  follows it and the file is not read. A zone change moves old markers: a
  move to a zone behind the old one can re-emit the last runs once as new
  Jobs (the markers carry no zone to tell them apart).
- A start marker later than the host clock plus 5 minutes
  (`schema.UserScriptMaxStartAhead`) is dropped, and an end taken from such
  a marker is not believed: a forged `Script Starting Dec 31, 2099 ...`
  would otherwise anchor the script's next expected run in 2099. The hub
  applies the same rule at ingest and when it evaluates lateness.

## Budget (ADR-0034 section 5, ADR-0024/ADR-0029 method)

Measured on **synthetic trees**, not on a real Unraid host: 50 and 200
invented scripts on this machine's file system (ext4, not rootfs/vfat), a
log per script (30 runs, every tenth past the 64 KiB tail), a running marker
every twentieth script. 2027-01-02, Linux 6.8.0-151-generic, x86_64,
i9-13900K, Go 1.27.5. The real ADR-0007 runtime with only this collector and
a discarding sink, cadence 10 s, window 120 s, CPU from `/proc/self/stat` as
`(cpu_end - cpu_start) / wall`, RSS from `/proc/self/status` sampled every
second, one size per process.

| Scripts | Cycles | CPU per cycle (incl. the cold first cycle) | At the 60 s cadence | RSS added at peak |
|---:|---:|---:|---:|---:|
| 50 | 12 | 5 ms (60 ms CPU in 120 s) | 0.008 % of a core | 1.14 MiB (13.73 → 14.87) |
| 200 | 12 | 9.2 ms (110 ms CPU in 120 s) | 0.015 % of a core | 1.59 MiB (13.79 → 15.38) |

Re-measured on 2027-01-02 after the review round of PR #206 (ingest
validation, future-marker drop, zone re-read). Two more 200-script runs gave
peaks of 15.33 and 15.49 MiB with 15 and 18 ms per cycle (0.025 and 0.031 %
of a core); their "before" baseline was sampled higher (15.23 and
14.67 MiB), so their "added" figures (0.11 and 0.82 MiB) are not comparable
and are not used. The absolute 200-script peak, 15.33–15.49 MiB, is below
the 15.87 MiB of the first round.

Both sizes are inside the collector's own cap (at most 2 MiB of RSS and
0.05 % of a core added), with 0.41 MiB of headroom at 200 scripts in the
comparable run: thin, which is why the real-host measurement stays an open
item. The CPU column is an upper bound: it averages in the
cold first cycle, and `/proc/self/stat` counts in 10 ms ticks. Before two
fixes in this change (building a `strings.Replacer` per call, and keeping
every parsed run after its Job was emitted) the 200-script run added
2.46–2.80 MiB at peak; `TestEmittedRunsAreNotRetained` pins the second fix.
The whole agent was measured with the ADR-0024 load harness
(`go test -tags loadharness`, hub down, journal at 20 lines/s, 3 minutes,
`development` at 1f35479 and this branch side by side on the same machine):
steady RSS median 45.6 → 46.1 MiB (peak 46.4 → 46.7), steady CPU 2.06 →
2.07 % of a core. This machine is not Unraid, so this collector does not run
there: the figure shows the rest of the agent is unchanged, not the
collector's cost on a real host. The harness's journal load keeps both
builds near the 2 % CPU line, as in earlier ADR-0024 reports.

Steady-state cycle (nothing changed, stat only) from
`go test -run '^$' -bench CollectSynthetic -benchmem`: about 0.8 ms and
160 KB allocated for 50 scripts, 3.1 ms and 700 KB for 200. The cold first
cycle (every file read, every logged run emitted): about 27 ms / 2.6 MB for
50 and 54 ms / 9.3 MB for 200.

Reproduce the process measurement with:

    BITACORA_UNRAID_US_BUDGET=50 go test -run TestBudgetSyntheticTree -v -count=1 ./internal/collector/unraiduserscripts/

**Open item:** the measurement ADR-0034 requires on a real Unraid test host
with at least 50 scripts has not been done.

## Manual check list for the owner (read-only commands only)

1. `ls -ld /tmp/user.scripts /tmp/user.scripts/*`: still root and 0755
   after a reboot.
2. `stat -c '%U:%G %a %n' /tmp/user.scripts/tmpScripts/*/`: every
   per-script log directory is `root:root` and not group- or
   world-writable (for example 755). Only the top-level directories were
   checked on 2026-12-31; a loose umask here would make every script read
   as unreadable.
3. `readlink -f /etc/localtime; date`: marker times agree with
   `stat -c %y` of a script's `log.txt`.
4. Run a script in the background from the plugin page: the panel shows it
   running, then "finished, result unknown", within about 2 minutes.
5. Abort one from the plugin page: it shows "aborted by hand" and the host
   does not go into attention.
6. A script with an array-start schedule shows "runs on an array event".
7. A custom schedule such as `@daily`, an `L`/`W` form or `0 0 *,5 * 1`
   shows "schedule not understood".
8. `grep VmRSS /proc/$(pidof bitacora-agent)/status`, before and after, with
   50 or more scripts (the real budget measurement).
9. Whether `crond` accepts `@` shorthands (not verified).
10. Whether dcron ORs the two day fields when both are restricted and do not
    start with `*` (`0 0 15 * 1`), as the evaluator assumes.
