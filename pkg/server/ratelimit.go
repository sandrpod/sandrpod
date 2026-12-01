// Copyright 2026 SandrPod Contributors
// Per-Identity rate limiting for user-role tokens. Admin/system tokens are
// exempt (poders poll and heartbeat constantly). Disabled unless
// SANDRPOD_RATE_LIMIT (requests/second per Identity) is set.

package server

import (
	"sync"
	"time"
)

// rateLimiter is a simple per-key token bucket (capacity = 2×rate, refill =
// rate/second). Good enough to stop accidental loops; not a DDoS control.
//
// Keys can be caller-controlled (a client IP), so entries are swept: without
// that, rotating addresses grows the map without bound and the limiter becomes
// the memory-exhaustion path it was meant to prevent.
type rateLimiter struct {
	mu        sync.Mutex
	rate      float64
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

const (
	rateLimiterSweepEvery = time.Minute
	rateLimiterStaleAfter = 10 * time.Minute
	// rateLimiterMaxKeys bounds the table between sweeps. The sweep alone was a
	// one-minute window in which a flood of distinct keys (client addresses)
	// grew the map at request speed — the limiter became the memory-exhaustion
	// path it exists to prevent.
	rateLimiterMaxKeys = 100_000
	// failLimiterMaxKeys is the same bound for the wrong-credential table.
	failLimiterMaxKeys = 100_000
)

func newRateLimiter(perSecond float64) *rateLimiter {
	return &rateLimiter{rate: perSecond, buckets: make(map[string]*bucket)}
}

// allow consumes one token for key, reporting whether the request may proceed.
func (rl *rateLimiter) allow(key string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	if now.Sub(rl.lastSweep) > rateLimiterSweepEvery {
		rl.sweepLocked(now)
	}
	b, ok := rl.buckets[key]
	if !ok {
		if len(rl.buckets) >= rateLimiterMaxKeys {
			// Sweep early: the table is full, so the minute may not have passed.
			rl.sweepLocked(now)
			if len(rl.buckets) >= rateLimiterMaxKeys {
				// Fail closed and track nothing new: admitting an untracked key
				// would let the flood bypass the limiter entirely.
				return false
			}
		}
		b = &bucket{tokens: rl.burst(), last: now}
		rl.buckets[key] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * rl.rate
	if max := rl.burst(); b.tokens > max {
		b.tokens = max
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// sweepLocked drops buckets no request has touched recently. Caller holds rl.mu.
func (rl *rateLimiter) sweepLocked(now time.Time) {
	for k, b := range rl.buckets {
		if now.Sub(b.last) > rateLimiterStaleAfter {
			delete(rl.buckets, k)
		}
	}
	rl.lastSweep = now
}

// burst is the bucket's capacity: two seconds' worth of requests, but never less
// than one request. A capacity below one (any rate under 0.5/s) could never
// hold the token a request spends, so every request was refused.
func (rl *rateLimiter) burst() float64 {
	if b := rl.rate * 2; b > 1 {
		return b
	}
	return 1
}

// failLimiter refuses a client address that keeps presenting wrong
// credentials. It counts failures inside window and, once max is reached,
// refuses that address for one window. A success does not reset the count:
// a client sharing the address must not hand a guesser fresh attempts.
type failLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	now    func() time.Time
	m      map[string]*failEntry
}

type failEntry struct {
	n     int
	first time.Time
	until time.Time
}

func newFailLimiter(max int, window time.Duration) *failLimiter {
	return &failLimiter{max: max, window: window, now: time.Now, m: map[string]*failEntry{}}
}

// locked reports whether key is currently refused.
func (f *failLimiter) locked(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.m[key]
	if !ok {
		return false
	}
	now := f.now()
	if !e.until.IsZero() {
		if now.Before(e.until) {
			return true
		}
		delete(f.m, key)
		return false
	}
	if now.Sub(e.first) > f.window {
		delete(f.m, key)
	}
	return false
}

// fail records one rejected credential from key.
func (f *failLimiter) fail(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	if len(f.m) > 10000 { // a scan from many addresses must not grow this unbounded
		for k, e := range f.m {
			if now.Sub(e.first) > f.window && (e.until.IsZero() || now.After(e.until)) {
				delete(f.m, k)
			}
		}
	}
	e, ok := f.m[key]
	if !ok || now.Sub(e.first) > f.window {
		if !ok && len(f.m) >= failLimiterMaxKeys {
			// Every entry is still live (a distributed attack inside one window).
			// Evict one to stay bounded; dropping the newest key instead would
			// let an attacker who rotates addresses never be counted at all.
			for k := range f.m {
				delete(f.m, k)
				break
			}
		}
		e = &failEntry{first: now}
		f.m[key] = e
	}
	e.n++
	if e.n >= f.max {
		e.until = now.Add(f.window)
	}
}
