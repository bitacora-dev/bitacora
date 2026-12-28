package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
)

// profiler is the agent's opt-in, local-only profiling hook (ADR-0024).
//
// It exists so the resource budget can be investigated with real profiles
// instead of guesses, and it is shaped to stay inside ADR-0012:
//   - it is off unless the operator passes -profile-dir;
//   - it opens no network listener (net/http/pprof is never linked);
//   - it executes nothing and derives no action from what it records;
//   - it only writes into the directory the operator named, which on a
//     packaged install must be under /var/lib/bitacora, the one directory
//     the unit's ReadWritePaths lets the daemon write.
//
// The CPU profile covers the whole life of the process; the heap profile
// and the memory report are written once, at shutdown, so they describe the
// steady state the process reached rather than its start-up.
type profiler struct {
	dir string
	cpu *os.File
}

// startProfiling starts the CPU profile in dir. An empty dir disables
// profiling and returns a nil profiler, whose Stop is a no-op.
func startProfiling(dir string) (*profiler, error) {
	if dir == "" {
		return nil, nil
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("profile directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("profile directory %s is not a directory", dir)
	}
	cpu, err := createPrivate(filepath.Join(dir, "cpu.pprof"))
	if err != nil {
		return nil, err
	}
	if err := pprof.StartCPUProfile(cpu); err != nil {
		_ = cpu.Close()
		return nil, fmt.Errorf("starting CPU profile: %w", err)
	}
	return &profiler{dir: dir, cpu: cpu}, nil
}

// Stop ends the CPU profile and writes heap.pprof and memory.txt.
func (p *profiler) Stop() error {
	if p == nil {
		return nil
	}
	pprof.StopCPUProfile()
	errs := []error{p.cpu.Close()}

	// A GC first makes the heap profile reflect live memory, not garbage
	// that happened to be waiting for the next cycle.
	runtime.GC()
	errs = append(errs, writePrivate(filepath.Join(p.dir, "heap.pprof"), func(f *os.File) error {
		return pprof.Lookup("heap").WriteTo(f, 0)
	}))
	errs = append(errs, writePrivate(filepath.Join(p.dir, "memory.txt"), func(f *os.File) error {
		_, err := f.Write(memoryReport())
		return err
	}))
	return errors.Join(errs...)
}

// memoryReport separates the Go heap from everything else in the RSS: the
// Go runtime's own view (heap, stacks, runtime metadata, memory returned to
// the OS but not yet reclaimed) next to the kernel's (/proc/self/status and
// smaps_rollup). What is in RSS but not in go_sys_bytes is native memory —
// libsystemd's journal mmaps, the blackbox mmap, C allocations — or file
// pages of the binary itself.
func memoryReport() []byte {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	var b bytes.Buffer
	fmt.Fprintf(&b, "go_heap_alloc_bytes %d\n", ms.HeapAlloc)
	fmt.Fprintf(&b, "go_heap_inuse_bytes %d\n", ms.HeapInuse)
	fmt.Fprintf(&b, "go_heap_idle_bytes %d\n", ms.HeapIdle)
	fmt.Fprintf(&b, "go_heap_released_bytes %d\n", ms.HeapReleased)
	fmt.Fprintf(&b, "go_stack_inuse_bytes %d\n", ms.StackInuse)
	fmt.Fprintf(&b, "go_runtime_meta_bytes %d\n", ms.MSpanSys+ms.MCacheSys+ms.BuckHashSys+ms.GCSys+ms.OtherSys)
	fmt.Fprintf(&b, "go_sys_bytes %d\n", ms.Sys)
	fmt.Fprintf(&b, "go_num_gc %d\n", ms.NumGC)
	fmt.Fprintf(&b, "go_total_alloc_bytes %d\n", ms.TotalAlloc)
	fmt.Fprintf(&b, "go_goroutines %d\n", runtime.NumGoroutine())
	appendProcFields(&b, "/proc/self/status", "Vm", "Rss", "Threads")
	appendProcFields(&b, "/proc/self/smaps_rollup", "Rss", "Pss", "Anonymous", "Private")
	return b.Bytes()
}

// appendProcFields copies the lines of path that start with any prefix.
// A missing file (non-Linux, restricted /proc) is noted, not fatal.
func appendProcFields(b *bytes.Buffer, path string, prefixes ...string) {
	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintf(b, "# %s unavailable: %v\n", path, err)
		return
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		for _, prefix := range prefixes {
			if strings.HasPrefix(line, prefix) {
				b.WriteString(strings.Join(strings.Fields(line), " "))
				b.WriteByte('\n')
				break
			}
		}
	}
}

func createPrivate(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
}

func writePrivate(path string, write func(*os.File) error) error {
	f, err := createPrivate(path)
	if err != nil {
		return err
	}
	if err := write(f); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
