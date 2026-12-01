// Copyright 2026 SandrPod Contributors
// Sandbox Store - in-memory sandbox storage

package sandpod

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sandrpod/sandrpod/pkg/egress"
)

// SandboxInfo holds metadata about a sandbox instance.
type SandboxInfo struct {
	ID string `json:"id"`
	// Name is the routing key: globally unique and immutable. Every URL, Host,
	// container and tunnel identifier uses it. Records created before
	// tenant-scoped names carry the old user-facing name here (so old links keep
	// working); new records get sb-<hex>.
	Name string `json:"routing_id"`
	// DisplayName is the name the user chose, unique per workspace (Owner) rather
	// than globally. API paths address sandboxes by this name and resolve it
	// within the caller's tenant.
	DisplayName  string `json:"name"`
	Region       string `json:"region"`
	ProviderType string `json:"provider_type,omitempty"` // provider type: local, aws, aliyun, azure, gcp
	InstanceType string `json:"instance_type"`
	ImageID      string `json:"image_id,omitempty"`
	// Desktop marks a sandbox whose screen can be watched/driven (KasmVNC on 6901).
	// The console used to infer this from the image name, which broke the moment an
	// image was not called "...desktop". Set at create time, it is a fact.
	Desktop bool   `json:"desktop,omitempty"`
	State   State  `json:"state"`
	IP      string `json:"ip,omitempty"`
	// Owner is the auth-token name that created the sandbox. Empty on records
	// created before multi-token auth (or with auth disabled); empty-owner
	// records are visible to every authenticated caller for upgrade smoothness.
	Owner string `json:"owner,omitempty"`
	// TTLSeconds > 0 = reap after this many idle seconds (per-sandbox override).
	TTLSeconds int64 `json:"ttl_seconds,omitempty"`
	// CPUCores and MemoryMB are what the create request reserved (0 = the
	// substrate's default). Kept on the record because metering and the
	// lifecycle events have to report what was reserved, and the request is
	// long gone by the time a sandbox is listed or reaped.
	CPUCores float64 `json:"cpu_cores,omitempty"`
	MemoryMB int64   `json:"memory_mb,omitempty"`
	// StorageMB is the workspace volume this sandbox reserves. It is a plan
	// budget, not a filesystem-enforced quota: Docker volumes have no portable
	// size limit, so the control plane accounts for it the same way it accounts
	// for vCPU and memory and refuses a create that would exceed the plan.
	StorageMB int64 `json:"storage_mb,omitempty"`
	// PrivatePorts requires the signed preview URL or an API key on every
	// public in-sandbox port, not only the desktop/debugger ones. E2B's
	// allowPublicTraffic=false maps here.
	PrivatePorts bool `json:"private_ports,omitempty"`
	GPU          int  `json:"gpu,omitempty"`
	// Runtime is the container runtime that was requested at create time:
	// "runc" (the default) or "gvisor". Empty on records created before the
	// field existed, which means the deployment default.
	Runtime     string `json:"runtime,omitempty"`
	PoderID     string `json:"poder_id,omitempty"`     // owning Poder ID
	PoderURL    string `json:"poder_url,omitempty"`    // Poder API URL
	ContainerID string `json:"container_id,omitempty"` // actual container ID
	ProxyURL    string `json:"proxy_url,omitempty"`    // Toolbox proxy URL
	APIURL      string `json:"api_url,omitempty"`
	// Runtime environment info (for AI-generated executable scripts)
	Arch         string            `json:"arch,omitempty"`       // e.g. amd64, arm64 (inherited from Poder host)
	OS           string            `json:"os,omitempty"`         // e.g. linux
	OSVersion    string            `json:"os_version,omitempty"` // e.g. Ubuntu 22.04.3 LTS
	CreatedAt    time.Time         `json:"created_at"`
	LastActivity time.Time         `json:"last_activity"`
	Labels       map[string]string `json:"labels,omitempty"`
	// Network is the egress allow-list this sandbox came with, as written at
	// create time. It is stored here (not only on the job) so the policy
	// outlives provisioning and can be served to the sandbox that enforces it
	// — `GET /api/v1/sandboxes/{name}/egress`. Nil means "no policy was
	// requested"; whether that means "no egress" or "unrestricted egress"
	// depends on the enforcement point, which is why the agent's mode is
	// explicit (`-egress-mode=server` denies until the control plane answers).
	Network *egress.Policy `json:"network,omitempty"`
}

