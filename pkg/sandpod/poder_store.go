// Copyright 2026 SandrPod Contributors
// Poder Store - in-memory Poder store

package sandpod

import (
	"fmt"
	"sync"
	"time"
)

// PoderInfo holds metadata for a registered Poder node.
type PoderInfo struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	URL          string         `json:"url"` // Poder API URL (e.g., http://poder1:8081)
	Region       string         `json:"region"`
	ProviderType string         `json:"provider_type"`   // aws, aliyun, local, docker
	VMID         string         `json:"vm_id,omitempty"` // cloud VM instance ID (aws/aliyun); empty for local/docker
	State        PoderState     `json:"state"`
	Resources    PoderResources `json:"resources"`
	// Capabilities is what this worker build can enforce, as advertised when it
	// connects ("egress" for the per-pod proxy). The control plane refuses to
	// put a sandbox that needs a capability on a worker that does not have it,
	// instead of creating one that looks walled and is not.
	Capabilities []string `json:"capabilities,omitempty"`
	// Workspace is the tenant that owns this worker (empty for a self-hosted
	// single-tenant fleet). A sandbox is only scheduled onto a worker whose
	// workspace matches the requester's, or onto one with no workspace at all.
	Workspace     string     `json:"workspace,omitempty"`
	Usage         PoderUsage `json:"usage"`
	LastHeartbeat time.Time  `json:"last_heartbeat"`
	CreatedAt     time.Time  `json:"created_at"`
}

// PoderState represents the online/offline state of a Poder node.
type PoderState string

const (
	PoderStateOnline  PoderState = "ONLINE"
	PoderStateOffline PoderState = "OFFLINE"
)

// PoderResources describes the hardware resources available on a Poder node.
type PoderResources struct {
	CPUCores      int    `json:"cpu_cores"`
	MemoryBytes   int64  `json:"memory_bytes"`
	MaxContainers int    `json:"max_containers"`
	Arch          string `json:"arch,omitempty"`           // e.g. amd64, arm64
	OS            string `json:"os,omitempty"`             // e.g. linux, darwin
	OSVersion     string `json:"os_version,omitempty"`     // e.g. Ubuntu 22.04.3 LTS
	KernelVersion string `json:"kernel_version,omitempty"` // e.g. 5.15.0-91-generic
}

// PoderUsage holds current resource utilization for a Poder node.
type PoderUsage struct {
	Containers  int     `json:"containers"`   // current container count
	CPUUsage    float64 `json:"cpu_usage"`    // CPU utilization 0-1
	MemoryUsage float64 `json:"memory_usage"` // memory utilization 0-1
}

// RegisterPoderRequest is the payload for registering a new Poder node.
type RegisterPoderRequest struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	URL          string         `json:"url"`
	Region       string         `json:"region"`
	ProviderType string         `json:"provider_type"`   // aws, aliyun, local, docker
	VMID         string         `json:"vm_id,omitempty"` // cloud VM instance ID (aws/aliyun); empty for local/docker
	Resources    PoderResources `json:"resources"`
	Capabilities []string       `json:"capabilities,omitempty"`
	Workspace    string         `json:"workspace,omitempty"`
}

// HasCapability reports whether this worker advertised the capability.
func (p *PoderInfo) HasCapability(name string) bool {
	if name == "" {
		return true
	}
	for _, c := range p.Capabilities {
		if c == name {
			return true
		}
	}
	return false
}

// CapabilityEgress is the per-pod egress proxy: a worker that does not have it
// starts containers with no route policy at all.
const CapabilityEgress = "egress"

// CapabilityGPU means the worker can hand a container real GPUs (the nvidia
// container runtime is installed and a device is visible). A sandbox that asks
// for a GPU is only placed on a worker that advertises this — the alternative is
// a CUDA job that fails confusingly on a CPU host.
const CapabilityGPU = "gpu"

// CapabilityGVisor means the worker's Docker daemon has the runsc runtime
// registered. A sandbox that asks for runtime=gvisor is only placed on a worker
// that advertises this; running it under runc while the record says gvisor
// would be a security claim the sandbox does not meet.
const CapabilityGVisor = "gvisor"

