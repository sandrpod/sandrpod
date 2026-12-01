// Copyright 2026 SandrPod
// Regression tests for the audit review: stuck uploads, rotation collisions,
// and lifecycle edges.

package audit

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingSink accepts batches and records how many events arrived.
type countingSink struct {
	mu     sync.Mutex
	events []Event
	srv    *httptest.Server
}

func newCountingSink(t *testing.T) *countingSink {
	t.Helper()
	c := &countingSink{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var b Batch
		if err := json.Unmarshal(body, &b); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		c.events = append(c.events, b.Events...)
		c.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *countingSink) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.events)
}

func newTestUploader(t *testing.T, dir string, sink *countingSink) *Uploader {
	t.Helper()
	rec, err := NewRecorder(Options{Dir: dir})
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	t.Cleanup(func() { _ = rec.Close() })
	up, err := NewUploader(UploaderOptions{
		URL:      sink.srv.URL,
		Token:    "tok",
		Recorder: rec,
		Interval: 10 * time.Millisecond,
	})
	if err != nil || up == nil {
		t.Fatalf("NewUploader: %v", err)
	}
	return up
}

// An empty (or fully corrupt) rotated file must be removed. It used to stay as
// pendingFiles()[0] forever, so every later file — active.log included —
// stopped being uploaded.
func TestUploader_EmptyRotatedFileDoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	sink := newCountingSink(t)
	empty := filepath.Join(dir, "audit-20260101-000000.000000000.log")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	up := newTestUploader(t, dir, sink)
	rec := up.opts.Recorder
	if err := rec.Record(Event{Source: SourcePathCheck, Decision: "allow", Path: "/p"}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := up.cycle(ctx); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
	}
	if _, err := os.Stat(empty); !os.IsNotExist(err) {
		t.Fatal("the empty rotated file was not removed")
	}
	if got := sink.count(); got != 1 {
		t.Fatalf("uploaded %d events, want 1 (active.log was blocked behind the empty file)", got)
	}
}

// A rotated file that ends mid-line can never become complete. Its valid lines
// must upload and the file must be drained (removed), not stall the queue.
func TestUploader_RotatedFileWithPartialTrailingLine(t *testing.T) {
	dir := t.TempDir()
	sink := newCountingSink(t)
	rotated := filepath.Join(dir, "audit-20260101-000001.000000000.log")
	ev, _ := json.Marshal(Event{EventID: "e1", Source: SourcePathCheck, Decision: "allow", Path: "/x"})
	content := string(ev) + "\n" + `{"half":`
	if err := os.WriteFile(rotated, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	up := newTestUploader(t, dir, sink)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := up.cycle(ctx); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
	}
	if got := sink.count(); got != 1 {
		t.Fatalf("uploaded %d events, want 1", got)
	}
	if _, err := os.Stat(rotated); !os.IsNotExist(err) {
		t.Fatal("the drained rotated file was not removed")
	}
}

// A file that shrank below the committed offset (rotated and recreated) must be
// re-read, not silently skipped.
func TestUploader_ShrunkFileResetsOffset(t *testing.T) {
	dir := t.TempDir()
	sink := newCountingSink(t)
	up := newTestUploader(t, dir, sink)
	if err := up.opts.Recorder.Record(Event{Source: SourcePathCheck, Decision: "allow", Path: "/p"}); err != nil {
		t.Fatal(err)
	}
	active := filepath.Join(dir, "active.log")
	up.mu.Lock()
	up.cursor = cursorState{File: active, Offset: 1 << 20} // beyond the file's size
	up.mu.Unlock()

	if err := up.cycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if got := sink.count(); got != 1 {
		t.Fatalf("uploaded %d events after a shrink, want the existing one", got)
	}
}

func TestLineReader_PartialLineRules(t *testing.T) {
	// Active file (final=false): a partial line waits for the next cycle.
	lr := newLineReader(strings.NewReader("done\npartial"))
	if line, _, err := lr.next(); err != nil || string(line) != "done" {
		t.Fatalf("first line = %q, %v", line, err)
	}
	if _, adv, err := lr.next(); err != io.EOF || adv != 0 {
		t.Fatalf("partial line on the active file: adv=%d err=%v, want io.EOF", adv, err)
	}

	// Rotated file (final=true): the partial line is final and consumed.
	lr = newLineReader(strings.NewReader("partial"))
	lr.final = true
	line, adv, err := lr.next()
	if err != nil || string(line) != "partial" || adv != len("partial") {
		t.Fatalf("final partial line = %q adv=%d err=%v", line, adv, err)
	}
}

