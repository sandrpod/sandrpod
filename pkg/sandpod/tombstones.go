// Copyright 2026 SandrPod Contributors
// Tombstones - a small expiring set of recently-deleted poder IDs.
//
// When a poder is deleted and its VM terminated, the poder container often
// survives a few more seconds and reconnects, re-registering itself and
// leaving a ghost OFFLINE record once the VM finally dies. Tombstoning the ID
// for a grace window lets the server reject that re-registration.

package sandpod

import (
	"sync"
	"time"
)

// Tombstones is a concurrency-safe set of IDs that expire after a TTL.
type Tombstones struct {
	mu  sync.Mutex
	m   map[string]entry // id -> lifetime
	ttl time.Duration
}

type entry struct {
	exp   time.Time // when the entry stops matching
	first time.Time // when Add last (re)started it; Extend never moves this
}

// NewTombstones creates a tombstone set whose entries expire after ttl.
func NewTombstones(ttl time.Duration) *Tombstones {
	return &Tombstones{m: make(map[string]entry), ttl: ttl}
}

// Add tombstones an ID for the configured TTL, restarting its lifetime.
func (t *Tombstones) Add(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	t.m[id] = entry{exp: now.Add(t.ttl), first: now}
	// Opportunistic prune so the map can't grow unbounded.
	for k, e := range t.m {
		if now.After(e.exp) {
			delete(t.m, k)
		}
	}
}

// Extend re-arms an existing entry without moving its start, and never past
// max after it was added. It reports whether the entry is still held.
//
// It exists for the rejection path that answers a retrying client: refreshing
// a tombstone on every refusal keeps a deleted record from coming back, but an
// unbounded refresh means a machine that was deleted and then deliberately
// reinstalled can never register again — its agent retries forever and holds
// the tombstone open. Bounding the refresh keeps the delete effective for a
// while and lets the machine back in afterwards.
func (t *Tombstones) Extend(id string, max time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	e, ok := t.m[id]
	if !ok || now.After(e.exp) {
		delete(t.m, id)
		return false
	}
	if !now.Before(e.first.Add(max)) {
		return true // still held, but past the cap: stop re-arming it
	}
	e.exp = now.Add(t.ttl)
	t.m[id] = e
	return true
}

// Contains reports whether an ID is currently tombstoned.
func (t *Tombstones) Contains(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[id]
	if !ok {
		return false
	}
	if time.Now().After(e.exp) {
		delete(t.m, id)
		return false
	}
	return true
}
