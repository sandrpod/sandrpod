// Copyright 2026 SandrPod Contributors
// Two masked files with the same basename must not collide.

package egress

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMaskFile_SameBasenameDoesNotOverwrite(t *testing.T) {
	root := t.TempDir()
	mk := func(dir, body string) string {
		p := filepath.Join(root, dir, "config.json")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	one := mk("app1", "key=sekrit-one\n")
	two := mk("app2", "key=sekrit-two\n")

	m, err := NewMasker(map[string]string{"K1": "sekrit-one", "K2": "sekrit-two"})
	if err != nil {
		t.Fatal(err)
	}
	fakeDir := filepath.Join(root, "fakes")
	m1, err := m.MaskFile(one, fakeDir)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := m.MaskFile(two, fakeDir)
	if err != nil {
		t.Fatal(err)
	}
	if m1.FakePath == m2.FakePath {
		t.Fatalf("both sources masked to %q", m1.FakePath)
	}
	for _, tc := range []struct {
		file, want, notWant string
	}{
		{m1.FakePath, "sekrit-one", "sekrit-two"},
		{m2.FakePath, "sekrit-two", "sekrit-one"},
	} {
		data, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), tc.notWant) || strings.Contains(string(data), tc.want) {
			t.Fatalf("%s holds a real value: %q", tc.file, data)
		}
		if !strings.HasSuffix(filepath.Base(tc.file), "config.json") {
			t.Fatalf("basename lost: %q", filepath.Base(tc.file))
		}
	}
}
