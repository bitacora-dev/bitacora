package capabilities

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ADR-0033 section 5: cpu.consumers shares the cgroup v2 detector with
// container.cgroupv2 but has its own name, detail "cgroup2" and reasons.
func TestDetect_CPUConsumers(t *testing.T) {
	cases := []struct {
		name       string
		files      map[string]string
		dirs       []string
		available  bool
		detail     string
		reason     string
		containers bool
	}{
		{
			name:      "unified hierarchy with a readable root cpu.stat",
			files:     map[string]string{"/sys/fs/cgroup/cgroup.controllers": "cpu io memory pids\n", "/sys/fs/cgroup/cpu.stat": "usage_usec 1\nuser_usec 1\nsystem_usec 0\n"},
			available: true, detail: "cgroup2", containers: true,
		},
		{
			name: "cgroup v1 host", dirs: []string{"/sys/fs/cgroup/cpu,cpuacct", "/sys/fs/cgroup/memory"},
			reason: "cgroup v2 unified hierarchy not mounted",
		},
		{
			name:   "hybrid host: v2 only under unified/",
			files:  map[string]string{"/sys/fs/cgroup/unified/cgroup.controllers": "", "/sys/fs/cgroup/unified/cpu.stat": "usage_usec 1\n"},
			dirs:   []string{"/sys/fs/cgroup/cpu,cpuacct"},
			reason: "cgroup v2 unified hierarchy not mounted",
		},
		{
			name:   "unified hierarchy without a root cpu.stat",
			files:  map[string]string{"/sys/fs/cgroup/cgroup.controllers": ""},
			reason: "cpu.stat unreadable at the cgroup root", containers: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := Detect(fakeRoot(t, tc.files, tc.dirs), "01HOST", "myhost", "0.1.0", time.Unix(0, 0).UTC())
			got := m.Capabilities[CPUConsumers]
			if got.Available != tc.available || got.Detail != tc.detail || got.Reason != tc.reason {
				t.Fatalf("cpu.consumers = %+v, want available=%v detail=%q reason=%q", got, tc.available, tc.detail, tc.reason)
			}
			if m.Capabilities[ContainerCgroupv2].Available != tc.containers {
				t.Fatalf("container.cgroupv2 changed meaning: %+v", m.Capabilities[ContainerCgroupv2])
			}
			degraded := false
			for _, d := range m.Degraded {
				if d.Capability == string(CPUConsumers) {
					degraded = true
				}
			}
			if degraded == tc.available {
				t.Fatalf("degraded listing = %v for available=%v: %+v", degraded, tc.available, m.Degraded)
			}
		})
	}
}

func TestDetect_CPUConsumersUnreadableRootStat(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a 0000 file")
	}
	cfg := fakeRoot(t, map[string]string{"/sys/fs/cgroup/cgroup.controllers": "", "/sys/fs/cgroup/cpu.stat": "usage_usec 1\n"}, nil)
	if err := os.Chmod(filepath.Join(cfg.Root, "sys/fs/cgroup/cpu.stat"), 0); err != nil {
		t.Fatal(err)
	}
	got := Detect(cfg, "01HOST", "myhost", "0.1.0", time.Unix(0, 0).UTC()).Capabilities[CPUConsumers]
	if got.Available || got.Reason != "cpu.stat unreadable at the cgroup root" {
		t.Fatalf("cpu.consumers = %+v", got)
	}
}
