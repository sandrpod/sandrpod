// Copyright 2026 SandrPod
// Permission decision engine.
//
// Check() is the single entry point called by Executor.resolveSafePath after
// the existing system-path blacklist passes. The flow is:
//
//   1. Path under hardlock entry? → DENY  (silent, audit only)
//   2. Path under work_dir?      → ALLOW (silent, no prompt)
//   3. Permanent rule covers it?  → ALLOW
//   4. Live session grant covers? → ALLOW
//   5. Otherwise                  → ASK the notifier; persist on grant
//
// The hardlock branch is first on purpose: work_dir is a convenience, and a
// broad one (it defaults to the directory the agent was started from, often
// $HOME) must never widen a hardlock. See the note in checkBody.
//
// This mirrors macOS's TCC model: most things are quietly allowed inside the
// sandbox root, sensitive paths require explicit consent, and a small
// hard-locked set can never be granted via the GUI.

package permission

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// DefaultPromptDeadline is the deadline for any single notifier prompt.
// Keep it short — if the human ignores the dialog we want to fail-close
// rather than block the agent forever.
const DefaultPromptDeadline = 30 * time.Second

// AuditSink is the minimal interface Manager uses to record decisions.
// We deliberately do NOT import pkg/audit here — that would make pkg/audit
// reachable from anything that imports pkg/permission, and we want audit
// to remain an opt-in observer rather than a core dependency.
//
// pkg/audit.Recorder satisfies this trivially via a thin adapter the agent
// main wires in (see cmd/agent/main.go).
type AuditSink interface {
	// modelReason is the caller-facing English explanation, empty when the
	// decision has none. reason stays the human one.
	Record(source, decision, path, mode, caller, sessionID, reason, modelReason, matchedCommand string)
}

// noopAuditSink is the zero-value behavior when no sink is installed.
type noopAuditSink struct{}

func (noopAuditSink) Record(string, string, string, string, string, string, string, string, string) {}

// Manager evaluates Requests against the persisted Snapshot and an optional
// in-process Notifier. It is safe for concurrent use.
type Manager struct {
	store    *Store
	notifier Notifier
	workDir  string
	homeDir  string

	// audit is read on every decision and replaced by SetAuditSink from the
	// agent's startup path. Guarded: the comment on SetAuditSink promises a
	// concurrent replacement is safe, and an unguarded interface field is a
	// data race (and can tear on a 32-bit build).
	auditMu sync.RWMutex
	audit   AuditSink

	// promptMu serializes prompts so the human only sees one dialog at a time
	// even if multiple sandbox sessions hit unmapped paths simultaneously.
	// Without this, osascript on macOS happily stacks dialogs and the user
	// gets a confusing avalanche of unrelated questions.
	promptMu sync.Mutex
}

// SetAuditSink installs (or replaces) the audit sink. Pass nil to disable.
// Safe to call any time; in-flight Check calls pick up the new sink on
// their next decision write.
func (m *Manager) SetAuditSink(s AuditSink) {
	if s == nil {
		s = noopAuditSink{}
	}
	m.auditMu.Lock()
	m.audit = s
	m.auditMu.Unlock()
}

// Options configures a new Manager.
type Options struct {
	Store    *Store   // required
	Notifier Notifier // required (use NopNotifier for fail-close headless mode)
	WorkDir  string   // sandbox root — silent allow inside this tree
	HomeDir  string   // employee home dir, used to expand "~" in stored rules
}

// NewManager constructs a Manager. The caller owns the Store and Notifier
// lifecycles (Manager does not close them).
func NewManager(opts Options) (*Manager, error) {
	if opts.Store == nil {
		return nil, errors.New("permission.NewManager: Store is required")
	}
	if opts.Notifier == nil {
		return nil, errors.New("permission.NewManager: Notifier is required (pass NopNotifier for fail-close)")
	}
	wd, err := canonicalize(opts.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("permission.NewManager: bad work_dir: %w", err)
	}
	hd := opts.HomeDir
	if hd == "" {
		hd, _ = os.UserHomeDir()
	}
	return &Manager{
		store:    opts.Store,
		notifier: opts.Notifier,
		workDir:  wd,
		homeDir:  hd,
		audit:    noopAuditSink{},
	}, nil
}

