// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"encoding/json"
	"errors"
	"fmt"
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

// The hub does not trust the agent for the bounds of ADR-0033: a hostile
// or buggy snapshot is rejected whole at ingest.
func TestCPUConsumersIngestRejectsHostileSnapshots(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 30, 0, time.UTC)
	manyItems := func(n int) []InventoryItem {
		items := make([]InventoryItem, n)
		for j := range items {
			id := fmt.Sprintf("system.slice/unit-%03d.service", j)
			items[j] = InventoryItem{ID: id, Name: id, Attrs: Labels{"kind": "systemd_unit", "cores": "0.001"}}
		}
		return items
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Inventory)
	}{
		{"window ends a day ahead", func(i *Inventory) {
			i.Attrs[AttrWindowStart] = now.Add(24*time.Hour - 30*time.Second).Format(time.RFC3339)
			i.Attrs[AttrWindowEnd] = now.Add(24 * time.Hour).Format(time.RFC3339)
		}},
		{"window ends in year 9999", func(i *Inventory) {
			i.Attrs[AttrWindowStart] = "9999-12-31T23:59:00Z"
			i.Attrs[AttrWindowEnd] = "9999-12-31T23:59:30Z"
		}},
		{"window ends just past the skew", func(i *Inventory) {
			i.Attrs[AttrWindowEnd] = now.Add(MeasurementClockSkew + time.Second).Format(time.RFC3339)
		}},
		{"window longer than the maximum", func(i *Inventory) {
			i.Attrs[AttrWindowStart] = now.Add(-MeasurementMaxWindow - time.Second).Format(time.RFC3339)
		}},
		{"513 items", func(i *Inventory) { i.Items = manyItems(CPUConsumersMaxItems + 1) }},
		{"256-byte id", func(i *Inventory) { i.Items[0].ID = strings.Repeat("a", CPUConsumersMaxIDBytes+1) }},
		{"256-byte name", func(i *Inventory) { i.Items[0].Name = strings.Repeat("a", CPUConsumersMaxIDBytes+1) }},
		{"NaN cores", func(i *Inventory) { i.Items[0].Attrs[CPUAttrCores] = "NaN" }},
		{"Inf cores", func(i *Inventory) { i.Items[0].Attrs[CPUAttrCores] = "Inf" }},
		{"-Inf user cores", func(i *Inventory) { i.Items[0].Attrs[CPUAttrUserCores] = "-Inf" }},
		{"1e300 system cores", func(i *Inventory) { i.Items[0].Attrs[CPUAttrSystemCores] = "1e300" }},
		{"negative cores", func(i *Inventory) { i.Items[0].Attrs[CPUAttrCores] = "-0.5" }},
		{"cores above online_cpus x slack", func(i *Inventory) { i.Items[0].Attrs[CPUAttrCores] = "8.001" }},
		{"missing cores", func(i *Inventory) { delete(i.Items[0].Attrs, CPUAttrCores) }},
		{"NaN host_busy_cores", func(i *Inventory) { i.Attrs[CPUAttrHostBusyCores] = "NaN" }},
		{"1e300 other_cores", func(i *Inventory) { i.Attrs[CPUAttrOtherCores] = "1e300" }},
		{"missing unattributed_cores", func(i *Inventory) { delete(i.Attrs, CPUAttrUnattributedCores) }},
		{"zero online_cpus", func(i *Inventory) { i.Attrs[CPUAttrOnlineCPUs] = "0" }},
		{"absurd online_cpus", func(i *Inventory) { i.Attrs[CPUAttrOnlineCPUs] = "1000000000" }},
		{"non-numeric online_cpus", func(i *Inventory) { i.Attrs[CPUAttrOnlineCPUs] = "four" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := validCPUConsumers()
			tc.mutate(&inv)
			if err := inv.ValidateForIngest(now); err == nil {
				t.Fatal("hostile snapshot accepted")
			}
		})
	}
}

func TestCPUConsumersIngestAcceptsTheBounds(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 30, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		mutate func(*Inventory)
	}{
		{"valid snapshot", func(*Inventory) {}},
		{"window ends exactly at the skew", func(i *Inventory) {
			i.Attrs[AttrWindowStart] = now.Format(time.RFC3339)
			i.Attrs[AttrWindowEnd] = now.Add(MeasurementClockSkew).Format(time.RFC3339)
		}},
		{"window of exactly the maximum", func(i *Inventory) {
			i.Attrs[AttrWindowStart] = now.Add(-MeasurementMaxWindow).Format(time.RFC3339)
		}},
		{"old window (backfill)", func(i *Inventory) {
			i.Attrs[AttrWindowStart] = now.Add(-2*time.Hour - 30*time.Second).Format(time.RFC3339)
			i.Attrs[AttrWindowEnd] = now.Add(-2 * time.Hour).Format(time.RFC3339)
		}},
		{"512 items", func(i *Inventory) {
			i.Items = make([]InventoryItem, CPUConsumersMaxItems)
			for j := range i.Items {
				id := fmt.Sprintf("system.slice/unit-%03d.service", j)
				i.Items[j] = InventoryItem{ID: id, Name: id, Attrs: Labels{"kind": "systemd_unit", "cores": "0.001"}}
			}
		}},
		{"255-byte id", func(i *Inventory) {
			i.Items[0].ID = strings.Repeat("a", CPUConsumersMaxIDBytes)
			i.Items[0].Name = i.Items[0].ID
		}},
		{"cores at online_cpus x slack", func(i *Inventory) { i.Items[0].Attrs[CPUAttrCores] = "8.000" }},
		{"residual row without user and system split", func(i *Inventory) {
			delete(i.Items[0].Attrs, CPUAttrUserCores)
			delete(i.Items[0].Attrs, CPUAttrSystemCores)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := validCPUConsumers()
			tc.mutate(&inv)
			if err := inv.ValidateForIngest(now); err != nil {
				t.Fatalf("rejected: %v", err)
			}
		})
	}
}

func TestIngestFutureWindowIsTyped(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 30, 0, time.UTC)
	inv := validCPUConsumers()
	inv.Attrs[AttrWindowStart] = now.Add(time.Hour).Format(time.RFC3339)
	inv.Attrs[AttrWindowEnd] = now.Add(time.Hour + 30*time.Second).Format(time.RFC3339)
	if err := inv.ValidateForIngest(now); !errors.Is(err, ErrMeasurementFromFuture) {
		t.Fatalf("err = %v, want ErrMeasurementFromFuture", err)
	}
}

// Declarative inventories carry no window: their reported_at is not
// checked against the hub clock by ValidateForIngest.
func TestIngestLimitsLeaveDeclarativeInventoriesAlone(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 30, 0, time.UTC)
	inv := Inventory{HostID: "01J8X0000000000000000000", Kind: InventoryShare, ReportedAt: now.Add(48 * time.Hour), Schema: 1,
		Items: []InventoryItem{{ID: strings.Repeat("s", 600), Name: "share"}}}
	if err := inv.ValidateForIngest(now); err != nil {
		t.Fatalf("declarative inventory rejected: %v", err)
	}
}

func TestParseCPUCores(t *testing.T) {
	for raw, want := range map[string]bool{
		"0": true, "0.000": true, "3.500": true, "64": true,
		"64.001": false, "NaN": false, "nan": false, "Inf": false, "+Inf": false, "-Inf": false,
		"1e300": false, "-1": false, "": false, "1,5": false,
	} {
		if _, ok := ParseCPUCores(raw, 64); ok != want {
			t.Errorf("ParseCPUCores(%q) ok = %v, want %v", raw, ok, want)
		}
	}
}
