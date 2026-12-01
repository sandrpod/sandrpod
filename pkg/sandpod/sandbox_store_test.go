// Copyright 2026 SandrPod Contributors
// Unit tests for SandboxStore

package sandpod

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func newTestSandbox(name, poderID string, state State) *SandboxInfo {
	return &SandboxInfo{
		ID:           fmt.Sprintf("id-%s", name),
		Name:         name,
		Region:       "us-east-1",
		ProviderType: "local",
		InstanceType: "t3.micro",
		ImageID:      "ami-123",
		State:        state,
		IP:           "10.0.0.1",
		PoderID:      poderID,
		PoderURL:     "http://poder:8080",
		CreatedAt:    time.Now(),
		LastActivity: time.Now(),
		Labels:       map[string]string{"env": "test"},
	}
}

func TestNewSandboxStore(t *testing.T) {
	s := NewSandboxStore()
	if s == nil {
		t.Fatal("NewSandboxStore returned nil")
	}
	items := s.List()
	if len(items) != 0 {
		t.Errorf("expected empty store, got %d items", len(items))
	}
}

func TestSandboxStore_Add(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		s := NewSandboxStore()
		sb := newTestSandbox("sb1", "poder1", StatePending)
		if err := s.Add(sb); err != nil {
			t.Fatalf("Add failed: %v", err)
		}
		if len(s.List()) != 1 {
			t.Errorf("expected 1 item, got %d", len(s.List()))
		}
	})

	t.Run("duplicate returns error", func(t *testing.T) {
		s := NewSandboxStore()
		sb := newTestSandbox("sb1", "poder1", StatePending)
		if err := s.Add(sb); err != nil {
			t.Fatalf("first Add failed: %v", err)
		}
		err := s.Add(sb)
		if err == nil {
			t.Fatal("expected error for duplicate add, got nil")
		}
	})

	t.Run("multiple distinct items", func(t *testing.T) {
		s := NewSandboxStore()
		for i := range 5 {
			sb := newTestSandbox(fmt.Sprintf("sb%d", i), "poder1", StatePending)
			if err := s.Add(sb); err != nil {
				t.Fatalf("Add(%d) failed: %v", i, err)
			}
		}
		if len(s.List()) != 5 {
			t.Errorf("expected 5 items, got %d", len(s.List()))
		}
	})
}

func TestSandboxStore_Get(t *testing.T) {
	t.Run("found", func(t *testing.T) {
		s := NewSandboxStore()
		sb := newTestSandbox("sb1", "poder1", StateRunning)
		_ = s.Add(sb)

		got, ok := s.Get("sb1")
		if !ok {
			t.Fatal("expected to find sb1, got not found")
		}
		if got.Name != "sb1" {
			t.Errorf("expected name sb1, got %s", got.Name)
		}
		if got.State != StateRunning {
			t.Errorf("expected state RUNNING, got %s", got.State)
		}
	})

	t.Run("not found", func(t *testing.T) {
		s := NewSandboxStore()
		_, ok := s.Get("nonexistent")
		if ok {
			t.Fatal("expected not found, got found")
		}
	})
}

func TestSandboxStore_Update(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		s := NewSandboxStore()
		sb := newTestSandbox("sb1", "poder1", StatePending)
		_ = s.Add(sb)

		err := s.Update("sb1", func(info *SandboxInfo) {
			info.State = StateRunning
			info.IP = "192.168.1.1"
		})
		if err != nil {
			t.Fatalf("Update failed: %v", err)
		}

		got, ok := s.Get("sb1")
		if !ok {
			t.Fatal("sb1 not found after update")
		}
		if got.State != StateRunning {
			t.Errorf("expected RUNNING state, got %s", got.State)
		}
		if got.IP != "192.168.1.1" {
			t.Errorf("expected IP 192.168.1.1, got %s", got.IP)
		}
	})

	t.Run("missing returns error", func(t *testing.T) {
		s := NewSandboxStore()
		err := s.Update("nonexistent", func(info *SandboxInfo) {
			info.State = StateRunning
		})
		if err == nil {
			t.Fatal("expected error for missing sandbox, got nil")
		}
	})
}

