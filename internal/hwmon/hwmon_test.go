package hwmon

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func linkDevice(t *testing.T, hwmonDir, target string) {
	t.Helper()
	if err := os.MkdirAll(hwmonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(hwmonDir, "device")); err != nil {
		t.Fatal(err)
	}
}

func TestReadFans_ReportsLabelledUnlabelledAndStoppedFans(t *testing.T) {
	root := t.TempDir()
	board := filepath.Join(root, "hwmon3")
	writeFile(t, filepath.Join(board, "name"), "nct6798\n")
	linkDevice(t, board, "../../../nct6775.656")
	writeFile(t, filepath.Join(board, "fan1_input"), "1180\n")
	writeFile(t, filepath.Join(board, "fan1_label"), "CPU Fan\n")
	writeFile(t, filepath.Join(board, "fan2_input"), "0\n")
	writeFile(t, filepath.Join(board, "fan3_input"), "garbage\n")
	writeFile(t, filepath.Join(board, "fan1_target"), "1200\n")
	writeFile(t, filepath.Join(board, "temp1_input"), "41000\n")

	fans, err := ReadFans(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []Fan{
		{Chip: "nct6798", Label: "CPU Fan", Input: "fan1", Device: "nct6775.656", RPM: 1180},
		{Chip: "nct6798", Label: "", Input: "fan2", Device: "nct6775.656", RPM: 0},
	}
	if !reflect.DeepEqual(fans, want) {
		t.Fatalf("ReadFans = %#v, want %#v", fans, want)
	}
}

func TestReadTemperatures_CarriesDeviceToTellApartSameDriverChips(t *testing.T) {
	root := t.TempDir()
	for dir, device := range map[string]string{"hwmon1": "nvme0", "hwmon2": "nvme1"} {
		path := filepath.Join(root, dir)
		writeFile(t, filepath.Join(path, "name"), "nvme\n")
		linkDevice(t, path, "../../../"+device)
		writeFile(t, filepath.Join(path, "temp1_input"), "49850\n")
		writeFile(t, filepath.Join(path, "temp1_label"), "Composite\n")
	}
	virtual := filepath.Join(root, "hwmon0")
	writeFile(t, filepath.Join(virtual, "name"), "acpitz\n")
	writeFile(t, filepath.Join(virtual, "temp1_input"), "27800\n")

	temperatures, err := ReadTemperatures(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []Temperature{
		{Chip: "acpitz", Input: "temp1", MilliC: 27800},
		{Chip: "nvme", Label: "Composite", Input: "temp1", Device: "nvme0", MilliC: 49850},
		{Chip: "nvme", Label: "Composite", Input: "temp1", Device: "nvme1", MilliC: 49850},
	}
	if !reflect.DeepEqual(temperatures, want) {
		t.Fatalf("ReadTemperatures = %#v, want %#v", temperatures, want)
	}
}

func TestReadFans_NoFanInputsReturnsNone(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "hwmon0", "name"), "coretemp\n")
	writeFile(t, filepath.Join(root, "hwmon0", "temp1_input"), "41000\n")

	fans, err := ReadFans(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(fans) != 0 {
		t.Fatalf("ReadFans = %#v, want none", fans)
	}
}

func TestReadFans_MissingRootIsAnError(t *testing.T) {
	if _, err := ReadFans(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("ReadFans must report a missing hwmon class directory")
	}
}

func TestIsInput_RequiresNumericIndex(t *testing.T) {
	cases := map[string]bool{
		"fan1_input":    true,
		"fan12_input":   true,
		"fan_input":     false,
		"fanless_input": false,
		"fan1_target":   false,
		"temp1_input":   false,
	}
	for name, want := range cases {
		if got := isInput(name, "fan"); got != want {
			t.Errorf("isInput(%q, fan) = %v, want %v", name, got, want)
		}
	}
}

// The black box keeps the list of temperature inputs between samples and
// reads the paths itself: reading TemperatureInputPaths in order and skipping
// the inputs that fail must give exactly ReadTemperatures' MilliC, in the
// same order, without reading names, labels or device links.
func TestTemperatureInputPaths_ReadInOrderMatchReadTemperatures(t *testing.T) {
	root := t.TempDir()
	board := filepath.Join(root, "hwmon3")
	writeFile(t, filepath.Join(board, "name"), "nct6798\n")
	linkDevice(t, board, "../../../nct6775.656")
	writeFile(t, filepath.Join(board, "temp10_input"), "52000\n")
	writeFile(t, filepath.Join(board, "temp2_input"), "41000\n")
	writeFile(t, filepath.Join(board, "temp2_label"), "SYSTIN\n")
	writeFile(t, filepath.Join(board, "temp3_input"), "garbage\n")
	writeFile(t, filepath.Join(board, "fan1_input"), "1180\n")
	nvme := filepath.Join(root, "hwmon1")
	writeFile(t, filepath.Join(nvme, "name"), "nvme\n")
	writeFile(t, filepath.Join(nvme, "temp1_input"), "-5000\n")
	writeFile(t, filepath.Join(root, "hwmon9", "name"), "fanonly\n")

	temperatures, err := ReadTemperatures(root)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]int64, 0, len(temperatures))
	for _, temperature := range temperatures {
		want = append(want, temperature.MilliC)
	}
	paths, err := TemperatureInputPaths(root)
	if err != nil {
		t.Fatal(err)
	}
	wantPaths := []string{
		filepath.Join(nvme, "temp1_input"),
		filepath.Join(board, "temp10_input"),
		filepath.Join(board, "temp2_input"),
		filepath.Join(board, "temp3_input"),
	}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Fatalf("TemperatureInputPaths = %v, want %v", paths, wantPaths)
	}
	var got []int64
	for _, path := range paths {
		if value, err := readInt(path); err == nil {
			got = append(got, value)
		}
	}
	if !reflect.DeepEqual(got, want) || len(got) != 3 {
		t.Fatalf("values read from TemperatureInputPaths = %v, want %v (3 readable inputs)", got, want)
	}
}

func TestTemperatureInputPaths_MissingRootIsAnError(t *testing.T) {
	if _, err := TemperatureInputPaths(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected an error for a missing root")
	}
}

// BenchmarkHostTemperatures measures the readers on the real /sys of the
// machine running the benchmark; it is skipped where there is no hwmon.
func BenchmarkHostTemperatures(b *testing.B) {
	const root = "/sys/class/hwmon"
	if _, err := os.Stat(root); err != nil {
		b.Skip("no /sys/class/hwmon")
	}
	b.Run("ReadTemperatures", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = ReadTemperatures(root)
		}
	})
	b.Run("TemperatureInputPaths", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = TemperatureInputPaths(root)
		}
	})
}
