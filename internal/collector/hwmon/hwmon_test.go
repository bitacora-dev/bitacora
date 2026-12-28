package hwmon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

type recordingSink struct{ gauges []gaugeCall }
type gaugeCall struct {
	name   string
	value  float64
	labels collector.Labels
}

func (s *recordingSink) Gauge(name string, value float64, labels collector.Labels) {
	s.gauges = append(s.gauges, gaugeCall{name: name, value: value, labels: labels})
}
func (s *recordingSink) named(name string) []gaugeCall {
	var out []gaugeCall
	for _, gauge := range s.gauges {
		if gauge.name == name {
			out = append(out, gauge)
		}
	}
	return out
}
func (*recordingSink) Counter(string, float64, collector.Labels) {}
func (*recordingSink) Event(collector.Event)                     {}
func (*recordingSink) LogLines(string, []collector.LogLine)      {}
func (*recordingSink) Inventory(collector.Inventory)             {}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCollector_EmitsReadableCPUSensorsWithStableLabels(t *testing.T) {
	sysRoot := t.TempDir()
	root := filepath.Join(sysRoot, "class", "hwmon")
	writeFixture(t, filepath.Join(root, "hwmon7", "name"), "coretemp\n")
	writeFixture(t, filepath.Join(root, "hwmon7", "temp1_input"), "59000\n")
	writeFixture(t, filepath.Join(root, "hwmon7", "temp1_label"), "Package id 0\n")
	writeFixture(t, filepath.Join(root, "hwmon7", "temp2_input"), "51000\n")
	writeFixture(t, filepath.Join(root, "hwmon7", "temp2_label"), "Core 0\n")
	writeFixture(t, filepath.Join(root, "hwmon7", "temp3_input"), "not-a-temperature\n")
	writeFixture(t, filepath.Join(root, "hwmon2", "name"), "nvme\n")
	writeFixture(t, filepath.Join(root, "hwmon2", "temp1_input"), "42000\n")

	c := New()
	if err := c.Init(context.Background(), collector.Config{"sys_root": sysRoot}, nil); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	cpuGauges := sink.named(CPUTemperatureMetric)
	if len(cpuGauges) != 2 {
		t.Fatalf("gauges = %#v, want only the two readable CPU sensors", cpuGauges)
	}
	bySensor := map[string]float64{}
	for _, gauge := range cpuGauges {
		if gauge.labels["chip"] != "coretemp" || len(gauge.labels) != 2 {
			t.Fatalf("unexpected gauge = %#v", gauge)
		}
		bySensor[gauge.labels["sensor"]] = gauge.value
	}
	if bySensor["package_id_0"] != 59 || bySensor["core_0"] != 51 {
		t.Fatalf("CPU gauges = %#v", bySensor)
	}
	for _, gauge := range sink.gauges {
		if gauge.labels["chip"] == "hwmon7" {
			t.Fatal("hwmon directory number must not be used as metric identity")
		}
	}
}

func TestCollector_NoHwmonProducesNoMetrics(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{"sys_root": t.TempDir()}, nil); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.gauges) != 0 {
		t.Fatalf("gauges = %#v, want none", sink.gauges)
	}
}

func TestCollector_RespectsContextCancellation(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Collect(ctx, &recordingSink{}); err == nil {
		t.Fatal("Collect must stop for an already-cancelled context")
	}
}

func TestCollector_RequiresHwmonCapability(t *testing.T) {
	got := New().Requires()
	if len(got) != 1 || got[0] != capabilities.HwHwmon {
		t.Fatalf("Requires() = %v, want hw.hwmon", got)
	}
}

func collect(t *testing.T, sysRoot string) *recordingSink {
	t.Helper()
	c := New()
	if err := c.Init(context.Background(), collector.Config{"sys_root": sysRoot}, nil); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	return sink
}

func linkDevice(t *testing.T, hwmonDir, device string) {
	t.Helper()
	if err := os.MkdirAll(hwmonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../"+device, filepath.Join(hwmonDir, "device")); err != nil {
		t.Fatal(err)
	}
}

func TestCollector_EmitsFansWithAndWithoutLabelsIncludingStopped(t *testing.T) {
	sysRoot := t.TempDir()
	board := filepath.Join(sysRoot, "class", "hwmon", "hwmon4")
	writeFixture(t, filepath.Join(board, "name"), "nct6798\n")
	linkDevice(t, board, "nct6775.656")
	writeFixture(t, filepath.Join(board, "fan1_input"), "1180\n")
	writeFixture(t, filepath.Join(board, "fan1_label"), "CPU Fan\n")
	writeFixture(t, filepath.Join(board, "fan2_input"), "0\n")
	writeFixture(t, filepath.Join(board, "fan3_input"), "unreadable\n")

	fans := collect(t, sysRoot).named(FanSpeedMetric)
	if len(fans) != 2 {
		t.Fatalf("fans = %#v, want the labelled fan and the stopped one, not the unreadable one", fans)
	}
	got := map[string]float64{}
	for _, fan := range fans {
		if fan.labels["chip"] != "nct6798" || fan.labels["device"] != "nct6775.656" {
			t.Fatalf("fan identity = %#v", fan.labels)
		}
		got[fan.labels["sensor"]] = fan.value
	}
	if got["cpu_fan"] != 1180 {
		t.Fatalf("labelled fan = %#v, want cpu_fan=1180", got)
	}
	if value, ok := got["fan2"]; !ok || value != 0 {
		t.Fatalf("stopped fan = %#v, want fan2=0 reported as data", got)
	}
}

