package agentbuffer

import (
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// Items buffered under an old host_id must still be accepted by the hub after
// the agent's identity changed: the batch is stamped with the current id.
func TestItemsToBatchStampsCurrentHostID(t *testing.T) {
	ts := time.Now()
	batch := ItemsToBatch("new-host", []Item{
		{Metric: &schema.Metric{Name: "bitacora_x", HostID: "old-host", Timestamp: ts}},
		{Event: &schema.Event{ID: "e", HostID: "old-host", TS: ts}},
		{LogLine: &schema.LogLine{HostID: "old-host", Source: "s", TS: ts}},
		{Inventory: &schema.Inventory{HostID: "old-host", Kind: "disk"}},
		{Job: &schema.Job{ID: "j", HostID: "old-host", PeerHostID: "peer"}},
	})
	if len(batch.Metrics) != 1 || len(batch.Events) != 1 || len(batch.LogLines) != 1 || len(batch.Inventories) != 1 || len(batch.Jobs) != 1 {
		t.Fatalf("unexpected batch shape: %+v", batch)
	}
	got := []string{batch.Metrics[0].HostId, batch.Events[0].HostId, batch.LogLines[0].HostId, batch.Inventories[0].HostId, batch.Jobs[0].HostId}
	for i, id := range got {
		if id != "new-host" {
			t.Errorf("item %d host_id = %q, want new-host", i, id)
		}
	}
	if batch.Jobs[0].PeerHostId != "peer" {
		t.Errorf("peer_host_id must be preserved, got %q", batch.Jobs[0].PeerHostId)
	}
}
