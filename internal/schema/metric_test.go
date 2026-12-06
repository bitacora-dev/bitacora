// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"testing"
	"time"
)

func validMetric() Metric {
	return Metric{
		Name:      "bitacora_cpu_seconds_total",
		HostID:    "01J8XQZZZZZZZZZZZZZZZZZZZZ",
		Labels:    Labels{"cpu": "0"},
		Value:     12.5,
		Timestamp: time.Now(),
	}
}

func TestMetric_ValidateAcceptsWellFormedMetric(t *testing.T) {
	if err := validMetric().Validate(); err != nil {
		t.Fatalf("expected valid metric to pass, got %v", err)
	}
}

func TestMetric_ValidateRejectsMissingPrefix(t *testing.T) {
	m := validMetric()
	m.Name = "cpu_seconds_total"
	if err := m.Validate(); err == nil {
		t.Fatal("expected error for missing bitacora_ prefix")
	}
}

func TestMetric_ValidateRejectsUnknownSuffix(t *testing.T) {
	m := validMetric()
	m.Name = "bitacora_cpu_widgets"
	if err := m.Validate(); err == nil {
		t.Fatal("expected error for unrecognized unit suffix")
	}
}

func TestMetric_ValidateRejectsMissingHostID(t *testing.T) {
	m := validMetric()
	m.HostID = ""
	if err := m.Validate(); err == nil {
		t.Fatal("expected error for missing host_id")
	}
}

func TestMetric_ValidateRejectsRatioOutOfBounds(t *testing.T) {
	m := validMetric()
	m.Name = "bitacora_cpu_usage_ratio"
	m.Value = 87 // a percentage, not a 0-1 ratio
	if err := m.Validate(); err == nil {
		t.Fatal("expected error for _ratio value outside 0-1")
	}
}

func TestMetric_ValidateRejectsPIDLabel(t *testing.T) {
	m := validMetric()
	m.Labels = Labels{"pid": "1234"}
	if err := m.Validate(); err == nil {
		t.Fatal("expected error for pid label")
	}
}

func TestMetric_ValidateRejectsFullContainerID(t *testing.T) {
	m := validMetric()
	m.Labels = Labels{
		"container_id":   "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b85",
		"container_name": "web",
	}
	if err := m.Validate(); err == nil {
		t.Fatal("expected error for untruncated container_id")
	}
}

func TestMetric_ValidateRejectsContainerIDWithoutName(t *testing.T) {
	m := validMetric()
	m.Labels = Labels{"container_id": "e3b0c44298fc"}
	if err := m.Validate(); err == nil {
		t.Fatal("expected error when container_id has no accompanying container_name")
	}
}

func TestMetric_ValidateAcceptsTruncatedContainerID(t *testing.T) {
	m := validMetric()
	m.Labels = Labels{"container_id": "e3b0c44298fc", "container_name": "web"}
	if err := m.Validate(); err != nil {
		t.Fatalf("expected truncated container_id with name to pass, got %v", err)
	}
}

func TestMetric_ValidateRejectsClientIPLabel(t *testing.T) {
	m := validMetric()
	m.Labels = Labels{"remote": "203.0.113.5"}
	if err := m.Validate(); err == nil {
		t.Fatal("expected error for a label value that looks like an IP address")
	}
}

func TestMetric_ValidateRejectsFilePathLabel(t *testing.T) {
	m := validMetric()
	m.Labels = Labels{"file": "/var/log/syslog/foo"}
	if err := m.Validate(); err == nil {
		t.Fatal("expected error for a label value that looks like a file path")
	}
}

func TestMetric_ValidateRejectsMissingTimestamp(t *testing.T) {
	m := validMetric()
	m.Timestamp = time.Time{}
	if err := m.Validate(); err == nil {
		t.Fatal("expected error for missing timestamp")
	}
}

// TestMetric_ValidateAcceptsNetworkBytesTotalName guards against the class
// of bug that shipped the network collector's traffic metrics under names
// like "bitacora_net_rx_bytes_per_second": that suffix matches none of
// allowedUnitSuffixes, so every sample was silently rejected by Validate
// and never reached storage. The collector's own tests never caught it
// because they use a fake sink that never calls Validate — this test
// exercises the real naming contract directly, against the exact name the
// network collector now emits.
func TestMetric_ValidateAcceptsNetworkBytesTotalName(t *testing.T) {
	m := validMetric()
	m.Name = "bitacora_net_rx_bytes_total"
	if err := m.Validate(); err != nil {
		t.Fatalf("expected bitacora_net_rx_bytes_total to satisfy the naming contract, got %v", err)
	}
}

// TestMetric_ValidateAcceptsHostVitalsNames pins the exact names and labels
// the diskio, hostvitals and memory collectors emit. Their own tests use fake
// sinks that never call Validate, so a name outside the ADR-0006 contract
// would be silently dropped in production.
func TestMetric_ValidateAcceptsHostVitalsNames(t *testing.T) {
	cases := []struct {
		name   string
		labels Labels
	}{
		{"bitacora_disk_read_bytes_total", Labels{"device": "nvme0n1"}},
		{"bitacora_disk_written_bytes_total", Labels{"device": "sda"}},
		{"bitacora_host_uptime_seconds", nil},
		{"bitacora_load_average_tasks", Labels{"window": "15m"}},
		{"bitacora_memory_cache_bytes", nil},
		{"bitacora_memory_shmem_bytes", nil},
		{"bitacora_memory_zfs_arc_bytes", nil},
	}
	for _, tc := range cases {
		m := validMetric()
		m.Name = tc.name
		m.Labels = tc.labels
		if err := m.Validate(); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// TestMetric_ValidateAcceptsRotationSpeed pins the _rpm suffix ADR-0006 admits
// for fan speed, and that a reported 0 rpm (a stalled fan) is a valid sample.
func TestMetric_ValidateAcceptsRotationSpeed(t *testing.T) {
	for _, value := range []float64{0, 1350} {
		m := validMetric()
		m.Name = "bitacora_hwmon_fan_speed_rpm"
		m.Labels = Labels{"sensor": "fan1"}
		m.Value = value
		if err := m.Validate(); err != nil {
			t.Errorf("value %v: %v", value, err)
		}
	}
}
