// Copyright 2026 SandrPod Contributors
// A decoded "." or ".." segment in a forwarded sub-path must never reach a
// worker: its mux cleans the path into a redirect to another sandbox's toolbox
// or a poder-internal route.

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	podpkg "github.com/sandrpod/sandrpod/pkg/sandpod"
)

func TestSandboxSubPath_RejectsDotSegments(t *testing.T) {
	h := newEgressTestHandler(t, &podpkg.SandboxInfo{Name: "a", Owner: "", State: podpkg.StateRunning})
	// "%2e%2e" passes the outer mux (it cleans the escaped path) and decodes to
	// "..", so it is the form that used to get through.
	for _, p := range []string{
		"/api/v1/sandboxes/a/toolbox/%2e%2e/b/files",
		"/api/v1/sandboxes/a/toolbox/files/%2e%2e/%2e%2e/logs",
		"/api/v1/sandboxes/a/mcp/%2e%2e/%2e%2e/b/mcp",
		"/api/v1/sandboxes/a/session/%2e%2e/%2e%2e/b",
		"/api/v1/sandboxes/a/toolbox/%2e/files",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", p, rec.Code)
		}
	}
}

func TestSandboxSubPath_OrdinaryPathNotRejected(t *testing.T) {
	h := newEgressTestHandler(t, &podpkg.SandboxInfo{Name: "a", State: podpkg.StateRunning})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes/a/toolbox/files..bak/x.y", nil))
	if rec.Code == http.StatusBadRequest {
		t.Fatalf("a name merely containing dots was refused: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPortProxy_RejectsDotSegments(t *testing.T) {
	d := isolationDeps(t)
	for _, p := range []string{"/%2e%2e/%2e%2e/8080/execute", "/a/%2e%2e/%2e%2e/x", "/./x"} {
		rec := httptest.NewRecorder()
		if !d.portProxy(rec, httptest.NewRequest(http.MethodGet, p, nil), "e2balice", 3000) {
			t.Fatalf("%s: portProxy did not answer", p)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", p, rec.Code)
		}
	}
}
