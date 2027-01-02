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
- Marker times carry no zone; they are read in the host's zone
  (`time.Local`). The PHP CLI default zone (UTC) is not used.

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
| 50 | 12 | 9.2 ms (110 ms CPU in 120 s) | 0.015 % of a core | 1.02 MiB (13.64 → 14.66) |
| 200 | 12 | 17.5 ms (210 ms CPU in 120 s) | 0.029 % of a core | 1.73 MiB (14.14 → 15.87) |

Both sizes are inside the collector's own cap (at most 2 MiB of RSS and
0.05 % of a core added). The CPU column is an upper bound: it averages in the
cold first cycle, and `/proc/self/stat` counts in 10 ms ticks. Before two
fixes in this change (building a `strings.Replacer` per call, and keeping
every parsed run after its Job was emitted) the 200-script run added
2.46–2.80 MiB at peak; `TestEmittedRunsAreNotRetained` pins the second fix.
The full agent's figure (ADR-0024, last published above its own budget) was
not re-measured here.

Steady-state cycle (nothing changed, stat only) from
`go test -run '^$' -bench CollectSynthetic -benchmem`: about 0.8 ms and
160 KB allocated for 50 scripts, 3.1 ms and 700 KB for 200. The cold first
cycle (every file read, every logged run emitted): about 27 ms / 2.6 MB for
50 and 54 ms / 9.3 MB for 200.

Reproduce the process measurement with:

    BITACORA_UNRAID_US_BUDGET=50 go test -run TestBudgetSyntheticTree -v -count=1 ./internal/collector/unraiduserscripts/

**Open item:** the measurement ADR-0034 requires on a real Unraid test host
with at least 50 scripts has not been done.
