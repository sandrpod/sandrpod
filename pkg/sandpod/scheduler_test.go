// Copyright 2026 SandrPod Contributors
// Unit tests for Scheduler

package sandpod

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sandrpod/sandrpod/pkg/egress"
)

// mockPoderRepo is a minimal implementation of PoderRepository for testing.
type mockPoderRepo struct {
	selectBestFn    func(region, providerType string) (*PoderInfo, error)
	selectBestForFn func(region, providerType string, require []string, tenant string) (*PoderInfo, error)
	listFn          func() []*PoderInfo
	getFn           func(id string) (*PoderInfo, bool)
}

func (m *mockPoderRepo) Register(req *RegisterPoderRequest) (*PoderInfo, error) {
	return nil, nil
}

func (m *mockPoderRepo) Heartbeat(id string, usage *HeartbeatRequest) error {
	return nil
}

func (m *mockPoderRepo) Get(id string) (*PoderInfo, bool) {
	if m.getFn != nil {
		return m.getFn(id)
	}
	return nil, false
}

func (m *mockPoderRepo) List() []*PoderInfo {
	if m.listFn != nil {
		return m.listFn()
	}
	return nil
}

func (m *mockPoderRepo) SelectBest(region, providerType string) (*PoderInfo, error) {
	return m.selectBestFn(region, providerType)
}

func (m *mockPoderRepo) SelectBestFor(region, providerType string, require []string, tenant string) (*PoderInfo, error) {
	if m.selectBestForFn != nil {
		return m.selectBestForFn(region, providerType, require, tenant)
	}
	p, err := m.selectBestFn(region, providerType)
	if err != nil || p == nil || len(require) == 0 {
		return p, err
	}
	for _, c := range require {
		if !p.HasCapability(c) {
			return nil, fmt.Errorf("no available poder with capability %q", c)
		}
	}
	return p, nil
}

func (m *mockPoderRepo) UpdateUsage(id string, fn func(*PoderUsage)) error {
	return nil
}

func (m *mockPoderRepo) SetOffline(id string) {}

func (m *mockPoderRepo) SetOnline(id string) error { return nil }

func (m *mockPoderRepo) Delete(id string) error {
	return nil
}

// Verify mockPoderRepo satisfies PoderRepository at compile time.
var _ PoderRepository = (*mockPoderRepo)(nil)

