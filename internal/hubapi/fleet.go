package hubapi

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bitacora-dev/bitacora/internal/metricstore"
	"github.com/bitacora-dev/bitacora/internal/schedule"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/prometheus/prometheus/model/labels"
)

type fleetMetricQuerier interface {
	QueryLatest(context.Context, string, time.Time, time.Time, ...*labels.Matcher) ([]metricstore.Sample, error)
}

type fleetInventoryLister interface {
	FleetInventories(context.Context) ([]schema.Inventory, error)
}
type fleetEventCounter interface {
	FleetEventCounts(context.Context, time.Time, time.Time) (map[string]int, error)
}

type fleetJobLister interface {
	FleetLatestJobs(context.Context) ([]schema.Job, error)
}

type fleetHost struct {
	schema.Host
	Status     string     `json:"status,omitempty"`
	Revoked    bool       `json:"revoked"`
	Reporting  string     `json:"reporting"`
	SampleAt   *time.Time `json:"sample_at,omitempty"`
	CPU        *float64   `json:"cpu_percent,omitempty"`
	Memory     *float64   `json:"memory_percent,omitempty"`
	Storage    *float64   `json:"storage_percent,omitempty"`
	NetworkIn  *float64   `json:"network_in,omitempty"`
	NetworkOut *float64   `json:"network_out,omitempty"`
	Uptime     *float64   `json:"uptime_seconds,omitempty"`
	OS         string     `json:"os,omitempty"`
	Updates    *int       `json:"updates,omitempty"`
	Jobs       *int       `json:"jobs_attention,omitempty"`
	Services   *int       `json:"failed_services,omitempty"`
	Disks      *int       `json:"disks_attention,omitempty"`
	Events     *int       `json:"events_attention,omitempty"`
}

