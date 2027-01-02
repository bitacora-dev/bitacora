package agentbuffer

import (
	"context"
	"fmt"

	"github.com/oklog/ulid/v2"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/transport"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
	"google.golang.org/protobuf/proto"
)

// TransportSender adapts a transport.Client into the Sender Backfill
// needs: it packs a batch of Items into a bitacorapb.Batch (with a fresh
// ULID batch_id, per ADR-0008) and sends it. This is the reference
// wiring a real agent uses; Backfill itself doesn't know transport
// exists, so agentbuffer stays testable without a network stack.
func TransportSender(client *transport.Client, hostID string) Sender {
	return func(ctx context.Context, items []Item) error {
		batch := ItemsToBatch(hostID, items)
		_, err := client.Send(ctx, batch)
		if err != nil {
			return fmt.Errorf("sending batch of %d item(s): %w", len(items), err)
		}
		return nil
	}
}

// TransportPoller sends an empty, valid ingest batch to receive an
// IngestResponse when no telemetry is buffered. It keeps the existing
// agent-initiated channel and cannot execute a received operation.
func TransportPoller(client *transport.Client, hostID string) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := client.Send(ctx, ItemsToBatch(hostID, nil))
		if err != nil {
			return fmt.Errorf("polling ingest response: %w", err)
		}
		return nil
	}
}

func ItemsToBatch(hostID string, items []Item) *bitacorapb.Batch {
	batch := &bitacorapb.Batch{
		BatchId: ulid.Make().String(),
		HostId:  hostID,
	}
	// The hub rejects a batch carrying items for another host. Items buffered
	// before this agent's host_id changed would otherwise be retried forever,
	// so every item is stamped with the current id.
	for _, it := range items {
		switch {
		case it.Metric != nil:
			batch.Metrics = append(batch.Metrics, metricToProto(it.Metric))
		case it.Event != nil:
			batch.Events = append(batch.Events, eventToProto(it.Event))
		case it.LogLine != nil:
			batch.LogLines = append(batch.LogLines, logLineToProto(it.LogLine))
		case it.Inventory != nil:
			batch.Inventories = append(batch.Inventories, inventoryToProto(it.Inventory))
		case it.Job != nil:
			batch.Jobs = append(batch.Jobs, jobToProto(it.Job))
		}
	}
	for _, m := range batch.Metrics {
		m.HostId = hostID
	}
	for _, e := range batch.Events {
		e.HostId = hostID
	}
	for _, l := range batch.LogLines {
		l.HostId = hostID
	}
	for _, i := range batch.Inventories {
		i.HostId = hostID
	}
	for _, j := range batch.Jobs {
		j.HostId = hostID
	}
	return batch
}

// jobToProto encodes a Job with explicit presence (ADR-0034): an end time or
// exit code that was not observed is left unset, never sent as 0, and
// ExplicitPresence tells the hub that an unset field means "not observed".
func jobToProto(job *schema.Job) *bitacorapb.Job {
	pb := &bitacorapb.Job{Id: job.ID, JobName: job.JobName, HostId: job.HostID,
		StartedAtMs: job.StartedAt.UnixMilli(),
		DurationMs:  int64(job.DurationSecond * 1000), Status: string(job.Status),
		Signal: job.Signal, PeerHostId: job.PeerHostID,
		Trigger: job.Trigger, NextExpectedMs: job.NextExpected.UnixMilli(), Schema: int32(job.Schema),
		FinishedAtApproximate: job.FinishedAtApproximate, ExplicitPresence: true}
	if !job.FinishedAt.IsZero() {
		pb.FinishedAtMs = proto.Int64(job.FinishedAt.UnixMilli())
	}
	if job.ExitCode != nil {
		pb.ExitCode = proto.Int32(int32(*job.ExitCode))
	}
	return pb
}

func metricToProto(m *schema.Metric) *bitacorapb.Metric {
	labels := make(map[string]string, len(m.Labels))
	for k, v := range m.Labels {
		labels[k] = v
	}
	return &bitacorapb.Metric{
		Name:        m.Name,
		HostId:      m.HostID,
		Labels:      labels,
		Value:       m.Value,
		TimestampMs: m.Timestamp.UnixMilli(),
	}
}

func eventToProto(e *schema.Event) *bitacorapb.Event {
	attrs := make(map[string]string, len(e.Attrs))
	for k, v := range e.Attrs {
		attrs[k] = v
	}

	var logRefs []*bitacorapb.LogRef
	for _, r := range e.LogRefs {
		logRefs = append(logRefs, &bitacorapb.LogRef{BlockId: r.BlockID, Line: int32(r.Line)})
	}

	pb := &bitacorapb.Event{
		Id:          e.ID,
		TsMs:        e.TS.UnixMilli(),
		HostId:      e.HostID,
		Source:      e.Source,
		Type:        e.Type,
		Severity:    string(e.Severity),
		Title:       e.Title,
		Attrs:       attrs,
		Fingerprint: e.Fingerprint,
		LogRefs:     logRefs,
		Schema:      int32(e.Schema),
		Subject: &bitacorapb.EventSubject{
			Kind: e.Subject.Kind,
			Name: e.Subject.Name,
			Pid:  int32(e.Subject.PID),
		},
	}
	if !e.TSReceived.IsZero() {
		pb.TsReceivedMs = e.TSReceived.UnixMilli()
	}
	return pb
}

func inventoryToProto(inv *schema.Inventory) *bitacorapb.Inventory {
	items := make([]*bitacorapb.InventoryItem, 0, len(inv.Items))
	for _, it := range inv.Items {
		attrs := make(map[string]string, len(it.Attrs))
		for k, v := range it.Attrs {
			attrs[k] = v
		}
		items = append(items, &bitacorapb.InventoryItem{Id: it.ID, Name: it.Name, Attrs: attrs})
	}
	var header map[string]string
	if len(inv.Attrs) > 0 {
		header = make(map[string]string, len(inv.Attrs))
		for k, v := range inv.Attrs {
			header[k] = v
		}
	}
	return &bitacorapb.Inventory{
		HostId:       inv.HostID,
		Kind:         string(inv.Kind),
		ReportedAtMs: inv.ReportedAt.UnixMilli(),
		Schema:       int32(inv.Schema),
		Items:        items,
		Attrs:        header,
	}
}

func logLineToProto(l *schema.LogLine) *bitacorapb.LogLine {
	return &bitacorapb.LogLine{
		TsMs:            l.TS.UnixMilli(),
		HostId:          l.HostID,
		Source:          l.Source,
		Stream:          l.Stream,
		UnitOrContainer: l.UnitOrContainer,
		Level:           l.Level,
		Pid:             int32(l.PID),
		Message:         l.Message,
	}
}
