// Copyright 2026 SandrPod Contributors
// Linux prompter behaviour that needs the real binaries to be slow or to
// record how they were called.

//go:build linux

package notify

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sandrpod/sandrpod/pkg/permission"
)

// fakeDialog writes a shell script and returns its path.
func fakeDialog(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "dialog")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// A dialog killed by the context is a timeout. It used to be reported as
// "unexpected exit -1", because the ctx check sat behind the exit-code one.
func TestAskZenity_KilledIsTimeout(t *testing.T) {
	bin := fakeDialog(t, "sleep 5")
	p := NewLinuxPrompter()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	resp, err := p.askZenity(ctx, bin, permission.Request{Path: "/x", Mode: permission.ModeRead})
	if err != nil {
		t.Fatalf("timeout returned an error: %v", err)
	}
	if resp != permission.PromptTimeout {
		t.Fatalf("response = %q, want timeout", resp)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("askZenity took %v", d)
	}
}

// The body carries sandbox-supplied text; Pango markup must be off.
func TestAskZenity_DisablesMarkup(t *testing.T) {
	out := filepath.Join(t.TempDir(), "args")
	bin := fakeDialog(t, "printf '%s\\n' \"$@\" > "+out)
	p := NewLinuxPrompter()
	if _, err := p.askZenity(context.Background(), bin, permission.Request{Path: "/x", Mode: permission.ModeRead}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "--no-markup") {
		t.Fatalf("zenity was not told to disable markup: %q", data)
	}
}

// PTY consent is session-scoped; kdialog's "Yes" must say so and return the
// session grant, not a permanent one.
func TestAskKDialog_ExecIsSessionScoped(t *testing.T) {
	out := filepath.Join(t.TempDir(), "body")
	// kdialog is invoked as: --title <title> --warningyesnocancel <body>
	bin := fakeDialog(t, "printf '%s' \"$4\" > "+out)
	p := NewLinuxPrompter()
	resp, err := p.askKDialog(context.Background(), bin, permission.Request{Path: "PTY:x", Mode: permission.ModeExec})
	if err != nil {
		t.Fatal(err)
	}
	if resp != permission.PromptAllowSession {
		t.Fatalf("response = %q, want session", resp)
	}
	body, _ := os.ReadFile(out)
	if !strings.Contains(string(body), "本会话允许") || strings.Contains(string(body), "永久允许") {
		t.Fatalf("legend does not describe a session grant: %q", body)
	}
}
