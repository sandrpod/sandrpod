// Copyright 2026 SandrPod
// Regression tests for the tray review: attribute escaping, the MCP action
// allow-list, hardlock normalization and the settings page's disk reload.

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sandrpod/sandrpod/pkg/permission"
)

// A rule path with a quote used to break out of the onclick attribute: the
// button was a JS syntax error for every path, and a crafted path was stored
// XSS on a page that can grant permanent filesystem access.
func TestRenderRuleRow_ValueIsEscapedAndInADataAttribute(t *testing.T) {
	out := renderRuleRow(permission.Rule{
		Scope: permission.ScopePermanent,
		Path:  `~/x"><script>alert(1)</script>`,
		Mode:  permission.ModeReadWrite,
	})
	if strings.Contains(out, "<script>") {
		t.Fatalf("unescaped script in the rendered row: %s", out)
	}
	if !strings.Contains(out, `data-path="`) || !strings.Contains(out, `onclick="rmRule(this.dataset.path)"`) {
		t.Fatalf("the remove button does not use the dataset indirection: %s", out)
	}
	if !strings.Contains(out, "&#34;") {
		t.Fatalf("the quote in the path was not HTML-escaped: %s", out)
	}
}

func TestRenderPolicyRow_ValueIsEscapedAndInADataAttribute(t *testing.T) {
	out := renderPolicyRow(`rm -rf "&<b>`, "deny")
	if strings.Contains(out, "<b>") {
		t.Fatalf("unescaped command in the rendered row: %s", out)
	}
	if !strings.Contains(out, `data-cmd="`) || !strings.Contains(out, `onclick="rmPolicy(this.dataset.cmd)"`) {
		t.Fatalf("the remove button does not use the dataset indirection: %s", out)
	}
}

func TestMCPAdminActionPath(t *testing.T) {
	ok, err := mcpAdminActionPath("notion", "restart")
	if err != nil || ok != "/admin/servers/notion/restart" {
		t.Fatalf("valid action: %q, %v", ok, err)
	}
	if p, err := mcpAdminActionPath("my server", "disable"); err != nil || p != "/admin/servers/my%20server/disable" {
		t.Fatalf("name was not escaped: %q, %v", p, err)
	}
	for _, tc := range []struct{ name, action string }{
		{"x", "delete"},
		{"x", "../reload"},
		{"..", "restart"},
		{"a/b", "restart"},
		{`a\b`, "restart"},
		{"", "restart"},
	} {
		if _, err := mcpAdminActionPath(tc.name, tc.action); err == nil {
			t.Fatalf("(%q, %q) was accepted", tc.name, tc.action)
		}
	}
}

// The hardlock pre-check compared raw strings, so "~/.ssh/" skipped the 403 and
// RemoveRule then silently kept the hardlock while answering 204.
func TestHTTPRuleRemove_NormalizesTheHardlockPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions.json")
	store, err := permission.LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddHardlock("~/.ssh"); err != nil {
		t.Fatal(err)
	}
	prev := runStore
	runStore = store
	t.Cleanup(func() { runStore = prev })

	body := strings.NewReader(`{"path":"~/.ssh/"}`)
	rec := httptest.NewRecorder()
	httpRuleRemove(rec, httptest.NewRequest(http.MethodPost, "/api/rules/rm", body))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for a hardlock spelled with a trailing slash", rec.Code)
	}
}

// The tray is not permissions.json's only writer; a read must refresh from disk
// or the user sees (and the next write preserves) a stale snapshot.
func TestHTTPSnapshot_ReloadsFromDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions.json")
	store, err := permission.LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	prev := runStore
	runStore = store
	t.Cleanup(func() { runStore = prev })

	// Another process (the agent, the CLI) writes a rule.
	other, err := permission.LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.AddPermanentRule(permission.Rule{Path: "/tmp/agent-grant", Mode: permission.ModeRead}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	httpSnapshot(rec, httptest.NewRequest(http.MethodGet, "/api/snapshot", nil))
	var snap permission.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	found := false
	for _, r := range snap.Rules {
		if r.Path == "/tmp/agent-grant" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the snapshot did not pick up the externally written rule: %+v", snap.Rules)
	}
}
