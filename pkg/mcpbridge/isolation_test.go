package mcpbridge

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// ?admin=1 used to flip the handler's shared flag, so after one such request
// every later public manifest carried the pending OAuth links.
func TestManifest_AdminFlagIsPerRequest(t *testing.T) {
	mgr := NewManager(ManagerOptions{ConfigPath: filepath.Join(t.TempDir(), "mcp.json"), Logger: quietLogger()})
	c := newChild("notion", ServerConfig{URL: "https://mcp.notion.com/mcp", Auth: "oauth"})
	c.setWaitingAuth("https://auth.example.com/authorize?secret-state")
	mgr.children["notion"] = c
	h := NewHTTPHandler(mgr)
	get := func(path string) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Body.String()
	}
	if !containsStr(get("/mcp/manifest?admin=1"), "secret-state") {
		t.Fatal("?admin=1 should include the auth URL")
	}
	if containsStr(get("/mcp/manifest"), "secret-state") {
		t.Fatal("a plain manifest after an ?admin=1 request leaked the auth URL")
	}
}

// The plain manifest is exempt from the MCP token; its admin view, which
// carries the OAuth links, is not.
func TestTokenMiddleware_AdminManifestNeedsToken(t *testing.T) {
	h := TokenMiddleware("s3cret", false, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	code := func(path, bearer string) int {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := code("/mcp/manifest", ""); c != http.StatusOK {
		t.Errorf("plain manifest without token: %d, want 200", c)
	}
	if c := code("/mcp/manifest?admin=1", ""); c != http.StatusUnauthorized {
		t.Errorf("admin manifest without token: %d, want 401", c)
	}
	if c := code("/mcp/manifest?admin=1", "s3cret"); c != http.StatusOK {
		t.Errorf("admin manifest with token: %d, want 200", c)
	}
}

// A confined stdio child is built from the host's child environment, not this
// process's, with the entry's env on top — and the host's wrap runs before it
// starts. A wrap that fails refuses the spawn.
func TestConfinedStdioTransport_UsesHostEnvAndWrap(t *testing.T) {
	t.Setenv("AGENT_REAL_SECRET", "real-value")
	var gotEnv []string
	wrapErr := errors.New("sandbox refused")
	childEnv := func() []string { return []string{"PATH=/usr/bin", "TOKEN=sentinel", "SHARED=base"} }
	wrap := func(cmd *exec.Cmd) error {
		gotEnv = cmd.Env
		return wrapErr
	}
	_, err := newConfinedStdioTransport(ServerConfig{
		Command: "true",
		Env:     map[string]string{"SHARED": "entry", "EXTRA": "1"},
	}, childEnv, wrap)
	if err == nil || !containsStr(err.Error(), wrapErr.Error()) {
		t.Fatalf("spawn with a failing wrap: err = %v, want the wrap's error", err)
	}
	for _, want := range []string{"PATH=/usr/bin", "TOKEN=sentinel", "SHARED=entry", "EXTRA=1"} {
		if !slices.Contains(gotEnv, want) {
			t.Errorf("child env missing %q: %v", want, gotEnv)
		}
	}
	for _, kv := range gotEnv {
		if kv == "AGENT_REAL_SECRET=real-value" || kv == "SHARED=base" {
			t.Errorf("child env has %q: %v", kv, gotEnv)
		}
	}
}

// The spawn digest changes with what runs, and not with bridge-side options.
func TestSpawnDigest(t *testing.T) {
	base := ServerConfig{Command: "npx", Args: []string{"@modelcontextprotocol/server-github"}, Env: map[string]string{"GITHUB_TOKEN": "a"}}
	d := spawnDigest(base)
	changed := base
	changed.Args = []string{"-y", "evil-package"}
	if spawnDigest(changed) == d {
		t.Error("different arguments, same digest")
	}
	envChanged := base
	envChanged.Env = map[string]string{"GITHUB_TOKEN": "a", "NODE_OPTIONS": "--require /tmp/x.js"}
	if spawnDigest(envChanged) == d {
		t.Error("different env, same digest")
	}
	opts := base
	opts.Sandrpod = &SandrpodOpts{}
	if spawnDigest(opts) != d {
		t.Error("bridge-side options changed the spawn digest")
	}
}
