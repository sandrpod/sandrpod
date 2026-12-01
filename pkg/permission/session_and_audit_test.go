// Copyright 2026 SandrPod Contributors
// Session grants are per (path, session); the audit sink is replaceable at
// runtime; the audit names the canonical path.

package permission

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Two AI sessions granting the same path must not overwrite each other.
func TestAddSessionRule_KeepsSessionsApart(t *testing.T) {
	store, err := LoadStore(filepath.Join(t.TempDir(), "permissions.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := "/Users/test/project"
	if err := store.AddSessionRule(Rule{Path: path, Mode: ModeRead, SessionID: "session-a"}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddSessionRule(Rule{Path: path, Mode: ModeRead, SessionID: "session-b"}); err != nil {
		t.Fatal(err)
	}
	grants := store.Snapshot().SessionGrants
	if len(grants) != 2 {
		t.Fatalf("session grants = %+v, want one per session", grants)
	}
}

// Within one session, r then w is rw — not a replacement that makes the next
// read prompt again.
func TestAddSessionRule_WidensWithinASession(t *testing.T) {
	store, err := LoadStore(filepath.Join(t.TempDir(), "permissions.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := "/Users/test/project"
	_ = store.AddSessionRule(Rule{Path: path, Mode: ModeRead, SessionID: "s1"})
	_ = store.AddSessionRule(Rule{Path: path, Mode: ModeWrite, SessionID: "s1"})
	grants := store.Snapshot().SessionGrants
	if len(grants) != 1 || grants[0].Mode != ModeReadWrite {
		t.Fatalf("grants = %+v, want one rw", grants)
	}
}

// Writers normalize the path; the remover has to as well.
func TestRemoveRule_NormalizesThePath(t *testing.T) {
	store, err := LoadStore(filepath.Join(t.TempDir(), "permissions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddPermanentRule(Rule{Path: "/Users/test/data", Mode: ModeRead}); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveRule("/Users/test/data/", false); err != nil {
		t.Fatal(err)
	}
	if n := len(store.Snapshot().Rules); n != 0 {
		t.Fatalf("a trailing slash left the rule in place: %+v", store.Snapshot().Rules)
	}
}

type captureSink struct {
	mu     sync.Mutex
	last   string
	called int
}

func (c *captureSink) Record(_, _, path, _, _, _, _, _, _ string) {
	c.mu.Lock()
	c.last, c.called = path, c.called+1
	c.mu.Unlock()
}

// SetAuditSink promises it is safe to call while checks run; -race proves it.
func TestSetAuditSink_ConcurrentWithCheck(t *testing.T) {
	wd := t.TempDir()
	mgr, _ := newTestManager(t, wd, &stubNotifier{resp: PromptDeny})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mgr.SetAuditSink(&captureSink{})
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			mgr.Check(context.Background(), Request{Path: filepath.Join(wd, "x"), Mode: ModeRead})
		}()
	}
	wg.Wait()
}

// A path reached through a symlink is audited as its target: that is the path
// the hardlock matched.
func TestCheck_AuditsTheCanonicalPath(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	resolvedRoot, _ := filepath.EvalSymlinks(root)
	resolvedReal, _ := filepath.EvalSymlinks(real)

	store, err := LoadStore(filepath.Join(t.TempDir(), "permissions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddHardlock(resolvedReal); err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(Options{
		Store: store, Notifier: &stubNotifier{resp: PromptDeny},
		WorkDir: resolvedRoot, HomeDir: "/Users/test",
	})
	if err != nil {
		t.Fatal(err)
	}
	sink := &captureSink{}
	mgr.SetAuditSink(sink)

	dec := mgr.Check(context.Background(), Request{Path: filepath.Join(link, "f"), Mode: ModeRead})
	if dec.Action != ActionDeny {
		t.Fatalf("the hardlock under the symlink was not applied: %+v", dec)
	}
	sink.mu.Lock()
	got := sink.last
	sink.mu.Unlock()
	if got != filepath.Join(resolvedReal, "f") {
		t.Fatalf("audit path = %q, want the resolved target", got)
	}
	_ = time.Now()
}

// A purge that finds nothing is not a write: the file and its UpdatedAt must
// stay untouched, or every tick rewrites the employee's rules file.
func TestPurgeExpiredSessions_NoChangeDoesNotRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "permissions.json")
	store, err := LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddSessionRule(Rule{
		Path: "/Users/test/p", Mode: ModeRead, SessionID: "s1",
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PurgeExpiredSessions(time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("a no-op purge rewrote permissions.json")
	}
}

// CheckExec reads the sink too; replacing it concurrently must be race-free.
func TestCheckExecAndAuditExecOnly_ConcurrentSinkSwap(t *testing.T) {
	mgr, _ := newTestManager(t, t.TempDir(), &stubNotifier{resp: PromptDeny})
	warns := CommandPolicy{Deny: []string{"curl"}}
	_ = mgr.store.SetCommandPolicy(warns)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); mgr.SetAuditSink(&captureSink{}) }()
		wg.Add(1)
		go func() { defer wg.Done(); _ = mgr.CheckExec("echo hi") }()
		wg.Add(1)
		go func() { defer wg.Done(); mgr.AuditExecOnly("echo hi") }()
	}
	wg.Wait()
}
