package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartProfilingIsOffWithoutDirectory(t *testing.T) {
	p, err := startProfiling("")
	if err != nil {
		t.Fatalf("startProfiling(\"\") error = %v", err)
	}
	if p != nil {
		t.Fatal("profiling must be off unless a directory is configured")
	}
	// Stop on a disabled profiler is a no-op so callers need no branch.
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop on disabled profiler error = %v", err)
	}
}

func TestStartProfilingWritesCPUHeapAndMemoryReport(t *testing.T) {
	dir := t.TempDir()
	p, err := startProfiling(dir)
	if err != nil {
		t.Fatalf("startProfiling error = %v", err)
	}
	if p == nil {
		t.Fatal("profiling must be on when a directory is configured")
	}
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop error = %v", err)
	}

	for _, name := range []string{"cpu.pprof", "heap.pprof", "memory.txt"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("expected %s: %v", name, err)
		}
		if info.Size() == 0 {
			t.Fatalf("%s is empty", name)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s mode = %v, want no group/other access", name, info.Mode().Perm())
		}
	}
	report, err := os.ReadFile(filepath.Join(dir, "memory.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"go_heap_inuse_bytes", "go_sys_bytes", "VmRSS", "RssAnon"} {
		if !strings.Contains(string(report), field) {
			t.Fatalf("memory report lacks %s:\n%s", field, report)
		}
	}
}

func TestStartProfilingRejectsMissingDirectory(t *testing.T) {
	if _, err := startProfiling(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected an error for a directory that does not exist")
	}
}
