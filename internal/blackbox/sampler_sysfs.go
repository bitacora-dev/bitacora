package blackbox

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bitacora-dev/bitacora/internal/hwmon"
)

// sampleCPUFreqAndThrottle reads each logical CPU's current scaling
// frequency and thermal-throttle event count from sysfs, indexed to match
// s.cpuIDs (set by sampleCPU) so CPUFreqMHz[i] and ThrottledMask bit i
// describe the same logical CPU as CPUBusyPct[i].
func (s *Sampler) sampleCPUFreqAndThrottle(out *Sample) {
	if len(s.cpuIDs) == 0 {
		return
	}

	curThrottle := s.curThrottle
	if curThrottle == nil {
		curThrottle = make(map[int64]uint64, len(s.cpuIDs))
	}
	clear(curThrottle)

	for i, id := range s.cpuIDs {
		paths := s.cpuSysfsPaths(id)

		if khz, err := s.readUint(paths.freq); err == nil {
			out.CPUFreqMHz[i] = uint32(khz / 1000)
		}

		if count, err := s.readUint(paths.throttle); err == nil {
			curThrottle[id] = count
			if prev, ok := s.prevThrottle[id]; ok && count > prev {
				out.ThrottledMask |= 1 << uint(i)
			}
		}
	}

	s.prevThrottle, s.curThrottle = curThrottle, s.prevThrottle
}

// cpuPaths are the sysfs files sampleCPUFreqAndThrottle reads for one
// logical CPU, built once per CPU instead of once per sample.
type cpuPaths struct{ freq, throttle string }

func (s *Sampler) cpuSysfsPaths(id int64) cpuPaths {
	if p, ok := s.cpuPaths[id]; ok {
		return p
	}
	if s.cpuPaths == nil {
		s.cpuPaths = map[int64]cpuPaths{}
	}
	base := filepath.Join(s.SysRoot, "devices", "system", "cpu", "cpu"+strconv.FormatInt(id, 10))
	p := cpuPaths{
		freq:     filepath.Join(base, "cpufreq", "scaling_cur_freq"),
		throttle: filepath.Join(base, "thermal_throttle", "core_throttle_count"),
	}
	s.cpuPaths[id] = p
	return p
}

// readUint reads an unsigned decimal sysfs attribute through the file cache.
func (s *Sampler) readUint(path string) (uint64, error) {
	raw, err := s.files.read(path)
	if err != nil {
		return 0, err
	}
	v, ok := parseDecimal(bytes.TrimSpace(raw))
	if !ok {
		return 0, errNotDecimal
	}
	return v, nil
}

var errNotDecimal = errors.New("not an unsigned decimal value")

// sampleSensors reads every hwmon temp*_input file under /sys/class/hwmon,
// in a stable (directory-then-filename) order — hwmon numbering isn't
// guaranteed stable across reboots, but within one recording session it's
// at least consistent sample to sample, which is what matters for the
// black box's own trend data. See sensorLayout for how the list of inputs
// is kept between samples.
func (s *Sampler) sampleSensors(out *Sample) {
	root := filepath.Join(s.SysRoot, "class", "hwmon")
	inputs, err := s.sensors.inputs(root)
	if err != nil {
		return
	}

	failed := false
	for _, path := range inputs {
		if out.NumSensors >= MaxSensors {
			break
		}
		raw, err := s.files.read(path)
		if err != nil {
			failed = true
			continue // an unreadable input is skipped, as the directory walk did
		}
		milliC, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
		if err != nil {
			failed = true
			continue
		}
		out.SensorTempMilliC[out.NumSensors] = int32(milliC)
		out.NumSensors++
	}
	if failed {
		// A sensor that cannot be read may be one whose device went away:
		// walk the directories again on the next sample.
		s.sensors.invalidate()
	}
}

// sensorLayout is the ordered list of hwmon temperature inputs, discovered
// by walking /sys/class/hwmon and kept between samples.
//
// Listing every hwmon device directory each second (a coretemp directory
// alone holds a hundred entries on a many-core host) cost more than reading
// the sensors themselves. The walk is redone whenever the set of hwmon
// devices changes — that list, a handful of entries, is still read every
// sample, so a device that appears or disappears is seen on the next sample
// — whenever an input fails to read, and at least every sensorRewalkEvery
// samples, which bounds how long an input added to a device that is already
// registered (hwmon drivers create their inputs when they register, so this
// is a corner case) goes unseen. Every known input is still read every
// second, in the same order, as ADR-0011 requires ("temperaturas de todos
// los sensores hwmon").
type sensorLayout struct {
	valid   bool
	age     int      // samples served since the last walk
	devices []string // sorted names of the hwmon device directories
	paths   []string // temperature inputs in directory-then-filename order
}

// sensorRewalkEvery is the longest, in samples, the layout is reused.
const sensorRewalkEvery = 60

func (l *sensorLayout) invalidate() { l.valid = false }

func (l *sensorLayout) inputs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		l.invalidate()
		return nil, err
	}
	if l.valid && l.age < sensorRewalkEvery && len(entries) == len(l.devices) {
		same := true
		for i, e := range entries { // os.ReadDir sorts by name
			if e.Name() != l.devices[i] {
				same = false
				break
			}
		}
		if same {
			l.age++
			return l.paths, nil
		}
	}
	paths, err := hwmon.TemperatureInputPaths(root)
	if err != nil {
		l.invalidate()
		return nil, err
	}
	l.devices = l.devices[:0]
	for _, e := range entries {
		l.devices = append(l.devices, e.Name())
	}
	l.paths = paths
	l.valid = true
	l.age = 1
	return paths, nil
}

// sampleEDAC reads ECC error counters from every memory controller under
// /sys/devices/system/edac/mc, summed, and reports the delta since the
// previous sample.
func (s *Sampler) sampleEDAC(out *Sample) {
	mcRoot := filepath.Join(s.SysRoot, "devices", "system", "edac", "mc")
	entries, err := os.ReadDir(mcRoot)
	if err != nil {
		return
	}

	var ce, ue uint64
	found := false
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "mc") {
			continue
		}
		mcPath := filepath.Join(mcRoot, e.Name())
		if v, err := readUintFile(filepath.Join(mcPath, "ce_count")); err == nil {
			ce += v
			found = true
		}
		if v, err := readUintFile(filepath.Join(mcPath, "ue_count")); err == nil {
			ue += v
			found = true
		}
	}
	if !found {
		return
	}

	if !s.prevAt.IsZero() {
		out.EDACCorrectableDelta = deltaUint64(s.prevEDACCe, ce)
		out.EDACUncorrectableDelta = deltaUint64(s.prevEDACUe, ue)
	}
	s.prevEDACCe = ce
	s.prevEDACUe = ue
}

func deltaUint64(prev, cur uint64) uint64 {
	if cur < prev {
		return 0 // counter reset (module reload, reboot) — never a negative delta
	}
	return cur - prev
}

func readUintFile(path string) (uint64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
}

func readIntFile(path string) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
}
