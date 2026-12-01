package server

import (
	"strconv"
	"testing"
	"time"
)

func TestRateLimiterBurstAndRefill(t *testing.T) {
	rl := newRateLimiter(1) // burst = 2
	if !rl.allow("k") || !rl.allow("k") {
		t.Fatal("the first two calls should fit the burst")
	}
	if rl.allow("k") {
		t.Fatal("a third call in the same instant should be limited")
	}
	// Refill the single token a rate of 1/s owes after a second.
	rl.buckets["k"].last = time.Now().Add(-1100 * time.Millisecond)
	if !rl.allow("k") {
		t.Fatal("a token should have refilled")
	}
}

// TestRateLimiterSweepsStaleKeys guards against the map growing forever when
// the key is a client IP: an attacker rotating addresses must not turn the
// limiter into a memory leak.
func TestRateLimiterSweepsStaleKeys(t *testing.T) {
	rl := newRateLimiter(10)
	rl.buckets["old"] = &bucket{tokens: 1, last: time.Now().Add(-time.Hour)}
	rl.lastSweep = time.Now().Add(-2 * rateLimiterSweepEvery)

	rl.allow("new")
	if _, ok := rl.buckets["old"]; ok {
		t.Fatal("a bucket idle for an hour should have been swept")
	}
	if _, ok := rl.buckets["new"]; !ok {
		t.Fatal("the current key must survive the sweep")
	}
}

// The sweep runs once a minute; a flood of distinct keys inside that window used
// to grow the map at request speed. At the hard cap, a new key is refused rather
// than admitted untracked.
func TestRateLimiterHardCapRefusesNewKeys(t *testing.T) {
	rl := newRateLimiter(10)
	now := time.Now()
	for i := 0; i < rateLimiterMaxKeys; i++ {
		rl.buckets[strconv.Itoa(i)] = &bucket{tokens: 1, last: now}
	}
	rl.lastSweep = now // the entries are fresh; a sweep cannot free space
	if rl.allow("brand-new-key") {
		t.Fatal("a new key was admitted while the table was at its hard cap")
	}
	if _, ok := rl.buckets["brand-new-key"]; ok {
		t.Fatal("the untracked key was inserted anyway")
	}
}