// Control-plane capabilities, advertised by GET /api/v1/capabilities. They are
// separate names from the worker's because they describe different halves of
// the same feature (the rules the server stores, the decisions it makes).
const (
	// CapabilityEgressPolicy is GET/PUT/DELETE /api/v1/sandboxes/{name}/egress.
	CapabilityEgressPolicy = "egress_policy"
	// CapabilityEgressDecider is POST /api/v1/policy/decide.
	CapabilityEgressDecider = "egress_decider"
)

// HeartbeatRequest carries usage stats sent by a Poder node on each heartbeat.
// ContainerNames is the authoritative list of sandbox container names currently
// running on this Poder; the Server uses it to reconcile RUNNING sandbox states.
type HeartbeatRequest struct {
	Containers     int      `json:"containers"`
	CPUUsage       float64  `json:"cpu_usage"`
	MemoryUsage    float64  `json:"memory_usage"`
	ContainerNames []string `json:"container_names,omitempty"`
}

// PoderStore is a thread-safe in-memory store for Poder node records.
type PoderStore struct {
	mu     sync.RWMutex
	poders map[string]*PoderInfo
}

// NewPoderStore creates a new in-memory PoderStore.
func NewPoderStore() *PoderStore {
	return &PoderStore{
		poders: make(map[string]*PoderInfo),
	}
}

// Register adds a new Poder node or updates an existing one with the same ID.
func (s *PoderStore) Register(req *RegisterPoderRequest) (*PoderInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Update the existing record if already registered.
	if existing, ok := s.poders[req.ID]; ok {
		// Update the existing Poder entry.
		existing.URL = req.URL
		existing.Region = req.Region
		existing.VMID = req.VMID
		existing.Resources = req.Resources
		existing.Capabilities = append([]string(nil), req.Capabilities...)
		// Same rule as the SQL store: a reconnect without a tenant never clears
		// the one the record has.
		if req.Workspace != "" {
			existing.Workspace = req.Workspace
		}
		existing.LastHeartbeat = time.Now()
		existing.State = PoderStateOnline
		return existing.clone(), nil
	}

	poder := &PoderInfo{
		ID:           req.ID,
		Name:         req.Name,
		URL:          req.URL,
		Region:       req.Region,
		ProviderType: req.ProviderType,
		VMID:         req.VMID,
		State:        PoderStateOnline,
		Resources:    req.Resources,
		// Both were dropped here, so on the in-memory store (the default
		// without -db) a new worker had no tenant — placement was not scoped —
		// and no capabilities until it reconnected.
		Capabilities: append([]string(nil), req.Capabilities...),
		Workspace:    req.Workspace,
		Usage: PoderUsage{
			Containers:  0,
			CPUUsage:    0,
			MemoryUsage: 0,
		},
		LastHeartbeat: time.Now(),
		CreatedAt:     time.Now(),
	}

	s.poders[req.ID] = poder
	return poder.clone(), nil
}

// Heartbeat updates usage stats and refreshes the last-heartbeat timestamp for a Poder node.
func (s *PoderStore) Heartbeat(id string, usage *HeartbeatRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	poder, ok := s.poders[id]
	if !ok {
		return fmt.Errorf("poder %s not found", id)
	}

	poder.Usage = PoderUsage{
		Containers:  usage.Containers,
		CPUUsage:    usage.CPUUsage,
		MemoryUsage: usage.MemoryUsage,
	}
	poder.LastHeartbeat = time.Now()
	poder.State = PoderStateOnline

	return nil
}

// Update mutates a record under the store's lock. Callers never hold the live
// object (Get/List return copies), so this is how a field outside the
// dedicated setters is changed.
func (s *PoderStore) Update(id string, fn func(*PoderInfo)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	poder, ok := s.poders[id]
	if !ok {
		return fmt.Errorf("poder %s not found", id)
	}
	fn(poder)
	return nil
}

// Get returns the PoderInfo for the given ID.
func (s *PoderStore) Get(id string) (*PoderInfo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	poder, ok := s.poders[id]
	if !ok {
		return nil, false
	}
	return poder.clone(), true
}

