package sandpod

import (
	"testing"
	"time"
)

func TestTombstones_AddContains(t *testing.T) {
	ts := NewTombstones(time.Minute)
	if ts.Contains("poder-x") {
		t.Error("empty set must not contain anything")
	}
	ts.Add("poder-x")
	if !ts.Contains("poder-x") {
		t.Error("added id must be contained")
	}
	if ts.Contains("poder-y") {
		t.Error("unrelated id must not be contained")
	}
}

func TestTombstones_Expiry(t *testing.T) {
	ts := NewTombstones(10 * time.Millisecond)
	ts.Add("poder-x")
	if !ts.Contains("poder-x") {
		t.Fatal("must be contained before expiry")
	}
	time.Sleep(20 * time.Millisecond)
	if ts.Contains("poder-x") {
		t.Error("must expire after ttl")
	}
}

func TestTombstones_Concurrent(t *testing.T) {
	ts := NewTombstones(time.Minute)
	done := make(chan struct{})
	go func() {
		for range 1000 {
			ts.Add("a")
		}
		close(done)
	}()
	for range 1000 {
		ts.Contains("a")
	}
	<-done
}

// A retrying client re-arms its tombstone; the cap stops that from lasting
// forever, so a machine deleted and then reinstalled can register again.
func TestTombstones_ExtendIsBounded(t *testing.T) {
	ts := NewTombstones(time.Second)
	if ts.Extend("absent", time.Minute) {
		t.Error("Extend on an unknown id reported it held")
	}
	ts.Add("poder-x")
	time.Sleep(300 * time.Millisecond) // past the cap, inside the TTL
	start := time.Now()
	if !ts.Extend("poder-x", 200*time.Millisecond) {
		t.Fatal("Extend on a live tombstone reported it gone")
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("test is too slow to distinguish the cases")
	}
	// The expiry is still the one Add set: had Extend re-armed it, the entry
	// would live another second from now.
	time.Sleep(800 * time.Millisecond)
	if ts.Contains("poder-x") {
		t.Fatal("the tombstone outlived its TTL: Extend ignored the cap")
	}
}