func (s *Server) handleFleet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.HostRecords == nil {
		http.Error(w, "fleet unavailable", http.StatusServiceUnavailable)
		return
	}
	hosts, err := s.HostRecords.ListHosts(r.Context())
	if err != nil {
		http.Error(w, "listing hosts", http.StatusInternalServerError)
		return
	}
	hosts = s.visibleHosts(r, hosts)
	credentials, _ := s.hostCredentials(r.Context())
	entries := make(map[string]*fleetHost, len(hosts))
	for _, host := range hosts {
		status := hostListEntry(host, credentials[host.ID], time.Now().UTC())
		entries[host.ID] = &fleetHost{Host: host, Reporting: "unknown", Status: status.Status, Revoked: status.Revoked}
	}
	if len(entries) == 0 {
		writeJSON(w, http.StatusOK, []fleetHost{})
		return
	}
	now := time.Now().UTC()
	names := []string{"bitacora_cpu_usage_ratio", "bitacora_memory_used_ratio", "bitacora_host_uptime_seconds", "bitacora_net_rx_bytes_total", "bitacora_net_tx_bytes_total", "bitacora_memory_total_bytes", "bitacora_memory_available_bytes"}
	grouped := make(map[string]map[string][]metricstore.Sample)
	for _, name := range names {
		if s.Metrics == nil {
			break
		}
		var samples []metricstore.Sample
		var e error
		if latest, ok := s.Metrics.(fleetMetricQuerier); ok {
			samples, e = latest.QueryLatest(r.Context(), name, now.Add(-7*24*time.Hour), now)
		} else {
			samples, e = s.Metrics.Query(r.Context(), name, now.Add(-24*time.Hour), now)
		}
		if e != nil {
			continue
		}
		grouped[name] = make(map[string][]metricstore.Sample)
		for _, sample := range samples {
			entry := entries[sample.Labels["host_id"]]
			if entry == nil {
				continue
			}
			if entry.SampleAt == nil || sample.Timestamp.After(*entry.SampleAt) {
				stamp := sample.Timestamp
				entry.SampleAt = &stamp
			}
			if name == "bitacora_cpu_usage_ratio" && sample.Labels["cpu"] != "total" {
				continue
			}
			if (name == "bitacora_net_rx_bytes_total" || name == "bitacora_net_tx_bytes_total") && sample.Labels["interface"] == "lo" {
				continue
			}
			grouped[name][entry.ID] = append(grouped[name][entry.ID], sample)
		}
	}
	for id, entry := range entries {
		entry.CPU = fleetLatest(grouped[names[0]][id], 100)
		entry.Memory = fleetLatest(grouped[names[1]][id], 100)
		if entry.Memory == nil {
			total, available := fleetLatest(grouped[names[5]][id], 1), fleetLatest(grouped[names[6]][id], 1)
			if total != nil && available != nil && *total > 0 && *available >= 0 && *available <= *total {
				value := (*total - *available) / *total * 100
				entry.Memory = &value
			}
		}
		entry.Uptime = fleetLatest(grouped[names[2]][id], 1)
		entry.NetworkIn = fleetRate(grouped[names[3]][id])
		entry.NetworkOut = fleetRate(grouped[names[4]][id])
		if entry.SampleAt != nil {
			if now.Sub(*entry.SampleAt) > 60*time.Second {
				entry.Reporting = "stale"
			} else {
				entry.Reporting = "reporting"
			}
		}
	}
	var inventories []schema.Inventory
	if batch, ok := s.Inventories.(fleetInventoryLister); ok {
		inventories, err = batch.FleetInventories(r.Context())
		if err != nil {
			inventories = nil
		}
	}
	var jobs []schema.Job
	jobsAvailable := false
	if batch, ok := s.Jobs.(fleetJobLister); ok {
		jobsAvailable = true
		jobs, err = batch.FleetLatestJobs(r.Context())
		if err != nil {
			jobsAvailable = false
			jobs = nil
		}
	}
	jobsByHost := map[string][]schema.Job{}
	for _, job := range jobs {
		jobsByHost[job.HostID] = append(jobsByHost[job.HostID], job)
	}
	for _, inv := range inventories {
		if entry := entries[inv.HostID]; entry != nil {
			fleetApplyInventory(entry, inv, jobsByHost[inv.HostID], jobsAvailable, now)
		}
	}
	if counter, ok := s.Events.(fleetEventCounter); ok {
		counts, e := counter.FleetEventCounts(r.Context(), now.Add(-24*time.Hour), now)
		if e != nil {
			counts = nil
		} else {
			for id, entry := range entries {
				count := counts[id]
				entry.Events = &count
			}
		}
	}

	result := make([]fleetHost, 0, len(entries))
	for _, entry := range entries {
		result = append(result, *entry)
	}
	sort.Slice(result, func(i, j int) bool {
		a, b := fleetRank(result[i]), fleetRank(result[j])
		if a != b {
			return a < b
		}
		return result[i].ID < result[j].ID
	})
	writeJSON(w, http.StatusOK, result)
}

func fleetLatest(samples []metricstore.Sample, scale float64) *float64 {
	var latest *metricstore.Sample
	for i := range samples {
		if !math.IsNaN(samples[i].Value) && !math.IsInf(samples[i].Value, 0) && (latest == nil || samples[i].Timestamp.After(latest.Timestamp)) {
			latest = &samples[i]
		}
	}
	if latest == nil {
		return nil
	}
	v := latest.Value * scale
	return &v
}
func fleetRate(samples []metricstore.Sample) *float64 {
	points := rateSeries(samples)
	if len(points) == 0 {
		return nil
	}
	v := points[len(points)-1].Value
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}
func fleetRank(h fleetHost) int {
	if h.Reporting != "reporting" {
		return 0
	}
	for _, n := range []*int{h.Updates, h.Jobs, h.Services, h.Disks, h.Events} {
		if n != nil && *n > 0 {
			return 1
		}
	}
	return 2
}

// addJobsAttention adds n to the host's scheduled-job attention count: both
// the declared jobs and the discovered Unraid scripts contribute to it, in
// whatever order their inventories arrive.
func addJobsAttention(h *fleetHost, n int) {
	if h.Jobs != nil {
		n += *h.Jobs
	}
	h.Jobs = &n
}