func TestShellQuoteSingleValue(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "plain string unchanged",
			input:    "hello",
			expected: "hello",
		},
		{
			name:     "string with single quote is escaped",
			input:    "it's",
			expected: "it'\\''s",
		},
		{
			name:     "empty string returns empty",
			input:    "",
			expected: "",
		},
		{
			name:     "multiple single quotes all escaped",
			input:    "it's a 'test'",
			expected: "it'\\''s a '\\''test'\\''",
		},
		{
			name:     "single quote only",
			input:    "'",
			expected: "'\\''",
		},
		{
			name:     "no special chars",
			input:    "http://localhost:8080",
			expected: "http://localhost:8080",
		},
		{
			name:     "url with path",
			input:    "https://api.example.com/v1",
			expected: "https://api.example.com/v1",
		},
		{
			name:     "string starting and ending with single quote",
			input:    "'wrapped'",
			expected: "'\\''wrapped'\\''",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := shellQuoteSingleValue(tc.input)
			if got != tc.expected {
				t.Errorf("shellQuoteSingleValue(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

func TestScheduler_ScheduleSandboxCreation_HappyPath(t *testing.T) {
	expectedPoder := &PoderInfo{
		ID:           "poder-abc",
		Name:         "poder-abc",
		URL:          "http://poder-abc:8081",
		Region:       "us-east-1",
		ProviderType: "local",
		State:        PoderStateOnline,
	}

	mock := &mockPoderRepo{
		selectBestFn: func(region, providerType string) (*PoderInfo, error) {
			return expectedPoder, nil
		},
	}

	scheduler := NewScheduler(mock, "http://localhost:8080", "")

	req := &CreateSandboxRequest{
		Name:         "my-sandbox",
		Region:       "us-east-1",
		ProviderType: "local",
		InstanceType: "t3.micro",
		ImageID:      "sandrpod/toolbox:latest",
	}

	job, err := scheduler.ScheduleSandboxCreation(context.Background(), req)
	if err != nil {
		t.Fatalf("ScheduleSandboxCreation failed: %v", err)
	}
	if job == nil {
		t.Fatal("expected a job, got nil")
	}
	if job.PoderID != "poder-abc" {
		t.Errorf("expected PoderID poder-abc, got %s", job.PoderID)
	}
	if job.SandboxName != "my-sandbox" {
		t.Errorf("expected SandboxName my-sandbox, got %s", job.SandboxName)
	}
	if job.Region != "us-east-1" {
		t.Errorf("expected Region us-east-1, got %s", job.Region)
	}
	if job.ProviderType != "local" {
		t.Errorf("expected ProviderType local, got %s", job.ProviderType)
	}
	if job.Type != JobTypeCreateSandbox {
		t.Errorf("expected type CREATE_SANDBOX, got %s", job.Type)
	}
	if job.Status != JobStatusPending {
		t.Errorf("expected status PENDING, got %s", job.Status)
	}
	if job.ID == "" {
		t.Error("expected non-empty job ID")
	}
	if job.PoderURL != "http://poder-abc:8081" {
		t.Errorf("expected PoderURL http://poder-abc:8081, got %s", job.PoderURL)
	}
}

func TestScheduler_ScheduleSandboxCreation_NoAvailableLocalPoder(t *testing.T) {
	// The local path now waits for a worker that may still be registering,
	// so shorten the window rather than making the test sit through it.
	prev := LocalPoderGracePeriod
	LocalPoderGracePeriod = 200 * time.Millisecond
	t.Cleanup(func() { LocalPoderGracePeriod = prev })

	mock := &mockPoderRepo{
		selectBestFn: func(region, providerType string) (*PoderInfo, error) {
			return nil, errors.New("no available poder found")
		},
	}

	scheduler := NewScheduler(mock, "http://localhost:8080", "")

	req := &CreateSandboxRequest{
		Name:         "my-sandbox",
		Region:       "us-east-1",
		ProviderType: "local",
	}

	_, err := scheduler.ScheduleSandboxCreation(context.Background(), req)
	if err == nil {
		t.Fatal("expected error when no local poder available, got nil")
	}

	// Contains, not equals: the message now also says where to look.
	if !strings.Contains(err.Error(), "no available local poder found") {
		t.Errorf("error %q does not identify the missing worker", err.Error())
	}
}

func TestScheduler_ScheduleSandboxCreation_NoAvailableDockerPoder(t *testing.T) {
	// The local path now waits for a worker that may still be registering,
	// so shorten the window rather than making the test sit through it.
	prev := LocalPoderGracePeriod
	LocalPoderGracePeriod = 200 * time.Millisecond
	t.Cleanup(func() { LocalPoderGracePeriod = prev })

	mock := &mockPoderRepo{
		selectBestFn: func(region, providerType string) (*PoderInfo, error) {
			return nil, errors.New("no available poder found")
		},
	}

	scheduler := NewScheduler(mock, "http://localhost:8080", "")

	req := &CreateSandboxRequest{
		Name:         "my-sandbox",
		Region:       "us-east-1",
		ProviderType: "docker",
	}

	_, err := scheduler.ScheduleSandboxCreation(context.Background(), req)
	if err == nil {
		t.Fatal("expected error when no docker poder available, got nil")
	}

	if !strings.Contains(err.Error(), "no available docker poder found") {
		t.Errorf("error %q does not identify the missing worker", err.Error())
	}
}

func TestScheduler_ScheduleSandboxCreation_EmptyProviderDefaultsToLocal(t *testing.T) {
	// The local path now waits for a worker that may still be registering,
	// so shorten the window rather than making the test sit through it.
	prev := LocalPoderGracePeriod
	LocalPoderGracePeriod = 200 * time.Millisecond
	t.Cleanup(func() { LocalPoderGracePeriod = prev })

	mock := &mockPoderRepo{
		selectBestFn: func(region, providerType string) (*PoderInfo, error) {
			return nil, errors.New("no available poder found")
		},
	}

	scheduler := NewScheduler(mock, "http://localhost:8080", "")

	req := &CreateSandboxRequest{
		Name:   "my-sandbox",
		Region: "us-east-1",
		// ProviderType intentionally empty
	}

	_, err := scheduler.ScheduleSandboxCreation(context.Background(), req)
	if err == nil {
		t.Fatal("expected error for empty provider type defaulting to local, got nil")
	}

	// Contains, not equals: the message now also says where to look.
	if !strings.Contains(err.Error(), "no available local poder found") {
		t.Errorf("error %q does not identify the missing worker", err.Error())
	}
}

func TestNewScheduler_DefaultAPIURL(t *testing.T) {
	mock := &mockPoderRepo{
		selectBestFn: func(region, providerType string) (*PoderInfo, error) {
			return nil, errors.New("no poders")
		},
	}

	// Empty apiURL should use DefaultAPIURL
	scheduler := NewScheduler(mock, "", "")
	if scheduler.apiURL != DefaultAPIURL {
		t.Errorf("expected default API URL %s, got %s", DefaultAPIURL, scheduler.apiURL)
	}
}

func TestNewScheduler_CustomAPIURL(t *testing.T) {
	mock := &mockPoderRepo{
		selectBestFn: func(region, providerType string) (*PoderInfo, error) {
			return nil, errors.New("no poders")
		},
	}

	customURL := "https://api.example.com"
	scheduler := NewScheduler(mock, customURL, "")
	if scheduler.apiURL != customURL {
		t.Errorf("expected custom API URL %s, got %s", customURL, scheduler.apiURL)
	}
}

func TestScheduler_SelectBestIsCalledWithCorrectArgs(t *testing.T) {
	// Exercises the no-worker path; keep it from sitting through the full
	// grace period.
	prev := LocalPoderGracePeriod
	LocalPoderGracePeriod = 200 * time.Millisecond
	t.Cleanup(func() { LocalPoderGracePeriod = prev })

	var capturedRegion, capturedProviderType string

	mock := &mockPoderRepo{
		selectBestFn: func(region, providerType string) (*PoderInfo, error) {
			capturedRegion = region
			capturedProviderType = providerType
			return nil, errors.New("no poder")
		},
	}

	scheduler := NewScheduler(mock, "http://localhost:8080", "")
	req := &CreateSandboxRequest{
		Name:         "test-sandbox",
		Region:       "ap-southeast-1",
		ProviderType: "local",
	}

	_, _ = scheduler.ScheduleSandboxCreation(context.Background(), req)

	if capturedRegion != "ap-southeast-1" {
		t.Errorf("SelectBest called with region %q, want %q", capturedRegion, "ap-southeast-1")
	}
	if capturedProviderType != "local" {
		t.Errorf("SelectBest called with providerType %q, want %q", capturedProviderType, "local")
	}
}

// A local worker cannot be provisioned on demand, but in the seconds after
// `docker compose up` it may simply not have registered yet — the control
// plane answers /health as soon as it binds. Failing immediately there turns a
// timing window into "this product is broken" for whoever is following the
// quickstart, which is the worst possible first impression and is not even
// accurate.
func TestScheduleLocal_WaitsForALateRegistration(t *testing.T) {
	prev := LocalPoderGracePeriod
	LocalPoderGracePeriod = 3 * time.Second
	t.Cleanup(func() { LocalPoderGracePeriod = prev })

	var calls atomic.Int32
	repo := &mockPoderRepo{
		selectBestFn: func(region, providerType string) (*PoderInfo, error) {
			// Absent for the first few polls, then registers.
			if calls.Add(1) < 3 {
				return nil, errors.New("no poder available")
			}
			return &PoderInfo{ID: "poder-late", State: PoderStateOnline, ProviderType: providerType}, nil
		},
	}

	s := NewScheduler(repo, "", "")
	job, err := s.ScheduleSandboxCreation(context.Background(),
		&CreateSandboxRequest{Name: "demo", ProviderType: "local"})
	if err != nil {
		t.Fatalf("a worker that registered during the grace period should have been used: %v", err)
	}
	if job.PoderID != "poder-late" {
		t.Errorf("scheduled on %q, want poder-late", job.PoderID)
	}
	if calls.Load() < 3 {
		t.Errorf("returned after %d checks — it cannot have waited", calls.Load())
	}
}

// A worker that is genuinely absent must still fail, and say something the
// reader can act on.
func TestScheduleLocal_StillFailsWhenNoWorkerAppears(t *testing.T) {
	prev := LocalPoderGracePeriod
	LocalPoderGracePeriod = 300 * time.Millisecond
	t.Cleanup(func() { LocalPoderGracePeriod = prev })

	repo := &mockPoderRepo{
		selectBestFn: func(string, string) (*PoderInfo, error) {
			return nil, errors.New("no poder available")
		},
	}
	s := NewScheduler(repo, "", "")
	_, err := s.ScheduleSandboxCreation(context.Background(),
		&CreateSandboxRequest{Name: "demo", ProviderType: "local"})
	if err == nil {
		t.Fatal("expected an error when no worker ever registers")
	}
	for _, want := range []string{"no available local poder", "docker compose ps"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q — the reader needs somewhere to look", err, want)
		}
	}
}

// The common case must not pay for the grace period: a worker that is already
// there is returned without sleeping.
func TestScheduleLocal_NoDelayWhenWorkerPresent(t *testing.T) {
	prev := LocalPoderGracePeriod
	LocalPoderGracePeriod = 30 * time.Second
	t.Cleanup(func() { LocalPoderGracePeriod = prev })

	repo := &mockPoderRepo{
		selectBestFn: func(region, providerType string) (*PoderInfo, error) {
			return &PoderInfo{ID: "poder-ready", State: PoderStateOnline, ProviderType: providerType}, nil
		},
	}
	s := NewScheduler(repo, "", "")
	start := time.Now()
	job, err := s.ScheduleSandboxCreation(context.Background(),
		&CreateSandboxRequest{Name: "demo", ProviderType: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if job.PoderID != "poder-ready" {
		t.Errorf("PoderID = %q", job.PoderID)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("took %v with a worker already online — the grace period should cost nothing", elapsed)
	}
}

// A worker that is online but full is the steady-state failure of a busy
// deployment, and it used to be reported as the cold-start one: SelectBest
// filters full workers out, so the grace period ran to completion and then
// blamed a worker that `docker compose ps` shows running. Both halves matter —
// the message must name capacity, and it must not spend the grace period first,
// or every rejected create under load costs 30s.
func TestScheduleLocal_FullWorkerFailsFastAndSaysSo(t *testing.T) {
	prev := LocalPoderGracePeriod
	LocalPoderGracePeriod = 10 * time.Second
	t.Cleanup(func() { LocalPoderGracePeriod = prev })

	full := &PoderInfo{
		ID: "poder-full", State: PoderStateOnline, ProviderType: "local", Region: "local",
		Resources: PoderResources{MaxContainers: 10},
		Usage:     PoderUsage{Containers: 10},
	}
	repo := &mockPoderRepo{
		selectBestFn: func(string, string) (*PoderInfo, error) {
			return nil, errors.New("no poder available") // what SelectBest does with a full worker
		},
		listFn: func() []*PoderInfo { return []*PoderInfo{full} },
	}

	s := NewScheduler(repo, "", "")
	start := time.Now()
	_, err := s.ScheduleSandboxCreation(context.Background(),
		&CreateSandboxRequest{Name: "demo", ProviderType: "local", Region: "local"})
	if err == nil {
		t.Fatal("expected an error when the only worker is at its container limit")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("took %v — waiting cannot free capacity, so it must not wait", elapsed)
	}
	if !strings.Contains(err.Error(), "container limit") {
		t.Errorf("error %q does not mention the container limit", err)
	}
	if strings.Contains(err.Error(), "docker compose ps") {
		t.Errorf("error %q still sends the reader to check a worker that is online", err)
	}
}

// The capacity check must not swallow the cold-start case it sits in front of:
// a worker below its limit that has not registered yet still gets waited for.
func TestScheduleLocal_UnfullWorkerDoesNotTriggerCapacityPath(t *testing.T) {
	prev := LocalPoderGracePeriod
	LocalPoderGracePeriod = 3 * time.Second
	t.Cleanup(func() { LocalPoderGracePeriod = prev })

	var calls atomic.Int32
	repo := &mockPoderRepo{
		selectBestFn: func(region, providerType string) (*PoderInfo, error) {
			if calls.Add(1) < 3 {
				return nil, errors.New("no poder available")
			}
			return &PoderInfo{ID: "poder-late", State: PoderStateOnline, ProviderType: providerType}, nil
		},
		// Present but with room — must not be counted as at-capacity.
		listFn: func() []*PoderInfo {
			return []*PoderInfo{{
				ID: "poder-roomy", State: PoderStateOnline, ProviderType: "local",
				Resources: PoderResources{MaxContainers: 10},
				Usage:     PoderUsage{Containers: 3},
			}}
		},
	}
	s := NewScheduler(repo, "", "")
	job, err := s.ScheduleSandboxCreation(context.Background(),
		&CreateSandboxRequest{Name: "demo", ProviderType: "local"})
	if err != nil {
		t.Fatalf("a worker with room must still go through the grace period: %v", err)
	}
	if job.PoderID != "poder-late" {
		t.Errorf("scheduled on %q, want poder-late", job.PoderID)
	}
}

// A sandbox that asks for an egress policy must not land on a worker that
// cannot enforce it: the record would say "walled" while the container runs
// with no route policy at all.
func TestSchedule_EgressNeedsACapablePoder(t *testing.T) {
	old := &PoderInfo{ID: "old-poder", State: PoderStateOnline, ProviderType: "local",
		Resources: PoderResources{MaxContainers: 10}}
	repo := &mockPoderRepo{
		selectBestFn: func(region, providerType string) (*PoderInfo, error) { return old, nil },
		// SelectBestFor filters by capability: an incapable fleet finds none
		// when a capability is required, and finds it when none is.
		selectBestForFn: func(region, providerType string, require []string, tenant string) (*PoderInfo, error) {
			if len(require) == 0 {
				return old, nil
			}
			return nil, errors.New("no available poder found")
		},
		listFn: func() []*PoderInfo { return []*PoderInfo{old} },
	}
	s := NewScheduler(repo, "", "")

	policy := &egress.Policy{AllowedDomains: []string{"example.com"}}
	_, err := s.ScheduleSandboxCreation(context.Background(), &CreateSandboxRequest{
		Name: "walled", ProviderType: "local", Network: policy,
	})
	if err == nil {
		t.Fatal("an egress policy on an incapable worker must be refused")
	}
	if !strings.Contains(err.Error(), "do not advertise") || !strings.Contains(err.Error(), "egress") {
		t.Fatalf("the error should name the capability, got: %v", err)
	}

	// Without a policy the same worker is fine.
	if _, err := s.ScheduleSandboxCreation(context.Background(), &CreateSandboxRequest{
		Name: "plain", ProviderType: "local",
	}); err != nil {
		t.Fatalf("a sandbox with no policy must still schedule: %v", err)
	}
}

// A sandbox is placed only on a worker of its own tenant. An unscoped worker
// (a self-hosted fleet) stays eligible, which is what keeps single-tenant
// deployments working unchanged.
func TestSchedule_TenantScopedPlacement(t *testing.T) {
	mine := &PoderInfo{ID: "mine", State: PoderStateOnline, ProviderType: "local", Workspace: "acme",
		Resources: PoderResources{MaxContainers: 10}}
	theirs := &PoderInfo{ID: "theirs", State: PoderStateOnline, ProviderType: "local", Workspace: "other",
		Resources: PoderResources{MaxContainers: 10}}
	shared := &PoderInfo{ID: "shared", State: PoderStateOnline, ProviderType: "local",
		Resources: PoderResources{MaxContainers: 10}}

	repo := &mockPoderRepo{
		selectBestFn: func(region, provider string) (*PoderInfo, error) { return theirs, nil },
		selectBestForFn: func(region, provider string, require []string, tenant string) (*PoderInfo, error) {
			for _, p := range []*PoderInfo{mine, theirs, shared} {
				if tenant != "" && p.Workspace != "" && p.Workspace != tenant {
					continue
				}
				return p, nil
			}
			return nil, errors.New("no available poder found")
		},
		listFn: func() []*PoderInfo { return []*PoderInfo{mine, theirs, shared} },
	}
	s := NewScheduler(repo, "", "")

	job, err := s.ScheduleSandboxCreation(context.Background(), &CreateSandboxRequest{
		Name: "scoped", ProviderType: "local", Workspace: "acme",
	})
	if err != nil {
		t.Fatalf("schedule: %v", err)
	}
	if job.PoderID != "mine" {
		t.Fatalf("placed on %q, want the tenant's own worker", job.PoderID)
	}

	// An unscoped request never lands on another tenant's worker either.
	job, err = s.ScheduleSandboxCreation(context.Background(), &CreateSandboxRequest{
		Name: "unscoped", ProviderType: "local",
	})
	if err != nil {
		t.Fatalf("schedule: %v", err)
	}
	if job.PoderID == "theirs" {
		t.Fatal("an unscoped request was placed on a scoped worker")
	}
}

// A pinned create still checks the worker's capabilities: a worker without
// runsc must not accept a gVisor sandbox and run it under runc.
func TestSchedule_PinnedGVisorRequiresCapability(t *testing.T) {
	plain := &PoderInfo{ID: "plain", State: PoderStateOnline, ProviderType: "local"}
	gvisor := &PoderInfo{ID: "gvisor", State: PoderStateOnline, ProviderType: "local",
		Capabilities: []string{CapabilityGVisor}}
	byID := map[string]*PoderInfo{"plain": plain, "gvisor": gvisor}
	repo := &mockPoderRepo{getFn: func(id string) (*PoderInfo, bool) {
		p, ok := byID[id]
		return p, ok
	}}
	s := NewScheduler(repo, "", "")

	if _, err := s.ScheduleSandboxCreation(context.Background(), &CreateSandboxRequest{
		Name: "no-gvisor", ProviderType: "local", PoderID: "plain", Runtime: SandboxRuntimeGVisor,
	}); err == nil || !strings.Contains(err.Error(), CapabilityGVisor) {
		t.Fatalf("pinned gVisor on an incapable worker must refuse and name the capability, got %v", err)
	}

	job, err := s.ScheduleSandboxCreation(context.Background(), &CreateSandboxRequest{
		Name: "yes-gvisor", ProviderType: "local", PoderID: "gvisor", Runtime: SandboxRuntimeGVisor,
	})
	if err != nil {
		t.Fatalf("pinned gVisor on a capable worker: %v", err)
	}
	if job.PoderID != "gvisor" {
		t.Fatalf("placed on %q, want gvisor", job.PoderID)
	}
}

// A pinned create follows the same tenant rule as placement. The operator
// (empty tenant) may pin any worker — this is how a fork returns to the node
// that holds its source snapshot. A tenant may pin its own or an unscoped
// worker and nothing else.
func TestSchedule_PinnedPlacementTenantRule(t *testing.T) {
	mine := &PoderInfo{ID: "mine", State: PoderStateOnline, ProviderType: "local", Workspace: "acme"}
	theirs := &PoderInfo{ID: "theirs", State: PoderStateOnline, ProviderType: "local", Workspace: "other"}
	shared := &PoderInfo{ID: "shared", State: PoderStateOnline, ProviderType: "local"}
	byID := map[string]*PoderInfo{"mine": mine, "theirs": theirs, "shared": shared}

	repo := &mockPoderRepo{getFn: func(id string) (*PoderInfo, bool) {
		p, ok := byID[id]
		return p, ok
	}}
	s := NewScheduler(repo, "", "")

	cases := []struct {
		name    string
		tenant  string
		poder   string
		wantErr bool
	}{
		{"operator pins a tenant worker", "", "theirs", false},
		{"tenant pins its own worker", "acme", "mine", false},
		{"tenant pins an unscoped worker", "acme", "shared", false},
		{"tenant pins another tenant's worker", "acme", "theirs", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.ScheduleSandboxCreation(context.Background(), &CreateSandboxRequest{
				Name: "pinned", ProviderType: "local", Workspace: tc.tenant, PoderID: tc.poder,
			})
			if tc.wantErr && err == nil {
				t.Fatalf("pinned to %q as tenant %q must be refused", tc.poder, tc.tenant)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("pinned to %q as tenant %q: %v", tc.poder, tc.tenant, err)
			}
		})
	}
}

// A provisioned VM must not be handed the platform token: that is an
// administrator key, and the machine outlives the create that booted it. The
// minter gets the VM id and the tenant recorded for it, so the credential it
// mints can be scoped to both.
func TestWorkerTokenFor_PrefersTheMintedPerVMCredential(t *testing.T) {
	RecordVMTenant("vm-mint-1", "tenant-x")
	var gotVM, gotTenant string
	s := NewScheduler(nil, "http://localhost:8080", "platform-admin-token")
	s.SetTokenMinter(func(vmID, tenant string) string {
		gotVM, gotTenant = vmID, tenant
		return "pv1_minted"
	})
	if tok := s.workerTokenFor("vm-mint-1"); tok != "pv1_minted" {
		t.Fatalf("token = %q, want the minted credential", tok)
	}
	if gotVM != "vm-mint-1" || gotTenant != "tenant-x" {
		t.Fatalf("minter called with (%q, %q), want the VM and its tenant", gotVM, gotTenant)
	}
}

func TestWorkerTokenFor_FallsBackWhenNoMinterOrNoSecret(t *testing.T) {
	s := NewScheduler(nil, "http://localhost:8080", "platform-admin-token")
	if tok := s.workerTokenFor("vm-plain"); tok != "platform-admin-token" {
		t.Fatalf("token = %q, want the platform token when no minter is installed", tok)
	}

	// A minter that cannot sign (auth disabled) returns "": the platform token
	// is empty too, so the worker starts without a credential, as before.
	empty := NewScheduler(nil, "http://localhost:8080", "")
	empty.SetTokenMinter(func(string, string) string { return "" })
	if tok := empty.workerTokenFor("vm-plain"); tok != "" {
		t.Fatalf("token = %q, want none", tok)
	}
}

// A cancelled create (client gone, shutdown) must not keep the scheduler
// sleeping out the whole registration window.
func TestWaitForPoderRegistration_HonoursContext(t *testing.T) {
	mock := &mockPoderRepo{
		selectBestForFn: func(string, string, []string, string) (*PoderInfo, error) {
			return nil, fmt.Errorf("no available poder found")
		},
	}
	s := NewScheduler(mock, "", "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	got := s.waitForPoderRegistration(ctx, "aws", "us-east-1", time.Hour, time.Minute, nil, "")
	if got != nil {
		t.Fatalf("returned a worker after cancellation: %+v", got)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("waited %v after cancellation", elapsed)
	}
}
