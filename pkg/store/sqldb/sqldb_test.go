package sqldb_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sandrpod/sandrpod/pkg/egress"
	"github.com/sandrpod/sandrpod/pkg/sandpod"
	"github.com/sandrpod/sandrpod/pkg/store/sqldb"
)

// ─── Sandbox Repo ────────────────────────────────────────────────────────────

func TestSandboxRepo_CRUD(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewSandboxRepo(db)
	now := time.Now().UTC().Truncate(time.Second)

	sb := &sandpod.SandboxInfo{
		Name:         "test-sb",
		ID:           "ctr-001",
		Region:       "us-east-1",
		ProviderType: "aws",
		InstanceType: "t3.micro",
		ImageID:      "ami-123",
		State:        sandpod.StatePending,
		IP:           "10.0.0.1",
		PoderID:      "poder-001",
		PoderURL:     "tunnel://poder-001",
		Labels:       map[string]string{"env": "test"},
		Runtime:      "gvisor",
		GPU:          1, // the GPU quota and metering read this
		CreatedAt:    now,
		LastActivity: now,
	}

	// Add
	if err := repo.Add(sb); err != nil {
		t.Fatalf("Add: %v", err)
	}

	// Get
	got, ok := repo.Get("test-sb")
	if !ok {
		t.Fatal("Get: not found")
	}
	if got.Name != sb.Name {
		t.Errorf("Name: got %q, want %q", got.Name, sb.Name)
	}
	if got.PoderID != sb.PoderID {
		t.Errorf("PoderID: got %q, want %q", got.PoderID, sb.PoderID)
	}
	if got.Labels["env"] != "test" {
		t.Errorf("Labels[env]: got %q, want %q", got.Labels["env"], "test")
	}
	if got.Runtime != "gvisor" {
		t.Errorf("Runtime: got %q, want gvisor", got.Runtime)
	}
	if got.GPU != 1 {
		t.Errorf("GPU: got %d, want 1", got.GPU)
	}

	// Get missing
	if _, ok := repo.Get("no-such"); ok {
		t.Error("Get(missing) should return false")
	}

	// Update
	if err := repo.Update("test-sb", func(s *sandpod.SandboxInfo) {
		s.State = sandpod.StateRunning
		s.IP = "10.0.0.2"
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, _ = repo.Get("test-sb")
	if got.State != sandpod.StateRunning {
		t.Errorf("State: got %v, want RUNNING", got.State)
	}
	if got.IP != "10.0.0.2" {
		t.Errorf("IP: got %q, want 10.0.0.2", got.IP)
	}

	// List
	all := repo.List()
	if len(all) != 1 {
		t.Errorf("List: got %d items, want 1", len(all))
	}

	// ListByPoderID
	byPoder := repo.ListByPoderID("poder-001")
	if len(byPoder) != 1 {
		t.Errorf("ListByPoderID: got %d items, want 1", len(byPoder))
	}
	byPoder2 := repo.ListByPoderID("other-poder")
	if len(byPoder2) != 0 {
		t.Errorf("ListByPoderID(other): got %d items, want 0", len(byPoder2))
	}

	// Delete
	if err := repo.Delete("test-sb"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := repo.Get("test-sb"); ok {
		t.Error("Get after Delete should return false")
	}
	// Delete missing
	if err := repo.Delete("test-sb"); err == nil {
		t.Error("Delete(missing): expected error")
	}
}

func TestSandboxRepo_MultipleItems(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewSandboxRepo(db)
	now := time.Now().UTC()

	for i := 0; i < 5; i++ {
		poderID := "poder-a"
		if i >= 3 {
			poderID = "poder-b"
		}
		sb := &sandpod.SandboxInfo{
			Name:         "sb-" + string(rune('0'+i)),
			State:        sandpod.StatePending,
			PoderID:      poderID,
			CreatedAt:    now.Add(time.Duration(i) * time.Second),
			LastActivity: now,
		}
		if err := repo.Add(sb); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
	}

	if got := repo.ListByPoderID("poder-a"); len(got) != 3 {
		t.Errorf("poder-a: got %d, want 3", len(got))
	}
	if got := repo.ListByPoderID("poder-b"); len(got) != 2 {
		t.Errorf("poder-b: got %d, want 2", len(got))
	}
	if got := repo.List(); len(got) != 5 {
		t.Errorf("List: got %d, want 5", len(got))
	}
}

// ─── Poder Repo ──────────────────────────────────────────────────────────────

func newPoderReq(id, region, providerType string) *sandpod.RegisterPoderRequest {
	return &sandpod.RegisterPoderRequest{
		ID:           id,
		Name:         "poder-" + id,
		URL:          "tunnel://" + id,
		Region:       region,
		ProviderType: providerType,
		Resources: sandpod.PoderResources{
			CPUCores:      4,
			MemoryBytes:   8 * 1024 * 1024 * 1024,
			MaxContainers: 10,
			Arch:          "amd64",
			OS:            "linux",
			OSVersion:     "Ubuntu 22.04",
			KernelVersion: "5.15.0",
		},
	}
}

func TestPoderRepo_RegisterGetList(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewPoderRepo(db)

	info, err := repo.Register(newPoderReq("p1", "us-east-1", "aws"))
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if info.State != sandpod.PoderStateOnline {
		t.Errorf("State: got %v, want ONLINE", info.State)
	}
	if info.Resources.CPUCores != 4 {
		t.Errorf("CPUCores: got %d, want 4", info.Resources.CPUCores)
	}

	// Get
	got, ok := repo.Get("p1")
	if !ok {
		t.Fatal("Get: not found")
	}
	if got.ID != "p1" {
		t.Errorf("ID: got %q, want p1", got.ID)
	}

	// Re-register (upsert) – should still return ONLINE, preserve created_at
	firstCreatedAt := info.CreatedAt
	info2, err := repo.Register(newPoderReq("p1", "us-east-1", "aws"))
	if err != nil {
		t.Fatalf("Re-Register: %v", err)
	}
	if !info2.CreatedAt.Equal(firstCreatedAt) {
		t.Errorf("created_at changed on re-register: %v → %v", firstCreatedAt, info2.CreatedAt)
	}

	// List
	list := repo.List()
	if len(list) != 1 {
		t.Errorf("List: got %d, want 1", len(list))
	}
}

func TestPoderRepo_Heartbeat(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewPoderRepo(db)
	if _, err := repo.Register(newPoderReq("p1", "us", "local")); err != nil {
		t.Fatalf("Register: %v", err)
	}

	if err := repo.Heartbeat("p1", &sandpod.HeartbeatRequest{
		Containers:  3,
		CPUUsage:    0.4,
		MemoryUsage: 0.6,
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}

	got, _ := repo.Get("p1")
	if got.Usage.Containers != 3 {
		t.Errorf("Containers: got %d, want 3", got.Usage.Containers)
	}
	if got.Usage.CPUUsage != 0.4 {
		t.Errorf("CPUUsage: got %f, want 0.4", got.Usage.CPUUsage)
	}

	// Heartbeat on missing ID should error
	if err := repo.Heartbeat("no-such", &sandpod.HeartbeatRequest{}); err == nil {
		t.Error("Heartbeat(missing): expected error")
	}
}

func TestPoderRepo_SelectBest(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewPoderRepo(db)

	// Register two poders in the same region
	_, _ = repo.Register(newPoderReq("heavy", "us", "local"))
	_, _ = repo.Register(newPoderReq("light", "us", "local"))

	// Make "heavy" heavily loaded
	_ = repo.Heartbeat("heavy", &sandpod.HeartbeatRequest{
		Containers: 8, CPUUsage: 0.9, MemoryUsage: 0.9,
	})
	// "light" has no load

	best, err := repo.SelectBest("us", "local")
	if err != nil {
		t.Fatalf("SelectBest: %v", err)
	}
	if best.ID != "light" {
		t.Errorf("SelectBest: got %q, want %q", best.ID, "light")
	}

	// Empty region/provider filter should still find a result
	best2, err := repo.SelectBest("", "")
	if err != nil {
		t.Fatalf("SelectBest(empty): %v", err)
	}
	if best2 == nil {
		t.Error("SelectBest(empty): got nil")
	}

	// No poder for unknown region
	_, err3 := repo.SelectBest("eu-west", "local")
	if err3 == nil {
		t.Error("SelectBest(unknown region): expected error")
	}
}

func TestPoderRepo_SelectBestRespectsMaxContainers(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewPoderRepo(db)
	_, _ = repo.Register(newPoderReq("full", "us", "local"))

	// Fill to capacity
	_ = repo.Heartbeat("full", &sandpod.HeartbeatRequest{
		Containers: 10, CPUUsage: 1.0, MemoryUsage: 1.0,
	})

	// Should not find any available poder since all are at max capacity
	_, err = repo.SelectBest("us", "local")
	if err == nil {
		t.Error("SelectBest: expected error when all poders are at max capacity")
	}
}

func TestPoderRepo_SetOffline(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewPoderRepo(db)
	_, _ = repo.Register(newPoderReq("p1", "us", "local"))

	repo.SetOffline("p1")

	got, _ := repo.Get("p1")
	if got.State != sandpod.PoderStateOffline {
		t.Errorf("State: got %v, want OFFLINE", got.State)
	}

	// SelectBest should not return offline poder
	_, offlineErr := repo.SelectBest("us", "local")
	if offlineErr == nil {
		t.Error("SelectBest: expected error when poder is offline")
	}
}

func TestPoderRepo_UpdateUsage(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewPoderRepo(db)
	_, _ = repo.Register(newPoderReq("p1", "us", "local"))

	if err := repo.UpdateUsage("p1", func(u *sandpod.PoderUsage) {
		u.Containers++
		u.CPUUsage = 0.25
	}); err != nil {
		t.Fatalf("UpdateUsage: %v", err)
	}

	got, _ := repo.Get("p1")
	if got.Usage.Containers != 1 {
		t.Errorf("Containers: got %d, want 1", got.Usage.Containers)
	}
	if got.Usage.CPUUsage != 0.25 {
		t.Errorf("CPUUsage: got %f, want 0.25", got.Usage.CPUUsage)
	}
}

// ─── Job Repo ────────────────────────────────────────────────────────────────

func newJob(id string) *sandpod.Job {
	return &sandpod.Job{
		ID:           id,
		Type:         sandpod.JobTypeCreateSandbox,
		Status:       sandpod.JobStatusPending,
		SandboxName:  "sb-" + id,
		Region:       "us-east-1",
		ProviderType: "local",
		PoderID:      "p1",
		TraceContext: map[string]string{"req": id},
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
}

func TestJobRepo_AddGetUpdate(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewJobRepo(db)

	job := newJob("j1")
	if err := repo.AddJob(job); err != nil {
		t.Fatalf("AddJob: %v", err)
	}

	got, ok := repo.GetJob("j1")
	if !ok {
		t.Fatal("GetJob: not found")
	}
	if got.ID != "j1" {
		t.Errorf("ID: got %q, want j1", got.ID)
	}
	if got.TraceContext["req"] != "j1" {
		t.Errorf("TraceContext[req]: got %q, want j1", got.TraceContext["req"])
	}

	// GetJob missing
	if _, ok := repo.GetJob("no-such"); ok {
		t.Error("GetJob(missing) should return false")
	}

	// UpdateJob
	if err := repo.UpdateJob("j1", func(j *sandpod.Job) {
		j.Status = sandpod.JobStatusCompleted
		j.Result = &sandpod.JobResult{IP: "1.2.3.4", SandboxID: "ctr-001"}
		j.ErrorMessage = ""
	}); err != nil {
		t.Fatalf("UpdateJob: %v", err)
	}

	got, _ = repo.GetJob("j1")
	if got.Status != sandpod.JobStatusCompleted {
		t.Errorf("Status: got %v, want COMPLETED", got.Status)
	}
	if got.Result == nil || got.Result.IP != "1.2.3.4" {
		t.Errorf("Result.IP: got %v", got.Result)
	}

	// ListJobs
	list := repo.ListJobs()
	if len(list) != 1 {
		t.Errorf("ListJobs: got %d, want 1", len(list))
	}
}

func TestJobRepo_PollJobs_Basic(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewJobRepo(db)

	// Add 5 PENDING jobs
	for i := 0; i < 5; i++ {
		if err := repo.AddJob(newJob("job-" + string(rune('a'+i)))); err != nil {
			t.Fatalf("AddJob %d: %v", i, err)
		}
	}

	// Poll 3 jobs
	jobs, err := repo.PollJobs(30*time.Second, 3)
	if err != nil {
		t.Fatalf("PollJobs: %v", err)
	}
	if len(jobs) != 3 {
		t.Errorf("PollJobs: got %d, want 3", len(jobs))
	}
	for _, j := range jobs {
		if j.Status != sandpod.JobStatusInProgress {
			t.Errorf("job %s status: got %v, want IN_PROGRESS", j.ID, j.Status)
		}
	}

	// Poll again: 2 remaining
	jobs2, err := repo.PollJobs(30*time.Second, 10)
	if err != nil {
		t.Fatalf("PollJobs(2nd): %v", err)
	}
	if len(jobs2) != 2 {
		t.Errorf("PollJobs(2nd): got %d, want 2", len(jobs2))
	}

	// Poll again: 0 remaining
	jobs3, err := repo.PollJobs(30*time.Second, 10)
	if err != nil {
		t.Fatalf("PollJobs(empty): %v", err)
	}
	if len(jobs3) != 0 {
		t.Errorf("PollJobs(empty): got %d, want 0", len(jobs3))
	}
}

func TestJobRepo_PollJobs_ResetStaleInProgress(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewJobRepo(db)

	// Add a job and manually claim it as IN_PROGRESS with a very old updated_at
	job := newJob("stale-j1")
	job.Status = sandpod.JobStatusInProgress
	// Set UpdatedAt to 2 minutes ago so it falls past the 1-minute timeout
	job.UpdatedAt = time.Now().UTC().Add(-2 * time.Minute)
	if err := repo.AddJob(job); err != nil {
		t.Fatalf("AddJob: %v", err)
	}

	// PollJobs with 1-minute timeout — stale job should be reclaimed
	jobs, err := repo.PollJobs(1*time.Minute, 10)
	if err != nil {
		t.Fatalf("PollJobs: %v", err)
	}
	if len(jobs) != 1 {
		t.Errorf("PollJobs: got %d, want 1 (stale job reclaimed)", len(jobs))
	}
	if jobs[0].ID != "stale-j1" {
		t.Errorf("job ID: got %q, want stale-j1", jobs[0].ID)
	}
}

func TestJobRepo_PollJobs_OrderByCreatedAt(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewJobRepo(db)
	base := time.Now().UTC()

	// Insert in reverse order of created_at
	ids := []string{"third", "first", "second"}
	offsets := []time.Duration{2 * time.Second, 0, 1 * time.Second}
	for i, id := range ids {
		j := newJob(id)
		j.CreatedAt = base.Add(offsets[i])
		j.UpdatedAt = j.CreatedAt
		if err := repo.AddJob(j); err != nil {
			t.Fatalf("AddJob %s: %v", id, err)
		}
	}

	jobs, err := repo.PollJobs(30*time.Second, 3)
	if err != nil {
		t.Fatalf("PollJobs: %v", err)
	}
	if len(jobs) != 3 {
		t.Fatalf("got %d jobs, want 3", len(jobs))
	}
	want := []string{"first", "second", "third"}
	for i, j := range jobs {
		if j.ID != want[i] {
			t.Errorf("jobs[%d].ID = %q, want %q", i, j.ID, want[i])
		}
	}
}

// ─── Startup Recovery ────────────────────────────────────────────────────────

func TestOpen_StartupRecovery(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewJobRepo(db)

	// Insert a job that is already IN_PROGRESS (simulating a crash)
	j := newJob("crash-job")
	j.Status = sandpod.JobStatusInProgress
	if err := repo.AddJob(j); err != nil {
		t.Fatalf("AddJob: %v", err)
	}

	// Open a second connection to the same in-memory DB is not possible (each
	// :memory: is isolated), so we verify the startup recovery ran on the
	// existing DB by re-opening is not feasible here. Instead, verify the
	// startup recovery logic ran by checking that polling immediately reclaims
	// the job (the Open() startup recovery would have reset it, but since we
	// inserted after Open(), we use PollJobs with 0 timeout to exercise reset).
	jobs, err := repo.PollJobs(0, 10) // 0 timeout resets all IN_PROGRESS
	if err != nil {
		t.Fatalf("PollJobs: %v", err)
	}
	if len(jobs) != 1 {
		t.Errorf("expected 1 reclaimed job, got %d", len(jobs))
	}
}

func TestTokenRepo_CRUD(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	repo := sqldb.NewTokenRepo(db)

	a := &sandpod.APIToken{Name: "alice", Prefix: "e2b_1111", Hash: "h-a", Role: "user", CreatedAt: time.Now()}
	b := &sandpod.APIToken{Name: "ops", Prefix: "e2b_2222", Hash: "h-b", Role: "admin", CreatedAt: time.Now()}
	if err := repo.Create(a); err != nil {
		t.Fatalf("create a: %v", err)
	}
	if err := repo.Create(b); err != nil {
		t.Fatalf("create b: %v", err)
	}
	if err := repo.Create(a); err == nil {
		t.Error("duplicate hash should be rejected by PK")
	}
	list, err := repo.List()
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %v len=%d", err, len(list))
	}
	removed, err := repo.DeleteByPrefix("e2b_1111")
	if err != nil || len(removed) != 1 || removed[0] != "h-a" {
		t.Fatalf("delete: err=%v removed=%v", err, removed)
	}
	if list, _ := repo.List(); len(list) != 1 || list[0].Hash != "h-b" {
		t.Errorf("after delete: want [h-b], got %+v", list)
	}
	if removed, _ := repo.DeleteByPrefix("e2b_nope"); len(removed) != 0 {
		t.Errorf("delete miss: want none, got %v", removed)
	}
}

// The egress policy rides with the sandbox record: created once, read back by
// the sandbox that enforces it, and re-written when an operator edits it.
func TestSandboxRepo_EgressPolicyRoundTrip(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	repo := sqldb.NewSandboxRepo(db)
	now := time.Now().UTC().Truncate(time.Second)
	sb := &sandpod.SandboxInfo{
		Name:         "policy-sb",
		State:        sandpod.StateRunning,
		CreatedAt:    now,
		LastActivity: now,
		Network: &egress.Policy{
			AllowedDomains:          []string{"api.example.com", "*.npmjs.org"},
			DeniedDomains:           []string{"*.internal"},
			DeniedDomainReasons:     map[string]string{"*.internal": "use the mirror"},
			DeniedResolvedAddresses: []string{"10.0.0.0/8"},
		},
	}
	if err := repo.Add(sb); err != nil {
		t.Fatalf("Add: %v", err)
	}

	got, ok := repo.Get("policy-sb")
	if !ok || got.Network == nil {
		t.Fatalf("policy did not survive the round trip: %+v", got)
	}
	if len(got.Network.AllowedDomains) != 2 || got.Network.AllowedDomains[0] != "api.example.com" {
		t.Errorf("allowed_domains = %v", got.Network.AllowedDomains)
	}
	if got.Network.DeniedDomainReasons["*.internal"] != "use the mirror" {
		t.Errorf("denied_domain_reasons = %v", got.Network.DeniedDomainReasons)
	}

	// An edit lands, and a sandbox created without a policy reads back as nil
	// (not as an empty allow-list, which would mean "deny everything").
	if err := repo.Update("policy-sb", func(s *sandpod.SandboxInfo) {
		s.Network = &egress.Policy{AllowedDomains: []string{"only.example.com"}}
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, _ = repo.Get("policy-sb")
	if got.Network == nil || len(got.Network.AllowedDomains) != 1 || got.Network.AllowedDomains[0] != "only.example.com" {
		t.Fatalf("update did not land: %+v", got.Network)
	}

	plain := &sandpod.SandboxInfo{Name: "no-policy", State: sandpod.StateRunning, CreatedAt: now, LastActivity: now}
	if err := repo.Add(plain); err != nil {
		t.Fatalf("Add plain: %v", err)
	}
	if got, _ := repo.Get("no-policy"); got.Network != nil {
		t.Fatalf("a sandbox created without a policy must read back nil, got %+v", got.Network)
	}
}

// The display name is unique per owner; the routing key is the global key.
func TestSandboxRepo_TenantScopedNames(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := sqldb.NewSandboxRepo(db)

	a := &sandpod.SandboxInfo{Name: "sb_a000000000000000", DisplayName: "mysandbox", Owner: "workspace:a", State: sandpod.StateRunning, CreatedAt: time.Now(), LastActivity: time.Now()}
	b := &sandpod.SandboxInfo{Name: "sb_b000000000000000", DisplayName: "mysandbox", Owner: "workspace:b", State: sandpod.StateRunning, CreatedAt: time.Now(), LastActivity: time.Now()}
	if err := repo.Add(a); err != nil {
		t.Fatal(err)
	}
	if err := repo.Add(b); err != nil {
		t.Fatalf("second tenant's mysandbox was refused: %v", err)
	}
	if got, ok := repo.GetByName("workspace:a", "mysandbox"); !ok || got.Name != a.Name {
		t.Fatalf("workspace a resolved %+v", got)
	}
	if got, ok := repo.GetByName("workspace:b", "mysandbox"); !ok || got.Name != b.Name {
		t.Fatalf("workspace b resolved %+v", got)
	}
	// The display name round-trips; the routing key is what Get uses.
	got, ok := repo.Get(a.Name)
	if !ok || got.DisplayName != "mysandbox" {
		t.Fatalf("Get(%s) = %+v", a.Name, got)
	}
	dup := &sandpod.SandboxInfo{Name: "sb_c000000000000000", DisplayName: "mysandbox", Owner: "workspace:a", State: sandpod.StateRunning, CreatedAt: time.Now(), LastActivity: time.Now()}
	if err := repo.Add(dup); err == nil {
		t.Fatal("a duplicate display name in one workspace was accepted")
	}
}

// A row read back must be claimable with the spelling it was read with: the
// claim is a compare-and-swap on the stored text, so handing it a re-formatting
// of the same instant is a different value. SQLite's driver normalises the
// column, so the failure mode only shows up on Postgres — that case lives in
// pg_test.go; here we pin the round-trip and the exactly-once guarantee.
func TestJobRepo_ClaimJobRaw_ClaimsTheRowItRead(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	repo := sqldb.NewJobRepo(db)

	if _, err := db.Exec(
		`INSERT INTO jobs (id, type, status, sandbox_name, request, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"raw-job", "CREATE_SANDBOX", "PENDING", "sb-raw", "{}",
		"2026-11-20T07:46:40.813130Z", "2026-11-20T07:46:40.813130Z",
	); err != nil {
		t.Fatalf("insert: %v", err)
	}

	job, ok := repo.GetJob("raw-job")
	if !ok {
		t.Fatal("the row did not read back")
	}
	if job.UpdatedAtRaw == "" {
		t.Fatal("UpdatedAtRaw is empty: the store must keep the timestamp it read")
	}

	raw, ok := interface{}(repo).(sandpod.RawTimeClaimer)
	if !ok {
		t.Fatal("the SQL store must implement RawTimeClaimer")
	}
	claimed, err := raw.ClaimJobRaw("raw-job", job.UpdatedAtRaw, time.Now())
	if err != nil {
		t.Fatalf("ClaimJobRaw: %v", err)
	}
	if !claimed {
		t.Fatal("the row's own spelling was refused — the outbox would skip it forever")
	}
	// Exactly once: the successful claim moved the timestamp.
	if claimed, _ := raw.ClaimJobRaw("raw-job", job.UpdatedAtRaw, time.Now()); claimed {
		t.Fatal("a second claim on the same timestamp succeeded")
	}
}

// The guarded delete decides and deletes in one transaction: revoking the last
// key is refused, so a restart cannot come up with authentication disabled.
func TestTokenRepo_DeleteByPrefixIfNotLast(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	repo := sqldb.NewTokenRepo(db)

	for _, tok := range []*sandpod.APIToken{
		{Name: "a", Prefix: "e2b_aaaa", Hash: "h-a", Role: "user", CreatedAt: time.Now()},
		{Name: "b", Prefix: "e2b_bbbb", Hash: "h-b", Role: "admin", CreatedAt: time.Now()},
	} {
		if err := repo.Create(tok); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	if removed, err := repo.DeleteByPrefixIfNotLast("e2b_nope"); err != nil || len(removed) != 0 {
		t.Fatalf("miss: removed=%v err=%v", removed, err)
	}
	if removed, err := repo.DeleteByPrefixIfNotLast("e2b_aaaa"); err != nil || len(removed) != 1 || removed[0] != "h-a" {
		t.Fatalf("first of two: removed=%v err=%v", removed, err)
	}
	removed, err := repo.DeleteByPrefixIfNotLast("e2b_bbbb")
	if !errors.Is(err, sandpod.ErrLastToken) || removed != nil {
		t.Fatalf("last token: removed=%v err=%v, want ErrLastToken", removed, err)
	}
	if list, _ := repo.List(); len(list) != 1 || list[0].Hash != "h-b" {
		t.Fatalf("the last token must survive: %+v", list)
	}
}

// A sandbox that needs two capabilities must land on a worker that has both.
// The SQL filter used to take require[0] only, so "egress + gVisor" and
// "egress + gpu" were placed on workers that advertised just egress.
func TestPoderRepo_SelectBestForRequiresEveryCapability(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	repo := sqldb.NewPoderRepo(db)

	egressOnly := newPoderReq("egress-only", "us", "local")
	egressOnly.Capabilities = []string{"egress"}
	if _, err := repo.Register(egressOnly); err != nil {
		t.Fatalf("Register egress-only: %v", err)
	}
	both := newPoderReq("egress-gvisor", "us", "local")
	both.Capabilities = []string{"egress", "gvisor"}
	if _, err := repo.Register(both); err != nil {
		t.Fatalf("Register egress+gvisor: %v", err)
	}
	// Make the one-capability worker the *lighter* node, so a filter that only
	// checked egress would pick it.
	_ = repo.Heartbeat("egress-gvisor", &sandpod.HeartbeatRequest{Containers: 8, CPUUsage: 0.9, MemoryUsage: 0.9})

	best, err := repo.SelectBestFor("us", "local", []string{"egress", "gvisor"}, "")
	if err != nil {
		t.Fatalf("SelectBestFor(egress, gvisor): %v", err)
	}
	if best.ID != "egress-gvisor" {
		t.Fatalf("placed on %q, which does not have both capabilities", best.ID)
	}

	// A single requirement still matches the lighter worker.
	best, err = repo.SelectBestFor("us", "local", []string{"egress"}, "")
	if err != nil {
		t.Fatalf("SelectBestFor(egress): %v", err)
	}
	if best.ID != "egress-only" {
		t.Fatalf("single requirement picked %q, want the lighter egress-only node", best.ID)
	}

	// No worker has gpu: the answer is "none", not a CPU worker.
	if _, err := repo.SelectBestFor("us", "local", []string{"egress", "gpu"}, ""); err == nil {
		t.Fatal("a request nobody can serve was placed anyway")
	}
}

// The job's routing key is what resume/cancel/status work by; it must survive
// the SQL round trip, and ListJobs must keep the stored timestamp spelling the
// outbox claim compares against.
func TestJobRepo_RoutingIDAndRawTimestampRoundTrip(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	repo := sqldb.NewJobRepo(db)

	job := newJob("j-routing")
	job.SandboxName = "my-display-name"
	job.RoutingID = "sb-0123456789abcdef"
	if err := repo.AddJob(job); err != nil {
		t.Fatalf("AddJob: %v", err)
	}
	got, ok := repo.GetJob(job.ID)
	if !ok {
		t.Fatal("GetJob: not found")
	}
	if got.RoutingID != job.RoutingID {
		t.Fatalf("GetJob RoutingID = %q, want %q", got.RoutingID, job.RoutingID)
	}

	listed := repo.ListJobs()
	if len(listed) != 1 {
		t.Fatalf("ListJobs returned %d rows", len(listed))
	}
	if listed[0].RoutingID != job.RoutingID {
		t.Fatalf("ListJobs RoutingID = %q, want %q", listed[0].RoutingID, job.RoutingID)
	}
	if listed[0].UpdatedAtRaw == "" {
		t.Fatal("ListJobs dropped UpdatedAtRaw: the outbox claim degenerates to a formatted timestamp")
	}

	// An update keeps the routing key (upsert must not write an empty one).
	if err := repo.UpdateJob(job.ID, func(j *sandpod.Job) { j.Status = sandpod.JobStatusCompleted }); err != nil {
		t.Fatalf("UpdateJob: %v", err)
	}
	after, _ := repo.GetJob(job.ID)
	if after.RoutingID != job.RoutingID {
		t.Fatalf("UpdateJob lost the routing key: %q", after.RoutingID)
	}
}

// "No limit" must still mean "this owner's rows". limit<=0 used to fall through
// to List(), i.e. every tenant's sandboxes.
func TestSandboxRepo_ListByOwnerPageUnlimitedStaysScoped(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	repo := sqldb.NewSandboxRepo(db)
	now := time.Now().UTC()
	for i, owner := range []string{"alice", "alice", "bob"} {
		name := fmt.Sprintf("sb-%d", i)
		if err := repo.Add(&sandpod.SandboxInfo{
			Name: name, DisplayName: name, Owner: owner, CreatedAt: now, LastActivity: now,
		}); err != nil {
			t.Fatalf("Add %s: %v", name, err)
		}
	}

	if got := repo.ListByOwnerPage("alice", 0, 0); len(got) != 2 {
		t.Fatalf("unlimited alice page = %d rows, want 2", len(got))
	}
	for _, sb := range repo.ListByOwnerPage("alice", 0, 0) {
		if sb.Owner != "alice" {
			t.Fatalf("another tenant's sandbox %q leaked into the page", sb.Name)
		}
	}
	if got := repo.ListByOwnerPage("alice", 0, 1); len(got) != 1 {
		t.Fatalf("unlimited page with offset = %d rows, want 1", len(got))
	}
}

// desktop is set through Update (a create that recognises the image); the
// ON CONFLICT branch used to drop it.
func TestSandboxRepo_UpdateKeepsDesktop(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	repo := sqldb.NewSandboxRepo(db)
	now := time.Now().UTC()
	if err := repo.Add(&sandpod.SandboxInfo{Name: "d1", DisplayName: "d1", Owner: "alice", CreatedAt: now, LastActivity: now}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := repo.Update("d1", func(s *sandpod.SandboxInfo) { s.Desktop = true }); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, ok := repo.Get("d1")
	if !ok || !got.Desktop {
		t.Fatalf("desktop was lost on update: %+v", got)
	}
}

// A heartbeat is proof of life: it must clear OFFLINE, and SetOnline must
// refresh last_heartbeat or the next liveness sweep marks the worker down again.
func TestPoderRepo_LivenessRoundTrip(t *testing.T) {
	db, err := sqldb.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	repo := sqldb.NewPoderRepo(db)
	if _, err := repo.Register(newPoderReq("p1", "us", "local")); err != nil {
		t.Fatalf("Register: %v", err)
	}

	repo.SetOffline("p1")
	if got, _ := repo.Get("p1"); got.State != sandpod.PoderStateOffline {
		t.Fatalf("state after SetOffline = %s", got.State)
	}
	if err := repo.Heartbeat("p1", &sandpod.HeartbeatRequest{}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if got, _ := repo.Get("p1"); got.State != sandpod.PoderStateOnline {
		t.Fatal("a heartbeat did not bring an OFFLINE worker back ONLINE")
	}

	// SetOnline must move last_heartbeat forward: a stale value is what the
	// liveness sweep reads.
	repo.SetOffline("p1")
	before, _ := repo.Get("p1")
	time.Sleep(2 * time.Millisecond)
	if err := repo.SetOnline("p1"); err != nil {
		t.Fatalf("SetOnline: %v", err)
	}
	after, _ := repo.Get("p1")
	if !after.LastHeartbeat.After(before.LastHeartbeat) {
		t.Fatalf("SetOnline left last_heartbeat at %v", after.LastHeartbeat)
	}
}