func fleetApplyInventory(h *fleetHost, inv schema.Inventory, jobs []schema.Job, jobsAvailable bool, now time.Time) {
	switch inv.Kind {
	case schema.InventoryHardwareIdentity:
		for _, item := range inv.Items {
			if item.ID == "system" {
				h.OS = strings.TrimSpace(item.Attrs["os_pretty_name"])
				if h.OS == "" {
					h.OS = strings.TrimSpace(item.Attrs["os_name"] + " " + item.Attrs["os_version"])
				}
			}
		}
	case schema.InventoryPackageUpdate:
		n := 0
		for _, item := range inv.Items {
			if item.ID != "package-actions" && item.Attrs["candidate_automatic"] != "false" {
				n++
			}
		}
		h.Updates = &n
	case schema.InventorySystemdService:
		n := 0
		for _, item := range inv.Items {
			if item.Attrs["active_state"] == "failed" {
				n++
			}
		}
		h.Services = &n
	case schema.InventoryScheduledJob:
		if !jobsAvailable {
			return
		}
		n := 0
		for _, ev := range schedule.Evaluate(schedule.FromInventory(inv), jobs, now) {
			if ev.NeedsAttention() {
				n++
			}
		}
		addJobsAttention(h, n)
	case schema.InventoryUnraidUserScript:
		// The fleet list reads no events, so a read failure newer than the
		// snapshot is not seen here; the snapshot stops counting once it is
		// older than userScriptsMaxAge, which is what a failure leads to.
		if !jobsAvailable {
			return
		}
		stale := now.Sub(inv.ReportedAt) > userScriptsMaxAge
		n := 0
		for _, ev := range schedule.EvaluateUnraidUserScripts(inv, jobs, now, stale) {
			if ev.NeedsAttention() {
				n++
			}
		}
		addJobsAttention(h, n)
	case schema.InventoryDisk:
		type disk struct {
			capacity, used, available float64
			hasAvailable              bool
			status, arrayType, pool   string
		}
		disks := map[string]disk{}
		for _, item := range inv.Items {
			key := item.Attrs["device"]
			if key == "" {
				key = item.ID
			}
			// Distinct filesystem IDs on the same device represent distinct
			// filesystems, except btrfs subvolumes sharing one pool.
			if fsid := item.Attrs["fs_id"]; fsid != "" && item.Attrs["fstype"] != "btrfs" {
				key += "\x00" + fsid
			}
			d := disks[key]
			capacity, e1 := strconv.ParseFloat(item.Attrs["capacity_bytes"], 64)
			used, e2 := strconv.ParseFloat(item.Attrs["used_bytes"], 64)
			if e1 == nil && e2 == nil && !math.IsNaN(capacity) && !math.IsInf(capacity, 0) && !math.IsNaN(used) && !math.IsInf(used, 0) && capacity > 0 && used >= 0 && capacity > d.capacity {
				d.capacity, d.used = capacity, used
				if available, err := strconv.ParseFloat(item.Attrs["available_bytes"], 64); err == nil && !math.IsNaN(available) && !math.IsInf(available, 0) && available >= 0 {
					d.available, d.hasAvailable = available, true
				}
			}
			if item.Attrs["array_health"] == "degraded" {
				d.status = "failed"
			}
			if item.Attrs["smart_status"] == "failed" || (d.status == "" && item.Attrs["smart_status"] == "passed") {
				d.status = item.Attrs["smart_status"]
			}
			d.arrayType, d.pool = item.Attrs["array_type"], item.Attrs["array_level"]
			disks[key] = d
		}
		type pool struct {
			used, available float64
			hasAvailable    bool
		}
		pools := map[string]pool{}
		n := 0
		total, used := 0.0, 0.0
		for _, d := range disks {
			if d.status == "failed" {
				n++
			}
			if d.capacity <= 0 {
				continue
			}
			if d.arrayType == "storage.zfs" {
				p := pools[d.pool]
				p.used += d.used
				if d.hasAvailable && (!p.hasAvailable || d.available > p.available) {
					p.available, p.hasAvailable = d.available, true
				}
				pools[d.pool] = p
				continue
			}
			total += d.capacity
			used += d.used
		}
		for _, p := range pools {
			if p.hasAvailable {
				total += p.used + p.available
				used += p.used
			}
		}
		h.Disks = &n
		if total > 0 {
			v := math.Min(100, used/total*100)
			h.Storage = &v
		}
	}
}