// recordDecision is a single chokepoint for audit emission so we can never
// forget a code path.
// auditSink returns the installed sink (never nil: the zero behaviour is
// noopAuditSink). Taking it under the lock is what makes SetAuditSink safe
// against every reader, not just recordDecision.
func (m *Manager) auditSink() AuditSink {
	m.auditMu.RLock()
	defer m.auditMu.RUnlock()
	if m.audit == nil {
		return noopAuditSink{}
	}
	return m.audit
}

func (m *Manager) recordDecision(source string, dec Decision, req Request) {
	sink := m.auditSink()
	if sink == nil {
		return
	}
	decisionStr := string(dec.Action)
	if decisionStr == "" {
		decisionStr = "unknown"
	}
	sink.Record(source, decisionStr, req.Path, string(req.Mode), req.Caller, req.SessionID,
		dec.Reason, dec.ModelReason, "")
}

// checkInternal is the original decision logic; Check wraps it to emit one
// audit record per call regardless of which branch fired.
func (m *Manager) checkInternal(ctx context.Context, req Request) Decision {
	return m.checkBody(ctx, req)
}

// Check evaluates req and returns Allow / Deny. Any disk writes (persisting
// new permanent or session grants) happen synchronously before Check returns.
//
// Defensive contract: even though resolveSafePath in the toolbox already
// canonicalizes paths before calling Check, we re-canonicalize here so that
// callers / tests that pass a non-resolved path (e.g. a path under a symlink
// like macOS's /var → /private/var) still get correct work_dir matching.
func (m *Manager) Check(ctx context.Context, req Request) Decision {
	// Canonicalize here, not only inside checkBody: the audit record names the
	// path the decision was made about, and "~/.ssh" reached through a symlink
	// must be recorded as the real target, which is the path the hardlock
	// matched.
	if req.Path != "" {
		if canonical, err := canonicalize(req.Path); err == nil {
			req.Path = canonical
		}
	}
	dec := m.checkBody(ctx, req)
	m.recordDecision("path", dec, req)
	return dec
}

// checkBody contains the original decision tree without audit emission so
// Check can record exactly once. Splitting this out keeps the decision
// logic readable and avoids the "did I forget to emit on this branch?"
// failure mode that creeps in when audit is sprinkled inline.
func (m *Manager) checkBody(ctx context.Context, req Request) Decision {
	if req.Path == "" {
		return Decision{Action: ActionDeny, Reason: "empty path", ModelReason: "the request had no path"}
	}
	if canonical, err := canonicalize(req.Path); err == nil {
		req.Path = canonical
	}

	// 1. Hardlock check — first, ahead of EVERY allow path, work_dir included.
	//
	//    The work_dir shortcut used to run first, and that was a hole. work_dir
	//    defaults to the directory the agent was started from (`-work-dir`
	//    unset → os.Getwd(), see toolbox.defaultWorkDir), which for the
	//    ordinary double-click / launchd / "run it from my home folder" install
	//    IS $HOME. With work_dir == ~, every hardlock under the home directory
	//    — ~/.ssh, ~/.aws, and ~/.sandrpod/permissions.json itself — matched
	//    the work_dir branch and was silently allowed, so the gate could
	//    re-grant its own rules. A hardlock is an invariant of the sandbox, not
	//    something a broad work_dir may widen. The ordering is load-bearing:
	//    do not move this below the work_dir branch.
	snap := m.store.Snapshot()
	if hit := matchHardlock(req.Path, snap.Rules, m.homeDir); hit != nil {
		return Decision{
			Action: ActionDeny,
			Reason: fmt.Sprintf("path %q is hard-locked (use `sandrpod-tray unlock` to enable)", req.Path),
			ModelReason: fmt.Sprintf("%s is hard-locked by the operator's policy and cannot be read or written; "+
				"do not retry, and ask the user to unlock it in the tray if this is genuinely needed", req.Path),
		}
	}

	// 2. Mandatory deny — the dangerous few *inside* the work tree.
	//
	//    The hardlock list protects what is outside the sandbox; this one
	//    protects what an agent could use to persist inside it: .git/hooks,
	//    .bashrc, .mcp.json, IDE launch configs. A permanent grant on the work
	//    tree, or the work_dir shortcut below, must not open them — that is the
	//    whole point, so this check sits above both. They stay readable; only
	//    writes are refused.
	if req.Mode != ModeRead && IsMandatoryDenied(req.Path) {
		return Decision{
			Action: ActionDeny,
			Reason: fmt.Sprintf("path %q is protected: agent-writable persistence (git hooks/config, shell startup, "+
				"MCP config, IDE launch config) is denied even inside the work tree", req.Path),
			ModelReason: fmt.Sprintf("%s is write-protected: git hooks, shell startup files, MCP config and IDE "+
				"launch config cannot be modified by the agent even inside the work tree. "+
				"Write somewhere else, or ask the user to make the change", req.Path),
		}
	}

	// 3. work_dir is the silent-allow zone — everything beneath it that no
	//    hardlock covers.
	if m.workDir != "" && pathInside(req.Path, m.workDir) {
		return Decision{Action: ActionAllow}
	}

	// 4. Permanent rule check.
	if matchAllow(req, snap.Rules, m.homeDir) {
		return Decision{Action: ActionAllow}
	}

	// 5. Live session grant check (with TTL).
	if matchSessionAllow(req, snap.SessionGrants, m.homeDir, time.Now()) {
		return Decision{Action: ActionAllow}
	}

	// 6. Ask the human.
	return m.askAndPersist(ctx, req)
}