func TestCollector_HostWithoutFansEmitsNoFanSeries(t *testing.T) {
	sysRoot := t.TempDir()
	cpu := filepath.Join(sysRoot, "class", "hwmon", "hwmon0")
	writeFixture(t, filepath.Join(cpu, "name"), "k10temp\n")
	writeFixture(t, filepath.Join(cpu, "temp1_input"), "48000\n")
	writeFixture(t, filepath.Join(cpu, "temp1_label"), "Tctl\n")

	sink := collect(t, sysRoot)
	if fans := sink.named(FanSpeedMetric); len(fans) != 0 {
		t.Fatalf("fans = %#v, want none on a host without fan inputs", fans)
	}
	if len(sink.named(CPUTemperatureMetric)) != 1 {
		t.Fatalf("gauges = %#v, want the CPU sensor still reported", sink.gauges)
	}
}

func TestCollector_EmitsBoardAndNVMeTemperaturesWithDeviceIdentity(t *testing.T) {
	sysRoot := t.TempDir()
	root := filepath.Join(sysRoot, "class", "hwmon")
	for dir, device := range map[string]string{"hwmon1": "nvme0", "hwmon2": "nvme1"} {
		writeFixture(t, filepath.Join(root, dir, "name"), "nvme\n")
		linkDevice(t, filepath.Join(root, dir), device)
		writeFixture(t, filepath.Join(root, dir, "temp1_input"), "49850\n")
		writeFixture(t, filepath.Join(root, dir, "temp1_label"), "Composite\n")
	}
	writeFixture(t, filepath.Join(root, "hwmon0", "name"), "acpitz\n")
	writeFixture(t, filepath.Join(root, "hwmon0", "temp1_input"), "27800\n")
	writeFixture(t, filepath.Join(root, "hwmon5", "name"), "nct6798\n")
	linkDevice(t, filepath.Join(root, "hwmon5"), "nct6775.656")
	writeFixture(t, filepath.Join(root, "hwmon5", "temp1_input"), "36000\n")
	writeFixture(t, filepath.Join(root, "hwmon5", "temp1_label"), "SYSTIN\n")

	sink := collect(t, sysRoot)
	if cpu := sink.named(CPUTemperatureMetric); len(cpu) != 0 {
		t.Fatalf("non-CPU chips must not be reported as CPU temperatures: %#v", cpu)
	}
	sensors := sink.named(SensorTemperatureMetric)
	got := map[string]float64{}
	for _, gauge := range sensors {
		got[gauge.labels["chip"]+"/"+gauge.labels["device"]+"/"+gauge.labels["sensor"]] = gauge.value
	}
	want := map[string]float64{
		"acpitz//temp1":              27.8,
		"nct6798/nct6775.656/systin": 36,
		"nvme/nvme0/composite":       49.85,
		"nvme/nvme1/composite":       49.85,
	}
	if len(got) != len(want) || len(sensors) != len(want) {
		t.Fatalf("sensor temperatures = %#v, want %#v", got, want)
	}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("sensor temperatures = %#v, want %#v", got, want)
		}
	}
	for _, gauge := range sensors {
		if gauge.labels["chip"] == "acpitz" {
			if _, ok := gauge.labels["device"]; ok {
				t.Fatalf("a virtual chip without a device link must not carry an empty device label: %#v", gauge.labels)
			}
		}
	}
}

