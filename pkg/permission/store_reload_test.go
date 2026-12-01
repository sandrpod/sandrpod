// Copyright 2026 SandrPod
package permission

import (
	"path/filepath"
	"testing"
)

// permissions.json is written by several processes. Reload must pick up what
// another writer persisted, and IsHardlock must normalize the path the same way
// RemoveRule does.
func TestStore_ReloadAndIsHardlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions.json")
	store, err := LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.Snapshot().Rules) != 0 {
		t.Fatal("fresh store is not empty")
	}

	other, err := LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.AddHardlock("~/.ssh"); err != nil {
		t.Fatal(err)
	}
	if err := other.AddPermanentRule(Rule{Path: "/tmp/grant", Mode: ModeRead}); err != nil {
		t.Fatal(err)
	}

	if err := store.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !store.IsHardlock("~/.ssh/") {
		t.Fatal("IsHardlock(\"~/.ssh/\") = false; the trailing slash must normalize")
	}
	if store.IsHardlock("/tmp/grant") {
		t.Fatal("a permanent grant was reported as a hardlock")
	}
	if len(store.Snapshot().Rules) != 2 {
		t.Fatalf("Reload did not pick up the external writes: %+v", store.Snapshot().Rules)
	}
}

// A missing file is not an error and must not erase the in-memory rules.
func TestStore_ReloadMissingFileKeepsSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions.json")
	store, err := LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddHardlock("~/.aws"); err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !store.IsHardlock("~/.aws") {
		t.Fatal("the snapshot was lost")
	}
}
