# scheduledjobs collector

Publishes the operator's declaration of the jobs to watch as the
`scheduled_job` inventory kind (ADR-0030, ADR-0015). It reads one file,
read-only and unprivileged, and never executes anything or reads cron,
systemd or any other scheduler.

## Declaration file

Default `/etc/bitacora/scheduled-jobs.yaml`; override with the agent flag
`-scheduled-jobs-file` or `BITACORA_SCHEDULED_JOBS_FILE`.

```yaml
scheduled_jobs:
  - job: rclone-aginsur-sync   # the same name as `bitacora-run --job`
    every: 24h                 # expected cadence between runs
    grace: 6h                  # extra margin; must cover the usual run time
```

`every` and `grace` use Go duration syntax (`90m`, `24h`; there is no `d`
unit, write `168h` for a week). Both are required and must be positive.

## Inventory

Kind `scheduled_job`, one item per job: id and name are the job name, attrs
`every_seconds` and `grace_seconds`. No command and no path. The snapshot is
replaced in full on every cycle (5 minutes).

## Failure behaviour

The hub replaces the whole `(host, kind)` snapshot on each upsert, so an empty
or partial list would erase the last valid declaration. Therefore:

| File state | Published | Timeline event |
|---|---|---|
| absent | nothing | none |
| `scheduled_jobs: []` | an empty snapshot (explicit "watch nothing") | none |
| unreadable, or invalid | nothing; the hub keeps the last valid declaration | one `scheduled_jobs.declaration` warning on entering the state (and when the reason changes), one info when it recovers |
| valid | one item per job | none |

Invalid means the whole file is rejected: missing `job`, `every` or `grace`,
a non-positive or unparsable duration, a duplicate job name, an unknown
field, malformed YAML, more than 200 jobs or a file over 64 KiB. `Collect`
never returns an error for any of these, since that would put the collector
into backoff. The event reason carries no filesystem path.

## What's NOT here

- Lateness is not evaluated here; the hub does it (`internal/schedule`).
- Deleting the file does not clear the hub's copy (an absent file publishes
  nothing, by design). To stop watching everything, publish an empty list.
- No calendar expressions; fixed cadence only (ADR-0030).