// askAndPersist routes to the notifier, persists the response if applicable,
// and returns the resulting Decision.
func (m *Manager) askAndPersist(ctx context.Context, req Request) Decision {
	m.promptMu.Lock()
	defer m.promptMu.Unlock()

	// Re-check rules after acquiring the lock — another concurrent Check()
	// may have just persisted a grant covering this path.
	snap := m.store.Snapshot()
	if matchAllow(req, snap.Rules, m.homeDir) ||
		matchSessionAllow(req, snap.SessionGrants, m.homeDir, time.Now()) {
		return Decision{Action: ActionAllow}
	}

	promptCtx, cancel := context.WithTimeout(ctx, DefaultPromptDeadline)
	defer cancel()

	resp, err := m.notifier.Ask(promptCtx, req)
	if err != nil {
		return Decision{
			Action: ActionDeny,
			Reason: fmt.Sprintf("permission prompt failed: %v", err),
		}
	}

	switch resp {
	case PromptAllowOnce:
		return Decision{Action: ActionAllow}

	case PromptAllowSession:
		// Session grants need a SessionID to be useful; if the caller didn't
		// provide one (bare exec/files API outside a session) we degrade to
		// allow-once rather than refusing.
		if req.SessionID == "" {
			return Decision{Action: ActionAllow}
		}
		_ = m.store.AddSessionRule(Rule{
			Path:      req.Path,
			Mode:      req.Mode,
			SessionID: req.SessionID,
			ExpiresAt: time.Now().Add(8 * time.Hour),
		})
		return Decision{Action: ActionAllow}

	case PromptAllowPermanent:
		_ = m.store.AddPermanentRule(Rule{
			Path: req.Path,
			Mode: req.Mode,
		})
		return Decision{Action: ActionAllow}

	case PromptDeny:
		return Decision{Action: ActionDeny, Reason: "denied by user",
			ModelReason: fmt.Sprintf("%s was refused by the user; do not retry it, and choose another approach",
				req.Path)}

	case PromptTimeout:
		return Decision{Action: ActionDeny, Reason: "permission prompt timed out (fail-close)",
			ModelReason: fmt.Sprintf("nobody answered the consent prompt for %s in time, so the request was refused; "+
				"the user may be away", req.Path)}

	default:
		return Decision{Action: ActionDeny, Reason: fmt.Sprintf("unknown prompt response %q", resp),
			ModelReason: "the consent prompt returned an unusable answer, so the request was refused"}
	}
}

// ExecDecision is the result of CheckExec — richer than Decision because
// callers want to log warn-level hits even when proceeding.
type ExecDecision struct {
	Action Action       // ActionAllow or ActionDeny
	Reason string       // populated on Deny
	Warns  []CommandHit // populated whether allowed or denied; informational
	Deny   *CommandHit  // populated on Deny; the hit that triggered the block
}

