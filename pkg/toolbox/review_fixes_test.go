// Copyright 2026 SandrPod Contributors
// Regression tests for the toolbox review: blacklist case folding, the
// sandbox's own environment winning over a caller's, and SSE framing.

package toolbox

import (
	"bytes"
	"strings"
	"testing"
)

// Windows and macOS resolve "c:\windows\..." and "C:\Windows\..." to the same
// file; the blacklist has to as well.
func TestIsBlacklisted_CaseInsensitive(t *testing.T) {
	list := []string{"/etc", "/usr/lib"}
	if !isBlacklisted("/ETC/passwd", list) {
		t.Error("an upper-case /ETC was not blacklisted")
	}
	if !isBlacklisted("/usr/LIB/x", list) {
		t.Error("a mixed-case child of /usr/lib was not blacklisted")
	}
	if isBlacklisted("/etcetera/x", list) {
		t.Error("a sibling that merely shares the prefix was blacklisted")
	}
}

// The egress proxy and credential sentinels belong to the sandbox: an E2B
// client's envs must not be able to unset them — but PATH and TERM are the
// caller's to override.
func TestMergeEnv_SandboxEnvironmentWins(t *testing.T) {
	SetChildEnv([]string{"HTTP_PROXY=http://127.0.0.1:3128", "SANDRPOD_TEST_TOKEN=fake_value_x"})
	t.Cleanup(func() { SetChildEnv(nil) })

	env := mergeEnv(map[string]string{
		"HTTP_PROXY":          "",
		"NO_PROXY":            "*",
		"SANDRPOD_TEST_TOKEN": "attacker",
		"PATH":                "/custom/bin",
		"TERM":                "dumb",
		"MY_OWN":              "ok",
	})
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "HTTP_PROXY=http://127.0.0.1:3128") {
		t.Fatalf("the sandbox proxy was overridden: %q", joined)
	}
	if !strings.Contains(joined, "SANDRPOD_TEST_TOKEN=fake_value_x") {
		t.Fatalf("the credential sentinel was overridden: %q", joined)
	}
	if !strings.Contains(joined, "PATH=/custom/bin") {
		t.Fatalf("the caller's PATH was dropped: %q", joined)
	}
	if !strings.Contains(joined, "TERM=dumb") {
		t.Fatalf("the caller's TERM was dropped: %q", joined)
	}
	if !strings.Contains(joined, "MY_OWN=ok") {
		t.Fatalf("an ordinary caller env was dropped: %q", joined)
	}
}

// A chunk of output usually contains several newlines; every line needs its
// own data: prefix or the event ends early.
func TestWriteSSEFrame_MultiLineData(t *testing.T) {
	var b bytes.Buffer
	writeSSEFrame(&b, "stdout", "one\ntwo\n")
	got := b.String()
	want := "event: stdout\ndata: one\ndata: two\n\n"
	if got != want {
		t.Fatalf("frame = %q, want %q", got, want)
	}
}

// A frame with no event name still produces one valid event.
func TestWriteSSEFrame_NoEvent(t *testing.T) {
	var b bytes.Buffer
	writeSSEFrame(&b, "", "line1\nline2")
	if got, want := b.String(), "data: line1\ndata: line2\n\n"; got != want {
		t.Fatalf("frame = %q, want %q", got, want)
	}
}
