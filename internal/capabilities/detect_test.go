package capabilities

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/collector"
)

// fakeRoot builds a Config rooted at a temp directory, with every
// production path preserved (so the "root" join logic under test matches
// DefaultConfig), and creates the given files/dirs beneath it.
func fakeRoot(t *testing.T, files map[string]string, dirs []string) Config {
	t.Helper()
	root := t.TempDir()

	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	for path, content := range files {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", path, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	cfg := DefaultConfig
	cfg.Root = root
	return cfg
}

func TestDetect_AllCapabilitiesUnavailableOnEmptyRoot(t *testing.T) {
	cfg := fakeRoot(t, nil, nil)

	m := Detect(cfg, "01HOST", "myhost", "0.1.0", time.Unix(0, 0).UTC())

	for _, cap := range All {
		status, ok := m.Capabilities[cap]
		if !ok {
			t.Fatalf("manifest missing capability %q", cap)
		}
		if cap == PublicExposed {
			continue // operator-declared, defaults to false either way
		}
		if status.Available {
			t.Errorf("expected %q to be unavailable on an empty root, got %+v", cap, status)
		}
		if status.Reason == "" {
			t.Errorf("expected %q to carry a reason when unavailable", cap)
		}
	}
}

func TestDetect_DetectsPresentCapabilities(t *testing.T) {
	cfg := fakeRoot(t,
		map[string]string{
			"/var/lib/dpkg/status":         "",
			"/proc/mdstat":                 "Personalities : [raid1]\nmd0 : active raid1 sda1[0] sdb1[1]\n",
			"/proc/sys/kernel/osrelease":   "6.8.0-45-generic\n",
			"/etc/os-release":              "ID=ubuntu\nVERSION_ID=\"24.04\"\n",
			"/sys/class/hwmon/hwmon0/name": "coretemp\n",
		},
		[]string{
			"/run/systemd/system",
			"/var/log/journal",
			"/sys/fs/selinux",
		},
	)

	m := Detect(cfg, "01HOST", "myhost", "0.1.0", time.Unix(0, 0).UTC())

	cases := map[collector.Capability]bool{
		InitSystemd:     true,
		LogsJournald:    true,
		PkgApt:          true,
		StorageMdraid:   true,
		HwHwmon:         true,
		SecSelinux:      true,
		PkgDnf:          false,
		ContainerDocker: false,
	}
	for cap, want := range cases {
		got := m.Capabilities[cap].Available
		if got != want {
			t.Errorf("capability %q: got available=%v, want %v (%+v)", cap, got, want, m.Capabilities[cap])
		}
	}

	if m.OS.Kernel != "6.8.0-45-generic" {
		t.Errorf("expected kernel to be parsed, got %q", m.OS.Kernel)
	}
	if m.OS.Distro != "ubuntu" || m.OS.Version != "24.04" {
		t.Errorf("expected distro/version to be parsed, got %q/%q", m.OS.Distro, m.OS.Version)
	}
	if got := m.Capabilities[StorageMdraid].Detail; got != "md0" {
		t.Errorf("expected mdraid detail to list the device, got %q", got)
	}
}

func TestDetect_DetectsAlmaLinuxDNFAndSELinuxMode(t *testing.T) {
	cfg := fakeRoot(t,
		map[string]string{
			"/etc/os-release":            "ID=almalinux\nVERSION_ID=\"9.4\"\n",
			"/sys/fs/selinux/enforce":    "1\n",
			"/proc/sys/kernel/osrelease": "5.14.0-427.el9.x86_64\n",
		},
		[]string{
			"/run/systemd/system",
			"/run/systemd/journal",
			"/var/lib/rpm",
			"/sys/fs/selinux",
		},
	)

	m := Detect(cfg, "01HOST", "alma", "0.1.0", time.Unix(0, 0).UTC())

	if !m.Capabilities[PkgDnf].Available {
		t.Fatalf("expected pkg.dnf to be available, got %+v", m.Capabilities[PkgDnf])
	}
	if got := m.Capabilities[SecSelinux].Detail; got != "enforcing" {
		t.Fatalf("expected SELinux enforcing detail, got %q", got)
	}
	if m.OS.Distro != "almalinux" || m.OS.Version != "9.4" {
		t.Fatalf("expected AlmaLinux OS info, got %+v", m.OS)
	}
}

func TestDetect_DetectsUnRaidSyslogAndArray(t *testing.T) {
	cfg := fakeRoot(t,
		map[string]string{
			"/var/log/syslog": "Aug 29 tower emhttpd: array started\n",
			"/proc/mdcmd":     "mdState=STARTED\n",
			"/etc/os-release": "ID=unraid\nVERSION_ID=\"6.12\"\n",
		},
		nil,
	)

	m := Detect(cfg, "01HOST", "tower", "0.1.0", time.Unix(0, 0).UTC())

	if !m.Capabilities[LogsSyslogfile].Available {
		t.Fatalf("expected syslog file capability, got %+v", m.Capabilities[LogsSyslogfile])
	}
	if !m.Capabilities[StorageUnraidArray].Available {
		t.Fatalf("expected UnRaid array capability, got %+v", m.Capabilities[StorageUnraidArray])
	}
	if m.Capabilities[InitSystemd].Available {
		t.Fatalf("expected systemd unavailable on UnRaid fixture")
	}
}

func TestDetect_PublicExposureIsOperatorDeclared(t *testing.T) {
	cfg := fakeRoot(t, nil, nil)
	cfg.PubliclyExposed = true

	m := Detect(cfg, "01HOST", "ovh-vps", "0.1.0", time.Unix(0, 0).UTC())

	status := m.Capabilities[PublicExposed]
	if !status.Available || status.Detail != "operator-declared" {
		t.Fatalf("expected operator-declared public exposure, got %+v", status)
	}
}

func TestDetect_DegradedListsOnlyKnownImpactfulGaps(t *testing.T) {
	cfg := fakeRoot(t, nil, nil)

	m := Detect(cfg, "01HOST", "myhost", "0.1.0", time.Unix(0, 0).UTC())

	found := map[string]bool{}
	for _, d := range m.Degraded {
		found[d.Capability] = true
		if d.Impact == "" {
			t.Errorf("degraded entry for %q has no impact", d.Capability)
		}
	}
	if !found[string(HwPstore)] {
		t.Error("expected hw.pstore to appear in degraded, it has a documented remedy")
	}
	if found[string(PkgDnf)] {
		t.Error("pkg.dnf missing on a non-RPM host is not a degradation, it shouldn't appear in degraded")
	}
}

func TestManifest_AvailableMapFeedsRegistryResolve(t *testing.T) {
	cfg := fakeRoot(t, nil, []string{"/run/systemd/system"})
	m := Detect(cfg, "01HOST", "myhost", "0.1.0", time.Now())

	available := m.Available()
	if !available[InitSystemd] {
		t.Fatal("expected init.systemd to be available in the reduced map")
	}
	if available[PkgDnf] {
		t.Fatal("expected pkg.dnf to be absent/false in the reduced map")
	}
}

func TestDetect_SurfaceCapabilities(t *testing.T) {
	cfg := fakeRoot(t,
		map[string]string{
			"/etc/samba/smb.conf":     "[global]\nworkgroup = WORKGROUP\n",
			"/etc/exports":            "/srv/nfs 192.168.1.0/24(rw)\n",
			"/etc/nut/ups.conf":       "[apc]\n\tdriver = usbhid-ups\n",
			"/etc/wireguard/wg0.conf": "[Interface]\nPrivateKey = xxx\n",
		},
		[]string{"/var/run/libvirt"},
	)
	if err := os.WriteFile(filepath.Join(cfg.Root, "/var/run/libvirt/libvirt-sock-ro"), nil, 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	m := Detect(cfg, "01HOST", "myhost", "0.1.0", time.Unix(0, 0).UTC())

	for _, cap := range []collector.Capability{ShareSMB, ShareNFS, VMLibvirt, NetWireguard, PowerUPS} {
		if !m.Capabilities[cap].Available {
			t.Errorf("expected %s to be available, got %+v", cap, m.Capabilities[cap])
		}
	}
}

// A host running only the modular libvirt daemons has no libvirt-sock-ro,
// but virtqemud-sock-ro is the same read-only protocol.
func TestDetect_LibvirtDetectedViaModularSocket(t *testing.T) {
	cfg := fakeRoot(t, nil, []string{"/var/run/libvirt"})
	if err := os.WriteFile(filepath.Join(cfg.Root, "/var/run/libvirt/virtqemud-sock-ro"), nil, 0o644); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	m := Detect(cfg, "01HOST", "myhost", "0.1.0", time.Unix(0, 0).UTC())

	if got := m.Capabilities[VMLibvirt]; !got.Available {
		t.Errorf("expected %s to be available via the modular socket, got %+v", VMLibvirt, got)
	}
}

func TestDetect_SurfaceCapabilitiesAbsent(t *testing.T) {
	cfg := fakeRoot(t, nil, nil)
	m := Detect(cfg, "01HOST", "myhost", "0.1.0", time.Unix(0, 0).UTC())

	for _, cap := range []collector.Capability{ShareSMB, ShareNFS, VMLibvirt, NetWireguard, PowerUPS} {
		if m.Capabilities[cap].Available {
			t.Errorf("expected %s to be unavailable on a bare host, got %+v", cap, m.Capabilities[cap])
		}
	}
}

func TestDetect_WireguardDetectedViaKernelModuleAlone(t *testing.T) {
	cfg := fakeRoot(t, nil, nil)
	if err := os.MkdirAll(filepath.Join(cfg.Root, "/sys/module/wireguard"), 0o755); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	m := Detect(cfg, "01HOST", "myhost", "0.1.0", time.Unix(0, 0).UTC())
	if !m.Capabilities[NetWireguard].Available {
		t.Fatal("expected the loaded kernel module alone to be enough, without any /etc/wireguard/*.conf")
	}
}

func TestDetect_SystemdBusNeedsSystemdAndTheBusSocket(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		dirs  []string
		want  bool
	}{
		{"systemd and bus", map[string]string{"/run/dbus/system_bus_socket": ""}, []string{"/run/systemd/system"}, true},
		{"systemd without bus", nil, []string{"/run/systemd/system"}, false},
		{"bus without systemd", map[string]string{"/run/dbus/system_bus_socket": ""}, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := Detect(fakeRoot(t, tc.files, tc.dirs), "01HOST", "myhost", "0.1.0", time.Unix(0, 0).UTC())
			status := m.Capabilities[InitSystemdBus]
			if status.Available != tc.want {
				t.Fatalf("init.systemd_bus: got %+v, want available=%v", status, tc.want)
			}
			if !status.Available && status.Reason == "" {
				t.Fatal("an unavailable capability must say why")
			}
		})
	}
}
