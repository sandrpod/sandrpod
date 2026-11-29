package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	podpkg "github.com/sandrpod/sandrpod/pkg/sandpod"
	"github.com/sandrpod/sandrpod/pkg/store"
)

const (
	aliceKey  = "alice-key-0123456789abcdef"
	bobKey    = "bob-key-0123456789abcdefgh"
	aliceEnvd = "e2b_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	bobEnvd   = "e2b_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func isolationDeps(t *testing.T) e2bDeps {
	t.Helper()
	stores := store.NewMemoryStores()
	for _, sb := range []*podpkg.SandboxInfo{
		{Name: "e2balice", Owner: "alice", State: podpkg.StateRunning, Labels: map[string]string{e2bEnvdTokenLabel: aliceEnvd}},
		{Name: "e2bbob", Owner: "bob", State: podpkg.StateRunning, Labels: map[string]string{e2bEnvdTokenLabel: bobEnvd}},
	} {
		if err := stores.Sandboxes.Add(sb); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{Token: "platform-admin-token-0123456789", Tokens: []NamedToken{
		{Name: "alice", Token: aliceKey, Role: RoleUser},
		{Name: "bob", Token: bobKey, Role: RoleUser},
	}}
	return e2bDeps{cfg: cfg, sandboxes: stores.Sandboxes}
}

// An empty identity owned every sandbox on the control plane. That is right
// only for a server with no authentication at all.
func TestE2BOwns_EmptyIdentityOwnsNothingWhenAuthIsOn(t *testing.T) {
	d := isolationDeps(t)
	b := &e2bSandboxBackend{d}
	if _, ok := b.GetSandbox("", "e2balice"); ok {
		t.Fatal("an anonymous caller read a sandbox")
	}
	if got := b.ListSandboxes("", nil); len(got) != 0 {
		t.Fatalf("an anonymous caller listed %d sandboxes", len(got))
	}
	if b.KillSandbox("", "e2balice") {
		t.Fatal("an anonymous caller killed a sandbox")
	}
	if _, ok := b.GetSandbox("alice", "e2balice"); !ok {
		t.Fatal("the owner could not read its sandbox")
	}
	open := &e2bSandboxBackend{e2bDeps{sandboxes: d.sandboxes}}
	if _, ok := open.GetSandbox("", "e2balice"); !ok {
		t.Fatal("a server with no auth at all stopped being open")
	}
}

// A desktop or debugger port needs the owner's credential. Any valid key used to
// do, and X-Sandrpod-Token — which the gateway does not read — got a request
// past the gateway's ownership check as anonymous.
func TestPreviewAuthorized_RequiresTheOwner(t *testing.T) {
	d := isolationDeps(t)
	try := func(header, key string) bool {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set(header, key)
		return d.previewAuthorized(httptest.NewRecorder(), r, "e2balice", 6901)
	}
	if try("X-Sandrpod-Token", bobKey) {
		t.Error("bob's key opened alice's desktop via X-Sandrpod-Token")
	}
	if try("Authorization", "Bearer "+bobKey) {
		t.Error("bob's key opened alice's desktop via Authorization")
	}
	if try("X-Access-Token", bobEnvd) {
		t.Error("bob's envd token opened alice's desktop")
	}
	if !try("X-Sandrpod-Token", aliceKey) {
		t.Error("alice's own key was refused")
	}
	if !try("X-Access-Token", aliceEnvd) {
		t.Error("alice's sandbox's envd token was refused")
	}
	if !try("X-Sandrpod-Token", d.cfg.Token) {
		t.Error("the platform token was refused")
	}
}

// The service inside the sandbox runs untrusted code: it must not receive the
// credential the caller used to reach it. Its own bearer (the MCP gateway's)
// still goes through.
func TestPortProxy_StripsPlatformCredentials(t *testing.T) {
	d := isolationDeps(t)
	tok := mintPreviewToken(d.cfg.previewSecret(), "e2balice", 6901, time.Hour)
	r := httptest.NewRequest(http.MethodGet, "/page?token="+url.QueryEscape(tok)+"&keep=1", nil)
	r.Header.Set("X-API-KEY", aliceKey)
	r.Header.Set("X-Access-Token", aliceEnvd)
	r.Header.Set("X-Sandrpod-Token", aliceKey)
	r.Header.Set("Authorization", "Bearer "+aliceKey)
	r.AddCookie(&http.Cookie{Name: PreviewCookie, Value: tok})
	r.AddCookie(&http.Cookie{Name: "app_session", Value: "keep-me"})

	out := d.withoutPlatformCredentials(r, "e2balice", 6901)
	for _, h := range []string{"X-API-KEY", "X-Access-Token", "X-Sandrpod-Token", "Authorization"} {
		if out.Header.Get(h) != "" {
			t.Errorf("%s forwarded into the sandbox", h)
		}
	}
	if c := out.Header.Get("Cookie"); strings.Contains(c, PreviewCookie) || !strings.Contains(c, "app_session=keep-me") {
		t.Errorf("cookies forwarded: %q", c)
	}
	if q := out.URL.Query(); q.Has("token") || q.Get("keep") != "1" {
		t.Errorf("query forwarded: %q", out.URL.RawQuery)
	}
	if r.Header.Get("X-API-KEY") == "" {
		t.Error("the caller's request was modified instead of copied")
	}

	mcp := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	mcp.Header.Set("Authorization", "Bearer in-sandbox-mcp-token")
	if got := d.withoutPlatformCredentials(mcp, "e2balice", 50005).Header.Get("Authorization"); got != "Bearer in-sandbox-mcp-token" {
		t.Errorf("the MCP gateway's own bearer was dropped: %q", got)
	}
}
