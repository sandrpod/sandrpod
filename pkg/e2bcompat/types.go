// Copyright 2026 SandrPod Contributors
// Package e2bcompat implements a wire-protocol-compatible gateway for the E2B
// SDKs (e2b / e2b-code-interpreter). The goal is a zero-config drop-in: point
// the unmodified E2B SDK at a SandrPod deployment via E2B_DOMAIN + an
// e2b_<hex> API key and it just works.
//
// E2B has two planes (see docs/E2B_COMPAT.md):
//   - control plane at https://api.<domain>  — REST/OpenAPI, X-API-KEY auth
//   - per-sandbox envd at https://<port>-<sandboxID>.<domain> — connect-rpc
//
// This package terminates BOTH at the SandrPod server: control-plane handlers
// map onto a SandboxBackend (our scheduler/store) and the envd connect-rpc
// services map onto an EnvdBackend (our toolbox, reached over the tunnel).
package e2bcompat

import (
	"encoding/json"
	"fmt"
	"time"
)

// The schemas below mirror E2B's spec/openapi.yml exactly (field names and JSON
// tags) so the SDK's generated client deserializes our responses unchanged.

// NewSandbox is the POST /sandboxes request body.
type NewSandbox struct {
	TemplateID          string            `json:"templateID"`
	Timeout             int32             `json:"timeout,omitempty"` // seconds; E2B default 15
	AutoPause           bool              `json:"autoPause,omitempty"`
	AutoPauseMemory     *bool             `json:"autoPauseMemory,omitempty"`
	Secure              bool              `json:"secure,omitempty"`
	AllowInternetAccess *bool             `json:"allow_internet_access,omitempty"`
	Metadata            map[string]string `json:"metadata,omitempty"`
	EnvVars             map[string]string `json:"envVars,omitempty"`
	// CPUCount is the 2.64+ per-create CPU request (cpuCount). Older SDKs
	// leave it unset; the backend then uses its declared default.
	CPUCount int32 `json:"cpuCount,omitempty"`
	// Network is the E2B create-time network policy. allow_out/deny_out are
	// translated to the egress policy; rules (per-method HTTP rules) are not
	// implemented and are refused rather than silently ignored.
	Network *E2BNetwork `json:"network,omitempty"`
	// Tenant is NOT part of E2B's wire format. The gateway fills it from the
	// authenticated identity so the backend can scope placement the same way
	// the native API does; a single-tenant host leaves it empty.
	Tenant string `json:"-"`
	// PoderID pins a server-internal create (fork) to the worker holding the
	// source snapshot image. It is not part of E2B's wire format.
	PoderID string `json:"-"`
}

// E2BNetwork is the subset of the SDK's SandboxNetworkOpts this deployment
// understands. Rules is the full per-domain HTTP rule set; it is decoded so
// the gateway can reject it explicitly instead of pretending to enforce it.
type E2BNetwork struct {
	AllowOut           []string                   `json:"allow_out,omitempty"`
	DenyOut            []string                   `json:"deny_out,omitempty"`
	Rules              map[string]json.RawMessage `json:"rules,omitempty"`
	AllowPublicTraffic *bool                      `json:"allow_public_traffic,omitempty"`
	MaskRequestHost    string                     `json:"mask_request_host,omitempty"`
}

// UnmarshalJSON accepts both wire spellings. The generated SDK clients send
// camelCase (allowOut, denyOut, allowPublicTraffic, maskRequestHost) while the
// OpenAPI examples and hand-written clients use snake_case. Accepting only one
// silently dropped the policy: the sandbox was created and reached the open
// internet, which is the worst possible failure for an allow-list.
func (n *E2BNetwork) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	pick := func(keys ...string) (json.RawMessage, bool) {
		for _, k := range keys {
			if v, ok := raw[k]; ok {
				return v, true
			}
		}
		return nil, false
	}
	// A field of the wrong type must fail the request, not be dropped: an empty
	// allow-list is "no restriction" downstream (pkg/server/e2bgateway.go), so
	// ignoring the error would open the sandbox to the internet while the caller
	// believes it asked for an allow-list.
	if v, ok := pick("allowOut", "allow_out"); ok {
		if err := json.Unmarshal(v, &n.AllowOut); err != nil {
			return fmt.Errorf("allowOut must be a list of hosts: %w", err)
		}
	}
	if v, ok := pick("denyOut", "deny_out"); ok {
		if err := json.Unmarshal(v, &n.DenyOut); err != nil {
			return fmt.Errorf("denyOut must be a list of hosts: %w", err)
		}
	}
	if v, ok := pick("rules"); ok {
		if err := json.Unmarshal(v, &n.Rules); err != nil {
			return fmt.Errorf("rules must be an object of per-method rules: %w", err)
		}
	}
	if v, ok := pick("allowPublicTraffic", "allow_public_traffic"); ok {
		var b bool
		if err := json.Unmarshal(v, &b); err != nil {
			return fmt.Errorf("allowPublicTraffic must be a boolean: %w", err)
		}
		n.AllowPublicTraffic = &b
	}
	if v, ok := pick("maskRequestHost", "mask_request_host"); ok {
		if err := json.Unmarshal(v, &n.MaskRequestHost); err != nil {
			return fmt.Errorf("maskRequestHost must be a string: %w", err)
		}
	}
	return nil
}

