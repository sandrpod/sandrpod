package toolbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestTreeGlob_Match(t *testing.T) {
	cases := []struct {
		pattern, rel string
		want         bool
	}{
		{"*.py", "top.py", true},
		{"*.py", "src/app/main.py", true},
		{"*.py", ".hidden.py", false},
		{"*.yml", ".github/workflows/ci.yml", true},
		{"**/*.yml", ".github/workflows/ci.yml", false},
		{"**/.github/**/*.yml", "a/.github/workflows/ci.yml", true},
		{"/*.py", "top.py", true},
		{"/*.py", "src/main.py", false},
		{"src/**/*.py", "src/main.py", true},
		{"src/**/*.py", "src/a/b/main.py", true},
		{"src/**/*.py", "lib/main.py", false},
		{"**/*.py", "top.py", true},
		{"**/**/*.py", "a/top.py", true},
		{"src/**", "src/a/b.txt", true},
		{"src/**", "src/a/.env", false},
		{"a.py/**", "a.py", false},
		{"src/", "src/a", false},
		{"a//b.py", "a/b.py", true},
		{".env", "cfg/.env", true},
		{"*", ".env", false},
		{"*.{py,go}", "x/main.go", true},
		{"{src,lib}/*.{a,{b,c}}", "lib/x.c", true},
		{"{one}.txt", "{one}.txt", true},
		{"{one}.{a,b}", "{one}.b", true},
		{"x{", "x{", true},
		{"[!a]*.py", "b.py", true},
		{"[!a]*.py", "a.py", false},
		{"[^a]*.py", "a.py", false},
		{"file?.txt", "file1.txt", true},
	}
	for _, c := range cases {
		g, err := compileTreeGlob(c.pattern)
		if err != nil {
			t.Errorf("compile %q: %v", c.pattern, err)
			continue
		}
		if got := g.match(c.rel); got != c.want {
			t.Errorf("%q vs %q = %v, want %v", c.pattern, c.rel, got, c.want)
		}
	}
}

func TestTreeGlob_RejectsHostilePatterns(t *testing.T) {
	for _, p := range []string{"", "../*.py", "a/../b", `a\..\b`, "[a-", strings.Repeat("{a,b}", 20)} {
		if _, err := compileTreeGlob(p); !errors.Is(err, ErrInvalidPattern) {
			t.Errorf("compile %q: err = %v, want ErrInvalidPattern", p, err)
		}
	}
	// Exponential for a backtracking matcher.
	g, err := compileTreeGlob(strings.Repeat("**/*/", 20) + "x")
	if err != nil {
		t.Fatal(err)
	}
	if g.match(strings.Repeat("a/", 60) + "y") {
		t.Error("unexpected match")
	}
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func relAll(t *testing.T, root string, files []string) []string {
	t.Helper()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, f := range files {
		rel, err := filepath.Rel(root, f)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, filepath.ToSlash(rel))
	}
	return out
}

