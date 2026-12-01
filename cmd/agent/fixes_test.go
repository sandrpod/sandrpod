// Copyright 2026 SandrPod Contributors
// Regression tests for the cmd/agent review: credential-mask directory reuse,
// the live egress token, decider masking and browser URL validation.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sandrpod/sandrpod/pkg/egress"
)

// The sandbox policy is rebuilt on every spawn; maskedFiles used to make a new
// temp directory each time, leaking one per executed command.
func TestMaskedFiles_ReusesOneDirectory(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "creds")
	if err := os.WriteFile(src, []byte("token=sekrit-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := egress.NewMasker(map[string]string{"TOKEN": "sekrit-value"})
	if err != nil {
		t.Fatal(err)
	}

	old := *credentialMaskFiles
	*credentialMaskFiles = src
	t.Cleanup(func() {
		*credentialMaskFiles = old
		cleanupMaskedFiles()
	})

	first := maskedFiles(m)
	if len(first) != 1 || first[0].FakePath == "" {
		t.Fatalf("first call: %+v", first)
	}
	second := maskedFiles(m)
	if len(second) != 1 || second[0].FakePath != first[0].FakePath {
		t.Fatalf("a second spawn created a new masked file: %v vs %v", second, first)
	}
	if got := filepath.Dir(first[0].FakePath); got != maskedDir {
		t.Fatalf("masked dir = %q, tracked %q", got, maskedDir)
	}

	cleanupMaskedFiles()
	if _, err := os.Stat(filepath.Dir(first[0].FakePath)); !os.IsNotExist(err) {
		t.Fatalf("masked directory survived cleanup: %v", err)
	}
}

// Reconciling a credential file must rebuild the fake: the page the sandbox
// reads is stale otherwise.
func TestMaskedFiles_RebuildsWhenSourceChanges(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "creds")
	if err := os.WriteFile(src, []byte("a=sekrit-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, _ := egress.NewMasker(map[string]string{"TOKEN": "sekrit-value"})
	old := *credentialMaskFiles
	*credentialMaskFiles = src
	t.Cleanup(func() { *credentialMaskFiles = old; cleanupMaskedFiles() })

	first := maskedFiles(m)
	if len(first) != 1 {
		t.Fatalf("first call: %+v", first)
	}
	// A different size guarantees a different stamp even on a coarse clock.
	if err := os.WriteFile(src, []byte("a=sekrit-value\nb=new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := maskedFiles(m)
	if len(second) != 1 || second[0].FakePath == first[0].FakePath {
		t.Fatalf("the fake was not rebuilt: %v vs %v", second, first)
	}
	if data, err := os.ReadFile(second[0].FakePath); err != nil || !strings.Contains(string(data), "b=new") {
		t.Fatalf("rebuilt fake does not carry the new content: %q %v", data, err)
	}
}

// Enrolment can replace the credential after the egress target is built; the
// sync loop and the decider must use the replacement.
func TestEgressTarget_BearerIsLive(t *testing.T) {
	prev := activeToken()
	t.Cleanup(func() { setToken(prev) })

	setToken("jn_invitation")
	tgt := egressTarget{apiURL: "http://x", sandbox: "sb-1"}
	if got := tgt.bearer(); got != "jn_invitation" {
		t.Fatalf("bearer = %q", got)
	}
	setToken("wk_worker_key")
	if got := tgt.bearer(); got != "wk_worker_key" {
		t.Fatalf("bearer after rotation = %q, want the worker key", got)
	}
}

// A decider proxy must mask credentials exactly like a policy proxy: skipping
// it silently sent real values while -credential-mask was set.
func TestApplyCredentialOptions_Decider(t *testing.T) {
	t.Setenv("SP_TEST_SECRET", "sekrit-value")
	oldMask, oldPorts, oldCA := *credentialMask, *credentialPorts, *credentialCA
	*credentialMask, *credentialPorts, *credentialCA = "SP_TEST_SECRET", "443", t.TempDir()
	t.Cleanup(func() { *credentialMask, *credentialPorts, *credentialCA = oldMask, oldPorts, oldCA })

	var opts egress.Options
	if err := applyCredentialOptions(&opts); err != nil {
		t.Fatalf("applyCredentialOptions: %v", err)
	}
	if opts.Mask == nil || opts.CA == nil || opts.Terminate == nil {
		t.Fatalf("masking not configured: mask=%v ca=%v terminate=%v", opts.Mask, opts.CA, opts.Terminate)
	}

	// No mask requested: nothing is configured, and no error.
	*credentialMask = ""
	opts = egress.Options{}
	if err := applyCredentialOptions(&opts); err != nil || opts.Mask != nil {
		t.Fatalf("unexpected configuration without -credential-mask: %v %v", err, opts.Mask)
	}
}

// The OAuth authorization URL comes from a remote server: only http(s) may be
// handed to the system launcher.
func TestOpenBrowser_RefusesDangerousURLs(t *testing.T) {
	for _, u := range []string{
		"file:///tmp/evil.sh",
		"javascript:alert(1)",
		"\\\\attacker\\share\\evil.exe",
		"-a Calculator",
		"https://",
		"cursor://callback",
	} {
		if err := openBrowser(u); err == nil {
			t.Errorf("openBrowser(%q) was allowed", u)
		}
	}
}

// A failed rebuild must not leave the tracked directory pointing at a deleted
// path: the next spawn would then be handed fakes that no longer exist.
func TestMaskedFiles_FailedRebuildKeepsConsistentState(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "creds")
	if err := os.WriteFile(src, []byte("a=sekrit-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, _ := egress.NewMasker(map[string]string{"TOKEN": "sekrit-value"})
	old := *credentialMaskFiles
	*credentialMaskFiles = src
	t.Cleanup(func() { *credentialMaskFiles = old; cleanupMaskedFiles() })

	first := maskedFiles(m)
	if len(first) != 1 {
		t.Fatalf("first call: %+v", first)
	}
	keptDir := maskedDir

	// Change the source so the next call rebuilds, then make the temp
	// directory impossible to create.
	if err := os.WriteFile(src, []byte("a=sekrit-value\nb=new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	origTmp := os.TempDir()
	t.Setenv("TMPDIR", filepath.Join(dir, "does-not-exist"))
	if got := maskedFiles(m); got != nil {
		t.Fatalf("a failed rebuild returned %d file(s)", len(got))
	}
	if maskedDir != keptDir {
		t.Fatalf("maskedDir moved to %q after a failed rebuild", maskedDir)
	}
	if _, err := os.Stat(maskedDir); err != nil {
		t.Fatalf("maskedDir points at a path that no longer exists: %v", err)
	}

	// Restore a usable temp root: the next call rebuilds normally.
	t.Setenv("TMPDIR", origTmp)
	if got := maskedFiles(m); len(got) != 1 {
		t.Fatalf("rebuild after recovery: %+v", got)
	}
}
