// Copyright 2026 SandrPod Contributors
// Poder core interface

package poder

import (
	"context"
	"time"

	"github.com/sandrpod/sandrpod/pkg/egress"
)

// PodState represents the lifecycle state of a pod.
type PodState string

const (
	PodStatePending  PodState = "PENDING"
	PodStateStarting PodState = "STARTING"
	PodStateRunning  PodState = "RUNNING"
	PodStateStopping PodState = "STOPPING"
	PodStateStopped  PodState = "STOPPED"
	PodStateError    PodState = "ERROR"
)

// PodInfo holds information about a running pod.
type PodInfo struct {
	ID           string    // Pod ID (Sandbox ID)
	Name         string    // Pod name
	Region       string    // Region
	Provider     string    // Cloud provider
	InstanceType string    // Instance type
	State        PodState  // Current state
	IP           string    // Container IP address
	CreatedAt    time.Time // Creation timestamp
	LastActivity time.Time // Last activity timestamp
}

// CreatePodRequest is the request payload for creating a pod.
//
// JSON tags are required because sandpod-server marshals an upstream
// CreateSandboxRequest (which has snake_case json tags) and forwards the
// JSON over the tunnel to this struct on the Poder side. Without explicit
// tags, Go's case-insensitive default field matching fails on snake_case
// keys like "image_id" → "ImageID" (underscore breaks the match), so the
// field silently stays at its zero value and the Poder docker driver
// fell back to the default toolbox image regardless of caller intent.
type CreatePodRequest struct {
	Name         string `json:"name"`
	Region       string `json:"region,omitempty"`
	InstanceType string `json:"instance_type,omitempty"`
	ImageID      string `json:"image_id,omitempty"`
	// EnvVars are the sandbox-level environment variables (E2B's envVars).
	// They are applied to the container so every process inherits them; the
	// toolbox's own variables are appended after these and win on collision.
	EnvVars map[string]string `json:"env_vars,omitempty"`
	// Tenant scopes the container to a per-tenant Docker network. Two tenants
	// on the same worker must not share a bridge (a sandbox can otherwise reach
	// every other sandbox's toolbox). Empty keeps the legacy shared network for
	// single-tenant/self-hosted deployments.
	Tenant        string            `json:"tenant,omitempty"`
	Provider      string            `json:"provider,omitempty"`
	NetworkConfig *NetworkConfig    `json:"network_config,omitempty"`
	DiskConfig    *DiskConfig       `json:"disk_config,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	// Network is the egress allow-list for this pod, forwarded verbatim from
	// the sandbox's create request. The docker driver enforces it with a
	// per-pod internal network and a proxy on its gateway; a driver that
	// cannot enforce it refuses the create rather than silently ignoring the
	// policy (see docker.go).
	Network *egress.Policy `json:"network,omitempty"`
	// CPUCores and MemoryMB, when > 0, cap the container's resources.
	CPUCores float64 `json:"cpu_cores,omitempty"`
	MemoryMB int64   `json:"memory_mb,omitempty"`
	// GPU is the number of GPUs to expose (0 = none). Implemented with docker's
	// DeviceRequests; a driver without that support rejects the create instead of
	// silently running CPU-only.
	GPU int `json:"gpu,omitempty"`
	// Runtime is the requested container runtime: "" or "runc" (Docker's
	// default), or "gvisor" (runsc). The docker driver refuses gvisor when the
	// daemon has no runsc registered rather than silently creating a runc
	// container under a gvisor record.
	Runtime string `json:"runtime,omitempty"`
	// PersistData mounts a docker volume at /workspace so the sandbox's files
	// survive the container: an idle sandbox is stopped (not deleted) to release
	// CPU and memory, and resumed later with its data intact. Drivers that
	// cannot offer a volume refuse or ignore it explicitly.
	PersistData bool `json:"persist_data,omitempty"`
	// Bootstrap configuration
	APIURL       string `json:"api_url,omitempty"`       // Toolbox API URL
	PoderVersion string `json:"poder_version,omitempty"` // Poder version
	LogLevel     string `json:"log_level,omitempty"`     // Log level
}

// NetworkConfig holds network configuration for a pod.
type NetworkConfig struct {
	VpcID         string `json:"vpc_id,omitempty"`
	SubnetID      string `json:"subnet_id,omitempty"`
	SecurityGroup string `json:"security_group,omitempty"`
}

// DiskConfig holds disk configuration for a pod.
type DiskConfig struct {
	SizeGiB    int    `json:"size_gib,omitempty"`
	VolumeType string `json:"volume_type,omitempty"`
}

// CommandResult holds the output of a remotely executed command.
type CommandResult struct {
	Output     string    // Standard output
	ExitCode   int       // Exit code
	Stderr     string    // Standard error output
	ExecutedAt time.Time // Execution timestamp
}

// HealthStatus reports the health of a pod and its services.
type HealthStatus struct {
	PodReady     bool // Pod is running
	DockerReady  bool // Docker is installed and running
	ToolboxReady bool // Toolbox service is started
	APIReachable bool // API endpoint is reachable
}

// Poder is the interface for a pod executor.
type Poder interface {
	// Metadata
	Name() string        // Poder identifier: aws-runner, azure-runner
	DisplayName() string // Human-readable display name
	Region() string      // Region this Poder manages

	// Pod lifecycle
	CreatePod(ctx context.Context, req *CreatePodRequest) (*PodInfo, error)
	DeletePod(ctx context.Context, podID string) error
	GetPod(ctx context.Context, podID string) (*PodInfo, error)
	ListPods(ctx context.Context) ([]*PodInfo, error)

	// Pod pause/resume (used for Start/Stop)
	PausePod(ctx context.Context, podID string) error
	UnpausePod(ctx context.Context, podID string) error

	// SnapshotPod commits the pod's current state to a new image, returning the
	// image reference (name:tag or image ID).
	// owner is the sandbox's owner as the control plane knows it; it is written
	// on the image so the snapshot stays attributable after the sandbox record
	// is gone.
	SnapshotPod(ctx context.Context, podID, imageName, owner string) (string, error)

	// Remote execution
	ExecuteCommand(ctx context.Context, podID, command string) (*CommandResult, error)

	// Health checks
	WaitUntilRunning(ctx context.Context, podID string, timeout time.Duration) error
	GetHealthStatus(ctx context.Context, podID string) (*HealthStatus, error)

	// Logs
	GetPodLogs(ctx context.Context, podID string, tail string) (string, error)

	// Cleanup
	Cleanup(ctx context.Context) error
}
