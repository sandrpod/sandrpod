package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Below 0.5 requests/second the bucket used to hold less than one token, so a
// request could never be served.
func TestRateLimiterSlowRateStillServes(t *testing.T) {
	rl := newRateLimiter(0.2)
	if !rl.allow("u") {
		t.Fatal("the first request at 0.2 req/s was refused")
	}
	if rl.allow("u") {
		t.Fatal("a second immediate request was allowed; the burst should be one")
	}
}

func TestFailLimiterLocksAndExpires(t *testing.T) {
	clock := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	f := newFailLimiter(3, time.Minute)
	f.now = func() time.Time { return clock }
	for i := 0; i < 2; i++ {
		f.fail("1.2.3.4")
	}
	if f.locked("1.2.3.4") {
		t.Fatal("locked before the threshold")
	}
	f.fail("1.2.3.4")
	if !f.locked("1.2.3.4") {
		t.Fatal("not locked at the threshold")
	}
	if f.locked("5.6.7.8") {
		t.Fatal("another address was locked")
	}
	clock = clock.Add(61 * time.Second)
	if f.locked("1.2.3.4") {
		t.Fatal("still locked after the window")
	}
}

// With -auth-fail-limit on, an address that keeps presenting wrong tokens is
// refused without the token being checked — even a right one — so guessing
// stops; other addresses are unaffected.
func TestAuthFailLimit_RefusesAGuessingAddress(t *testing.T) {
	prev := authFailLimit
	authFailLimit = newFailLimiter(3, time.Minute)
	t.Cleanup(func() { authFailLimit = prev })
	h := newTestHandler(t, Config{Token: "the-right-admin-token-0123456789"})

	call := func(addr, tok string) int {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes", nil)
		r.RemoteAddr = addr + ":40000"
		r.Header.Set("X-Sandrpod-Token", tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for i := 0; i < 3; i++ {
		if code := call("203.0.113.9", "guess"); code != http.StatusUnauthorized {
			t.Fatalf("guess %d: %d, want 401", i+1, code)
		}
	}
	if code := call("203.0.113.9", "guess"); code != http.StatusTooManyRequests {
		t.Fatalf("after three failures: %d, want 429", code)
	}
	if code := call("203.0.113.9", "the-right-admin-token-0123456789"); code != http.StatusTooManyRequests {
		t.Fatalf("right token from the locked address: %d, want 429 (no oracle while locked)", code)
	}
	if code := call("198.51.100.4", "the-right-admin-token-0123456789"); code != http.StatusOK {
		t.Fatalf("another address: %d, want 200", code)
	}
}

// An embedding build brings its own authenticator; the built-in address lock
// does not apply to it (behind its proxy, one address is everyone).
func TestAuthFailLimit_SkippedForCustomAuthenticator(t *testing.T) {
	prev := authFailLimit
	authFailLimit = newFailLimiter(1, time.Minute)
	t.Cleanup(func() { authFailLimit = prev })
	h := newTestHandler(t, Config{Token: "x-admin-token-0123456789abcdef", Authenticator: denyAll{}})
	for i := 0; i < 3; i++ {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes", nil)
		r.Header.Set("X-Sandrpod-Token", "guess")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code == http.StatusTooManyRequests {
			t.Fatal("the built-in lock applied to a custom authenticator")
		}
	}
}

type denyAll struct{}

func (denyAll) Authenticate(*http.Request) (Identity, error) { return Identity{}, ErrUnauthenticated }
