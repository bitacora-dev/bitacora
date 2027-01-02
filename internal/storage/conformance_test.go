package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

func sampleInventory(hostID string, kind schema.InventoryKind, reportedAt time.Time) schema.Inventory {
	return schema.Inventory{
		HostID:     hostID,
		Kind:       kind,
		ReportedAt: reportedAt,
		Schema:     schema.CurrentSchemaVersion,
		Items: []schema.InventoryItem{
			{ID: "multimedia", Name: "Multimedia", Attrs: schema.Labels{"path": "/mnt/user/multimedia", "protocol": "smb"}},
		},
	}
}

func sampleCPUConsumers(hostID string, windowEnd time.Time, topID string) schema.Inventory {
	return schema.Inventory{
		HostID: hostID, Kind: schema.InventoryCPUConsumers, ReportedAt: windowEnd, Schema: schema.CurrentSchemaVersion,
		Attrs: schema.Labels{
			schema.AttrWindowStart: windowEnd.Add(-30 * time.Second).Format(time.RFC3339Nano),
			schema.AttrWindowEnd:   windowEnd.Format(time.RFC3339Nano),
			"online_cpus":          "4", "host_busy_cores": "2.500", "listed_cores": "2.000",
			"other_cores": "0.000", "unattributed_cores": "0.500", "source": "cgroup2", "coverage": "full",
		},
		Items: []schema.InventoryItem{{ID: topID, Name: topID, Attrs: schema.Labels{"kind": "systemd_unit", "cores": "2.000"}}},
	}
}

func sampleEvent(id string, ts time.Time, hostID string) schema.Event {
	return schema.Event{
		ID:       id,
		TS:       ts,
		HostID:   hostID,
		Source:   "kernel",
		Type:     "kernel.segfault",
		Severity: schema.SeverityError,
		Title:    "segfault in node (cpu 8)",
		Schema:   schema.CurrentSchemaVersion,
	}
}

func sampleRunningJob(id string, startedAt time.Time, hostID string) schema.Job {
	return schema.Job{
		ID:        id,
		JobName:   "nightly-backup",
		HostID:    hostID,
		StartedAt: startedAt,
		Status:    schema.JobRunning,
		Schema:    schema.CurrentSchemaVersion,
	}
}

