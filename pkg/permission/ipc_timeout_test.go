// Copyright 2026 SandrPod Contributors
// A prompt that nobody answers is PromptTimeout, not an error — and it must not
// depend on the request carrying a deadline.

package permission

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// blockingNotifier never answers until its context ends.
type blockingNotifier struct{}

func (blockingNotifier) Ask(ctx context.Context, _ Request) (PromptResponse, error) {
	<-ctx.Done()
	return PromptDeny, ctx.Err()
}

func startBlockingTray(t *testing.T) *IPCClient {
	t.Helper()
	// A short path: the unix socket limit is ~104 bytes and t.TempDir() under
	// the test name is longer than that on macOS.
	dir, err := os.MkdirTemp("", "spipc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "a.sock")
	srv := NewIPCServer(sock, blockingNotifier{})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); srv.Stop() })
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("server start: %v", err)
	}
	time.Sleep(50 * time.Millisecond) // let it accept
	return NewIPCClient(sock)
}

func TestIPC_DeadlineIsPromptTimeout(t *testing.T) {
	cli := startBlockingTray(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	resp, err := cli.Ask(ctx, Request{Path: "/x", Mode: ModeRead})
	if err != nil {
		t.Fatalf("a timed-out prompt must be PromptTimeout, not an error: %v", err)
	}
	if resp != PromptTimeout {
		t.Fatalf("response = %q, want timeout", resp)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Ask took %v; the deadline did not interrupt the read", d)
	}
}

// Cancellation without a deadline must interrupt the read too, instead of
// waiting for the tray's own timeout.
func TestIPC_CancelWithoutDeadlineInterrupts(t *testing.T) {
	cli := startBlockingTray(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	done := make(chan struct{})
	var resp PromptResponse
	var err error
	go func() {
		defer close(done)
		resp, err = cli.Ask(ctx, Request{Path: "/x", Mode: ModeRead})
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Ask ignored the cancellation")
	}
	if err != nil {
		t.Fatalf("cancelled prompt returned an error: %v", err)
	}
	if resp != PromptTimeout {
		t.Fatalf("response = %q, want timeout", resp)
	}
}
