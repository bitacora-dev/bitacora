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