// CreateSandboxRequest is the request body for creating a sandbox.
type CreateSandboxRequest struct {
	// Name is the user's chosen name on the wire. The control plane replaces it
	// with the generated routing key before provisioning and keeps the original
	// in DisplayName, so the request that reaches a worker is globally unique.
	Name string `json:"name"`
	// DisplayName is the user-facing name while Name is a routing key. Set by
	// the control plane; a client-supplied value is overwritten.
	DisplayName  string `json:"display_name,omitempty"`
	Region       string `json:"region"`
	ProviderType string `json:"provider_type"` // provider type: local, aws, aliyun, azure, gcp
	InstanceType string `json:"instance_type"`
	ImageID      string `json:"image_id,omitempty"`
	Desktop      bool   `json:"desktop,omitempty"`
	// EnvVars are set on the sandbox container, so every process inside it
	// inherits them. The E2B SDK's Sandbox.create(envs=…) lands here; putting
	// them on the container (rather than each command) also covers the Jupyter
	// kernel the code interpreter starts.
	EnvVars map[string]string `json:"env_vars,omitempty"`
	// TTLSeconds, when > 0, overrides the server's idle timeout for this
	// sandbox: it is reaped after this many seconds without activity, even if
	// the global idle reaper is otherwise disabled.
	TTLSeconds int64 `json:"ttl_seconds,omitempty"`
	// CPUCores and MemoryMB, when > 0, cap the sandbox container's resources
	// (local/docker poders only). Field names match CreatePodRequest so they
	// pass straight through the server → poder forwarding.
	CPUCores float64 `json:"cpu_cores,omitempty"`
	MemoryMB int64   `json:"memory_mb,omitempty"`
	// StorageMB is the workspace volume reservation. 0 means the deployment
	// default; the hosted build's admission gate adds it to the workspace's
	// plan budget. It is a reservation (Docker volumes have no portable size
	// limit), not a promise that a container cannot write past it.
	StorageMB int64 `json:"storage_mb,omitempty"`
	// Labels are stored on the record and the container. They are how the
	// gateway remembers a client's intent (E2B autoPause) and how the console's
	// metadata filter finds a sandbox.
	Labels map[string]string `json:"labels,omitempty"`
	// PrivatePorts maps E2B allowPublicTraffic=false: every public port needs
	// the signed URL or an API key, not just desktop/debugger ports.
	PrivatePorts bool `json:"private_ports,omitempty"`
	// GPU is how many GPUs the sandbox needs (0 = none). Placement requires a
	// worker advertising the gpu capability; the container gets DeviceRequests.
	GPU int `json:"gpu,omitempty"`
	// Runtime selects the container runtime: "" or "runc" for Docker's default,
	// "gvisor" for runsc. A gVisor sandbox is only placed on a worker that
	// advertises the gvisor capability, because a worker without runsc would
	// otherwise run it unwrapped while the record claimed otherwise.
	Runtime string `json:"runtime,omitempty"`
	// Workspace is the tenant this sandbox belongs to. It is NOT part of the
	// wire format: the control plane fills it from the caller's identity and
	// uses it only to choose a worker. Empty means "no placement scoping".
	Workspace string `json:"-"`
	// Tenant is the same identity carried to the poder, which uses it to put
	// the container on a per-tenant Docker network. It is not a user-facing
	// field; the server derives it from Workspace.
	Tenant string `json:"tenant,omitempty"`
	// Async makes POST /sandboxes return a job id immediately and provision in
	// the background; poll GET /api/v1/jobs/{id} (or the sandbox state) for
	// progress. Cloud provisioning takes minutes — long synchronous responses
	// are routinely killed by intermediate proxies.
	Async bool `json:"async,omitempty"`
	// PoderID pins this sandbox to one worker: "the node I registered", or a
	// platform experience node. Placement is skipped; the scheduler validates
	// the worker exists, is online, and accepts this tenant (its own, or an
	// unscoped platform node). Empty = automatic placement.
	PoderID string `json:"poder_id,omitempty"`
	// PersistData mounts a volume at /workspace so the sandbox's files survive
	// the container. Defaults to true for container workers: an idle sandbox is
	// stopped to release CPU/memory and resumed later with its data intact.
	PersistData bool `json:"persist_data,omitempty"`
	// Network is the egress allow-list for this sandbox. Validated at create
	// time (a policy that does not parse is a 400, not a sandbox that starts
	// and then denies everything), stored with the record, and handed to the
	// sandbox that enforces it. See docs/EGRESS_POLICY.md.
	Network *egress.Policy `json:"network,omitempty"`
}