// List returns all registered Poder nodes.
func (s *PoderStore) List() []*PoderInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make([]*PoderInfo, 0, len(s.poders))
	for _, poder := range s.poders {
		// Copies, for the same reason as Get: a reader iterating this slice must
		// not see a concurrent SetOffline/UpdateHeartbeat write.
		result = append(result, poder.clone())
	}
	return result
}

// SelectBest returns the online Poder node with the lowest weighted load score,
// suitable for scheduling a new container. An empty providerType matches any type.
func (s *PoderStore) SelectBest(region, providerType string) (*PoderInfo, error) {
	return s.SelectBestFor(region, providerType, nil, "")
}

// SelectBestFor is SelectBest with a capability requirement: a sandbox that
// asks for per-pod egress must not land on a worker that cannot enforce it,
// because the alternative is a sandbox the control plane reports as walled
// while it runs with no route policy at all.
func (s *PoderStore) SelectBestFor(region, providerType string, require []string, tenant string) (*PoderInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var best *PoderInfo
	var bestScore float64 = 999999 // lower is better

	for _, poder := range s.poders {
		// Skip offline nodes.
		if poder.State != PoderStateOnline {
			continue
		}

		// Filter by region when specified.
		if region != "" && poder.Region != region {
			continue
		}

		// Filter by provider type when specified.
		if providerType != "" && poder.ProviderType != providerType {
			continue
		}

		// Skip nodes that have reached their container limit.
		if poder.Usage.Containers >= poder.Resources.MaxContainers {
			continue
		}

		// Skip nodes that belong to a different tenant. An empty tenant on the
		// worker means "unscoped" — the self-hosted fleet — and stays eligible.
		if tenant != "" && poder.Workspace != "" && poder.Workspace != tenant {
			continue
		}

		// Skip nodes that cannot enforce what this sandbox needs.
		missing := false
		for _, cap := range require {
			if !poder.HasCapability(cap) {
				missing = true
				break
			}
		}
		if missing {
			continue
		}

		// Container ratio — lower container count means lower (better) score.
		containerScore := float64(poder.Usage.Containers) / float64(poder.Resources.MaxContainers)
		// CPU utilization.
		cpuScore := poder.Usage.CPUUsage
		// Memory utilization.
		memoryScore := poder.Usage.MemoryUsage

		// Weighted composite score.
		totalScore := containerScore*0.6 + cpuScore*0.2 + memoryScore*0.2

		if totalScore < bestScore {
			bestScore = totalScore
			best = poder
		}
	}

	if best == nil {
		return nil, fmt.Errorf("no available poder found")
	}

	return best.clone(), nil
}

// UpdateUsage atomically updates the usage stats for a Poder node via a callback.
func (s *PoderStore) UpdateUsage(id string, fn func(*PoderUsage)) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	poder, ok := s.poders[id]
	if !ok {
		return fmt.Errorf("poder %s not found", id)
	}

	fn(&poder.Usage)
	return nil
}

// SetOffline marks a Poder node as offline.
func (s *PoderStore) SetOffline(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if poder, ok := s.poders[id]; ok {
		poder.State = PoderStateOffline
	}
}

// SetOnline marks a Poder node online again.
//
// The tunnel is the authority: a worker that is serving its sandboxes is not
// offline because one HTTPS heartbeat missed. Without this, a worker whose
// heartbeat channel is flaky (a local proxy, a reset connection) disappears from
// placement and from the operator's list while it keeps running sandboxes.
func (s *PoderStore) SetOnline(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	poder, ok := s.poders[id]
	if !ok {
		return fmt.Errorf("poder %s not found", id)
	}
	poder.State = PoderStateOnline
	poder.LastHeartbeat = time.Now()
	return nil
}

// Delete removes the Poder record from the store.
func (s *PoderStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.poders[id]; !ok {
		return fmt.Errorf("poder %s not found", id)
	}
	delete(s.poders, id)
	return nil
}

// clone returns a copy a caller may keep. The store mutates its records in
// place (Heartbeat, SetOffline, UpdateUsage), so handing out the live pointer
// let a reader race with those writes; Capabilities is a slice, so the struct
// copy alone would still share its backing array.
func (p *PoderInfo) clone() *PoderInfo {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Capabilities = append([]string(nil), p.Capabilities...)
	return &cp
}
