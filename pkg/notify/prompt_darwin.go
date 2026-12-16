// Copyright 2026 SandrPod
// macOS consent-prompt implementation via osascript.
//
//go:build darwin

package notify

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/sandrpod/sandrpod/pkg/brand"
	"github.com/sandrpod/sandrpod/pkg/permission"
)

// MacPrompter implements permission.Notifier by invoking osascript.
//
// Concurrent calls are serialized by the permission.Manager, but we still
// honor ctx so a slow user (or a stuck dialog) cannot block the agent forever.
type MacPrompter struct {
	// AppTitle is shown as the dialog window title.
	AppTitle string
}

// NewMacPrompter constructs a MacPrompter with sensible defaults.
func NewMacPrompter() *MacPrompter {
	return &MacPrompter{AppTitle: brand.Name() + " Sandbox 权限请求"}
}

// newPlatformPrompter is the build-tag-selected constructor used by
// pkg/notify.NewPrompter(). On macOS we return MacPrompter.
func newPlatformPrompter() permission.Notifier { return NewMacPrompter() }

// Ask renders a 3-button modal dialog and returns the employee's choice.
//
// Buttons depend on the request mode:
//
//   - Mode != ModeExec (path access)
//     [拒绝] [允许本次] [永久允许]
//     — third button persists a permanent rule
//
//   - Mode == ModeExec (PTY shell consent)
//     [拒绝] [允许本次] [本会话允许]
//     — third button persists a session-scoped grant; opening a new
//     AI conversation will re-prompt. We deliberately do NOT offer
//     "永久允许" for PTY because a shell session can do anything
//     the path rules already permit, and giving forever-silent-PTY
//     crosses the threshold from "consent UI" into "set-and-forget
//     remote control" — out of scope for this feature.
//
// macOS `display dialog` enforces a hard maximum of 3 buttons (osascript
// error -50: "最多允许使用三个按钮").
//
// We use `display dialog` rather than `display notification` because:
//   - notification is fire-and-forget (no return value).
//   - dialog is modal, focus-stealing, and returns the clicked button.
//
// `giving up after` enforces a hard cap as a safety net; the manager also
// passes a ctx-derived deadline.
func (p *MacPrompter) Ask(ctx context.Context, req permission.Request) (permission.PromptResponse, error) {
	deadline := 25 // seconds — slightly under permission.PromptTimeout
	if dl, ok := ctx.Deadline(); ok {
		if remaining := int(timeUntil(dl)); remaining < deadline && remaining > 1 {
			deadline = remaining - 1
		}
	}

	body := buildPromptBody(req)
	thirdButton := "永久允许"
	if req.Mode == permission.ModeExec {
		thirdButton = "本会话允许"
	}
	script := fmt.Sprintf(`
		set theButtons to {"拒绝", "允许本次", %s}
		set theResult to display dialog %s ¬
			with title %s ¬
			buttons theButtons ¬
			default button "拒绝" ¬
			cancel button "拒绝" ¬
			with icon caution ¬
			giving up after %d
		set btn to button returned of theResult
		set giveUp to gave up of theResult
		if giveUp then
			return "TIMEOUT"
		end if
		return btn
	`,
		quoteAS(thirdButton),
		quoteAS(body),
		quoteAS(p.AppTitle),
		deadline,
	)

	cmd := exec.CommandContext(ctx, "osascript", "-e", script)
	boundDialogWait(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		// `display dialog` exits with 1 when the user clicks the cancel
		// button — for our purposes that is a normal "deny", not an error.
		// osascript writes "User canceled. (-128)" to stderr in that case.
		if strings.Contains(stderr.String(), "-128") {
			return permission.PromptDeny, nil
		}
		// Any other failure (osascript missing, ctx cancelled, …) is an
		// infrastructure error — surface to the manager which will fail-close.
		if ctx.Err() != nil {
			return permission.PromptTimeout, nil
		}
		return permission.PromptDeny, fmt.Errorf("osascript failed: %v: %s", err, stderr.String())
	}

	answer := strings.TrimSpace(stdout.String())
	switch answer {
	case "允许本次":
		return permission.PromptAllowOnce, nil
	case "永久允许":
		return permission.PromptAllowPermanent, nil
	case "本会话允许":
		return permission.PromptAllowSession, nil
	case "拒绝":
		return permission.PromptDeny, nil
	case "TIMEOUT":
		return permission.PromptTimeout, nil
	default:
		// Defensive: any unrecognized answer is treated as deny.
		return permission.PromptDeny, fmt.Errorf("unexpected osascript response %q", answer)
	}
}

// buildPromptBody / modeLabel moved to prompt_body.go (cross-platform).

// quoteAS escapes a Go string into an AppleScript string literal.
//
// Backslash IS an escape character in AppleScript ("\"" is a quote, "\\" a
// backslash), so it has to be doubled first and only then the quotes escaped.
// Doing it the other way round turned the input `\"` into `\\"`, which
// AppleScript reads as a literal backslash followed by the end of the string —
// the rest of the caller's text then ran as AppleScript. The path and reason in
// a prompt come from the sandbox, so that was host-side code execution.
//
// Newlines become `& return &` concatenation, which is how a dialog renders
// multiple lines.
func quoteAS(s string) string {
	// One line break per line: a CRLF (or a lone CR) would otherwise render
	// an extra blank line or an opaque character.
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	parts := strings.Split(s, "\n")
	for i, part := range parts {
		part = strings.ReplaceAll(part, `\`, `\\`)
		part = strings.ReplaceAll(part, `"`, `\"`)
		parts[i] = `"` + part + `"`
	}
	return strings.Join(parts, " & return & ")
}
