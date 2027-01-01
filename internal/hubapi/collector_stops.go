package hubapi

import (
	"context"
	"sort"
	"time"

	"github.com/bitacora-dev/bitacora/internal/metricstore"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
)

// collectorDisabledEventType is the agent's event for a collector it does
// not run: at start-up (missing capability, failed Init) or at runtime
// (ADR-0007 rule 2, stage=runtime).
const collectorDisabledEventType = "agent.collector_disabled"

// collectorRecoveredEventType is the agent's event for a collector that is
// working again, including one a cool-down retry brought back (ADR-0036).
const collectorRecoveredEventType = "agent.collector_recovered"

// collectorStopsLookback bounds how far back the summary looks for a
// runtime stop. It is the event-history page limit, so one bounded query
// answers it on both backends.
const collectorStopsLookback = storage.MaxEventPageRange

// collectorStopsPageLimit is the most agent.collector_disabled events the
// summary reads. Each agent start emits one per collector it cannot run, so
// this covers dozens of restarts within the lookback.
const collectorStopsPageLimit = storage.MaxEventPageLimit

// CollectorStop is a collector the host's agent stopped while running
// (ADR-0007: disabled after its third consecutive timeout) and that has not
// come back since. Since ADR-0036 the agent retries it after a cool-down;
// RetryAt is the next retry the agent announced, absent from agents that do
// not retry (only a restart resumes those). An agent restart always resumes
// it. The panel uses it to say "reading stopped by the agent" instead of "no
// samples yet". Stops are looked up within collectorStopsLookback (31
// days): an older stop is no longer reported.
type CollectorStop struct {
	Collector string     `json:"collector"`
	Since     time.Time  `json:"since"`
	Reason    string     `json:"reason,omitempty"`
	RetryAt   *time.Time `json:"retry_at,omitempty"`
}

// collectorStops derives the host's current runtime stops from its
// agent.collector_disabled events in the lookback:
//
//   - only the newest disable event of each collector counts, and only when
//     its stage is "runtime" (a start-up disable has its own wording);
//   - a start-up disable event of any collector newer than the stop means
//     the agent restarted after it, since every start re-emits them;
//   - an agent.collector_recovered event of that collector newer than the
//     stop means a retry brought it back (ADR-0036);
//   - a sample in lastSample newer than the stop means the collector is
//     reporting again.
//
// lastSample holds, per collector, the newest sample the summary already
// read in its window; collectors without an entry are judged on events
// alone. The result is sorted by collector name and never nil.
func collectorStops(ctx context.Context, events EventLister, hostID string, now time.Time, lastSample map[string]time.Time) ([]CollectorStop, error) {
	disabled, _, err := events.ListEventPage(ctx, now.Add(-collectorStopsLookback), now, hostID, "", collectorDisabledEventType, collectorStopsPageLimit, 0)
	if err != nil {
		return nil, err
	}

	starts, _, err := events.ListEventPage(ctx, now.Add(-collectorStopsLookback), now, hostID, "", "agent.started", 1, 0)
	if err != nil {
		return nil, err
	}
	var latestStart time.Time
	if len(starts) > 0 {
		latestStart = starts[0].TS
	}
	newest := map[string]schema.Event{}
	for _, e := range disabled {
		name := e.Attrs["collector"]
		if name == "" {
			continue
		}
		if e.Attrs["stage"] != "runtime" && e.TS.After(latestStart) {
			latestStart = e.TS
		}
		if prev, ok := newest[name]; !ok || e.TS.After(prev.TS) {
			newest[name] = e
		}
	}

	candidates := []schema.Event{}
	for name, e := range newest {
		if e.Attrs["stage"] != "runtime" || latestStart.After(e.TS) {
			continue
		}
		if seen, ok := lastSample[name]; ok && seen.After(e.TS) {
			continue
		}
		candidates = append(candidates, e)
	}

	recovered, err := newestRecoveries(ctx, events, hostID, now, candidates)
	if err != nil {
		return nil, err
	}
	stops := []CollectorStop{}
	for _, e := range candidates {
		name := e.Attrs["collector"]
		if back, ok := recovered[name]; ok && back.After(e.TS) {
			continue
		}
		stop := CollectorStop{Collector: name, Since: e.TS, Reason: e.Attrs["reason"]}
		if retryAt, err := time.Parse(time.RFC3339, e.Attrs["next_retry"]); err == nil {
			stop.RetryAt = &retryAt
		}
		stops = append(stops, stop)
	}
	sort.Slice(stops, func(i, j int) bool { return stops[i].Collector < stops[j].Collector })
	return stops, nil
}