// CheckExec applies command policy to a piece of code about to be executed.
//
// It does NOT consult the file path tree (Check is the right method for
// that). Callers that need both — file-level resolveSafePath authorization
// AND command-level policy — must call both.
//
// The policy itself comes from the persisted store; if the store has no
// deny/warn entries (e.g. a fresh install with no seeds), CheckExec is a
// no-op pass.
//
// Audit emission: warn-level hits are recorded individually so a single
// piece of code triggering multiple warns produces one audit row per
// matched command. Deny is recorded once.
func (m *Manager) CheckExec(code string) ExecDecision {
	snap := m.store.Snapshot()
	warns, deny, hasDeny := CheckCommandPolicy(snap.CommandPolicy, code)

	// Emit warns regardless of final decision so admins see the full
	// risk surface even when the same code is also blocked by a deny.
	// The sink is taken once for the whole decision, so a SetAuditSink that
	// lands mid-call cannot split one decision across two sinks.
	sink := m.auditSink()
	for _, w := range warns {
		sink.Record("exec", "warn", "", "", "", "", w.Token, "", w.Command)
	}

	if hasDeny && deny != nil {
		dec := ExecDecision{
			Action: ActionDeny,
			Reason: fmt.Sprintf("command %q is denied by policy (matched token %q)", deny.Command, deny.Token),
			Warns:  warns,
			Deny:   deny,
		}
		sink.Record("exec", "deny", "", "", "", "", dec.Reason,
			fmt.Sprintf("%s is on the command deny list; choose a different tool or ask the user", deny.Command),
			deny.Command)
		return dec
	}
	sink.Record("exec", "allow", "", "", "", "", "", "", "")
	return ExecDecision{Action: ActionAllow, Warns: warns}
}

// AuditExecOnly records an audit trail for an execution that is deliberately
// NOT gated by the deny-list — the code interpreter, where scanning arbitrary
// (e.g. Python) source for shell-command basenames yields false positives.
// Warn tokens are recorded as warnings, and a deny-listed token is recorded as
// a warning too (surfacing the risky content in the trail) rather than as a
// "deny" — because the run is allowed, so an audit entry claiming it was
// blocked would be false. It never blocks.
func (m *Manager) AuditExecOnly(code string) {
	sink := m.auditSink()
	warns, deny, hasDeny := CheckCommandPolicy(m.store.Snapshot().CommandPolicy, code)
	for _, w := range warns {
		sink.Record("exec", "warn", "", "", "", "", w.Token, "", w.Command)
	}
	if hasDeny && deny != nil {
		sink.Record("exec", "warn", "", "", "", "", "deny-listed token permitted (code-interpreter is audit-only)", "", deny.Command)
		return
	}
	sink.Record("exec", "allow", "", "", "", "", "", "", "")
}

// CheckPTY asks the human for consent before opening an interactive PTY
// session. Unlike file-level Check, this is always asked — there is no
// "silent allow" zone for shells, since by definition a PTY can do anything
// inside whatever paths the existing rules already allow.
//
// We surface ModeExec on the prompt so the dialog wording can differentiate
// from a plain file read.
func (m *Manager) CheckPTY(ctx context.Context, sandboxName, sessionID string) Decision {
	// PTY is always silent-allow when the manager is uninstalled
	// (off mode in the agent). This branch keeps callers ergonomic.
	if m == nil {
		return Decision{Action: ActionAllow}
	}

	req := Request{
		Path:      "PTY:" + sandboxName,
		Mode:      ModeExec,
		Caller:    "pty.open",
		SessionID: sessionID,
		Reason:    "AI 请求打开交互式终端会话（一旦允许，AI 在该会话中可以执行任意 shell 命令，仅受路径授权和命令策略限制）",
	}

	// Short-circuit: if the same AI session already got "本会话允许" for
	// this sandbox's PTY, don't bother the user again. New sessions get
	// new sessionIDs and will re-prompt — that is the entire point of
	// session-scoped grants over permanent ones for shells.
	snap := m.store.Snapshot()
	if matchSessionAllow(req, snap.SessionGrants, m.homeDir, time.Now()) {
		dec := Decision{Action: ActionAllow}
		m.recordDecision("pty", dec, req)
		return dec
	}

	m.promptMu.Lock()
	defer m.promptMu.Unlock()

	// Re-check after acquiring the lock — a concurrent CheckPTY for the
	// same sessionID may have just persisted a session grant.
	snap = m.store.Snapshot()
	if matchSessionAllow(req, snap.SessionGrants, m.homeDir, time.Now()) {
		dec := Decision{Action: ActionAllow}
		m.recordDecision("pty", dec, req)
		return dec
	}

	promptCtx, cancel := context.WithTimeout(ctx, DefaultPromptDeadline)
	defer cancel()

	resp, err := m.notifier.Ask(promptCtx, req)
	if err != nil {
		dec := Decision{Action: ActionDeny, Reason: fmt.Sprintf("pty consent prompt failed: %v", err)}
		m.recordDecision("pty", dec, req)
		return dec
	}
	var dec Decision
	switch resp {
	case PromptAllowOnce:
		dec = Decision{Action: ActionAllow}

	case PromptAllowSession:
		// Session-scoped persistence: subsequent PTY opens within the
		// same AI conversation will silent-allow until ExpiresAt.
		// Without a session id we can't write a session grant — fall
		// back to allow-once so the click isn't a no-op.
		if sessionID == "" {
			dec = Decision{Action: ActionAllow}
			break
		}
		_ = m.store.AddSessionRule(Rule{
			Path:      req.Path,
			Mode:      req.Mode,
			SessionID: sessionID,
			ExpiresAt: time.Now().Add(8 * time.Hour),
		})
		dec = Decision{Action: ActionAllow}

	case PromptAllowPermanent:
		// Defensive: the macOS / Linux / Windows prompters all swap the
		// third button to "本会话允许" when Mode==Exec, so this branch
		// shouldn't be reachable in practice. Treat it as session-scoped
		// (the safer interpretation) so a future prompter that returns
		// PromptAllowPermanent for a PTY request doesn't silently grant
		// forever-shell.
		if sessionID != "" {
			_ = m.store.AddSessionRule(Rule{
				Path:      req.Path,
				Mode:      req.Mode,
				SessionID: sessionID,
				ExpiresAt: time.Now().Add(8 * time.Hour),
			})
		}
		dec = Decision{Action: ActionAllow}

	case PromptDeny:
		dec = Decision{Action: ActionDeny, Reason: "PTY denied by user"}
	case PromptTimeout:
		dec = Decision{Action: ActionDeny, Reason: "PTY consent prompt timed out (fail-close)"}
	default:
		dec = Decision{Action: ActionDeny, Reason: fmt.Sprintf("unknown prompt response %q", resp)}
	}
	m.recordDecision("pty", dec, req)
	return dec
}

