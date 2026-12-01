// Copyright 2026 SandrPod Contributors
// Mandatory deny rules must hold on the case-insensitive filesystems macOS and
// Windows actually use, and must cover a worktree's .git pointer file.

package permission

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsMandatoryDenied_CaseInsensitive(t *testing.T) {
	sep := string(filepath.Separator)
	for _, p := range []string{
		sep + "w" + sep + ".GIT" + sep + "hooks" + sep + "pre-commit",
		sep + "w" + sep + ".git" + sep + "CONFIG",
		sep + "w" + sep + ".VSCode" + sep + "tasks.json",
		sep + "w" + sep + ".CLAUDE" + sep + "commands" + sep + "x.md",
	} {
		if !IsMandatoryDenied(p) {
			t.Errorf("%s should be mandatory-denied regardless of case", p)
		}
	}
	if IsMandatoryDenied(sep + "w" + sep + "src" + sep + "main.go") {
		t.Error("an ordinary source file was denied")
	}
}

func TestMandatoryDenyPaths_CaseInsensitiveAndGitFile(t *testing.T) {
	root := t.TempDir()
	mustMkdir := func(p string) {
		t.Helper()
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustMkdir(filepath.Join(root, "repo", ".GIT", "hooks"))
	mustMkdir(filepath.Join(root, "repo", ".VSCODE"))
	// A worktree: .git is a plain file pointing at the real git dir.
	worktree := filepath.Join(root, "wt")
	mustMkdir(worktree)
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := MandatoryDenyPaths(root, 4)
	want := map[string]bool{
		filepath.Join(root, "repo", ".GIT", "hooks"): true,
		filepath.Join(root, "repo", ".VSCODE"):       true,
		filepath.Join(worktree, ".git"):              true,
	}
	seen := map[string]bool{}
	for _, p := range got {
		seen[p] = true
	}
	for p := range want {
		if !seen[p] {
			t.Errorf("MandatoryDenyPaths missed %s (got %v)", p, got)
		}
	}
}