func TestExecutor_SearchTree_FilesOnlyAndInsideRoot(t *testing.T) {
	e := newTestExecutor(t)
	outside := t.TempDir()
	writeTree(t, outside, map[string]string{"secret.py": ""})
	writeTree(t, e.workDir, map[string]string{"top.py": "", "src/a/deep.py": "", "src/note.txt": ""})
	if err := os.MkdirAll(filepath.Join(e.workDir, "dir.py"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.py"), filepath.Join(e.workDir, "link.py")); err != nil {
		t.Skipf("symlink: %v", err)
	}

	res, err := e.SearchTree(context.Background(), e.workDir, "*.py")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := relAll(t, e.workDir, res.Files), []string{"src/a/deep.py", "top.py"}; !reflect.DeepEqual(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if !res.Recursive || res.Truncated {
		t.Errorf("recursive=%v truncated=%v", res.Recursive, res.Truncated)
	}
}

func TestExecutor_SearchTree_ReportsUnreadableSubtree(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	e := newTestExecutor(t)
	writeTree(t, e.workDir, map[string]string{"a.py": "", "locked/b.py": ""})
	locked := filepath.Join(e.workDir, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o755) //nolint:errcheck
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("platform ignores directory modes")
	}
	res, err := e.SearchTree(context.Background(), e.workDir, "*.py")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 1 || !res.Truncated || res.TruncationReason != TruncatedByUnreadable {
		t.Errorf("got %+v", res)
	}
}

func TestExecutor_FindInFilesWith_Options(t *testing.T) {
	e := newTestExecutor(t)
	writeTree(t, e.workDir, map[string]string{
		"a.py":       "Needle\nneedle\n",
		"src/b.py":   "needle\n",
		"src/c.txt":  "needle\n",
		".git/pack":  "needle\n",
		"x/.git/obj": "needle\n",
	})
	find := func(opts FindOptions) *FindResult {
		t.Helper()
		res, err := e.FindInFilesWith(context.Background(), e.workDir, "needle", opts)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if n := len(find(FindOptions{}).Matches); n != 5 {
		t.Errorf("plain search: %d matches, want 5", n)
	}
	if n := len(find(FindOptions{IgnoreCase: true}).Matches); n != 6 {
		t.Errorf("ignore case: %d matches, want 6", n)
	}
	if n := len(find(FindOptions{ExcludeDirs: []string{".git"}}).Matches); n != 3 {
		t.Errorf("exclude .git: %d matches, want 3", n)
	}
	if n := len(find(FindOptions{Glob: "src/**/*.py"}).Matches); n != 1 {
		t.Errorf("path glob: %d matches, want 1", n)
	}
	// Exactly at the cap is complete; one past it is not.
	if res := find(FindOptions{MaxCount: 5}); len(res.Matches) != 5 || res.Truncated {
		t.Errorf("at cap: %d truncated=%v", len(res.Matches), res.Truncated)
	}
	if res := find(FindOptions{MaxCount: 4}); len(res.Matches) != 4 || !res.Truncated {
		t.Errorf("past cap: %d truncated=%v", len(res.Matches), res.Truncated)
	}
	// A search rooted at an excluded directory still searches it.
	res, err := e.FindInFilesWith(context.Background(), filepath.Join(e.workDir, ".git"), "needle", FindOptions{ExcludeDirs: []string{".git"}})
	if err != nil || len(res.Matches) != 1 {
		t.Errorf("rooted at .git: %+v, %v", res, err)
	}
}

// The original response shapes are a contract with clients already deployed.
func TestSearchEndpoints_KeepLegacyShapes(t *testing.T) {
	s, dir := newTestServer(t)
	writeTree(t, dir, map[string]string{"top.py": "x", "src/deep.py": "x"})
	q := url.Values{"path": {dir}, "pattern": {"*.py"}}

	rec := doRequest(t, s, http.MethodGet, "/files/search?"+q.Encode(), "")
	var legacy map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &legacy); err != nil {
		t.Fatal(err)
	}
	if _, ok := legacy["recursive"]; ok || len(legacy["files"].([]any)) != 1 {
		t.Errorf("legacy search changed: %s", rec.Body)
	}

	q.Set("recursive", "true")
	rec = doRequest(t, s, http.MethodGet, "/files/search?"+q.Encode(), "")
	var tree TreeSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &tree); err != nil || len(tree.Files) != 2 || !tree.Recursive {
		t.Errorf("recursive search: %s (%v)", rec.Body, err)
	}

	q = url.Values{"path": {dir}, "pattern": {"x"}}
	rec = doRequest(t, s, http.MethodGet, "/files/find?"+q.Encode(), "")
	if !strings.HasPrefix(rec.Body.String(), "[") {
		t.Errorf("legacy find is no longer an array: %s", rec.Body)
	}
	q.Set("detail", "true")
	q.Set("pattern", "absent")
	rec = doRequest(t, s, http.MethodGet, "/files/find?"+q.Encode(), "")
	if got := strings.TrimSpace(rec.Body.String()); got != `{"matches":[],"truncated":false}` {
		t.Errorf("detail find = %s", got)
	}
	q.Set("glob", "../x")
	if rec = doRequest(t, s, http.MethodGet, "/files/find?"+q.Encode(), ""); rec.Code != http.StatusBadRequest {
		t.Errorf("bad glob: status %d, want 400", rec.Code)
	}
}