func TestCollector_CapKeepsCPUThenFansThenOtherTemperatures(t *testing.T) {
	sysRoot := t.TempDir()
	root := filepath.Join(sysRoot, "class", "hwmon")
	// 100 CPU core sensors, 20 fans, and 40 NVMe/board temperatures: 160
	// candidates for 128 slots. The cap must drop only the last tier.
	cpu := filepath.Join(root, "hwmon9")
	writeFixture(t, filepath.Join(cpu, "name"), "coretemp\n")
	for i := 1; i <= 100; i++ {
		writeFixture(t, filepath.Join(cpu, fmt.Sprintf("temp%d_input", i)), "40000\n")
	}
	board := filepath.Join(root, "hwmon1")
	writeFixture(t, filepath.Join(board, "name"), "nct6798\n")
	linkDevice(t, board, "nct6775.656")
	for i := 1; i <= 20; i++ {
		writeFixture(t, filepath.Join(board, fmt.Sprintf("fan%d_input", i)), "900\n")
	}
	for i := 1; i <= 40; i++ {
		writeFixture(t, filepath.Join(board, fmt.Sprintf("temp%d_input", i)), "35000\n")
	}

	sink := collect(t, sysRoot)
	if len(sink.gauges) != maxSeries {
		t.Fatalf("emitted %d series, want the %d cap", len(sink.gauges), maxSeries)
	}
	cpuCount, fanCount, sensorCount := len(sink.named(CPUTemperatureMetric)), len(sink.named(FanSpeedMetric)), len(sink.named(SensorTemperatureMetric))
	if cpuCount != 100 || fanCount != 20 || sensorCount != 8 {
		t.Fatalf("cpu=%d fans=%d sensors=%d, want 100/20/8: other temperatures are dropped first", cpuCount, fanCount, sensorCount)
	}

	// With more CPU and fan series than slots, fans are the next to go.
	for i := 101; i <= 120; i++ {
		writeFixture(t, filepath.Join(cpu, fmt.Sprintf("temp%d_input", i)), "40000\n")
	}
	sink = collect(t, sysRoot)
	cpuCount, fanCount, sensorCount = len(sink.named(CPUTemperatureMetric)), len(sink.named(FanSpeedMetric)), len(sink.named(SensorTemperatureMetric))
	if cpuCount != 120 || fanCount != 8 || sensorCount != 0 {
		t.Fatalf("cpu=%d fans=%d sensors=%d, want 120/8/0", cpuCount, fanCount, sensorCount)
	}
}

func TestCollector_CapSelectionIsStableAcrossHwmonRenumbering(t *testing.T) {
	build := func(boardDir, nvmeDir string) map[string]bool {
		sysRoot := t.TempDir()
		root := filepath.Join(sysRoot, "class", "hwmon")
		cpu := filepath.Join(root, "hwmon0")
		writeFixture(t, filepath.Join(cpu, "name"), "coretemp\n")
		for i := 1; i <= 120; i++ {
			writeFixture(t, filepath.Join(cpu, fmt.Sprintf("temp%d_input", i)), "40000\n")
		}
		writeFixture(t, filepath.Join(root, boardDir, "name"), "nct6798\n")
		linkDevice(t, filepath.Join(root, boardDir), "nct6775.656")
		for i := 1; i <= 6; i++ {
			writeFixture(t, filepath.Join(root, boardDir, fmt.Sprintf("temp%d_input", i)), "35000\n")
		}
		writeFixture(t, filepath.Join(root, nvmeDir, "name"), "nvme\n")
		linkDevice(t, filepath.Join(root, nvmeDir), "nvme0")
		for i := 1; i <= 6; i++ {
			writeFixture(t, filepath.Join(root, nvmeDir, fmt.Sprintf("temp%d_input", i)), "45000\n")
		}
		kept := map[string]bool{}
		for _, gauge := range collect(t, sysRoot).named(SensorTemperatureMetric) {
			kept[gauge.labels["chip"]+"/"+gauge.labels["sensor"]] = true
		}
		return kept
	}
	first, second := build("hwmon1", "hwmon2"), build("hwmon2", "hwmon1")
	if len(first) != 8 || fmt.Sprint(first) != fmt.Sprint(second) {
		t.Fatalf("kept series changed with hwmon numbering: %v vs %v", first, second)
	}
}

func TestCollector_EveryEmittedSeriesPassesSchemaValidation(t *testing.T) {
	sysRoot := t.TempDir()
	root := filepath.Join(sysRoot, "class", "hwmon")
	writeFixture(t, filepath.Join(root, "hwmon3", "name"), "eno1\n")
	linkDevice(t, filepath.Join(root, "hwmon3"), "0000:0d:00.0")
	writeFixture(t, filepath.Join(root, "hwmon3", "temp1_input"), "53000\n")
	writeFixture(t, filepath.Join(root, "hwmon3", "temp1_label"), "PHY Temperature\n")
	writeFixture(t, filepath.Join(root, "hwmon4", "name"), "it8792\n")
	linkDevice(t, filepath.Join(root, "hwmon4"), "it87.2608")
	writeFixture(t, filepath.Join(root, "hwmon4", "fan1_input"), "760\n")

	sink := collect(t, sysRoot)
	if len(sink.gauges) != 2 {
		t.Fatalf("gauges = %#v", sink.gauges)
	}
	for _, gauge := range sink.gauges {
		metric := schema.Metric{Name: gauge.name, HostID: "host-a", Labels: gauge.labels, Value: gauge.value, Timestamp: time.Unix(1, 0)}
		if err := metric.Validate(); err != nil {
			t.Fatalf("%s rejected by ADR-0006 validation: %v", gauge.name, err)
		}
	}
}
