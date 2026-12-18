package hubpipeline

import (
	"context"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

type recordingEvents struct{ got []schema.Event }

func (r *recordingEvents) InsertEvent(_ context.Context, e schema.Event) error {
	r.got = append(r.got, e)
	return nil
}

func TestProcess_ExtractedEventFromOutOfWindowLineIsStoredAtHubTime(t *testing.T) {
	events := &recordingEvents{}
	p, err := New(events, Config{})
	if err != nil {
		t.Fatal(err)
	}
	hub := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return hub }
	line := schema.LogLine{TS: time.Unix(0, 0).UTC(), HostID: "host-a", Source: "kernel",
		Message: "node[4242]: segfault at 0 ip 00007f2a12345678 sp 00007ffd87654321 error 4 in libnode.so.115[7f2a12000000+abc000]"}
	if err := p.Process(context.Background(), line); err != nil {
		t.Fatal(err)
	}
	if len(events.got) != 1 {
		t.Fatalf("want one extracted event, got %d", len(events.got))
	}
	e := events.got[0]
	if !e.TS.Equal(hub) || e.Attrs[schema.AttrOriginalTS] == "" {
		t.Fatalf("extracted event must be stored at hub time with the original kept: %+v", e)
	}
}
