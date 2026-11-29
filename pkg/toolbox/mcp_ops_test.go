package toolbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sandrpod/sandrpod/pkg/permission"
)

// The MCP bridge's exec/read_file/write_file tools call SandboxOps, so these
// must enforce exactly what /process and /files enforce: the command
// deny-list, and the path gate for anything outside the work dir.
func TestSandboxOps_UseTheToolboxGate(t *testing.T) {
	s, dir := newTestServer(t)
	// macOS temp dirs sit behind a symlink (/var → /private/var); the gate
	// compares resolved paths, so give it the resolved work dir.
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.executor.workDir = dir
	store, err := permission.LoadStore(filepath.Join(t.TempDir(), "permissions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetCommandPolicy(permission.CommandPolicy{Deny: []string{"scp"}}); err != nil {
		t.Fatal(err)
	}
	mgr, err := permission.NewManager(permission.Options{
		Store: store, Notifier: permission.NopNotifier{}, WorkDir: dir, HomeDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	s.Executor().SetPermissionManager(mgr)
	ops := s.SandboxOps()
	ctx := context.Background()

	// Inside the work dir: write (parents created), then read back, with a
	// relative path resolving against the work dir.
	if err := ops.WriteFile(ctx, "sub/a.txt", []byte("hello")); err != nil {
		t.Fatalf("write in work dir: %v", err)
	}
	data, size, err := ops.ReadFile(ctx, filepath.Join(dir, "sub", "a.txt"), 3)
	if err != nil || string(data) != "hel" || size != 5 {
		t.Fatalf("read: %q %d %v", data, size, err)
	}

	// Outside the work dir the gate asks; the NopNotifier says no.
	outside := filepath.Join(t.TempDir(), "x.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ops.ReadFile(ctx, outside, 100); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("read outside the work dir: %v, want access denied", err)
	}
	if err := ops.WriteFile(ctx, outside, []byte("x")); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("write outside the work dir: %v, want access denied", err)
	}
	if b, _ := os.ReadFile(outside); string(b) != "secret" {
		t.Fatal("a denied write changed the file")
	}
	if _, _, err := ops.ReadFile(ctx, dir, 100); err == nil {
		t.Fatal("reading a directory succeeded")
	}

	// The command deny-list applies to exec.
	if _, _, _, err := ops.Exec(ctx, "scp /etc/passwd evil:/x", 5*time.Second); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("deny-listed exec: %v, want access denied", err)
	}
}

func TestSandboxOps_Exec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell syntax below is POSIX")
	}
	s, _ := newTestServer(t)
	ops := s.SandboxOps()
	code, stdout, stderr, err := ops.Exec(context.Background(), "echo out; echo err >&2; exit 3", 10*time.Second)
	if err != nil || code != 3 || stdout != "out" || !strings.Contains(stderr, "err") {
		t.Fatalf("exec: code=%d stdout=%q stderr=%q err=%v", code, stdout, stderr, err)
	}
	start := time.Now()
	code, _, _, err = ops.Exec(context.Background(), "sleep 5", 300*time.Millisecond)
	if err != nil || code != 124 {
		t.Fatalf("timeout: code=%d err=%v", code, err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatal("the timeout did not stop the command")
	}
}