// newestRecoveries returns, per collector, the newest recovery event since
// the oldest candidate stop. It queries nothing when there is no candidate,
// and reads only events newer than the stops it can clear.
func newestRecoveries(ctx context.Context, events EventLister, hostID string, now time.Time, candidates []schema.Event) (map[string]time.Time, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	oldest := candidates[0].TS
	for _, e := range candidates[1:] {
		if e.TS.Before(oldest) {
			oldest = e.TS
		}
	}
	page, _, err := events.ListEventPage(ctx, oldest, now, hostID, "", collectorRecoveredEventType, collectorStopsPageLimit, 0)
	if err != nil {
		return nil, err
	}
	newest := map[string]time.Time{}
	for _, e := range page {
		name := e.Attrs["collector"]
		if name == "" {
			continue
		}
		if e.TS.After(newest[name]) {
			newest[name] = e.TS
		}
	}
	return newest, nil
}

// newestSample returns the latest timestamp across the given sample sets,
// and false when they are all empty.
func newestSample(sets ...[]metricstore.Sample) (time.Time, bool) {
	var newest time.Time
	for _, samples := range sets {
		for _, s := range samples {
			if s.Timestamp.After(newest) {
				newest = s.Timestamp
			}
		}
	}
	return newest, !newest.IsZero()
}

// cachedCollectorStops bounds the cost of the history query on a frequently
// polled endpoint. New stops and restarts can take up to ten seconds to appear.
type cachedCollectorStops struct {
	until time.Time
	stops []CollectorStop
}

// collectorStopsCacheTTL is how long one host's stops are reused.
const collectorStopsCacheTTL = 10 * time.Second

// cachedCollectorStops returns the host's runtime stops, minus collectors
// reporting again according to lastSample. collectorStopsMu only guards the
// maps and is never held during the database queries, so a slow refresh for
// one host does not hold up /v1/summary for any other. One refresh per host
// is in flight at a time: other requests for that host get the previous
// entry if there is one, and otherwise wait for the refresh (or their own
// context) rather than repeat the same queries.
func (s *Server) cachedCollectorStops(ctx context.Context, hostID string, now time.Time, lastSample map[string]time.Time) ([]CollectorStop, error) {
	stops, err := s.collectorStopsEntry(ctx, hostID, now)
	if err != nil {
		return nil, err
	}
	result := make([]CollectorStop, 0, len(stops))
	for _, stop := range stops {
		if seen, ok := lastSample[stop.Collector]; ok && seen.After(stop.Since) {
			continue
		}
		result = append(result, stop)
	}
	return result, nil
}

func (s *Server) collectorStopsEntry(ctx context.Context, hostID string, now time.Time) ([]CollectorStop, error) {
	for {
		s.collectorStopsMu.Lock()
		entry, cached := s.collectorStopsCache[hostID]
		if cached && now.Before(entry.until) {
			s.collectorStopsMu.Unlock()
			return entry.stops, nil
		}
		if wait, busy := s.collectorStopsInflight[hostID]; busy {
			s.collectorStopsMu.Unlock()
			if cached {
				return entry.stops, nil
			}
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if s.collectorStopsInflight == nil {
			s.collectorStopsInflight = make(map[string]chan struct{})
		}
		done := make(chan struct{})
		s.collectorStopsInflight[hostID] = done
		s.collectorStopsMu.Unlock()

		stops, err := collectorStops(ctx, s.Events, hostID, now, nil)

		s.collectorStopsMu.Lock()
		delete(s.collectorStopsInflight, hostID)
		close(done)
		if err == nil {
			if s.collectorStopsCache == nil || len(s.collectorStopsCache) >= 1024 {
				s.collectorStopsCache = make(map[string]cachedCollectorStops)
			}
			s.collectorStopsCache[hostID] = cachedCollectorStops{until: now.Add(collectorStopsCacheTTL), stops: stops}
		}
		s.collectorStopsMu.Unlock()
		return stops, err
	}
}