// suppress unused warning when audit logic is not yet active; checkInternal
// is reserved for future paths that want to bypass audit (none today).
var _ = (*Manager).checkInternal

// ---- helpers ----

// caseInsensitiveFS is true on platforms whose default filesystem is
// case-insensitive (macOS APFS/HFS+, Windows NTFS) — the employee-PC targets.
// On those, path matching must fold case or a hardlock on ~/.ssh is trivially
// bypassed by requesting ~/.SSH/id_rsa (same file, different case).
var caseInsensitiveFS = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// pathInside reports whether `child` is `parent` itself or a path beneath it.
// Both inputs must be clean and absolute; ruleAbsPath/canonicalize resolve
// symlinks. Comparison folds case on case-insensitive filesystems.
func pathInside(child, parent string) bool {
	if parent == "" {
		return false
	}
	if caseInsensitiveFS {
		child = strings.ToLower(child)
		parent = strings.ToLower(parent)
	}
	if child == parent {
		return true
	}
	return strings.HasPrefix(child, parent+string(filepath.Separator))
}

// ruleAbsPath expands a leading ~ and canonicalizes a stored rule path the same
// way request paths are canonicalized (clean + absolute + symlinks resolved),
// so rule/request comparison is apples-to-apples. A trailing slash, `..`, or a
// symlinked home no longer makes a rule silently fail to match. Falls back to a
// cleaned path when the target does not exist yet.
func ruleAbsPath(p, home string) string {
	expanded := expandTilde(p, home)
	// Only canonicalize genuine filesystem paths. Synthetic keys like
	// "PTY:<sandbox>" (used by CheckPTY) are non-absolute and must match
	// verbatim — running filepath.Abs on them would prepend the cwd.
	if !filepath.IsAbs(expanded) {
		return expanded
	}
	if c, err := canonicalize(expanded); err == nil && c != "" {
		return c
	}
	return filepath.Clean(expanded)
}

