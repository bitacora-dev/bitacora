package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// maxInspectResponseBytes bounds one container inspect response. A real
// inspect document (config, env, mounts, network settings) is tens of
// kilobytes; 4 MiB leaves room for an image with a very large environment
// or label set while keeping four concurrent decodes to a fixed few MiB,
// well inside ADR-0024's agent memory budget. A larger body fails to
// decode and is treated like any other failed inspection.
const maxInspectResponseBytes = 4 << 20

// maxListResponseBytes bounds the /containers/json list. An entry is about
// 1-2 KiB (labels and port bindings dominate), so 16 MiB covers well over ten
// thousand containers; anything larger is a misbehaving proxy and fails to
// decode as an error instead of growing the agent's heap (ADR-0024).
const maxListResponseBytes = 16 << 20

// maxConcurrentContainerInspects bounds the extra read-only requests needed
// to obtain State.StartedAt. A host can have many historical containers; four
// in-flight responses keep the collector's memory and socket use bounded while
// letting a normal inventory complete within the collector deadline.
const maxConcurrentContainerInspects = 4

// MetadataClient reads container and image metadata through
// docker-socket-proxy — never the real Docker socket directly (ADR-0005:
// the agent is never in the docker group, since that's root-equivalent).
// The proxy is configured read-only over /containers, /images, /info,
// /events, /version.
type MetadataClient struct {
	BaseURL    string
	HTTPClient *http.Client
}

// NewMetadataClient returns a client talking to the proxy at baseURL
// (e.g. "http://127.0.0.1:2375").
func NewMetadataClient(baseURL string) *MetadataClient {
	return &MetadataClient{
		BaseURL:    strings.TrimSuffix(baseURL, "/"),
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
	}
}

// ContainerState is the lifecycle state Docker reports for a container,
// kept in Docker's own vocabulary rather than mapped onto a smaller set.
// "restarting" and "dead" are different answers from "exited", and
// collapsing them would throw away the very detail that explains why a
// container is not serving.
type ContainerState string

// The states Docker's container list can report. Treat this as open: an
// unknown state is passed through rather than rewritten, so a newer
// Docker talking to an older agent degrades to "a state we have no word
// for" instead of to a wrong one.
const (
	StateCreated    ContainerState = "created"
	StateRunning    ContainerState = "running"
	StatePaused     ContainerState = "paused"
	StateRestarting ContainerState = "restarting"
	StateRemoving   ContainerState = "removing"
	StateExited     ContainerState = "exited"
	StateDead       ContainerState = "dead"
)

// ContainerHealth is the healthcheck verdict, which only exists for an
// image that defines a healthcheck. The empty value means "this image
// declares no healthcheck" — not the same claim as "healthy", and it must
// never be rendered as one.
type ContainerHealth string

// The healthcheck verdicts Docker reports.
const (
	HealthStarting  ContainerHealth = "starting"
	HealthHealthy   ContainerHealth = "healthy"
	HealthUnhealthy ContainerHealth = "unhealthy"
)

// Container is one container as the proxy's container list describes it,
// running or not.
//
// Every field is "what Docker said", never a derived judgement. An empty
// State or a zero StartedAt is an absence — the proxy did not say — and
// consumers have to keep treating it as one: ADR-0012's warning against
// deriving an action from an observation applies just as much to deriving
// a reassurance from a silence.
type Container struct {
	ID    string
	Name  string
	State ContainerState
	// Health is "" when the image defines no healthcheck.
	Health ContainerHealth
	Image  string
	// Status is Docker's own human-readable line ("Up 3 hours",
	// "Exited (0) 2 days ago"). It is the only place the container list
	// says how long the current state has lasted, so it travels verbatim
	// rather than being reformatted here.
	Status string
	// StartedAt is Docker's State.StartedAt instant. It is absent for a
	// container that Docker has never started or whose inspection failed.
	StartedAt time.Time
}

type containerListEntry struct {
	ID     string   `json:"Id"`
	Names  []string `json:"Names"`
	State  string   `json:"State"`
	Status string   `json:"Status"`
	Image  string   `json:"Image"`
}

type containerInspectEntry struct {
	State struct {
		StartedAt string `json:"StartedAt"`
		Health    struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
}

// Containers returns every container the proxy reports, including the
// ones that are not running (`all=true`) — a stopped container is
// precisely what the operator cannot see today, and leaving it out of the
// request is what made it vanish from the panel.
//
// This stays a plain GET against a read-only proxy (ADR-0005, ADR-0012):
// `all` filters what gets listed, it does not instruct Docker to do
// anything.
func (m *MetadataClient) Containers(ctx context.Context) ([]Container, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.BaseURL+"/containers/json?all=true", nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling docker-socket-proxy: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker-socket-proxy returned %s", resp.Status)
	}

	var entries []containerListEntry
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxListResponseBytes)).Decode(&entries); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	containers := make([]Container, 0, len(entries))
	for _, e := range entries {
		if e.ID == "" {
			continue
		}
		name := ""
		if len(e.Names) > 0 {
			name = strings.TrimPrefix(e.Names[0], "/")
		}
		containers = append(containers, Container{
			ID:     e.ID,
			Name:   name,
			State:  ContainerState(e.State),
			Health: healthFromStatus(e.Status),
			Image:  e.Image,
			Status: e.Status,
		})
	}
	m.enrichContainers(ctx, containers)
	// A deadline that expired mid-inspection leaves an unknown number of
	// containers un-enriched. Individual failed inspections are honest
	// (their start time is simply absent), but a snapshot cut short by the
	// context is not something to present as a finished reading.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("reading container details: %w", err)
	}
	return containers, nil
}