// A corrupt line with no newline must be discarded in bounded chunks, not
// buffered into memory until the process dies.
func TestLineReader_OversizedLineIsDiscarded(t *testing.T) {
	big := strings.Repeat("x", 3<<20) + "\n" + `{"ok":true}` + "\n"
	lr := newLineReader(strings.NewReader(big))
	total := 0
	for i := 0; i < 100; i++ {
		line, adv, err := lr.next()
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		total += adv
		if len(line) > 0 && string(line) == `{"ok":true}` {
			return // reached the line after the oversized one
		}
		if adv == 0 {
			t.Fatal("no progress")
		}
	}
	t.Fatalf("never reached the line after the oversized one (read %d bytes)", total)
}

// Two rotations inside the same second must not overwrite each other.
func TestRecorder_RotationNamesAreUnique(t *testing.T) {
	dir := t.TempDir()
	rec, err := NewRecorder(Options{Dir: dir, MaxBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()
	for i := 0; i < 6; i++ {
		if err := rec.Record(Event{Source: SourcePathCheck, Decision: "allow"}); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	rotated := 0
	for _, e := range entries {
		if !isRotated(e.Name()) {
			continue
		}
		if seen[e.Name()] {
			t.Fatalf("duplicate rotation name %q", e.Name())
		}
		seen[e.Name()] = true
		rotated++
	}
	if rotated < 5 {
		t.Fatalf("only %d rotated files from 6 records; rotations overwrote each other", rotated)
	}
}

func TestRecorder_CloseIsIdempotentAndRecordFailsAfter(t *testing.T) {
	dir := t.TempDir()
	rec, err := NewRecorder(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := rec.Record(Event{Source: SourcePathCheck}); err == nil {
		t.Fatal("Record after Close must fail")
	}
}

// Stop must not panic on a second call, and must not block when the loop was
// never started.
func TestUploader_StopIsSafeWithoutStart(t *testing.T) {
	dir := t.TempDir()
	sink := newCountingSink(t)
	up := newTestUploader(t, dir, sink)

	done := make(chan struct{})
	go func() {
		up.Stop()
		up.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop blocked or panicked without a Start")
	}
}

// The first failure after a successful cycle retries promptly instead of
// starting at twice the poll interval.
func TestUploader_BackoffResetsAfterSuccess(t *testing.T) {
	dir := t.TempDir()
	rec, _ := NewRecorder(Options{Dir: dir})
	defer rec.Close()
	var fails atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fails.Add(1) == 1 {
			http.Error(w, "boom", http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	up, err := NewUploader(UploaderOptions{
		URL: srv.URL, Token: "t", Recorder: rec,
		Interval: 50 * time.Millisecond,
	})
	if err != nil || up == nil {
		t.Fatalf("NewUploader: %v", err)
	}
	_ = rec.Record(Event{Source: SourcePathCheck, Decision: "allow"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	up.Start(ctx)

	// One failure, then a success. The next scan must not wait 2×Interval.
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if fails.Load() >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	up.Stop()
	if fails.Load() < 2 {
		t.Fatalf("the retry never happened within the deadline (attempts=%d)", fails.Load())
	}
}

// An oversized line that ends a rotated file without a newline must still be
// consumed to the end: returning "no advance" left startOffset short of the
// file size, so the file was never drained and every later file queued behind
// it forever.
func TestLineReader_OversizedFinalLineAtEOF(t *testing.T) {
	const size = 128 << 10 // two bufio fragments, no newline
	content := strings.Repeat("x", size)

	lr := newLineReader(strings.NewReader(content))
	lr.final = true
	line, adv, err := lr.next()
	if err != nil {
		t.Fatalf("final oversized line: %v", err)
	}
	if adv != size || len(line) != 0 {
		t.Fatalf("adv=%d len(line)=%d, want adv=%d and a skipped line", adv, len(line), size)
	}

	// On the active file the same bytes may still be completed, so they are
	// left for the next cycle.
	lr = newLineReader(strings.NewReader(content))
	if _, adv, err := lr.next(); err != io.EOF || adv != 0 {
		t.Fatalf("active oversized line: adv=%d err=%v, want io.EOF", adv, err)
	}
}

// The file-level version of the same bug: a rotated file whose trailing
// oversized partial line must not block the queue.
func TestUploader_RotatedFileEndingInOversizedPartialLine(t *testing.T) {
	dir := t.TempDir()
	sink := newCountingSink(t)
	rotated := filepath.Join(dir, "audit-20260101-000002.000000000.log")
	ev, _ := json.Marshal(Event{EventID: "e1", Source: SourcePathCheck, Decision: "allow", Path: "/x"})
	content := string(ev) + "\n" + strings.Repeat("x", 128<<10)
	if err := os.WriteFile(rotated, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	up := newTestUploader(t, dir, sink)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := up.cycle(ctx); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
	}
	if got := sink.count(); got != 1 {
		t.Fatalf("uploaded %d events, want 1", got)
	}
	if _, err := os.Stat(rotated); !os.IsNotExist(err) {
		t.Fatal("the drained rotated file was not removed")
	}
}
