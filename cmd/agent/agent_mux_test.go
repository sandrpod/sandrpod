package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The documented sandbox MCP URL is /api/v1/sandboxes/<name>/toolbox/mcp, which
// reaches the agent as /toolbox/<ref>/mcp. The bridge is mounted on the agent
// mux, not on the toolbox, so that path used to land on the toolbox and 404.
func TestAgentMux_ToolboxMCPReachesBridge(t *testing.T) {
	tag := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Served-By", name)
			w.Header().Set("X-Path", r.URL.Path)
		})
	}
	h := newAgentMux(tag("toolbox"), "my-agent", tag("bridge"))
	cases := []struct{ path, by, gotPath string }{
		{"/mcp", "bridge", "/mcp"},
		{"/toolbox/my-agent/mcp", "bridge", "/mcp"},
		{"/toolbox/sb-3dd4bd93578f6eba/mcp", "bridge", "/mcp"}, // routing id, not the agent's name
		{"/toolbox/sb-3dd4bd93578f6eba/mcp/manifest", "bridge", "/mcp/manifest"},
		{"/toolbox/my-agent/files", "toolbox", "/files"},
		{"/toolbox/my-agent/mcpx", "toolbox", "/mcpx"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, c.path, nil))
		if by, p := rec.Header().Get("X-Served-By"), rec.Header().Get("X-Path"); by != c.by || p != c.gotPath {
			t.Errorf("%s → %s %s, want %s %s", c.path, by, p, c.by, c.gotPath)
		}
	}

	// MCP disabled: the path falls through to the toolbox as before.
	rec := httptest.NewRecorder()
	newAgentMux(tag("toolbox"), "my-agent", nil).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/toolbox/x/mcp", nil))
	if by := rec.Header().Get("X-Served-By"); by != "toolbox" {
		t.Errorf("without a bridge: served by %q", by)
	}
}
