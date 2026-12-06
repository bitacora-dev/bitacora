package main

import (
	"errors"
	"strings"
	"syscall"
	"time"

	"github.com/bitacora-dev/bitacora/internal/metricstore"
)

const (
	metricStoreLockWait          = 30 * time.Second
	metricStoreLockRetryInterval = time.Second
)

func openMetricStoreWithRetry(dir string, retention, wait, interval time.Duration, open func(string, time.Duration) (*metricstore.Store, error), logf func(string, ...any)) (*metricstore.Store, error) {
	store, err := open(dir, retention)
	if err == nil || !isMetricStoreLockHeld(err) {
		return store, err
	}

	original := err
	deadline := time.Now().Add(wait)
	logf("metric store directory is locked; waiting up to %s", wait)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			logf("metric store directory is still locked; giving up")
			return nil, original
		}
		time.Sleep(min(interval, remaining))
		if !time.Now().Before(deadline) {
			logf("metric store directory is still locked; giving up")
			return nil, original
		}
		store, err = open(dir, retention)
		if err == nil {
			logf("metric store directory lock released; store opened")
			return store, nil
		}
		if !isMetricStoreLockHeld(err) {
			logf("opening metric store failed while waiting for the lock: %v", err)
			return nil, err
		}
	}
}

func isMetricStoreLockHeld(err error) bool {
	// Prometheus does not expose a typed directory-lock error. Require both
	// its lock-specific context and the OS contention error.
	return errors.Is(err, syscall.EWOULDBLOCK) && strings.Contains(err.Error(), "lock DB directory: ")
}
