// Copyright 2026 SandrPod Contributors
// Regression tests for the poder review: key expiry parsing, the response-head
// bound, and host-usage sampling.

package main

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"
	"time"
)

// An unreadable expiry used to be treated as valid, so a corrupted key file was
// presented forever instead of re-enrolling.
func TestWorkerKeyValid(t *testing.T) {
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	cases := []struct {
		name string
		key  workerKey
		want bool
	}{
		{"future", workerKey{Token: "wk_1", ExpiresAt: future}, true},
		{"past", workerKey{Token: "wk_1", ExpiresAt: past}, false},
		{"corrupt", workerKey{Token: "wk_1", ExpiresAt: "not-a-time"}, false},
		{"static without expiry", workerKey{Token: "static"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := workerKeyValid(tc.key); got != tc.want {
				t.Fatalf("workerKeyValid = %v, want %v", got, tc.want)
			}
		})
	}
}

// The response head reader must not buffer an unbounded stream.
func TestReadResponseHead_Bounded(t *testing.T) {
	var huge bytes.Buffer
	huge.WriteString("HTTP/1.1 200 OK\r\n")
	huge.WriteString("X-Big: ")
	huge.WriteString(strings.Repeat("a", maxResponseHeadBytes+1024))
	huge.WriteString("\r\n\r\n")
	if _, _, err := readResponseHead(bufio.NewReader(&huge)); err == nil {
		t.Fatal("an oversized response head was accepted")
	}

	// Two oversized header lines also cross the total cap.
	var many bytes.Buffer
	many.WriteString("HTTP/1.1 200 OK\r\n")
	for i := 0; i < 200; i++ {
		many.WriteString("X-Filler-" + strings.Repeat("x", 1024) + ": y\r\n")
	}
	many.WriteString("\r\n")
	if _, _, err := readResponseHead(bufio.NewReaderSize(&many, 64)); err == nil {
		t.Fatal("a response head over the byte cap was accepted")
	}
}

func TestReadResponseHead_StatusLine(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\npayload"))
	head, status, err := readResponseHead(r)
	if err != nil {
		t.Fatalf("readResponseHead: %v", err)
	}
	if !strings.Contains(status, "101") {
		t.Fatalf("status = %q", status)
	}
	if !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
		t.Fatalf("head does not end at the blank line: %q", head)
	}
	rest, _ := io.ReadAll(r)
	if string(rest) != "payload" {
		t.Fatalf("bytes after the head were consumed: %q", rest)
	}
}

// Host usage is a term in the placement score; a missing /proc (any non-Linux
// worker, a restricted container) must read as 0, never as a negative load.
func TestHostUsage_NeverNegative(t *testing.T) {
	for i := 0; i < 3; i++ {
		cpu, mem := getHostUsage()
		if cpu < 0 || cpu > 1 {
			t.Fatalf("cpu usage = %v, want 0..1", cpu)
		}
		if mem < 0 || mem > 1 {
			t.Fatalf("memory usage = %v, want 0..1", mem)
		}
	}
}
