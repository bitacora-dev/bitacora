// Package hwmon reads Linux hwmon temperature and fan inputs.
package hwmon

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Temperature is one readable tempN_input entry. Chip and Label come from
// hwmon's device-provided names; Input is retained for a stable fallback when
// a driver does not provide a tempN_label file. Device is the name of the
// kernel device behind the hwmon directory (for example "nvme0" or
// "nct6775.656"), which tells apart two chips that share a driver name.
type Temperature struct {
	Chip   string
	Label  string
	Input  string
	Device string
	MilliC int64
}

// Fan is one readable fanN_input entry, in revolutions per minute exactly as
// the driver reports it. A reading of 0 is a stopped fan the sensor reports,
// not an absent one: absent or unreadable inputs are not returned at all.
type Fan struct {
	Chip   string
	Label  string
	Input  string
	Device string
	RPM    int64
}

// reading is one tempN_input or fanN_input value with its identity.
type reading struct {
	chip, label, input, device string
	value                      int64
}

// ReadTemperatures reads every readable hwmon tempN_input beneath root. Its
// directory-then-filename ordering is intentional: the black box uses it to
// preserve the order of its fixed-size sensor array between samples.
func ReadTemperatures(root string) ([]Temperature, error) {
	readings, err := readInputs(root, "temp")
	if err != nil {
		return nil, err
	}
	temperatures := make([]Temperature, 0, len(readings))
	for _, r := range readings {
		temperatures = append(temperatures, Temperature{Chip: r.chip, Label: r.label, Input: r.input, Device: r.device, MilliC: r.value})
	}
	return temperatures, nil
}

// ReadTemperatureValues returns the same values as ReadTemperatures, in the
// same order, without the identity: no name, label or device link is read.
// The black box samples temperatures every second and keeps only the values,
// so reading the identity there tripled the sysfs reads per sensor for
// nothing (ADR-0024 investigation).
func ReadTemperatureValues(root string) ([]int64, error) {
	readings, err := walkInputs(root, "temp", false)
	if err != nil {
		return nil, err
	}
	values := make([]int64, 0, len(readings))
	for _, r := range readings {
		values = append(values, r.value)
	}
	return values, nil
}

// ReadFans reads every readable hwmon fanN_input beneath root, in the same
// directory-then-filename order as ReadTemperatures.
func ReadFans(root string) ([]Fan, error) {
	readings, err := readInputs(root, "fan")
	if err != nil {
		return nil, err
	}
	fans := make([]Fan, 0, len(readings))
	for _, r := range readings {
		fans = append(fans, Fan{Chip: r.chip, Label: r.label, Input: r.input, Device: r.device, RPM: r.value})
	}
	return fans, nil
}

// readInputs walks root/*/<kind>N_input. A device directory or input that
// cannot be read is skipped instead of failing the whole walk: one broken
// driver must not hide every other sensor.
func readInputs(root, kind string) ([]reading, error) {
	return walkInputs(root, kind, true)
}

// walkInputs is readInputs with the identity optional: withIdentity=false
// reads only the input values, leaving chip, label, input and device empty.
func walkInputs(root, kind string, withIdentity bool) ([]reading, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}

	dirs := make([]string, 0, len(entries))
	for _, entry := range entries {
		dirs = append(dirs, entry.Name())
	}
	sort.Strings(dirs)

	var readings []reading
	for _, dir := range dirs {
		devicePath := filepath.Join(root, dir)
		files, err := os.ReadDir(devicePath)
		if err != nil {
			continue
		}

		inputs := make([]string, 0, len(files))
		for _, file := range files {
			if isInput(file.Name(), kind) {
				inputs = append(inputs, file.Name())
			}
		}
		if len(inputs) == 0 {
			continue
		}
		sort.Strings(inputs)

		var chip, device string
		if withIdentity {
			chip = readTrimmed(filepath.Join(devicePath, "name"))
			device = deviceName(devicePath)
		}
		for _, input := range inputs {
			value, err := readInt(filepath.Join(devicePath, input))
			if err != nil {
				continue
			}
			if !withIdentity {
				readings = append(readings, reading{value: value})
				continue
			}
			base := strings.TrimSuffix(input, "_input")
			readings = append(readings, reading{
				chip:   chip,
				label:  readTrimmed(filepath.Join(devicePath, base+"_label")),
				input:  base,
				device: device,
				value:  value,
			})
		}
	}
	return readings, nil
}

// isInput reports whether name is <kind>N_input with N a decimal index, so
// "fan1_input" matches "fan" but "fan1_target" or "fanless_input" do not.
func isInput(name, kind string) bool {
	index, ok := strings.CutPrefix(name, kind)
	if !ok {
		return false
	}
	index, ok = strings.CutSuffix(index, "_input")
	if !ok || index == "" {
		return false
	}
	for _, r := range index {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// deviceName returns the last element of the hwmon directory's "device"
// link, or "" when the chip is virtual and has none. Only the link itself is
// read; the target is never resolved or opened.
func deviceName(devicePath string) string {
	target, err := os.Readlink(filepath.Join(devicePath, "device"))
	if err != nil {
		return ""
	}
	name := filepath.Base(target)
	if name == "." || name == string(filepath.Separator) {
		return ""
	}
	return name
}

func readTrimmed(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func readInt(path string) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
}
