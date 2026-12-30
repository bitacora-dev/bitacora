// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// The closed field lists of ADR-0033 section 2 (items) and section 4
// (header). Adding a field here means amending ADR-0033 first: that is the
// point of this test. It fails when the exported lists grow, shrink or
// change, so nobody can widen what leaves the host by accident.
func TestCPUConsumersFieldListsAreClosed(t *testing.T) {
	wantItem := []string{"container_id", "cores", "kind", "residual", "system_cores", "uid", "user_cores", "user_name"}
	wantHeader := []string{
		"coverage", "coverage_reason", "host_busy_cores", "listed_cores", "online_cpus",
		"other_cores", "source", "unattributed_cores", "window_end", "window_start",
	}

	gotItem := append([]string(nil), CPUConsumerItemAttrs...)
	gotHeader := append([]string(nil), CPUConsumersHeaderAttrs...)
	sort.Strings(gotItem)
	sort.Strings(gotHeader)

	if !reflect.DeepEqual(gotItem, wantItem) {
		t.Fatalf("item attrs = %v, want exactly %v (ADR-0033 section 2: amend the ADR before adding a field)", gotItem, wantItem)
	}
	if !reflect.DeepEqual(gotHeader, wantHeader) {
		t.Fatalf("header attrs = %v, want exactly %v (ADR-0033 section 4)", gotHeader, wantHeader)
	}
}

func TestCPUConsumerKindsAreTheClosedEnum(t *testing.T) {
	want := []string{"cgroup", "container", "systemd_slice", "systemd_unit", "user_slice", "vm"}
	got := make([]string, 0, len(CPUConsumerKinds))
	for _, k := range CPUConsumerKinds {
		got = append(got, string(k))
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("consumer kinds = %v, want %v", got, want)
	}
}

func validCPUConsumers() Inventory {
	return Inventory{
		HostID:     "01J8X0000000000000000000",
		Kind:       InventoryCPUConsumers,
		ReportedAt: time.Date(2026, 12, 30, 10, 0, 30, 0, time.UTC),
		Schema:     CurrentSchemaVersion,
		Attrs: Labels{
			"window_start": "2026-12-30T10:00:00Z", "window_end": "2026-12-30T10:00:30Z",
			"online_cpus": "4", "host_busy_cores": "1.500", "listed_cores": "1.200",
			"other_cores": "0.000", "unattributed_cores": "0.300", "source": "cgroup2", "coverage": "full",
		},
		Items: []InventoryItem{{
			ID: "system.slice/ci-runner-alpha.service", Name: "system.slice/ci-runner-alpha.service",
			Attrs: Labels{"kind": "systemd_unit", "cores": "1.200", "user_cores": "1.000", "system_cores": "0.200"},
		}},
	}
}

func TestMeasurementInventoryRequiresItsWindow(t *testing.T) {
	if !InventoryCPUConsumers.IsMeasurement() {
		t.Fatal("cpu_consumers must be a measurement inventory (ADR-0033, amendment 1 to ADR-0015)")
	}
	if InventoryShare.IsMeasurement() || InventoryDockerContainer.IsMeasurement() {
		t.Fatal("declarative inventories must not be measurement inventories")
	}

	if err := validCPUConsumers().Validate(); err != nil {
		t.Fatalf("valid snapshot rejected: %v", err)
	}
	for _, field := range []string{"window_start", "window_end"} {
		inv := validCPUConsumers()
		delete(inv.Attrs, field)
		if err := inv.Validate(); err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("missing %s: err = %v, want an error naming it", field, err)
		}
		inv = validCPUConsumers()
		inv.Attrs[field] = "yesterday"
		if err := inv.Validate(); err == nil {
			t.Errorf("unparseable %s accepted", field)
		}
	}
	inv := validCPUConsumers()
	inv.Attrs["window_end"] = "2026-12-30T09:59:00Z"
	if err := inv.Validate(); err == nil {
		t.Error("window_end before window_start accepted")
	}

	// A declarative inventory keeps working without any header.
	share := sampleInventory()
	share.Attrs = nil
	if err := share.Validate(); err != nil {
		t.Fatalf("declarative inventory without attrs rejected: %v", err)
	}
}

func TestInventoryWindowEnd(t *testing.T) {
	end, ok := validCPUConsumers().WindowEnd()
	if !ok || !end.Equal(time.Date(2026, 12, 30, 10, 0, 30, 0, time.UTC)) {
		t.Fatalf("WindowEnd = %v, %v", end, ok)
	}
	if _, ok := sampleInventory().WindowEnd(); ok {
		t.Fatal("a declarative inventory has no window")
	}
}

func TestInventoryAttrsRoundTripAndStayOptional(t *testing.T) {
	encoded, err := json.Marshal(sampleInventory())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"attrs":{}`) || strings.Contains(string(encoded), `"attrs":null`) {
		t.Fatalf("declarative inventory grew an empty attrs header: %s", encoded)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &top); err != nil {
		t.Fatal(err)
	}
	if _, ok := top["attrs"]; ok {
		t.Fatalf("declarative inventory must not carry a header attrs: %s", encoded)
	}

	encoded, err = json.Marshal(validCPUConsumers())
	if err != nil {
		t.Fatal(err)
	}
	var back Inventory
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatal(err)
	}
	if back.Attrs["window_end"] != "2026-12-30T10:00:30Z" {
		t.Fatalf("header lost in round trip: %+v", back.Attrs)
	}
}
