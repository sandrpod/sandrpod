package poder

import "testing"

// The names are the contract: cleanup must work without the in-memory map, which
// is empty after a restart.
func TestEgressCleanupTargets_KnownNames(t *testing.T) {
	sidecar, network := egressCleanupTargets(nil, "sp-1")
	if sidecar != "sandrpod-egress-proxy-sp-1" {
		t.Fatalf("sidecar = %q", sidecar)
	}
	if network != "sandrpod-egress-sp-1" {
		t.Fatalf("network = %q", network)
	}
}

// A recorded entry wins, so a deployment that ever changes the naming still
// cleans up what it actually created.
func TestEgressCleanupTargets_RecordedWins(t *testing.T) {
	e := &podEgress{sidecar: "custom-proxy", network: "custom-net"}
	sidecar, network := egressCleanupTargets(e, "sp-1")
	if sidecar != "custom-proxy" || network != "custom-net" {
		t.Fatalf("got %q / %q", sidecar, network)
	}
}

// An entry with empty fields (a partially built record) must not erase the
// deterministic names, or the objects would never be found again.
func TestEgressCleanupTargets_EmptyFieldsFallBack(t *testing.T) {
	sidecar, network := egressCleanupTargets(&podEgress{}, "sp-2")
	if sidecar != "sandrpod-egress-proxy-sp-2" || network != "sandrpod-egress-sp-2" {
		t.Fatalf("got %q / %q", sidecar, network)
	}
}

// The proxy variables are appended after the caller's env, so these entries are
// what wins. NO_PROXY=* from the caller (or inherited) otherwise survives and
// every request skips the proxy — and the credential masking it performs. The
// pinned value is loopback only: the sandbox's own local services must not be
// sent to a proxy that refuses loopback.
func TestEgressEnv_PinsNoProxyToLoopback(t *testing.T) {
	env := egressEnv("http://sandbox:tok@proxy:3128", "socks5://sandbox:tok@proxy:1080")
	want := map[string]bool{
		"NO_PROXY=localhost,127.0.0.1,::1": false,
		"no_proxy=localhost,127.0.0.1,::1": false,
	}
	for _, kv := range env {
		if _, ok := want[kv]; ok {
			want[kv] = true
		}
	}
	for kv, seen := range want {
		if !seen {
			t.Fatalf("%q missing from the enforced env: %v", kv, env)
		}
	}
	if env[len(env)-1] != "NODE_USE_ENV_PROXY=1" {
		t.Fatalf("proxy variables must be the last entries so they win: %v", env)
	}
}
