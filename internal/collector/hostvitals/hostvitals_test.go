package hostvitals

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/collector"
)

type recordingSink struct {
	gauges map[string]float64 // name or name{window}
}

func (s *recordingSink) Gauge(name string, value float64, labels collector.Labels) {
	key := name
	if w := labels["window"]; w != "" {
		key += "{" + w + "}"
	}
	s.gauges[key] = value
}
func (s *recordingSink) Counter(string, float64, collector.Labels) {}
func (s *recordingSink) Event(collector.Event)                     {}
func (s *recordingSink) LogLines(string, []collector.LogLine)      {}
func (s *recordingSink) Inventory(collector.Inventory)             {}

func TestCollector_TableDriven(t *testing.T) {
	cases := []struct {
		name    string
		uptime  *string
		loadavg *string
		want    map[string]float64
	}{
		{
			name:    "both files",
			uptime:  ptr("350735.47 234388.90\n"),
			loadavg: ptr("0.52 0.58 0.59 1/467 12345\n"),
			want: map[string]float64{
				"bitacora_host_uptime_seconds":     350735.47,
				"bitacora_load_average_tasks{1m}":  0.52,
				"bitacora_load_average_tasks{5m}":  0.58,
				"bitacora_load_average_tasks{15m}": 0.59,
			},
		},
		{
			name:    "zero is a measurement and is kept",
			uptime:  ptr("0.00 0.00\n"),
			loadavg: ptr("0.00 0.00 0.00 1/100 1\n"),
			want: map[string]float64{
				"bitacora_host_uptime_seconds":     0,
				"bitacora_load_average_tasks{1m}":  0,
				"bitacora_load_average_tasks{5m}":  0,
				"bitacora_load_average_tasks{15m}": 0,
			},
		},
		{
			name:   "loadavg missing leaves only uptime",
			uptime: ptr("42.5 10.0\n"),
			want:   map[string]float64{"bitacora_host_uptime_seconds": 42.5},
		},
		{
			name:    "uptime malformed leaves only load",
			uptime:  ptr("garbage\n"),
			loadavg: ptr("1.00 2.00 3.00 2/10 99\n"),
			want: map[string]float64{
				"bitacora_load_average_tasks{1m}":  1,
				"bitacora_load_average_tasks{5m}":  2,
				"bitacora_load_average_tasks{15m}": 3,
			},
		},
		{
			name:    "partial load triple is not published",
			loadavg: ptr("1.00 nope 3.00 2/10 99\n"),
			want:    map[string]float64{},
		},
		{
			name:    "negative and empty are rejected",
			uptime:  ptr(""),
			loadavg: ptr("-1 0 0\n"),
			want:    map[string]float64{},
		},
		{name: "neither file", want: map[string]float64{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.uptime != nil {
				write(t, filepath.Join(root, "uptime"), *tc.uptime)
			}
			if tc.loadavg != nil {
				write(t, filepath.Join(root, "loadavg"), *tc.loadavg)
			}
			c := New()
			if err := c.Init(context.Background(), collector.Config{"proc_root": root}, nil); err != nil {
				t.Fatal(err)
			}
			sink := &recordingSink{gauges: map[string]float64{}}
			if err := c.Collect(context.Background(), sink); err != nil {
				t.Fatalf("Collect must never fail on a missing or malformed file: %v", err)
			}
			if len(sink.gauges) != len(tc.want) {
				t.Fatalf("got %v, want %v", sink.gauges, tc.want)
			}
			for k, v := range tc.want {
				if got, ok := sink.gauges[k]; !ok || got != v {
					t.Errorf("%s = %v (present=%v), want %v", k, got, ok, v)
				}
			}
		})
	}
}

func ptr(s string) *string { return &s }

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