// UpdateJobStatusRequest is the request body for updating a job's status.
type UpdateJobStatusRequest struct {
	Status       JobStatus  `json:"status"`
	ErrorMessage string     `json:"error_message,omitempty"`
	Result       *JobResult `json:"result,omitempty"`
}

// ExecuteCodeRequest is the request body for executing code in a sandbox.
type ExecuteCodeRequest struct {
	Language string `json:"language"` // language: python, node, bash
	Code     string `json:"code"`
}

// Default resource reservations. A create that omits them used to reach Docker
// as zero, which Docker reads as "unlimited" — one sandbox could then take the
// whole host. The console already displayed these as the implied defaults, so
// making them explicit keeps the record, the meter and the container agreeing.
const (
	DefaultCPUCores = 1
	DefaultMemoryMB = 1024
	// DefaultStorageMB mirrors the E2B diskSizeMB this deployment reports.
	DefaultStorageMB = 2048
)

// Container runtimes a sandbox may request. Empty means "the deployment
// default", which is Docker's runc.
const (
	SandboxRuntimeRunc   = "runc"
	SandboxRuntimeGVisor = "gvisor"
)

// NormalizeSandboxRuntime canonicalizes the user-facing runtime spelling.
// "runsc" is accepted as an alias because that is the Docker runtime name a
// worker operator sees in `docker info`; the API and the store use "gvisor".
func NormalizeSandboxRuntime(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case SandboxRuntimeRunc:
		return SandboxRuntimeRunc, nil
	case SandboxRuntimeGVisor, "runsc":
		return SandboxRuntimeGVisor, nil
	default:
		return "", fmt.Errorf("unsupported runtime %q: use %q or %q", raw, SandboxRuntimeRunc, SandboxRuntimeGVisor)
	}
}

// ValidateRuntime canonicalizes the request's runtime and rejects combinations
// this iteration cannot support. GPU passthrough under gVisor is not part of
// the supported surface; accepting it would produce a sandbox that fails deep
// inside the driver rather than at the API.
func (r *CreateSandboxRequest) ValidateRuntime() error {
	rt, err := NormalizeSandboxRuntime(r.Runtime)
	if err != nil {
		return err
	}
	r.Runtime = rt
	if r.Runtime == SandboxRuntimeGVisor && r.GPU > 0 {
		return fmt.Errorf("GPU sandboxes cannot use the gVisor runtime in this release; create the sandbox with runtime=runc")
	}
	return nil
}

// ApplyResourceDefaults fills unset CPU/memory/storage reservations in place.
// It is called at every create entry point, including the pinned-worker path
// that does not go through the scheduler.
func (r *CreateSandboxRequest) ApplyResourceDefaults() {
	if r.CPUCores <= 0 {
		r.CPUCores = DefaultCPUCores
	}
	if r.MemoryMB <= 0 {
		r.MemoryMB = DefaultMemoryMB
	}
	if r.StorageMB <= 0 {
		r.StorageMB = DefaultStorageMB
	}
}

// SandboxStore is the in-memory sandbox store.
type SandboxStore struct {
	mu        sync.RWMutex
	sandboxes map[string]*SandboxInfo
	// byDisplay maps owner → display name → routing key. The display name is
	// unique per owner (tenant), not globally.
	byDisplay map[string]map[string]string
}

// NewSandboxStore creates a new SandboxStore.
func NewSandboxStore() *SandboxStore {
	return &SandboxStore{
		sandboxes: make(map[string]*SandboxInfo),
		byDisplay: make(map[string]map[string]string),
	}
}

// Add inserts a new sandbox into the store.
func (s *SandboxStore) Add(sb *SandboxInfo) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	stored := *sb
	if stored.DisplayName == "" {
		stored.DisplayName = stored.Name // records created before display names
	}
	if _, exists := s.sandboxes[stored.Name]; exists {
		return fmt.Errorf("sandbox %s already exists", stored.Name)
	}
	if s.byDisplay[stored.Owner] != nil {
		if _, exists := s.byDisplay[stored.Owner][stored.DisplayName]; exists {
			return fmt.Errorf("sandbox name %q is already taken in this workspace", stored.DisplayName)
		}
	}

	s.sandboxes[stored.Name] = &stored
	if s.byDisplay[stored.Owner] == nil {
		s.byDisplay[stored.Owner] = make(map[string]string)
	}
	s.byDisplay[stored.Owner][stored.DisplayName] = stored.Name
	return nil
}

// Get retrieves a sandbox by routing key.
func (s *SandboxStore) Get(name string) (*SandboxInfo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	sb, ok := s.sandboxes[name]
	return sb, ok
}

