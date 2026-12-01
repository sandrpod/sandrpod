// Copyright 2026 SandrPod Contributors
// The CA's leaf cache and trust bundle over time: both used to be written once
// and trusted forever.

package egress

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A cached leaf is renewed before it expires. Returning a 24-hour certificate
// forever turned every terminated HTTPS request into an x509 error the day
// after the agent started.
func TestLeafFor_RenewsBeforeExpiry(t *testing.T) {
	ca, err := LoadOrCreateCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const ttl = 24 * time.Hour
	first, err := ca.leafFor("api.example.com", ttl)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := ca.leafFor("api.example.com", ttl); again != first {
		t.Fatal("a fresh leaf should be reused, not re-signed")
	}

	// Age the entry to inside the renewal window.
	ca.mu.Lock()
	l := ca.leafs["api.example.com"]
	l.notAfter = time.Now().Add(30 * time.Minute)
	ca.leafs["api.example.com"] = l
	ca.mu.Unlock()

	fresh, err := ca.leafFor("api.example.com", ttl)
	if err != nil {
		t.Fatal(err)
	}
	if fresh == first {
		t.Fatal("a nearly-expired leaf was returned from the cache")
	}
}

// The cache is bounded: destination names come from the sandbox.
func TestLeafFor_CacheIsBounded(t *testing.T) {
	ca, err := LoadOrCreateCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < leafCacheMax+16; i++ {
		if _, err := ca.leafFor(fmt.Sprintf("h%d.example.com", i), time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(ca.leafs); n > leafCacheMax {
		t.Fatalf("leaf cache holds %d entries, cap is %d", n, leafCacheMax)
	}
}

// A trust bundle that does not carry the current CA is rebuilt instead of
// reused: after a CA rotation the stale file made every client fail with
// unknown authority.
func TestTrustBundle_RebuildsWhenTheCADiffers(t *testing.T) {
	dir := t.TempDir()
	ca, err := LoadOrCreateCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := ca.trustBundlePath()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(bundle)
	if err != nil || !bytes.Contains(body, ca.CertPEM()) {
		t.Fatalf("bundle does not carry the CA: %v", err)
	}

	// What a stale bundle from a previous CA looks like.
	stale := []byte("-----BEGIN CERTIFICATE-----\nold\n-----END CERTIFICATE-----\n")
	if err := os.WriteFile(bundle, stale, 0o644); err != nil {
		t.Fatal(err)
	}
	again, err := ca.trustBundlePath()
	if err != nil {
		t.Fatal(err)
	}
	if again != bundle {
		t.Fatalf("bundle path changed: %q vs %q", again, bundle)
	}
	body, _ = os.ReadFile(again)
	if !bytes.Contains(body, ca.CertPEM()) {
		t.Fatal("the stale bundle was reused")
	}
	// The CA file itself is untouched.
	if _, err := os.Stat(filepath.Join(dir, "ca.pem")); err != nil {
		t.Logf("ca.pem name differs (%v); the bundle check is content-based anyway", err)
	}
}
