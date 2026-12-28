// Package hwmon emits bounded CPU temperature, fan speed, and board sensor
// metrics from Linux hwmon.
package hwmon

import (
	"context"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/collector"
	sharedhwmon "github.com/bitacora-dev/bitacora/internal/hwmon"
)

const defaultSysRoot = "/sys"

// Metric names. CPUTemperatureMetric keeps its original contract (labels
// chip and sensor) because alert rules already reference it.
const (
	CPUTemperatureMetric    = "bitacora_cpu_temperature_celsius"
	FanSpeedMetric          = "bitacora_fan_speed_rpm"
	SensorTemperatureMetric = "bitacora_hwmon_temperature_celsius"
)

// maxSeries bounds this collector to 128 active series per host, leaving
// ample room inside ADR-0006's 2,000-series host budget. When a host exposes
// more, the series are kept in priority order (see priority) and the tail is
// dropped.
const maxSeries = 128

var cpuChips = map[string]bool{
	"coretemp": true,
	"k10temp":  true,
	"zenpower": true,
}

// priority is the explicit order in which series survive the maxSeries cap.
// Lower is kept first, so the last tier is the first one dropped:
//
//  1. CPU temperatures: the CPU panel and the ADR-0009 example alert depend
//     on them, and a host has a handful.
//  2. Fan speeds: one per header, rarely more than a dozen, and the only
//     source of the fan line.
//  3. Every other temperature (board, chipset, NVMe, NIC, ...): the most
//     numerous family, since every disk and add-in card can bring its own.
type priority int

const (
	priorityCPUTemperature priority = iota
	priorityFan
	prioritySensorTemperature
)

// series is one candidate sample before the cap is applied.
type series struct {
	priority priority
	metric   string
	value    float64
	labels   collector.Labels
}

// Collector reports CPU temperatures, fan speeds, and the remaining hwmon
// temperatures, at most maxSeries series per host.
type Collector struct{ sysRoot string }

// New returns a collector using the host sysfs mount.
func New() *Collector { return &Collector{} }

// Name implements collector.Collector.
func (c *Collector) Name() string { return "hwmon" }

// Requires implements collector.Collector.
func (c *Collector) Requires() []collector.Capability {
	return []collector.Capability{capabilities.HwHwmon}
}

// Init implements collector.Collector.
func (c *Collector) Init(_ context.Context, cfg collector.Config, _ *collector.HostInfo) error {
	c.sysRoot = defaultSysRoot
	if value, ok := cfg["sys_root"].(string); ok && value != "" {
		c.sysRoot = value
	}
	return nil
}

// Collect implements collector.Collector. An absent or unreadable sensor is
// omitted rather than represented as a fabricated zero measurement; a fan the
// driver reads as 0 rpm is reported, because a stopped fan is a fact.
func (c *Collector) Collect(ctx context.Context, sink collector.Sink) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	root := filepath.Join(c.sysRoot, "class", "hwmon")
	var candidates []series
	if temperatures, err := sharedhwmon.ReadTemperatures(root); err == nil {
		for _, temperature := range temperatures {
			candidates = append(candidates, temperatureSeries(temperature))
		}
	}
	if fans, err := sharedhwmon.ReadFans(root); err == nil {
		for _, fan := range fans {
			candidates = append(candidates, series{
				priority: priorityFan,
				metric:   FanSpeedMetric,
				value:    float64(fan.RPM),
				labels:   deviceLabels(fan.Chip, fan.Device, sensorName(fan.Label, fan.Input)),
			})
		}
	}

	for _, s := range capSeries(candidates) {
		sink.Gauge(s.metric, s.value, s.labels)
	}
	return nil
}

func temperatureSeries(temperature sharedhwmon.Temperature) series {
	value := float64(temperature.MilliC) / 1000
	sensor := sensorName(temperature.Label, temperature.Input)
	if cpuChips[temperature.Chip] {
		return series{
			priority: priorityCPUTemperature,
			metric:   CPUTemperatureMetric,
			value:    value,
			labels:   collector.Labels{"chip": temperature.Chip, "sensor": sensor},
		}
	}
	return series{
		priority: prioritySensorTemperature,
		metric:   SensorTemperatureMetric,
		value:    value,
		labels:   deviceLabels(temperature.Chip, temperature.Device, sensor),
	}
}

// deviceLabels identifies a non-CPU sensor. The device label separates two
// chips with the same driver name (two NVMe drives both report "nvme" and
// "Composite"); a virtual chip without a device link simply has none.
func deviceLabels(chip, device, sensor string) collector.Labels {
	labels := collector.Labels{"chip": chip, "sensor": sensor}
	if device != "" {
		labels["device"] = device
	}
	return labels
}

// capSeries orders candidates by priority and stable identity, drops exact
// duplicates (two virtual chips without a device link and the same name), and
// keeps at most maxSeries. Sorting by identity rather than by hwmonN keeps the
// surviving set stable across reboots that renumber the directories.
func capSeries(candidates []series) []series {
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].priority != candidates[j].priority {
			return candidates[i].priority < candidates[j].priority
		}
		return identity(candidates[i]) < identity(candidates[j])
	})
	kept := make([]series, 0, min(len(candidates), maxSeries))
	seen := make(map[string]bool, len(candidates))
	for _, s := range candidates {
		if len(kept) >= maxSeries {
			break
		}
		key := identity(s)
		if seen[key] {
			continue
		}
		seen[key] = true
		kept = append(kept, s)
	}
	return kept
}

func identity(s series) string {
	return s.metric + "\x00" + s.labels["chip"] + "\x00" + s.labels["device"] + "\x00" + s.labels["sensor"]
}

// sensorName prefers the driver's label and falls back to the input name
// ("temp1", "fan2"), normalised to a lower-case, underscore-separated token.
func sensorName(label, input string) string {
	sensor := label
	if sensor == "" {
		sensor = input
	}
	return strings.ToLower(strings.Join(strings.Fields(sensor), "_"))
}

// Close implements collector.Collector.
func (c *Collector) Close() error { return nil }
