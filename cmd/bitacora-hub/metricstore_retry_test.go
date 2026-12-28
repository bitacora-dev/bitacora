package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/metricstore"
)

func TestOpenMetricStoreWithRetry(t *testing.T) {
	const retention = time.Hour
	t.Run("lock released within wait", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "raw")
		held, err := metricstore.Open(dir, retention)
		if err != nil {
			t.Fatal(err)
		}
		released := make(chan error, 1)
		go func() { time.Sleep(50 * time.Millisecond); released <- held.Close() }()
		var messages []string
		store, err := openMetricStoreWithRetry(dir, retention, time.Second, 10*time.Millisecond, metricstore.Open, func(format string, args ...any) { messages = append(messages, fmt.Sprintf(format, args...)) })
		if closeErr := <-released; closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if len(messages) != 2 {
			t.Fatalf("got %d log messages, want 2: %v", len(messages), messages)
		}
	})
	t.Run("lock held past wait", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "raw")
		held, err := metricstore.Open(dir, retention)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Close()
		var first error
		open := func(dir string, retention time.Duration) (*metricstore.Store, error) {
			s, err := metricstore.Open(dir, retention)
			if first == nil {
				first = err
			}
			return s, err
		}
		var messages []string
		_, err = openMetricStoreWithRetry(dir, retention, 80*time.Millisecond, 10*time.Millisecond, open, func(format string, args ...any) { messages = append(messages, fmt.Sprintf(format, args...)) })
		if err != first || !errors.Is(err, syscall.EWOULDBLOCK) || !strings.Contains(err.Error(), "lock DB directory") {
			t.Fatalf("got %v, want original lock error %v", err, first)
		}
		if len(messages) != 2 {
			t.Fatalf("got %d log messages, want 2: %v", len(messages), messages)
		}
	})
	t.Run("unrelated error is not retried", func(t *testing.T) {
		expected := fmt.Errorf("unrelated operation: %w", syscall.EWOULDBLOCK)
		attempts := 0
		open := func(string, time.Duration) (*metricstore.Store, error) { attempts++; return nil, expected }
		_, err := openMetricStoreWithRetry("unused", retention, time.Second, time.Millisecond, open, func(string, ...any) { t.Error("unexpected retry log") })
		if err != expected || attempts != 1 {
			t.Fatalf("got error %v and %d attempts, want original error and one attempt", err, attempts)
		}
	})
}
