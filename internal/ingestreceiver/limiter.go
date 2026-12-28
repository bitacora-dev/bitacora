package ingestreceiver

import (
	"container/list"
	"log/slog"
	"sync"
	"time"
)

const (
	// maxRejectionKeysPerHost bounds distinct (kind, name, reason) keys one
	// host may hold. Keys include agent-chosen names, so without a per-host
	// cap a single authenticated host could fill a shared table and silence
	// diagnostics for every other host.
	maxRejectionKeysPerHost = 200
	// maxRejectionHosts bounds the host table. Hosts are authenticated and
	// enrolled, so this is a backstop; past it the least recently active
	// host entry is evicted so a new host always gets its diagnostics.
	maxRejectionHosts = 10_000
)

type rejectionVerdict int

const (
	// rejectionAllow: emit the diagnostic event for this key.
	rejectionAllow rejectionVerdict = iota
	// rejectionDrop: already reported inside the interval; emit nothing.
	rejectionDrop
	// rejectionSuppressed: the host is over its key budget; emit the one
	// aggregated "suppressed" line for this interval.
	rejectionSuppressed
)

// validationRejectionLimiter bounds diagnostic events by host, data name, and
// stable reason. Rejected input must stay observable without allowing a broken
// agent to turn one malformed sample per batch into an event flood.
//
// Memory is bounded per host (maxRejectionKeysPerHost) and expired keys are
// reclaimed per host in O(budget) when a host hits its cap, plus one
// time-gated sweep of idle hosts per interval: no request ever triggers a
// scan of the whole table.
type validationRejectionLimiter struct {
	mu        sync.Mutex
	hosts     map[string]*rejectionHost
	lru       *list.List // front = most recently active host
	lastSweep time.Time
	lastWarn  time.Time
}

type rejectionHost struct {
	id           string
	el           *list.Element
	last         map[string]time.Time
	suppressedAt time.Time // last aggregated line emitted
	sweptAt      time.Time // last expiry pass over this host's keys
	touched      time.Time
}

func (l *validationRejectionLimiter) allow(hostID, key string, now time.Time) rejectionVerdict {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hosts == nil {
		l.hosts = make(map[string]*rejectionHost)
		l.lru = list.New()
	}
	if now.Sub(l.lastSweep) >= validationRejectionInterval {
		l.lastSweep = now
		for id, h := range l.hosts {
			if now.Sub(h.touched) >= validationRejectionInterval {
				l.lru.Remove(h.el)
				delete(l.hosts, id)
			}
		}
	}
	h := l.hosts[hostID]
	if h == nil {
		if len(l.hosts) >= maxRejectionHosts {
			oldest := l.lru.Back().Value.(*rejectionHost)
			l.lru.Remove(oldest.el)
			delete(l.hosts, oldest.id)
			if now.Sub(l.lastWarn) >= time.Minute {
				l.lastWarn = now
				slog.Warn("ingestreceiver: validation-rejection host table saturated; evicting least recently active host", "limit", maxRejectionHosts)
			}
		}
		h = &rejectionHost{id: hostID, last: make(map[string]time.Time)}
		h.el = l.lru.PushFront(h)
		l.hosts[hostID] = h
	} else {
		l.lru.MoveToFront(h.el)
	}
	h.touched = now
	if last, ok := h.last[key]; ok && now.Sub(last) < validationRejectionInterval {
		return rejectionDrop
	}
	if len(h.last) >= maxRejectionKeysPerHost && now.Sub(h.sweptAt) >= validationRejectionInterval/5 {
		// Time-gated, so a host at its cap cannot make every call scan.
		h.sweptAt = now
		for k, t := range h.last {
			if now.Sub(t) >= validationRejectionInterval {
				delete(h.last, k)
			}
		}
	}
	if len(h.last) >= maxRejectionKeysPerHost {
		if h.suppressedAt.IsZero() || now.Sub(h.suppressedAt) >= validationRejectionInterval {
			h.suppressedAt = now
			slog.Warn("ingestreceiver: validation-rejection budget saturated for host; further distinct rejections are suppressed", "host_id", hostID, "limit", maxRejectionKeysPerHost)
			return rejectionSuppressed
		}
		return rejectionDrop
	}
	h.last[key] = now
	return rejectionAllow
}
