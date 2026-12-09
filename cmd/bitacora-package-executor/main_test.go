package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestUnitProcessesListsTheOtherProcessesOfTheOwnCgroup(t *testing.T) {
	root := t.TempDir()
	selfCgroup := filepath.Join(root, "self-cgroup")
	if err := os.WriteFile(selfCgroup, []byte("0::/system.slice/bitacora-package-executor.service\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unitDir := filepath.Join(root, "sys", "system.slice", "bitacora-package-executor.service")
	if err := os.MkdirAll(unitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// dpkg is started by apt-get in a process group of its own, so after a
	// timeout it is only reachable as a member of the unit's cgroup.
	if err := os.WriteFile(filepath.Join(unitDir, "cgroup.procs"), []byte("100\n4242\n4300\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := unitProcesses(selfCgroup, filepath.Join(root, "sys"), 100)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{4242, 4300}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unitProcesses = %v, want %v", got, want)
	}
}

func TestUnitProcessesRequiresTheUnifiedHierarchy(t *testing.T) {
	selfCgroup := filepath.Join(t.TempDir(), "self-cgroup")
	if err := os.WriteFile(selfCgroup, []byte("12:pids:/system.slice/x.service\n1:name=systemd:/system.slice/x.service\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := unitProcesses(selfCgroup, t.TempDir(), 1); err == nil {
		t.Fatal("unitProcesses on a legacy hierarchy = nil error, want an error")
	}
}

func TestUnitProcessesRejectsSharedCgroups(t *testing.T) {
	for _, tc := range []struct {
		name, cgroup string
	}{
		{"root", "0::/\n"},
		{"user session", "0::/user.slice/user-1000.slice/session-4.scope\n"},
		{"container", "0::/system.slice/docker-abc.scope\n"},
		{"service prefix", "0::/system.slice/not-bitacora-package-executor.service\n"},
		{"nested scope", "0::/system.slice/bitacora-package-executor.service/other.scope\n"},
		{"relative path", "0::system.slice/bitacora-package-executor.service\n"},
		{"unclean path", "0::/system.slice/other/../bitacora-package-executor.service\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			selfCgroup := filepath.Join(root, "self-cgroup")
			if err := os.WriteFile(selfCgroup, []byte(tc.cgroup), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := unitProcesses(selfCgroup, root, 1); !errors.Is(err, errSharedCgroup) {
				t.Fatalf("unitProcesses = %v, want shared cgroup error", err)
			}
		})
	}
}