// expandTilde replaces a leading "~" in `p` with `home`.
func expandTilde(p, home string) string {
	if home == "" || !strings.HasPrefix(p, "~") {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p // "~user/..." style not supported; return as-is so it won't match
}

// canonicalize returns a clean absolute path with symlinks resolved as far
// as possible.
//
// For non-existent leaf paths (e.g. a file the AI is about to create), we
// recurse up to the nearest existing parent, resolve that, then re-append
// the trailing segments. This matches the executor's resolveSymlinks()
// helper and is essential on macOS where t.TempDir() returns
// /var/folders/... which is a symlink to /private/var/folders/... — without
// this walk, work_dir matching fails for any not-yet-existent file.
func canonicalize(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return resolveAncestors(filepath.Clean(abs)), nil
}

// resolveAncestors walks up p until it finds an existing path it can
// EvalSymlinks, then re-joins the unresolved suffix.
func resolveAncestors(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(resolveAncestors(parent), filepath.Base(p))
}

// matchHardlock returns the first hardlock rule covering `path`, or nil.
func matchHardlock(path string, rules []Rule, home string) *Rule {
	for i := range rules {
		r := &rules[i]
		if r.Scope != ScopeHardlock {
			continue
		}
		rp := ruleAbsPath(r.Path, home)
		if pathInside(path, rp) {
			return r
		}
	}
	return nil
}

// HardlockMatcher returns a predicate reporting whether a canonical path lies
// under a hardlock, with the rules resolved once up front.
//
// It is for operations that authorize one root and then touch many paths
// beneath it (a content search walking a tree): Check on the root does not
// cover a hardlock nested inside it, and calling Check per file would prompt
// the human for every file. The predicate never prompts and never audits; the
// caller skips what it matches.
func (m *Manager) HardlockMatcher() func(path string) bool {
	snap := m.store.Snapshot()
	var locked []string
	for _, r := range snap.Rules {
		if r.Scope == ScopeHardlock {
			locked = append(locked, ruleAbsPath(r.Path, m.homeDir))
		}
	}
	return func(path string) bool {
		for _, rp := range locked {
			if pathInside(path, rp) {
				return true
			}
		}
		return false
	}
}

// PathInside reports whether child is parent itself or a path beneath it,
// folding case on case-insensitive filesystems. Both must be clean, absolute
// and symlink-resolved.
func PathInside(child, parent string) bool { return pathInside(child, parent) }

// HardlocksUnder reports the hardlock entries that live inside dir, in their
// stored (unexpanded) form, e.g. ["~/.ssh", "~/.sandrpod/permissions.json"].
//
// It exists to make a policy smell visible at startup rather than only in a
// denial an hour later: when work_dir is the employee's home directory (the
// default once `-work-dir` is left unset and the agent is launched from `~`),
// every seeded hardlock sits under it. Since checkBody tests hardlocks before
// work_dir this is no longer a hole — those paths are denied as they should
// be, and that is exactly what makes the case worth printing: the operator
// thinks they handed the agent their whole home directory, and ~/.ssh
// silently behaves differently. The fix is a narrower `-work-dir`.
//
// home expands a leading "~" in stored rules; pass "" to use the current
// user's home directory.
func HardlocksUnder(dir string, rules []Rule, home string) []string {
	root, err := canonicalize(dir)
	if err != nil || root == "" {
		return nil
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	var out []string
	for _, r := range rules {
		if r.Scope != ScopeHardlock {
			continue
		}
		rp := ruleAbsPath(r.Path, home)
		if pathInside(rp, root) {
			out = append(out, r.Path)
		}
	}
	return out
}

// matchAllow reports whether any permanent allow-rule covers req.
func matchAllow(req Request, rules []Rule, home string) bool {
	for _, r := range rules {
		if r.Scope != ScopePermanent {
			continue
		}
		if r.Mode == "deny" {
			continue // explicit deny rules don't grant access (handled separately)
		}
		if !r.Mode.Allows(req.Mode) {
			continue
		}
		if pathInside(req.Path, ruleAbsPath(r.Path, home)) {
			return true
		}
	}
	return false
}

// matchSessionAllow reports whether any non-expired session grant covers req.
func matchSessionAllow(req Request, grants []Rule, home string, now time.Time) bool {
	for _, r := range grants {
		if !r.ExpiresAt.IsZero() && now.After(r.ExpiresAt) {
			continue
		}
		// A session-scoped grant matches only its own session. The earlier
		// `req.SessionID != ""` guard made a sessionless request (SessionID
		// == "", e.g. a stateless one-shot exec) match ANY session grant,
		// leaking a "this session only" consent to later sessionless callers.
		if r.SessionID != "" && r.SessionID != req.SessionID {
			continue
		}
		if !r.Mode.Allows(req.Mode) {
			continue
		}
		if pathInside(req.Path, ruleAbsPath(r.Path, home)) {
			return true
		}
	}
	return false
}