// Sandbox is the POST /sandboxes (and resume) response.
type Sandbox struct {
	TemplateID         string  `json:"templateID"`
	SandboxID          string  `json:"sandboxID"`
	Alias              string  `json:"alias,omitempty"`
	ClientID           string  `json:"clientID"` // deprecated in E2B, still emitted
	EnvdVersion        string  `json:"envdVersion"`
	EnvdAccessToken    string  `json:"envdAccessToken,omitempty"`
	TrafficAccessToken *string `json:"trafficAccessToken,omitempty"`
	Domain             *string `json:"domain,omitempty"`
}

// ListedSandbox is one element of the GET /sandboxes response array.
type ListedSandbox struct {
	TemplateID  string            `json:"templateID"`
	SandboxID   string            `json:"sandboxID"`
	Alias       string            `json:"alias,omitempty"`
	ClientID    string            `json:"clientID"`
	StartedAt   time.Time         `json:"startedAt"`
	EndAt       time.Time         `json:"endAt"`
	CPUCount    int32             `json:"cpuCount"`
	MemoryMB    int32             `json:"memoryMB"`
	DiskSizeMB  int32             `json:"diskSizeMB"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	State       SandboxState      `json:"state"`
	EnvdVersion string            `json:"envdVersion"`
}

// SandboxDetail is the GET /sandboxes/{id} response.
type SandboxDetail struct {
	TemplateID          string            `json:"templateID"`
	SandboxID           string            `json:"sandboxID"`
	Alias               string            `json:"alias,omitempty"`
	ClientID            string            `json:"clientID"`
	StartedAt           time.Time         `json:"startedAt"`
	EndAt               time.Time         `json:"endAt"`
	EnvdVersion         string            `json:"envdVersion"`
	EnvdAccessToken     string            `json:"envdAccessToken,omitempty"`
	AllowInternetAccess *bool             `json:"allowInternetAccess,omitempty"`
	Domain              *string           `json:"domain,omitempty"`
	CPUCount            int32             `json:"cpuCount"`
	MemoryMB            int32             `json:"memoryMB"`
	DiskSizeMB          int32             `json:"diskSizeMB"`
	Metadata            map[string]string `json:"metadata,omitempty"`
	State               SandboxState      `json:"state"`
}

// SandboxState mirrors E2B's enum.
type SandboxState string

const (
	StateRunning SandboxState = "running"
	StatePaused  SandboxState = "paused"
)

// SetTimeoutRequest is POST /sandboxes/{id}/timeout.
type SetTimeoutRequest struct {
	Timeout int32 `json:"timeout"`
}

// RefreshRequest is POST /sandboxes/{id}/refreshes.
type RefreshRequest struct {
	Duration int32 `json:"duration,omitempty"`
}

// ResumeRequest is POST /sandboxes/{id}/resume.
type ResumeRequest struct {
	Timeout int32 `json:"timeout,omitempty"`
}

// InvalidError is a request the gateway understood and refuses: the control
// plane maps it to 400 rather than the generic 500 a backend failure gets.
type InvalidError struct{ Msg string }

func (e InvalidError) Error() string { return e.Msg }

// apiError is E2B's error envelope (spec Error schema: {code, message}).
type apiError struct {
	Code    int32  `json:"code"`
	Message string `json:"message"`
}

// DefaultEnvdVersion is what we report for the in-sandbox daemon. Chosen high
// enough that the SDK's version gates take the modern code paths: 0.5.2 enables
// CloseStdin (implemented by /process.Process/CloseStdin) and the default-user
// URL shape. It stays below 0.5.7 on purpose — that gate switches uploads to
// raw octet-stream, which is a separate wire change and not needed here.
const DefaultEnvdVersion = "0.5.2"

// DefaultTimeoutSeconds mirrors E2B's create default.
const DefaultTimeoutSeconds int32 = 15

// DefaultDiskSizeMB is the disk size this deployment reports for a sandbox.
// Docker volumes have no portable per-volume quota, so it is a declared size
// (matching the plan's storage reservation), not a filesystem limit.
const DefaultDiskSizeMB int32 = 2048