func TestSandboxStore_List(t *testing.T) {
	t.Run("empty store returns empty slice", func(t *testing.T) {
		s := NewSandboxStore()
		items := s.List()
		if items == nil {
			t.Fatal("List returned nil, expected empty slice")
		}
		if len(items) != 0 {
			t.Errorf("expected 0 items, got %d", len(items))
		}
	})

	t.Run("returns all items", func(t *testing.T) {
		s := NewSandboxStore()
		names := []string{"alpha", "beta", "gamma"}
		for _, n := range names {
			_ = s.Add(newTestSandbox(n, "poder1", StatePending))
		}

		items := s.List()
		if len(items) != len(names) {
			t.Errorf("expected %d items, got %d", len(names), len(items))
		}

		// Verify all names present
		found := make(map[string]bool)
		for _, item := range items {
			found[item.Name] = true
		}
		for _, n := range names {
			if !found[n] {
				t.Errorf("missing sandbox %s in List result", n)
			}
		}
	})
}

func TestSandboxStore_ListByPoderID(t *testing.T) {
	t.Run("filters correctly", func(t *testing.T) {
		s := NewSandboxStore()
		_ = s.Add(newTestSandbox("sb1", "poder-A", StateRunning))
		_ = s.Add(newTestSandbox("sb2", "poder-A", StateRunning))
		_ = s.Add(newTestSandbox("sb3", "poder-B", StateRunning))
		_ = s.Add(newTestSandbox("sb4", "poder-B", StateStopped))

		listA := s.ListByPoderID("poder-A")
		if len(listA) != 2 {
			t.Errorf("expected 2 sandboxes for poder-A, got %d", len(listA))
		}
		for _, sb := range listA {
			if sb.PoderID != "poder-A" {
				t.Errorf("unexpected PoderID %s in poder-A list", sb.PoderID)
			}
		}

		listB := s.ListByPoderID("poder-B")
		if len(listB) != 2 {
			t.Errorf("expected 2 sandboxes for poder-B, got %d", len(listB))
		}
	})

	t.Run("returns empty for unknown poder", func(t *testing.T) {
		s := NewSandboxStore()
		_ = s.Add(newTestSandbox("sb1", "poder-A", StateRunning))

		list := s.ListByPoderID("poder-unknown")
		if len(list) != 0 {
			t.Errorf("expected 0 items for unknown poder, got %d", len(list))
		}
	})

	t.Run("empty store returns empty slice", func(t *testing.T) {
		s := NewSandboxStore()
		list := s.ListByPoderID("poder-A")
		if len(list) != 0 {
			t.Errorf("expected empty, got %d", len(list))
		}
	})
}

func TestSandboxStore_Delete(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		s := NewSandboxStore()
		sb := newTestSandbox("sb1", "poder1", StateRunning)
		_ = s.Add(sb)

		if err := s.Delete("sb1"); err != nil {
			t.Fatalf("Delete failed: %v", err)
		}

		_, ok := s.Get("sb1")
		if ok {
			t.Fatal("expected sb1 to be deleted, still found")
		}
		if len(s.List()) != 0 {
			t.Errorf("expected empty store after delete, got %d items", len(s.List()))
		}
	})

	t.Run("missing returns error", func(t *testing.T) {
		s := NewSandboxStore()
		err := s.Delete("nonexistent")
		if err == nil {
			t.Fatal("expected error for deleting nonexistent sandbox, got nil")
		}
	})

	t.Run("delete does not affect other items", func(t *testing.T) {
		s := NewSandboxStore()
		_ = s.Add(newTestSandbox("sb1", "poder1", StateRunning))
		_ = s.Add(newTestSandbox("sb2", "poder1", StateRunning))
		_ = s.Delete("sb1")

		if len(s.List()) != 1 {
			t.Errorf("expected 1 item after deleting sb1, got %d", len(s.List()))
		}
		_, ok := s.Get("sb2")
		if !ok {
			t.Fatal("sb2 should still exist after deleting sb1")
		}
	})
}

