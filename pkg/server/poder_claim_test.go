package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	podpkg "github.com/sandrpod/sandrpod/pkg/sandpod"
	"github.com/sandrpod/sandrpod/pkg/store"
	"github.com/sandrpod/sandrpod/pkg/tunnel"
)

// headerAuth authenticates by a test header naming a fixed identity.
type headerAuth map[string]Identity

func (h headerAuth) Authenticate(r *http.Request) (Identity, error) {
	if id, ok := h[r.Header.Get("X-Test-Identity")]; ok {
		return id, nil
	}
	return Identity{}, ErrUnauthenticated
}

func TestWorkerMayClaimPoder(t *testing.T) {
	a := &podpkg.PoderInfo{ID: "poder-a", Workspace: "ws-a"}
	shared := &podpkg.PoderInfo{ID: "poder-shared"}
	cases := []struct {
		name     string
		id       Identity
		poderID  string
		existing *podpkg.PoderInfo
		ok       bool
	}{
		{"new id", Identity{Role: RoleWorker, Tenant: "ws-b"}, "poder-new", nil, true},
		{"own record", Identity{Role: RoleWorker, Tenant: "ws-a"}, "poder-a", a, true},
		{"another tenant's record", Identity{Role: RoleWorker, Tenant: "ws-b"}, "poder-a", a, false},
		{"shared record, tenant worker", Identity{Role: RoleWorker, Tenant: "ws-b"}, "poder-shared", shared, false},
		{"shared record, untenanted worker", Identity{Role: RoleWorker}, "poder-shared", shared, true},
		{"bound key, other id", Identity{Role: RoleWorker, Tenant: "ws-a", PoderID: "poder-x"}, "poder-a", a, false},
		{"bound key, own id", Identity{Role: RoleWorker, Tenant: "ws-a", PoderID: "poder-a"}, "poder-a", a, true},
		{"admin takes anything", Identity{Role: RoleAdmin}, "poder-a", a, true},
	}
	for _, c := range cases {
		err := workerMayClaimPoder(c.id, c.poderID, c.existing, c.existing != nil)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want allowed=%v", c.name, err, c.ok)
		}
	}
}

// The handshake refuses before the upgrade, so a refused claim leaves the
// record (and its workspace) exactly as it was. Before, the upsert rewrote the
// workspace to the newcomer's and the live tunnel was replaced.
func TestPoderHandshake_RefusesTakeover(t *testing.T) {
	stores := store.NewMemoryStores()
	for _, p := range []*podpkg.RegisterPoderRequest{
		{ID: "poder-aaaaaaaa", Workspace: "ws-a"},
		{ID: "poder-shared01"},
	} {
		if _, err := stores.Poders.Register(p); err != nil {
			t.Fatal(err)
		}
	}
	auth := headerAuth{
		"tenant-b":    {Name: "worker", Role: RoleWorker, Tenant: "ws-b"},
		"bound-other": {Name: "worker:poder-zzzzzzzz", Role: RoleWorker, Tenant: "ws-a", PoderID: "poder-zzzzzzzz"},
	}
	h := New(Config{Token: "admin-token-0123456789abcdef", Authenticator: auth},
		stores, tunnel.NewTunnelStore(), tunnel.NewDirectTunnelStore())

	try := func(who, poderID string) int {
		r := httptest.NewRequest(http.MethodGet, "/ws/poder/connect", nil)
		r.Header.Set("X-Test-Identity", who)
		r.Header.Set("X-Poder-ID", poderID)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if code := try("tenant-b", "poder-aaaaaaaa"); code != http.StatusForbidden {
		t.Errorf("tenant B claiming tenant A's poder: %d, want 403", code)
	}
	if code := try("tenant-b", "poder-shared01"); code != http.StatusForbidden {
		t.Errorf("tenant B claiming the shared poder: %d, want 403", code)
	}
	if code := try("bound-other", "poder-aaaaaaaa"); code != http.StatusForbidden {
		t.Errorf("a key bound to another machine: %d, want 403", code)
	}
	if p, _ := stores.Poders.Get("poder-aaaaaaaa"); p.Workspace != "ws-a" {
		t.Fatalf("workspace rewritten to %q by a refused claim", p.Workspace)
	}
	if p, _ := stores.Poders.Get("poder-shared01"); p.Workspace != "" {
		t.Fatalf("shared poder moved into %q", p.Workspace)
	}

	// The heartbeat follows the same rule.
	hb := func(who, poderID string) int {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/poders/"+poderID+"/heartbeat", nil)
		r.Header.Set("X-Test-Identity", who)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if code := hb("tenant-b", "poder-shared01"); code != http.StatusForbidden {
		t.Errorf("tenant B heartbeating the shared poder: %d, want 403", code)
	}
	if code := hb("bound-other", "poder-aaaaaaaa"); code != http.StatusForbidden {
		t.Errorf("a bound key heartbeating another machine: %d, want 403", code)
	}
}
