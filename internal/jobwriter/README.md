# internal/jobwriter

Hands a finished `schema.Job` off to the local agent (ADR-0010): a
newline-delimited JSON object over the agent's Unix socket
(`DefaultSocketPath`, `/run/bitacora/agent.sock`) when reachable, or into
the ADR-0005 spool (`DefaultSpoolDir`,
`/var/lib/bitacora/spool/jobs/<job_id>.json`, one file per job) when it
isn't.

`Write` never treats an unreachable socket as an error — that's the
expected path whenever the agent is stopped or hasn't started yet, and
it's exactly the case ADR-0010 calls out as mandatory to handle without
losing the job.

## Who reads what this package writes

The spool path is consumed: `bitacora-agent` runs the `job-spool` collector
(`internal/collector/jobspool`, every 5 s), which decodes each
`<job_id>.json` in `DefaultSpoolDir`, hands the job to the agent's durable
outbound buffer and only then deletes the file. Details that matter to
writers of this directory:

- `host_id` is always the agent's. An empty one (bitacora-run could not read
  its `host_id` file) is filled in; a different one is replaced and logged.
- Entries that cannot be decoded or fail `schema.Job.Validate` are moved to
  `jobs/rejected/` and logged. At most 100 are kept (oldest dropped first).
- The agent runs as `bitacora`, the wrapper as root: `spool.WriteAtomic`
  writes `0640` files and `packaging/scripts/provision-user.sh` creates the
  directory as `root:bitacora 2770` (setgid) so the agent can read and delete
  them. Without that provisioning the directory is root-only and jobs stay
  spooled.
- A job may be delivered twice after a crash; its stable `id` makes the
  hub's insert a no-op (`ON CONFLICT(id) DO NOTHING`).
- The directory can be changed with `--job-spool-dir` or
  `BITACORA_JOB_SPOOL_DIR` on the agent (and `--spool-dir` on bitacora-run).

## What's NOT here yet

`bitacora-agent` doesn't listen on `DefaultSocketPath` yet, so `Write`
always ends up in the spool. Wiring the listener (accept the connection,
decode the JSON line, hand it to the same buffer) is a separate agent-side
task; this package's contract (line-delimited JSON `schema.Job`, one per
connection) is simple enough that binding it needs no Go dependency beyond
`encoding/json` and `net`, matching bitacora-run's "no dependencies,
millisecond startup" requirement (ADR-0010).