// GetByName resolves a tenant-scoped display name to its record.
func (s *SandboxStore) GetByName(owner, name string) (*SandboxInfo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	key, ok := s.byDisplay[owner][name]
	if !ok {
		return nil, false
	}
	sb, ok := s.sandboxes[key]
	return sb, ok
}

// Update applies an update function to an existing sandbox.
func (s *SandboxStore) Update(name string, updateFn func(*SandboxInfo)) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	sb, ok := s.sandboxes[name]
	if !ok {
		return fmt.Errorf("sandbox %s not found", name)
	}

	// Copy-on-write: List/Get hand out pointers that readers inspect without the
	// lock (status polls, the console), so mutating the live record raced with
	// them. Replace the entry instead; the old object stays frozen.
	next := *sb
	updateFn(&next)
	if next.DisplayName == "" {
		next.DisplayName = next.Name
	}
	if next.Name != name {
		return fmt.Errorf("sandbox routing key is immutable (%q -> %q)", name, next.Name)
	}
	// The display index is keyed by (owner, display name), so a change to
	// *either* moves the entry. Watching only the name left an owner backfill —
	// a direct agent's reconnect claiming a legacy ownerless record — resolving
	// under the old (empty) owner, where GetByName(owner, name) never looked.
	if next.Owner != sb.Owner || next.DisplayName != sb.DisplayName {
		if m := s.byDisplay[next.Owner]; m != nil {
			if other, taken := m[next.DisplayName]; taken && other != next.Name {
				return fmt.Errorf("sandbox name %q is already taken in this workspace", next.DisplayName)
			}
		}
		if m := s.byDisplay[sb.Owner]; m != nil && m[sb.DisplayName] == sb.Name {
			delete(m, sb.DisplayName)
		}
		if s.byDisplay[next.Owner] == nil {
			s.byDisplay[next.Owner] = make(map[string]string)
		}
		s.byDisplay[next.Owner][next.DisplayName] = next.Name
	}
	s.sandboxes[name] = &next
	return nil
}

// List returns all sandboxes in the store.
func (s *SandboxStore) List() []*SandboxInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make([]*SandboxInfo, 0, len(s.sandboxes))
	for _, sb := range s.sandboxes {
		result = append(result, sb)
	}
	return result
}

// ListByPoderID returns all sandboxes belonging to the given Poder.
func (s *SandboxStore) ListByPoderID(poderID string) []*SandboxInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make([]*SandboxInfo, 0)
	for _, sb := range s.sandboxes {
		if sb.PoderID == poderID {
			result = append(result, sb)
		}
	}
	return result
}

// Delete removes a sandbox from the store by name.
func (s *SandboxStore) Delete(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	sb, ok := s.sandboxes[name]
	if !ok {
		return fmt.Errorf("sandbox %s not found", name)
	}

	delete(s.sandboxes, name)
	// The display index is the name-uniqueness index. Leaving it behind makes a
	// deleted display name look taken forever (and a later create fails 409 with
	// no row behind it). Remove the owner bucket too when it becomes empty.
	if byOwner := s.byDisplay[sb.Owner]; byOwner != nil {
		delete(byOwner, sb.DisplayName)
		if len(byOwner) == 0 {
			delete(s.byDisplay, sb.Owner)
		}
	}
	return nil
}

// ListPage returns one page ordered newest-first, for the admin view.
func (s *SandboxStore) ListPage(limit, offset int) []*SandboxInfo {
	s.mu.RLock()
	list := make([]*SandboxInfo, 0, len(s.sandboxes))
	for _, sb := range s.sandboxes {
		list = append(list, sb)
	}
	s.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
	return pageSlice(list, limit, offset)
}

// ListByOwnerPage returns a tenant's page. Legacy ownerless records are not
// included: they belong to no tenant and are admin-only (canAccessSandbox).
func (s *SandboxStore) ListByOwnerPage(owner string, limit, offset int) []*SandboxInfo {
	s.mu.RLock()
	list := make([]*SandboxInfo, 0)
	for _, sb := range s.sandboxes {
		if sb.Owner == owner {
			list = append(list, sb)
		}
	}
	s.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
	return pageSlice(list, limit, offset)
}

func pageSlice(list []*SandboxInfo, limit, offset int) []*SandboxInfo {
	if offset < 0 {
		offset = 0
	}
	if offset >= len(list) {
		return []*SandboxInfo{}
	}
	list = list[offset:]
	if limit > 0 && limit < len(list) {
		list = list[:limit]
	}
	return list
}