// enrichContainers reads the per-container inspection endpoint, the only
// Docker API response that carries State.StartedAt. It is best effort: a
// failed inspection never turns a successful list into an empty inventory:
// that container keeps its list-derived fields and an absent StartedAt.
// The list still provides the state, image and status line, while an absent
// StartedAt remains explicitly absent rather than guessed.
func (m *MetadataClient) enrichContainers(ctx context.Context, containers []Container) {
	sem := make(chan struct{}, maxConcurrentContainerInspects)
	var wg sync.WaitGroup
	for i := range containers {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			inspection, err := m.inspectContainer(ctx, containers[i].ID)
			if err != nil {
				return
			}
			if inspection.State.StartedAt != "" {
				if startedAt, err := time.Parse(time.RFC3339Nano, inspection.State.StartedAt); err == nil && !startedAt.IsZero() {
					containers[i].StartedAt = startedAt.UTC()
				}
			}
			if health := ContainerHealth(inspection.State.Health.Status); isKnownHealth(health) {
				containers[i].Health = health
			}
		}()
	}
	wg.Wait()
}

func (m *MetadataClient) inspectContainer(ctx context.Context, id string) (containerInspectEntry, error) {
	var inspection containerInspectEntry
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.BaseURL+"/containers/"+id+"/json", nil)
	if err != nil {
		return inspection, fmt.Errorf("building container inspect request: %w", err)
	}
	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return inspection, fmt.Errorf("inspecting container: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return inspection, fmt.Errorf("container inspect returned %s", resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxInspectResponseBytes)).Decode(&inspection); err != nil {
		return inspection, fmt.Errorf("decoding container inspect: %w", err)
	}
	return inspection, nil
}

// healthFromStatus reads the healthcheck verdict Docker appends to a
// container's status line ("Up 2 hours (healthy)").
//
// The container list carries no dedicated health field. This is a fallback
// for an individual inspect request that fails; a successful inspect provides
// the authoritative State.Health.Status separately.
//
// Matching is on the three exact literals Docker emits rather than a
// general parse of the parenthesis: a stopped container's
// "Exited (0) 2 days ago" carries a parenthesis too, and reading an exit
// code as a health verdict is exactly the invented certainty this panel
// must not print. Anything unrecognised yields "", i.e. no healthcheck
// reported.
func healthFromStatus(status string) ContainerHealth {
	switch {
	case strings.Contains(status, "(healthy)"):
		return HealthHealthy
	case strings.Contains(status, "(unhealthy)"):
		return HealthUnhealthy
	case strings.Contains(status, "(health: starting)"):
		return HealthStarting
	default:
		return ""
	}
}

func isKnownHealth(health ContainerHealth) bool {
	return health == HealthStarting || health == HealthHealthy || health == HealthUnhealthy
}

type imageListEntry struct {
	RepoTags    []string `json:"RepoTags"`
	RepoDigests []string `json:"RepoDigests"`
}

// Image is one locally present image with both a real tag and a digest
// to compare against its registry — a dangling/untagged image
// (RepoTags == ["<none>:<none>"]) or one that was built locally and
// never pulled (no RepoDigests) has nothing meaningful to check, so
// those are filtered out by Images rather than returned with empty
// fields.
type Image struct {
	RepoTag    string // e.g. "nginx:1.25"
	RepoDigest string // e.g. "sha256:abcd..."
}

// Images returns every locally present image that has both a real tag
// and a digest.
func (m *MetadataClient) Images(ctx context.Context) ([]Image, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.BaseURL+"/images/json", nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling docker-socket-proxy: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker-socket-proxy returned %s", resp.Status)
	}

	var entries []imageListEntry
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	var images []Image
	for _, e := range entries {
		tag := firstRealTag(e.RepoTags)
		digest := firstDigest(e.RepoDigests)
		if tag == "" || digest == "" {
			continue
		}
		images = append(images, Image{RepoTag: tag, RepoDigest: digest})
	}
	return images, nil
}

func firstRealTag(tags []string) string {
	for _, t := range tags {
		if t != "" && t != "<none>:<none>" {
			return t
		}
	}
	return ""
}

// firstDigest extracts the "sha256:..." part of a RepoDigest entry
// ("nginx@sha256:abcd..."), Docker's own format for pairing a repo name
// with the exact digest it was pulled at.
func firstDigest(digests []string) string {
	for _, d := range digests {
		if _, digest, ok := strings.Cut(d, "@"); ok && digest != "" {
			return digest
		}
	}
	return ""
}
