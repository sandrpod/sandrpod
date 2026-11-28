package toolbox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"testing"
)

func ptrMode(m os.FileMode) *os.FileMode { return &m }

// Changing only the owner leaves the mode alone. The endpoint used to default
// the mode to 0644, so it stripped a script's execute bit.
func TestSetFilePermissions_OwnerOnlyKeepsMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX ownership")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	e := NewExecutor()
	// Our own uid, by name and by number: chown to ourselves needs no privilege.
	for _, owner := range []string{me.Username, me.Uid} {
		if err := e.SetFilePermissions(context.Background(), p, owner, "", nil); err != nil {
			t.Fatalf("owner %q: %v", owner, err)
		}
		if st, _ := os.Stat(p); st.Mode().Perm() != 0o755 {
			t.Fatalf("owner %q: mode %o, want 0755 kept", owner, st.Mode().Perm())
		}
	}
}

// A failure is reported, not swallowed: an unknown owner name used to be
// parsed as a number, dropped, and answered with success.
func TestSetFilePermissions_ReportsWhatItCouldNotDo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX ownership")
	}
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e := NewExecutor()
	if err := e.SetFilePermissions(context.Background(), p, "no-such-user-sandrpod", "", ptrMode(0o644)); err == nil {
		t.Fatal("an unknown owner was reported as success")
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode changed to %o although the request failed", st.Mode().Perm())
	}
	if os.Geteuid() != 0 {
		// Giving a file away needs privilege; the error must say so.
		if err := e.SetFilePermissions(context.Background(), p, "0", "", nil); err == nil {
			t.Fatal("a chown that cannot succeed without root was reported as success")
		}
	}
}

func TestFilesPermissionsHandler_ModeParsing(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewServer("", "")
	call := func(mode string) int {
		q := "?path=" + p
		if mode != "" {
			q += "&mode=" + mode
		}
		rec := httptest.NewRecorder()
		s.filesPermissionsHandler(rec, httptest.NewRequest(http.MethodPost, "/files/permissions"+q, nil))
		return rec.Code
	}
	if code := call("not-octal"); code != http.StatusBadRequest {
		t.Fatalf("bad mode: %d, want 400", code)
	}
	if code := call("0640"); code != http.StatusOK {
		t.Fatalf("mode 0640: %d", code)
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(p); st.Mode().Perm() != 0o640 {
			t.Fatalf("mode = %o, want 0640", st.Mode().Perm())
		}
	}
}