func TestSandboxStore_Concurrency(t *testing.T) {
	s := NewSandboxStore()

	const goroutines = 50
	var wg sync.WaitGroup

	// Concurrent adds
	wg.Add(goroutines)
	for i := range goroutines {
		go func() {
			defer wg.Done()
			sb := newTestSandbox(fmt.Sprintf("sb-concurrent-%d", i), "poder1", StatePending)
			// Ignore duplicate errors — race adds expected
			_ = s.Add(sb)
		}()
	}
	wg.Wait()

	// Concurrent reads while writing
	wg.Add(goroutines)
	for i := range goroutines {
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("sb-concurrent-%d", i%goroutines)
			s.Get(name)
			s.List()
			s.ListByPoderID("poder1")
		}()
	}
	wg.Wait()

	// Concurrent updates
	wg.Add(goroutines)
	for i := range goroutines {
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("sb-concurrent-%d", i)
			_ = s.Update(name, func(info *SandboxInfo) {
				info.State = StateRunning
			})
		}()
	}
	wg.Wait()
}

// Two workspaces may both call a sandbox "mysandbox": the display name is
// unique per owner, while the routing key (what hosts and tunnels use) is
// globally unique.
func TestSandboxStore_TenantScopedNames(t *testing.T) {
	s := NewSandboxStore()
	a := &SandboxInfo{Name: "sb_aaaaaaaaaaaaaaaa", DisplayName: "mysandbox", Owner: "workspace:a", State: StateRunning}
	b := &SandboxInfo{Name: "sb_bbbbbbbbbbbbbbbb", DisplayName: "mysandbox", Owner: "workspace:b", State: StateRunning}
	if err := s.Add(a); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(b); err != nil {
		t.Fatalf("the second workspace's mysandbox was refused: %v", err)
	}
	if got, ok := s.GetByName("workspace:a", "mysandbox"); !ok || got.Name != a.Name {
		t.Fatalf("workspace a resolved %+v, want %s", got, a.Name)
	}
	if got, ok := s.GetByName("workspace:b", "mysandbox"); !ok || got.Name != b.Name {
		t.Fatalf("workspace b resolved %+v, want %s", got, b.Name)
	}
	// A third sandbox with the same display name in the same workspace is a
	// conflict; the routing key is what separates tenants.
	dup := &SandboxInfo{Name: "sb_cccccccccccccccc", DisplayName: "mysandbox", Owner: "workspace:a", State: StateRunning}
	if err := s.Add(dup); err == nil {
		t.Fatal("a duplicate display name in the same workspace was accepted")
	}
	// Deleting one frees its routing key only; the other workspace keeps its name.
	if err := s.Delete(a.Name); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.GetByName("workspace:b", "mysandbox"); !ok {
		t.Fatal("deleting one workspace's sandbox removed the other's name")
	}
}

func TestNewRoutingID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := NewRoutingID()
		if len(id) < 18 || id[:3] != "sb-" {
			t.Fatalf("unexpected routing id %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate routing id %q", id)
		}
		seen[id] = true
	}
}

func TestApplyResourceDefaults(t *testing.T) {
	var req CreateSandboxRequest
	req.ApplyResourceDefaults()
	if req.CPUCores != DefaultCPUCores || req.MemoryMB != DefaultMemoryMB || req.StorageMB != DefaultStorageMB {
		t.Fatalf("defaults = %+v", req)
	}

	req = CreateSandboxRequest{CPUCores: 4, MemoryMB: 8192, StorageMB: 10240}
	req.ApplyResourceDefaults()
	if req.CPUCores != 4 || req.MemoryMB != 8192 || req.StorageMB != 10240 {
		t.Fatalf("explicit values were overwritten: %+v", req)
	}
}

// A direct agent reconnecting claims its legacy ownerless record by setting
// Owner. The display index is keyed by (owner, name), so the entry has to move
// with it or GetByName(owner, name) keeps missing the sandbox.
func TestSandboxStore_OwnerBackfillMovesTheDisplayIndex(t *testing.T) {
	s := NewSandboxStore()
	if err := s.Add(&SandboxInfo{Name: "sb-1", DisplayName: "macbook", Owner: ""}); err != nil {
		t.Fatal(err)
	}
	if err := s.Update("sb-1", func(sb *SandboxInfo) { sb.Owner = "workspace:alice" }); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.GetByName("workspace:alice", "macbook"); !ok || got.Name != "sb-1" {
		t.Fatalf("the backfilled owner cannot resolve its own sandbox: %+v, %v", got, ok)
	}
	if _, ok := s.GetByName("", "macbook"); ok {
		t.Fatal("the sandbox is still indexed under the empty owner")
	}
}