// runConformanceTests exercises the Relational contract itself, so every
// backend is held to exactly the same behavior (ADR-0003: "misma
// interfaz... cobertura en CI equivalente"). newStore must return a fresh,
// empty store — sqlite_test.go and postgres_test.go each supply their own
// way of getting one.
func runConformanceTests(t *testing.T, newStore func(t *testing.T) Relational) {
	t.Run("JobLifecycleAndIncrementalOutput", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		startedAt := time.Date(2026, 9, 19, 1, 5, 12, 0, time.UTC)
		running := sampleRunningJob("job-live", startedAt, "host-a")
		if err := s.CreateJob(ctx, running); err != nil {
			t.Fatalf("creating running job: %v", err)
		}

		got, ok, err := s.GetJob(ctx, "host-a", running.ID)
		if err != nil || !ok {
			t.Fatalf("getting running job: job=%+v ok=%t err=%v", got, ok, err)
		}
		if got.Status != schema.JobRunning || !got.FinishedAt.IsZero() {
			t.Fatalf("unexpected running job: %+v", got)
		}

		for _, line := range []schema.JobOutputLine{
			{JobID: running.ID, Sequence: 1, TS: startedAt, Stream: "stdout", Message: "started"},
			{JobID: running.ID, Sequence: 2, TS: startedAt.Add(time.Second), Stream: "stderr", Message: "progress"},
		} {
			if err := s.AppendJobOutput(ctx, "host-a", line); err != nil {
				t.Fatalf("appending output: %v", err)
			}
		}

		first, next, err := s.ListJobOutput(ctx, "host-a", running.ID, 0, 1)
		if err != nil || len(first) != 1 || first[0].Sequence != 1 || next != 1 {
			t.Fatalf("first output page=%+v next=%d err=%v", first, next, err)
		}
		second, next, err := s.ListJobOutput(ctx, "host-a", running.ID, next, 10)
		if err != nil || len(second) != 1 || second[0].Sequence != 2 || next != 2 {
			t.Fatalf("incremental output page=%+v next=%d err=%v", second, next, err)
		}

		finished := running
		finished.Status = schema.JobSuccess
		finished.FinishedAt = startedAt.Add(2 * time.Minute)
		finished.DurationSecond = 120
		if err := s.FinishJob(ctx, finished); err != nil {
			t.Fatalf("finishing job: %v", err)
		}
		if err := s.AppendJobOutput(ctx, "host-a", schema.JobOutputLine{JobID: running.ID, Sequence: 3, TS: finished.FinishedAt, Stream: "stdout", Message: "late"}); err == nil {
			t.Fatal("expected output after terminal transition to be rejected")
		}
		if err := s.FinishJob(ctx, finished); err != nil {
			t.Fatalf("replaying same terminal result must be idempotent: %v", err)
		}
		changed := finished
		changed.Status = schema.JobFailed
		if err := s.FinishJob(ctx, changed); err == nil {
			t.Fatal("expected a different terminal result to be rejected")
		}
	})

	t.Run("InsertJobKeepsHistoricalTerminalCompatibility", func(t *testing.T) {
		s := newStore(t)
		startedAt := time.Date(2026, 9, 19, 2, 0, 0, 0, time.UTC)
		job := sampleRunningJob("historical-job", startedAt, "host-a")
		job.Status = schema.JobSuccess
		job.FinishedAt = startedAt.Add(time.Minute)
		job.DurationSecond = 60
		if err := s.InsertJob(context.Background(), job); err != nil {
			t.Fatalf("inserting historical terminal job: %v", err)
		}
		got, ok, err := s.GetJob(context.Background(), "host-a", job.ID)
		if err != nil || !ok || got.Status != schema.JobSuccess {
			t.Fatalf("historical job was not persisted: job=%+v ok=%t err=%v", got, ok, err)
		}
	})
	t.Run("UnknownJobKeepsAMissingEndAndExitCodeMissing", func(t *testing.T) {
		// ADR-0034: a run that finished with an unknown result has no exit
		// code and may have no end time. Both stay NULL, never 0, through
		// every write and read path.
		s := newStore(t)
		ctx := context.Background()
		startedAt := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
		running := sampleRunningJob("unknown-no-end", startedAt, "host-a")
		running.JobName = "copia-fotos-nocturna"
		if err := s.CreateJob(ctx, running); err != nil {
			t.Fatal(err)
		}
		noEnd := running
		noEnd.Status = schema.JobUnknown
		noEnd.Trigger = schema.TriggerUnraidUserScripts
		if err := s.FinishJob(ctx, noEnd); err != nil {
			t.Fatalf("finishing as unknown without an end: %v", err)
		}
		if err := s.FinishJob(ctx, noEnd); err != nil {
			t.Fatalf("replaying the same unknown result must be idempotent: %v", err)
		}
		got, ok, err := s.GetJob(ctx, "host-a", noEnd.ID)
		if err != nil || !ok {
			t.Fatalf("GetJob: ok=%t err=%v", ok, err)
		}
		if got.Status != schema.JobUnknown || got.ExitCode != nil || !got.FinishedAt.IsZero() || got.DurationSecond != 0 || got.FinishedAtApproximate {
			t.Fatalf("unknown job read back as %+v", got)
		}
		columns, ok := s.(interface {
			jobNullColumns(ctx context.Context, hostID, jobID string) (bool, bool, error)
		})
		if !ok {
			t.Fatal("every backend must expose jobNullColumns to the conformance suite")
		}
		finishedNull, exitNull, err := columns.jobNullColumns(ctx, "host-a", noEnd.ID)
		if err != nil || !finishedNull || !exitNull {
			t.Fatalf("finished_at NULL=%t exit_code NULL=%t err=%v, want both NULL", finishedNull, exitNull, err)
		}
		withExit := noEnd
		withExit.Status, withExit.ExitCode, withExit.FinishedAt = schema.JobSuccess, schema.KnownExitCode(0), startedAt.Add(time.Minute)
		if err := s.FinishJob(ctx, withExit); err == nil {
			t.Fatal("an unknown job must stay final; a success with exit code 0 cannot replace it")
		}

		withEnd := sampleRunningJob("unknown-with-end", startedAt.Add(time.Hour), "host-a")
		withEnd.JobName = "copia-fotos-nocturna"
		withEnd.Status = schema.JobUnknown
		withEnd.FinishedAt = withEnd.StartedAt.Add(time.Minute)
		withEnd.DurationSecond = 60
		aborted := sampleRunningJob("killed-approximate", startedAt.Add(2*time.Hour), "host-a")
		aborted.JobName = "copia-fotos-nocturna"
		aborted.Status = schema.JobKilled
		aborted.FinishedAt = aborted.StartedAt.Add(time.Minute)
		aborted.FinishedAtApproximate = true
		aborted.Trigger = schema.TriggerUnraidUserScripts
		success := sampleRunningJob("success-zero", startedAt.Add(3*time.Hour), "host-a")
		success.Status = schema.JobSuccess
		success.FinishedAt = success.StartedAt.Add(time.Second)
		success.ExitCode = schema.KnownExitCode(0)
		for _, job := range []schema.Job{withEnd, aborted, success} {
			if err := s.InsertJob(ctx, job); err != nil {
				t.Fatalf("InsertJob(%s): %v", job.ID, err)
			}
		}
		byID := func(jobs []schema.Job) map[string]schema.Job {
			out := map[string]schema.Job{}
			for _, j := range jobs {
				out[j.ID] = j
			}
			return out
		}
		latest, err := s.ListLatestJobs(ctx, "host-a", 10)
		if err != nil {
			t.Fatal(err)
		}
		ranged, err := s.ListJobs(ctx, startedAt.Add(-time.Hour), startedAt.Add(24*time.Hour), "host-a")
		if err != nil {
			t.Fatal(err)
		}
		for name, jobs := range map[string]map[string]schema.Job{"ListLatestJobs": byID(latest), "ListJobs": byID(ranged)} {
			if j, ok := jobs[noEnd.ID]; !ok || j.Status != schema.JobUnknown || j.ExitCode != nil || !j.FinishedAt.IsZero() {
				t.Errorf("%s: unknown without end = %+v (present=%t)", name, j, ok)
			}
			if j := jobs[withEnd.ID]; j.Status != schema.JobUnknown || j.ExitCode != nil || !j.FinishedAt.Equal(withEnd.FinishedAt) {
				t.Errorf("%s: unknown with end = %+v", name, j)
			}
			if j := jobs[aborted.ID]; !j.FinishedAtApproximate || j.ExitCode != nil || j.Trigger != schema.TriggerUnraidUserScripts {
				t.Errorf("%s: aborted = %+v", name, j)
			}
			if j := jobs[success.ID]; j.ExitCode == nil || *j.ExitCode != 0 {
				t.Errorf("%s: a known zero exit code must stay 0, got %+v", name, j)
			}
		}
		named, err := s.LatestJobsByName(ctx, "host-a", []string{"copia-fotos-nocturna"})
		if err != nil || len(named) != 1 || named[0].ID != aborted.ID || !named[0].FinishedAtApproximate {
			t.Fatalf("LatestJobsByName = %+v, err = %v", named, err)
		}
	})

	t.Run("InsertJobFinishesTheRunningJobOfTheSameHost", func(t *testing.T) {
		// The ingest path stores every job through InsertJob. A job reported
		// running and later reported terminal (ADR-0022 package operations)
		// must end terminal, not stay running because the id already exists.
		s := newStore(t)
		ctx := context.Background()
		startedAt := time.Date(2026, 12, 6, 19, 0, 0, 0, time.UTC)
		running := sampleRunningJob("package-op", startedAt, "host-a")
		if err := s.InsertJob(ctx, running); err != nil {
			t.Fatalf("inserting running job: %v", err)
		}
		finished := running
		finished.Status, finished.ExitCode = schema.JobFailed, schema.KnownExitCode(100)
		finished.FinishedAt = startedAt.Add(time.Minute)
		finished.DurationSecond = 60
		if err := s.InsertJob(ctx, finished); err != nil {
			t.Fatalf("inserting terminal job: %v", err)
		}
		got, ok, err := s.GetJob(ctx, "host-a", running.ID)
		if err != nil || !ok || got.Status != schema.JobFailed || got.ExitCode == nil || *got.ExitCode != 100 || !got.FinishedAt.Equal(finished.FinishedAt) {
			t.Fatalf("terminal update was not applied: job=%+v ok=%t err=%v", got, ok, err)
		}

		// Replays, a different later terminal state and a job from another
		// host reusing the id are all ignored, as before: terminal is final.
		other := finished
		other.Status, other.ExitCode = schema.JobSuccess, schema.KnownExitCode(0)
		foreign := finished
		foreign.HostID = "host-b"
		for _, job := range []schema.Job{finished, other, foreign} {
			if err := s.InsertJob(ctx, job); err != nil {
				t.Fatalf("re-inserting job %+v: %v", job, err)
			}
		}
		got, ok, err = s.GetJob(ctx, "host-a", running.ID)
		if err != nil || !ok || got.Status != schema.JobFailed || got.ExitCode == nil || *got.ExitCode != 100 {
			t.Fatalf("terminal job changed after being final: job=%+v ok=%t err=%v", got, ok, err)
		}
	})

	t.Run("PackagePickupTransitionsToRunning", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Millisecond)
		picked := sampleRunningJob("package-picked", now, "host-a")
		picked.JobName = "refresh-package-cache"
		picked.Trigger = "package-order-picked"
		if err := s.InsertJob(ctx, picked); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.GetJob(ctx, "host-a", picked.ID)
		if err != nil || !ok || got.Trigger != "package-order-picked" {
			t.Fatalf("picked=%+v %v %v", got, ok, err)
		}
		running := picked
		running.Trigger = "systemd-path"
		running.StartedAt = now.Add(time.Second)
		if err := s.InsertJob(ctx, running); err != nil {
			t.Fatal(err)
		}
		got, ok, err = s.GetJob(ctx, "host-a", picked.ID)
		if err != nil || !ok || got.Trigger != "systemd-path" || !got.StartedAt.Equal(running.StartedAt) {
			t.Fatalf("running=%+v %v %v", got, ok, err)
		}
		stalled := running
		stalled.Trigger = "package-order-stalled"
		if err := s.InsertJob(ctx, stalled); err != nil {
			t.Fatal(err)
		}
		// An old marker report cannot hide an unknown systemd state.
		if err := s.InsertJob(ctx, running); err != nil {
			t.Fatal(err)
		}
		got, ok, err = s.GetJob(ctx, "host-a", picked.ID)
		if err != nil || !ok || got.Trigger != "package-order-stalled" {
			t.Fatalf("stalled=%+v %v %v", got, ok, err)
		}
		active := running
		active.Trigger = "package-order-active"
		if err := s.InsertJob(ctx, active); err != nil {
			t.Fatal(err)
		}
		got, ok, err = s.GetJob(ctx, "host-a", picked.ID)
		if err != nil || !ok || got.Trigger != "package-order-active" {
			t.Fatalf("active=%+v %v %v", got, ok, err)
		}
	})
	t.Run("PackageResultFinishesRunningJob", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		started := time.Date(2026, 9, 19, 3, 0, 0, 0, time.UTC)
		running := sampleRunningJob("package-live", started, "host-a")
		running.JobName = "refresh-package-cache"
		running.Trigger = "systemd-path"
		if err := s.InsertJob(ctx, running); err != nil {
			t.Fatal(err)
		}
		finished := running
		finished.Status = schema.JobSuccess
		finished.FinishedAt = started.Add(time.Minute)
		finished.DurationSecond = 60
		if err := s.InsertJob(ctx, finished); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.GetJob(ctx, "host-a", running.ID)
		if err != nil || !ok || got.Status != schema.JobSuccess {
			t.Fatalf("job=%+v ok=%v err=%v", got, ok, err)
		}
	})
	t.Run("InsertAndListEvents", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		ts := time.Date(2026, 8, 25, 1, 5, 12, 0, time.UTC)
		e := sampleEvent("evt-1", ts, "host-a")

		if err := s.InsertEvent(ctx, e); err != nil {
			t.Fatalf("unexpected error inserting event: %v", err)
		}

		got, err := s.ListEvents(ctx, ts.Add(-time.Hour), ts.Add(time.Hour), "host-a")
		if err != nil {
			t.Fatalf("unexpected error listing events: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("expected 1 event, got %d", len(got))
		}
		if got[0].ID != e.ID || got[0].Title != e.Title || !got[0].TS.Equal(ts) {
			t.Fatalf("round-tripped event doesn't match: got %+v", got[0])
		}
	})

	t.Run("InsertSameIDTwiceIsNoOp", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		ts := time.Date(2026, 8, 25, 1, 5, 12, 0, time.UTC)
		e := sampleEvent("evt-dup", ts, "host-a")

		if err := s.InsertEvent(ctx, e); err != nil {
			t.Fatalf("unexpected error on first insert: %v", err)
		}
		if err := s.InsertEvent(ctx, e); err != nil {
			t.Fatalf("unexpected error on duplicate insert: %v", err)
		}

		got, err := s.ListEvents(ctx, ts.Add(-time.Hour), ts.Add(time.Hour), "")
		if err != nil {
			t.Fatalf("unexpected error listing events: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("expected exactly 1 event after a duplicate insert, got %d", len(got))
		}
	})

	t.Run("ListEventsFiltersByHost", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		ts := time.Date(2026, 8, 25, 1, 5, 12, 0, time.UTC)

		if err := s.InsertEvent(ctx, sampleEvent("evt-a", ts, "host-a")); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := s.InsertEvent(ctx, sampleEvent("evt-b", ts, "host-b")); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		got, err := s.ListEvents(ctx, ts.Add(-time.Hour), ts.Add(time.Hour), "host-a")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 1 || got[0].ID != "evt-a" {
			t.Fatalf("expected only host-a's event, got %+v", got)
		}
	})

	// The dashboard's events panel asks for "the newest N", not "the last
	// N minutes". These cases pin the part that makes that possible: no
	// lower time bound at all, so an event from months ago is still the
	// most recent event when nothing newer exists.
	t.Run("ListLatestEventsHasNoLowerTimeBound", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		// Three distinct months, so the SQLite backend has to look past
		// the newest month file to fill the limit.
		instants := []time.Time{
			time.Date(2025, 12, 31, 23, 59, 0, 0, time.UTC),
			time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC),
			time.Date(2026, 3, 2, 11, 0, 0, 0, time.UTC),
			time.Date(2026, 7, 14, 6, 30, 0, 0, time.UTC),
		}
		for i, ts := range instants {
			if err := s.InsertEvent(ctx, sampleEvent(fmt.Sprintf("latest-%d", i), ts, "host-a")); err != nil {
				t.Fatalf("inserting event %d: %v", i, err)
			}
		}

		got, err := s.ListLatestEvents(ctx, "host-a", 3)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"latest-3", "latest-2", "latest-1"}
		if len(got) != len(want) {
			t.Fatalf("expected %d events, got %d: %+v", len(want), len(got), got)
		}
		for i, id := range want {
			if got[i].ID != id {
				t.Fatalf("event %d = %q, want %q (order must be newest first): %+v", i, got[i].ID, id, got)
			}
		}
		// The oldest event is over half a year older than the newest and
		// still reachable: nothing here filters on "recent enough".
		all, err := s.ListLatestEvents(ctx, "host-a", 10)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(all) != len(instants) {
			t.Fatalf("expected every event with a limit above the row count, got %d", len(all))
		}
	})

	t.Run("ListLatestEventsFiltersByHostAndBoundsTheLimit", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		ts := time.Date(2026, 8, 25, 1, 5, 12, 0, time.UTC)
		if err := s.InsertEvent(ctx, sampleEvent("recent-a", ts, "host-a")); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := s.InsertEvent(ctx, sampleEvent("recent-b", ts.Add(time.Minute), "host-b")); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		got, err := s.ListLatestEvents(ctx, "host-a", 5)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 1 || got[0].ID != "recent-a" {
			t.Fatalf("expected only host-a's event, got %+v", got)
		}

		every, err := s.ListLatestEvents(ctx, "", 5)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(every) != 2 {
			t.Fatalf("an empty host id must mean every host, got %+v", every)
		}

		none, err := s.ListLatestEvents(ctx, "host-a", 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(none) != 0 {
			t.Fatalf("a non-positive limit must return nothing, got %+v", none)
		}
	})

	t.Run("ListLatestEventsOnAnEmptyStoreIsEmptyNotAnError", func(t *testing.T) {
		got, err := newStore(t).ListLatestEvents(context.Background(), "host-a", 5)
		if err != nil {
			t.Fatalf("a freshly installed hub must not error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected no events, got %+v", got)
		}
	})

	t.Run("ListLatestJobsOrdersByWhenTheOperationLastMoved", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		base := time.Date(2026, 5, 4, 2, 0, 0, 0, time.UTC)

		// Two finished jobs and one still running. ListJobs keys off
		// finished_at and cannot see the running one at all; the recent
		// panel has to, and it sorts by started_at for that row.
		for i, at := range []time.Time{base, base.Add(2 * time.Hour)} {
			job := sampleRunningJob(fmt.Sprintf("done-%d", i), at, "host-a")
			job.Status = schema.JobSuccess
			job.FinishedAt = at.Add(10 * time.Minute)
			job.DurationSecond = 600
			if err := s.InsertJob(ctx, job); err != nil {
				t.Fatalf("inserting finished job %d: %v", i, err)
			}
		}
		if err := s.CreateJob(ctx, sampleRunningJob("in-flight", base.Add(5*time.Hour), "host-a")); err != nil {
			t.Fatalf("creating running job: %v", err)
		}
		if err := s.CreateJob(ctx, sampleRunningJob("other-host", base.Add(6*time.Hour), "host-b")); err != nil {
			t.Fatalf("creating other host's job: %v", err)
		}

		got, err := s.ListLatestJobs(ctx, "host-a", 5)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"in-flight", "done-1", "done-0"}
		if len(got) != len(want) {
			t.Fatalf("expected %d jobs, got %d: %+v", len(want), len(got), got)
		}
		for i, id := range want {
			if got[i].ID != id {
				t.Fatalf("job %d = %q, want %q: %+v", i, got[i].ID, id, got)
			}
		}

		capped, err := s.ListLatestJobs(ctx, "host-a", 1)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(capped) != 1 || capped[0].ID != "in-flight" {
			t.Fatalf("expected only the newest job, got %+v", capped)
		}
	})

	t.Run("LatestJobsByNamePicksNewestStartedAtOfAnyStatusPerHost", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		base := time.Date(2026, 5, 4, 2, 0, 0, 0, time.UTC)

		old := sampleRunningJob("backup-old", base, "host-a")
		old.JobName = "backup"
		old.Status = schema.JobSuccess
		old.FinishedAt = base.Add(time.Minute)
		old.DurationSecond = 60
		if err := s.InsertJob(ctx, old); err != nil {
			t.Fatal(err)
		}
		newer := sampleRunningJob("backup-new", base.Add(24*time.Hour), "host-a")
		newer.JobName = "backup"
		newer.Status = schema.JobFailed
		newer.ExitCode = schema.KnownExitCode(1)
		newer.FinishedAt = base.Add(24*time.Hour + time.Minute)
		newer.DurationSecond = 60
		if err := s.InsertJob(ctx, newer); err != nil {
			t.Fatal(err)
		}
		otherHost := sampleRunningJob("backup-b", base.Add(48*time.Hour), "host-b")
		otherHost.JobName = "backup"
		if err := s.CreateJob(ctx, otherHost); err != nil {
			t.Fatal(err)
		}

		got, err := s.LatestJobsByName(ctx, "host-a", []string{"backup", "missing"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 1 || got[0].ID != "backup-new" || got[0].Status != schema.JobFailed {
			t.Fatalf("expected only host-a's newest backup run, got %+v", got)
		}
	})

	t.Run("ListLatestJobsOnAFreshlyInstalledHostIsEmptyNotAnError", func(t *testing.T) {
		got, err := newStore(t).ListLatestJobs(context.Background(), "host-a", 5)
		if err != nil {
			t.Fatalf("a host that has never run an operation must not error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected no jobs, got %+v", got)
		}
	})

	t.Run("ListEventPageFiltersAndPaginates", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		ts := time.Date(2026, 8, 25, 1, 5, 12, 0, time.UTC)
		for _, id := range []string{"page-a", "page-b", "page-c"} {
			event := sampleEvent(id, ts, "host-a")
			if err := s.InsertEvent(ctx, event); err != nil {
				t.Fatalf("inserting %s: %v", id, err)
			}
		}
		otherHost := sampleEvent("page-other-host", ts, "host-b")
		if err := s.InsertEvent(ctx, otherHost); err != nil {
			t.Fatalf("inserting other host event: %v", err)
		}

		page, total, err := s.ListEventPage(ctx, ts.Add(-time.Minute), ts.Add(time.Minute), "host-a", "", "", 2, 0)
		if err != nil {
			t.Fatalf("listing first page: %v", err)
		}
		if total != 3 || len(page) != 2 || page[0].ID != "page-c" || page[1].ID != "page-b" {
			t.Fatalf("unexpected newest-first first page: events=%+v total=%d", page, total)
		}

		page, total, err = s.ListEventPage(ctx, ts.Add(-time.Minute), ts.Add(time.Minute), "host-a", "", "", 2, 2)
		if err != nil {
			t.Fatalf("listing offset page: %v", err)
		}
		if total != 3 || len(page) != 1 || page[0].ID != "page-a" {
			t.Fatalf("unexpected offset page: events=%+v total=%d", page, total)
		}

		page, total, err = s.ListEventPage(ctx, ts.Add(-time.Minute), ts.Add(time.Minute), "host-a", "", "", 2, 4)
		if err != nil {
			t.Fatalf("listing empty page: %v", err)
		}
		if total != 3 || len(page) != 0 {
			t.Fatalf("expected empty page after final offset: events=%+v total=%d", page, total)
		}
	})

	t.Run("SearchEventTitlesFindsMatch", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		ts := time.Date(2026, 8, 25, 1, 5, 12, 0, time.UTC)

		segfault := sampleEvent("evt-segfault", ts, "host-a")
		segfault.Title = "segfault in node (cpu 8)"

		oom := sampleEvent("evt-oom", ts, "host-a")
		oom.Type = "kernel.oom"
		oom.Title = "out of memory killer invoked"

		if err := s.InsertEvent(ctx, segfault); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := s.InsertEvent(ctx, oom); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		got, err := s.SearchEventTitles(ctx, "segfault", 10)
		if err != nil {
			t.Fatalf("unexpected error searching: %v", err)
		}
		if len(got) != 1 || got[0].ID != "evt-segfault" {
			t.Fatalf("expected exactly the segfault event via full-text match, got %+v", got)
		}
	})

	t.Run("InsertRejectsInvalidEvent", func(t *testing.T) {
		s := newStore(t)
		invalid := schema.Event{ID: "bad"} // missing host_id, ts, etc.
		if err := s.InsertEvent(context.Background(), invalid); err == nil {
			t.Fatal("expected an invalid event to be rejected before it touches storage")
		}
	})

	t.Run("ConcurrentInsertsAllLand", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		ts := time.Date(2026, 8, 25, 1, 5, 12, 0, time.UTC)

		const n = 50
		errCh := make(chan error, n)
		for i := 0; i < n; i++ {
			i := i
			go func() {
				errCh <- s.InsertEvent(ctx, sampleEvent(fmt.Sprintf("evt-%d", i), ts, "host-a"))
			}()
		}
		for i := 0; i < n; i++ {
			if err := <-errCh; err != nil {
				t.Fatalf("unexpected error from concurrent insert: %v", err)
			}
		}

		got, err := s.ListEvents(ctx, ts.Add(-time.Hour), ts.Add(time.Hour), "host-a")
		if err != nil {
			t.Fatalf("unexpected error listing events: %v", err)
		}
		if len(got) != n {
			t.Fatalf("expected all %d concurrently written events to land, got %d", n, len(got))
		}
	})

	t.Run("UpsertAndGetInventory", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		ts := time.Date(2026, 8, 29, 20, 0, 0, 0, time.UTC)

		inv := sampleInventory("host-a", schema.InventoryShare, ts)
		if err := s.UpsertInventory(ctx, inv); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		got, ok, err := s.GetInventory(ctx, "host-a", schema.InventoryShare)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !ok {
			t.Fatal("expected the inventory to be found")
		}
		if got.HostID != inv.HostID || got.Kind != inv.Kind || !got.ReportedAt.Equal(inv.ReportedAt) {
			t.Fatalf("round-tripped inventory doesn't match: got %+v, want %+v", got, inv)
		}
		if len(got.Items) != 1 || got.Items[0].ID != "multimedia" || got.Items[0].Attrs["path"] != "/mnt/user/multimedia" {
			t.Fatalf("unexpected items: %+v", got.Items)
		}
	})

	// ADR-0031: the systemd collector's two kinds are stored and read back
	// per kind, attrs intact, and neither snapshot replaces the other.
	t.Run("SystemdUnitInventoriesRoundTrip", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		ts := time.Date(2026, 12, 6, 3, 0, 30, 0, time.UTC)

		timers := schema.Inventory{HostID: "host-a", Kind: schema.InventorySystemdTimer, ReportedAt: ts, Schema: schema.CurrentSchemaVersion,
			Items: []schema.InventoryItem{{ID: "backup.timer", Name: "backup.timer", Attrs: schema.Labels{
				"origin": "operator", "fragment_path": "/etc/systemd/system/backup.timer", "unit": "backup.service",
				"calendar": "OnCalendar=*-*-* 03:00:00", "next_elapse": "2026-12-07T03:00:00Z", "persistent": "true",
			}}}}
		services := schema.Inventory{HostID: "host-a", Kind: schema.InventorySystemdService, ReportedAt: ts, Schema: schema.CurrentSchemaVersion,
			Items: []schema.InventoryItem{
				{ID: "backup.service", Name: "backup.service", Attrs: schema.Labels{"origin": "operator", "result": "exit-code", "exec_main_status": "3", "invocation_id": "ab000000000000000000000000000002"}},
				{ID: "ssh.service", Name: "ssh.service", Attrs: schema.Labels{"origin": "vendor", "active_state": "active", "control_group": "/system.slice/ssh.service"}},
			}}
		for _, inv := range []schema.Inventory{timers, services} {
			if err := s.UpsertInventory(ctx, inv); err != nil {
				t.Fatalf("upserting %s: %v", inv.Kind, err)
			}
		}

		gotTimers, ok, err := s.GetInventory(ctx, "host-a", schema.InventorySystemdTimer)
		if err != nil || !ok {
			t.Fatalf("timers: ok=%t err=%v", ok, err)
		}
		if len(gotTimers.Items) != 1 || gotTimers.Items[0].Attrs["calendar"] != "OnCalendar=*-*-* 03:00:00" || gotTimers.Items[0].Attrs["unit"] != "backup.service" {
			t.Fatalf("timers round trip: %+v", gotTimers.Items)
		}
		gotServices, ok, err := s.GetInventory(ctx, "host-a", schema.InventorySystemdService)
		if err != nil || !ok {
			t.Fatalf("services: ok=%t err=%v", ok, err)
		}
		if len(gotServices.Items) != 2 {
			t.Fatalf("services round trip: %+v", gotServices.Items)
		}
		byID := map[string]schema.InventoryItem{}
		for _, it := range gotServices.Items {
			byID[it.ID] = it
		}
		if byID["backup.service"].Attrs["exec_main_status"] != "3" || byID["ssh.service"].Attrs["control_group"] != "/system.slice/ssh.service" {
			t.Fatalf("service attrs lost: %+v", gotServices.Items)
		}
	})

	t.Run("UpsertInventoryReplacesPreviousSnapshot", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		ts := time.Date(2026, 8, 29, 20, 0, 0, 0, time.UTC)

		first := sampleInventory("host-a", schema.InventoryShare, ts)
		if err := s.UpsertInventory(ctx, first); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		second := first
		second.ReportedAt = ts.Add(time.Hour)
		second.Items = []schema.InventoryItem{{ID: "isos", Name: "ISOs"}}
		if err := s.UpsertInventory(ctx, second); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		got, ok, err := s.GetInventory(ctx, "host-a", schema.InventoryShare)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !ok {
			t.Fatal("expected the inventory to be found")
		}
		if len(got.Items) != 1 || got.Items[0].ID != "isos" {
			t.Fatalf("expected the snapshot to have been fully replaced, got %+v", got.Items)
		}
		if !got.ReportedAt.Equal(second.ReportedAt) {
			t.Fatalf("expected reported_at to reflect the newer snapshot, got %v", got.ReportedAt)
		}
	})

	t.Run("DifferentKindsForSameHostAreIndependent", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		ts := time.Date(2026, 8, 29, 20, 0, 0, 0, time.UTC)

		shares := sampleInventory("host-a", schema.InventoryShare, ts)
		vms := sampleInventory("host-a", schema.InventoryVM, ts)
		vms.Items = []schema.InventoryItem{{ID: "plex", Name: "plex"}}

		if err := s.UpsertInventory(ctx, shares); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := s.UpsertInventory(ctx, vms); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		gotShares, ok, err := s.GetInventory(ctx, "host-a", schema.InventoryShare)
		if err != nil || !ok {
			t.Fatalf("unexpected: ok=%v err=%v", ok, err)
		}
		if gotShares.Items[0].ID != "multimedia" {
			t.Fatalf("expected the share inventory untouched, got %+v", gotShares.Items)
		}

		gotVMs, ok, err := s.GetInventory(ctx, "host-a", schema.InventoryVM)
		if err != nil || !ok {
			t.Fatalf("unexpected: ok=%v err=%v", ok, err)
		}
		if gotVMs.Items[0].ID != "plex" {
			t.Fatalf("expected the vm inventory independent of shares, got %+v", gotVMs.Items)
		}
	})

	t.Run("GetInventoryNotFound", func(t *testing.T) {
		s := newStore(t)
		_, ok, err := s.GetInventory(context.Background(), "host-nope", schema.InventoryShare)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ok {
			t.Fatal("expected ok=false for a host/kind that was never reported")
		}
	})

	t.Run("UpsertInventoryRejectsInvalid", func(t *testing.T) {
		s := newStore(t)
		invalid := schema.Inventory{HostID: "host-a"} // missing kind, reported_at, schema
		if err := s.UpsertInventory(context.Background(), invalid); err == nil {
			t.Fatal("expected an invalid inventory to be rejected before it touches storage")
		}
	})

	t.Run("CreatesListsAndUpdatesHostMetadata", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		seenAt := time.Date(2026, 9, 4, 10, 0, 0, 0, time.UTC)
		if err := s.CreateHost(ctx, "host-a", "Production"); err != nil {
			t.Fatalf("creating host: %v", err)
		}
		if err := s.RecordHostManifest(ctx, "host-a", "web-01", "1.2.3", seenAt); err != nil {
			t.Fatalf("recording manifest: %v", err)
		}
		hosts, err := s.ListHosts(ctx)
		if err != nil {
			t.Fatalf("listing hosts: %v", err)
		}
		if len(hosts) != 1 {
			t.Fatalf("host count = %d, want 1", len(hosts))
		}
		got := hosts[0]
		if got.ID != "host-a" || got.Name != "Production" || got.Hostname != "web-01" || got.AgentVersion != "1.2.3" || !got.LastSeenAt.Equal(seenAt) {
			t.Fatalf("unexpected host: %+v", got)
		}
	})

	t.Run("RecordsSeenHostWithoutOverwritingManifestMetadata", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		manifestSeenAt := time.Date(2026, 9, 4, 10, 0, 0, 0, time.UTC)
		seenAt := manifestSeenAt.Add(time.Minute)
		if err := s.RecordHostManifest(ctx, "host-with-manifest", "web-01", "1.2.3", manifestSeenAt); err != nil {
			t.Fatalf("recording manifest: %v", err)
		}
		if err := s.RecordHostSeen(ctx, "host-with-manifest", seenAt); err != nil {
			t.Fatalf("recording seen host: %v", err)
		}
		if err := s.RecordHostSeen(ctx, "legacy-host", seenAt); err != nil {
			t.Fatalf("recording legacy host: %v", err)
		}

		hosts, err := s.ListHosts(ctx)
		if err != nil {
			t.Fatalf("listing hosts: %v", err)
		}
		if len(hosts) != 2 {
			t.Fatalf("host count = %d, want 2", len(hosts))
		}
		byID := make(map[string]schema.Host, len(hosts))
		for _, host := range hosts {
			byID[host.ID] = host
		}
		if got := byID["host-with-manifest"]; got.Hostname != "web-01" || got.AgentVersion != "1.2.3" || !got.LastSeenAt.Equal(seenAt) {
			t.Fatalf("seen update overwrote manifest metadata: %+v", got)
		}
		if got := byID["legacy-host"]; got.ID != "legacy-host" || !got.LastSeenAt.Equal(seenAt) || got.Name != "" || got.Hostname != "" || got.AgentVersion != "" {
			t.Fatalf("legacy host was not created with only seen metadata: %+v", got)
		}
	})

	// ADR-0033 review, MUST 1: a stored window that ends after the hub's
	// clock plus schema.MeasurementClockSkew never blocks a newer
	// snapshot. Ingest rejects such windows, so the row can only predate
	// that rule (or the hub clock was stepped back); the agent whose clock
	// ran a day ahead recovers on its first corrected snapshot, and a
	// hostile far-future row is replaced the same way.
	t.Run("FutureStoredWindowDoesNotFreezeTheSnapshot", func(t *testing.T) {
		for name, ahead := range map[string]time.Time{
			"clock a day ahead": time.Now().UTC().Add(24 * time.Hour),
			"hostile year 9999": time.Date(9999, 12, 31, 23, 59, 30, 0, time.UTC),
		} {
			t.Run(name, func(t *testing.T) {
				s := newStore(t)
				ctx := context.Background()
				if err := s.UpsertInventory(ctx, sampleCPUConsumers("host-a", ahead, "system.slice/ahead.service")); err != nil {
					t.Fatal(err)
				}
				corrected := time.Now().UTC().Add(-time.Second)
				if err := s.UpsertInventory(ctx, sampleCPUConsumers("host-a", corrected, "system.slice/corrected.service")); err != nil {
					t.Fatal(err)
				}
				got, ok, err := s.GetInventory(ctx, "host-a", schema.InventoryCPUConsumers)
				if err != nil || !ok || got.Items[0].ID != "system.slice/corrected.service" {
					t.Fatalf("future stored window blocked the corrected snapshot: ok=%t err=%v items=%+v", ok, err, got.Items)
				}
				// From then on the ordinary rule applies again: an older
				// backfilled window does not replace it.
				if err := s.UpsertInventory(ctx, sampleCPUConsumers("host-a", corrected.Add(-time.Minute), "system.slice/backfill.service")); err != nil {
					t.Fatal(err)
				}
				got, _, _ = s.GetInventory(ctx, "host-a", schema.InventoryCPUConsumers)
				if got.Items[0].ID != "system.slice/corrected.service" {
					t.Fatalf("an older window replaced the snapshot: %+v", got.Items)
				}
			})
		}
	})

	// A stored window inside the skew is a legitimate snapshot: it still
	// blocks an older, backfilled one.
	t.Run("StoredWindowWithinSkewStillBlocksOlderWindow", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		now := time.Now().UTC()
		if err := s.UpsertInventory(ctx, sampleCPUConsumers("host-a", now.Add(schema.MeasurementClockSkew/2), "system.slice/slightly-ahead.service")); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertInventory(ctx, sampleCPUConsumers("host-a", now.Add(-time.Minute), "system.slice/backfill.service")); err != nil {
			t.Fatal(err)
		}
		got, _, err := s.GetInventory(ctx, "host-a", schema.InventoryCPUConsumers)
		if err != nil || got.Items[0].ID != "system.slice/slightly-ahead.service" {
			t.Fatalf("older window replaced a snapshot inside the skew: err=%v items=%+v", err, got.Items)
		}
	})

	t.Run("OlderMeasurementDiagnostic", func(t *testing.T) {
		s := newStore(t)
		reporter, ok := s.(interface {
			UpsertInventoryWithResult(context.Context, schema.Inventory) (bool, error)
		})
		if !ok {
			t.Fatal("missing result reporting")
		}
		ctx := context.Background()
		now := time.Now().UTC()
		ignored, err := reporter.UpsertInventoryWithResult(ctx, sampleCPUConsumers("host-a", now.Add(-time.Minute), "system.slice/stored.service"))
		if err != nil || ignored {
			t.Fatalf("initial: ignored=%v err=%v", ignored, err)
		}
		ignored, err = reporter.UpsertInventoryWithResult(ctx, sampleCPUConsumers("host-a", now.Add(-90*time.Second), "system.slice/reordered.service"))
		if err != nil || ignored {
			t.Fatalf("minor reordering: ignored=%v err=%v", ignored, err)
		}
		ignored, err = reporter.UpsertInventoryWithResult(ctx, sampleCPUConsumers("host-a", now.Add(-time.Hour), "system.slice/old.service"))
		if err != nil || !ignored {
			t.Fatalf("backwards clock: ignored=%v err=%v", ignored, err)
		}
		got, ok, err := s.GetInventory(ctx, "host-a", schema.InventoryCPUConsumers)
		if err != nil || !ok || got.Items[0].ID != "system.slice/stored.service" {
			t.Fatalf("stored snapshot changed: %+v %v", got, err)
		}
	})

	// ADR-0033 review, SHOULD 3: the header is stored and served for
	// measurement kinds only, so a declarative inventory reads back exactly
	// as before ADR-0033 even if an agent sent attrs with it.
	t.Run("DeclarativeInventoryDoesNotExposeHeaderAttrs", func(t *testing.T) {
		s := newStore(t)
		inv := sampleInventory("host-a", schema.InventoryShare, time.Now())
		inv.Attrs = schema.Labels{"unexpected": "value"}
		if err := s.UpsertInventory(context.Background(), inv); err != nil {
			t.Fatal(err)
		}
		got, _, err := s.GetInventory(context.Background(), "host-a", schema.InventoryShare)
		if err != nil || len(got.Attrs) != 0 {
			t.Fatalf("unexpected header: %+v, %v", got.Attrs, err)
		}
	})

	// ADR-0034: the unraid_user_script inventory is declarative but keeps
	// its header (the closed "degraded" set), and the fleet list reads it so
	// overdue scripts count in the host's attention.
	t.Run("UnraidUserScriptInventoryKeepsItsHeaderAndReachesTheFleet", func(t *testing.T) {
		s := newStore(t)
		inv := schema.Inventory{
			HostID: "host-a", Kind: schema.InventoryUnraidUserScript, ReportedAt: time.Now().UTC().Truncate(time.Millisecond), Schema: 1,
			Attrs: schema.Labels{schema.UserScriptsHeaderDegraded: schema.UserScriptsDegradedIDCollision, "hostname": "nas-ejemplo"},
			Items: []schema.InventoryItem{{ID: "copia-fotos-nocturna", Name: "Copia nocturna de fotos", Attrs: schema.Labels{"source": "unraid_user_scripts", "schedule_kind": "daily"}}},
		}
		if err := s.UpsertInventory(context.Background(), inv); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.GetInventory(context.Background(), "host-a", schema.InventoryUnraidUserScript)
		if err != nil || !ok || got.Attrs[schema.UserScriptsHeaderDegraded] != schema.UserScriptsDegradedIDCollision || len(got.Items) != 1 {
			t.Fatalf("read back %+v, %v, %v", got, ok, err)
		}
		// Only the one known header key is stored (review of PR #206, M1).
		if len(got.Attrs) != 1 {
			t.Fatalf("stored header %v, want only %q", got.Attrs, schema.UserScriptsHeaderDegraded)
		}
		fleet, ok := s.(interface {
			FleetInventories(context.Context) ([]schema.Inventory, error)
		})
		if !ok {
			t.Skip("store has no fleet listing")
		}
		all, err := fleet.FleetInventories(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, it := range all {
			if it.Kind == schema.InventoryUnraidUserScript && it.HostID == "host-a" {
				found = it.Attrs[schema.UserScriptsHeaderDegraded] == schema.UserScriptsDegradedIDCollision
			}
		}
		if !found {
			t.Fatalf("fleet listing lacks the unraid_user_script snapshot or its header: %+v", all)
		}
	})

	// ADR-0033: a measurement inventory keeps its header, and the hub never
	// replaces a stored snapshot with one whose window ends earlier (a late
	// backfill after a reconnection). Equal or later windows replace it.
	t.Run("MeasurementInventoryKeepsHeaderAndIgnoresOlderWindow", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		end := time.Date(2026, 12, 30, 10, 0, 30, 0, time.UTC)

		newer := sampleCPUConsumers("host-a", end, "system.slice/ci-runner-alpha.service")
		if err := s.UpsertInventory(ctx, newer); err != nil {
			t.Fatalf("storing snapshot: %v", err)
		}
		older := sampleCPUConsumers("host-a", end.Add(-30*time.Second), "system.slice/stale.service")
		if err := s.UpsertInventory(ctx, older); err != nil {
			t.Fatalf("an older snapshot is ignored, not an error: %v", err)
		}
		got, ok, err := s.GetInventory(ctx, "host-a", schema.InventoryCPUConsumers)
		if err != nil || !ok {
			t.Fatalf("get: ok=%t err=%v", ok, err)
		}
		if got.Items[0].ID != "system.slice/ci-runner-alpha.service" || got.Attrs[schema.AttrWindowEnd] != end.Format(time.RFC3339Nano) {
			t.Fatalf("older window overwrote the stored snapshot: %+v", got)
		}
		if got.Attrs[schema.CPUAttrHostBusyCores] != "2.500" || got.Attrs[schema.CPUAttrCoverage] != "full" {
			t.Fatalf("header not round-tripped: %+v", got.Attrs)
		}

		later := sampleCPUConsumers("host-a", end.Add(30*time.Second), "system.slice/ci-runner-beta.service")
		if err := s.UpsertInventory(ctx, later); err != nil {
			t.Fatal(err)
		}
		got, _, _ = s.GetInventory(ctx, "host-a", schema.InventoryCPUConsumers)
		if got.Items[0].ID != "system.slice/ci-runner-beta.service" {
			t.Fatalf("a later window must replace the snapshot: %+v", got.Items)
		}

		// Declarative inventories keep the unconditional replace, even with
		// an older reported_at, and come back without a header.
		share := sampleInventory("host-a", schema.InventoryShare, end)
		if err := s.UpsertInventory(ctx, share); err != nil {
			t.Fatal(err)
		}
		share2 := sampleInventory("host-a", schema.InventoryShare, end.Add(-time.Hour))
		share2.Items = []schema.InventoryItem{{ID: "isos", Name: "ISOs"}}
		if err := s.UpsertInventory(ctx, share2); err != nil {
			t.Fatal(err)
		}
		gotShare, _, _ := s.GetInventory(ctx, "host-a", schema.InventoryShare)
		if gotShare.Items[0].ID != "isos" || gotShare.Attrs != nil {
			t.Fatalf("declarative inventory: %+v", gotShare)
		}
	})

	// ADR-0033 section 5: the panel tells "capability not declared" from
	// "not available: <reason>", so the hub keeps what the manifest said.
	t.Run("HostCapabilitiesRoundTrip", func(t *testing.T) {
		s := newStore(t)
		ctx := context.Background()
		if _, ok, err := s.GetHostCapabilities(ctx, "host-a"); err != nil || ok {
			t.Fatalf("unknown host: ok=%t err=%v", ok, err)
		}
		if err := s.RecordHostSeen(ctx, "host-a", time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.GetHostCapabilities(ctx, "host-a"); err != nil || ok {
			t.Fatalf("host without a manifest: ok=%t err=%v", ok, err)
		}

		caps := []byte(`{"cpu.consumers":{"available":false,"reason":"cgroup v2 unified hierarchy not mounted"}}`)
		if err := s.RecordHostCapabilities(ctx, "host-a", caps); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.GetHostCapabilities(ctx, "host-a")
		if err != nil || !ok {
			t.Fatalf("ok=%t err=%v", ok, err)
		}
		var decoded map[string]map[string]any
		if err := json.Unmarshal(got, &decoded); err != nil {
			t.Fatalf("stored capabilities are not JSON: %v (%s)", err, got)
		}
		if decoded["cpu.consumers"]["reason"] != "cgroup v2 unified hierarchy not mounted" {
			t.Fatalf("capabilities = %s", got)
		}

		// A later manifest replaces them in full, and recording them never
		// touches the identity fields.
		if err := s.RecordHostManifest(ctx, "host-a", "web-01", "1.2.3", time.Date(2026, 12, 30, 10, 1, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordHostCapabilities(ctx, "host-a", []byte(`{"cpu.consumers":{"available":true,"detail":"cgroup2"}}`)); err != nil {
			t.Fatal(err)
		}
		got, _, _ = s.GetHostCapabilities(ctx, "host-a")
		if err := json.Unmarshal(got, &decoded); err != nil || decoded["cpu.consumers"]["detail"] != "cgroup2" {
			t.Fatalf("capabilities = %s, err = %v", got, err)
		}
		hosts, err := s.ListHosts(ctx)
		if err != nil || len(hosts) != 1 || hosts[0].Hostname != "web-01" {
			t.Fatalf("hosts = %+v, err = %v", hosts, err)
		}
	})
}
