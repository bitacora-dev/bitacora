# proto

Protobuf message definitions for the agent-to-hub ingest protocol
(ADR-0008).

- `ingest.proto` — `Batch` (metrics + events + log lines + inventories +
  a ULID `batch_id` for idempotency), `IngestResponse`. `Inventory`
  (ADR-0015) is the wire form of `schema.Inventory` — a declarative list
  snapshot, resent in full each time rather than appended.
- `bitacorapb/` — generated Go code, committed (ADR-0008: "el código
  generado se commitea para que compilar no requiera `protoc`").

## Compatibility of `Job` across versions (ADR-0034)

`finished_at_ms` and `exit_code` are `optional` with their original field
numbers, so a missing end time or exit code is not confused with 0. Proto3
cannot tell an absent optional field from an older sender's zero (a zero is
never encoded), so every sender that encodes presence sets
`explicit_presence` (field 15):

| Agent | Hub | Result |
|---|---|---|
| older (no `explicit_presence`) | newer | fields keep their old meaning: an absent exit code is 0, `finished_at_ms` is read as before |
| newer | newer | an absent `finished_at_ms`/`exit_code` is stored as NULL; `finished_at_approximate` (field 14) round-trips |
| newer | older | fields 14 and 15 are ignored; a job with status `unknown` fails validation and is dropped with an `ingest.validation_rejected` event, never stored as a success. A `killed` job without an exit code reads as exit code 0 on that hub |

Upgrade the hub before the agents that emit `unknown` jobs.

## Regenerating

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.10
protoc --go_out=. --go_opt=module=github.com/bitacora-dev/bitacora proto/ingest.proto
```

Requires `protoc` itself (`brew install protobuf` / `apt install
protobuf-compiler`). Only needed when `ingest.proto` changes — normal
builds use the committed `bitacorapb/ingest.pb.go`.
