package diskio

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/collector"
)

type recordingSink struct {
	counters map[string]float64 // "name|device"
}

func (s *recordingSink) Gauge(string, float64, collector.Labels) {}
func (s *recordingSink) Counter(name string, value float64, labels collector.Labels) {
	s.counters[name+"|"+labels["device"]] = value
}
func (s *recordingSink) Event(collector.Event)                {}
func (s *recordingSink) LogLines(string, []collector.LogLine) {}
func (s *recordingSink) Inventory(collector.Inventory)        {}

// sysfsFixture creates /sys/block/<name>/device for each physical device.
func sysfsFixture(t *testing.T, physical ...string) string {
	t.Helper()
	root := t.TempDir()
	// Virtual devices are listed in /sys/block but have no device link.
	for _, name := range []string{"loop0", "md0", "dm-0", "zram0"} {
		if err := os.MkdirAll(filepath.Join(root, "block", name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range physical {
		if err := os.MkdirAll(filepath.Join(root, "block", name, "device"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func collect(t *testing.T, sysRoot string) map[string]float64 {
	t.Helper()
	c := New()
	cfg := collector.Config{"proc_root": "testdata/proc", "sys_root": sysRoot}
	if err := c.Init(context.Background(), cfg, nil); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{counters: map[string]float64{}}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	return sink.counters
}

func TestCollector_SysfsTierReportsPhysicalWholeDisksOnly(t *testing.T) {
	// sr0 has a device link too (optical drive) and must still be dropped.
	got := collect(t, sysfsFixture(t, "sda", "sdb", "nvme0n1", "sr0"))
	want := map[string]float64{
		"bitacora_disk_read_bytes_total|sda":        20000 * 512,
		"bitacora_disk_written_bytes_total|sda":     40000 * 512,
		"bitacora_disk_read_bytes_total|sdb":        80 * 512,
		"bitacora_disk_written_bytes_total|sdb":     96 * 512,
		"bitacora_disk_read_bytes_total|nvme0n1":    70000 * 512,
		"bitacora_disk_written_bytes_total|nvme0n1": 160000 * 512,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestCollector_NameFallbackWhenSysfsHasNoPhysicalDevice(t *testing.T) {
	// sdc has malformed numbers and is skipped by the parser, not reported as 0.
	got := collect(t, filepath.Join(t.TempDir(), "absent"))
	for key := range got {
		switch key {
		case "bitacora_disk_read_bytes_total|sda", "bitacora_disk_written_bytes_total|sda",
			"bitacora_disk_read_bytes_total|sdb", "bitacora_disk_written_bytes_total|sdb",
			"bitacora_disk_read_bytes_total|nvme0n1", "bitacora_disk_written_bytes_total|nvme0n1":
		default:
			t.Errorf("unexpected series %s", key)
		}
	}
	if len(got) != 6 {
		t.Fatalf("expected 6 series, got %d: %v", len(got), got)
	}
}

func TestSelectDevices_FallbackNames(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"sda", true}, {"sdaa", true}, {"vda", true}, {"xvdb", true}, {"hdc", true},
		{"nvme0n1", true}, {"nvme12n2", true}, {"mmcblk0", true},
		{"sda1", false}, {"vda2", false}, {"nvme0n1p1", false}, {"mmcblk0p1", false},
		{"loop0", false}, {"ram0", false}, {"zram0", false}, {"md127", false},
		{"dm-0", false}, {"sr0", false}, {"nbd0", false}, {"zd0", false},
	}
	for _, tc := range cases {
		got := selectDevices([]string{tc.name}, filepath.Join(t.TempDir(), "absent"))
		if (len(got) == 1) != tc.want {
			t.Errorf("%s: selected=%v, want %v", tc.name, len(got) == 1, tc.want)
		}
	}
}

func TestSelectDevices_CapsAtMaxDevices(t *testing.T) {
	var names []string
	for i := 0; i < maxDevices+10; i++ {
		names = append(names, "sd"+string(rune('a'+i/26))+string(rune('a'+i%26)))
	}
	got := selectDevices(names, filepath.Join(t.TempDir(), "absent"))
	if len(got) != maxDevices {
		t.Fatalf("got %d devices, want %d", len(got), maxDevices)
	}
}

func TestCollector_MissingDiskstatsIsNotAnError(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{"proc_root": t.TempDir()}, nil); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{counters: map[string]float64{}}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("missing diskstats must degrade silently, got %v", err)
	}
	if len(sink.counters) != 0 {
		t.Fatalf("expected no series, got %v", sink.counters)
	}
}
