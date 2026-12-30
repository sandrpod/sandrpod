// Copyright 2026 SandrPod Contributors
// Recursive glob matching for the search endpoints.
//
// The semantics are the ones agent frameworks agreed on (deepagents' backend
// contract, itself modelled on ripgrep's --glob), not filepath.Glob's:
//
//   - a pattern without "/" matches the basename at any depth;
//   - a pattern with "/" matches the path relative to the search root, with
//     "**" crossing directories; a leading "/" anchors it to that root;
//   - a wildcard never matches a leading dot, and "**" does not descend into
//     dot-directories, so "*.yml" finds .github/ci.yml and "**/*.yml" does not;
//   - "{a,b}" expands, "[!a]" and "[^a]" both negate.

package toolbox

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// ErrInvalidPattern marks a glob the caller must rewrite: it is a bad request,
// not a failed search.
var ErrInvalidPattern = errors.New("invalid glob pattern")

// globMaxExpansions bounds brace expansion. The pattern is model-supplied and
// "{a,b}" repeated n times expands to 2^n candidates.
const globMaxExpansions = 1000

// treeGlob is a compiled pattern. match takes a slash-separated path relative
// to the search root.
type treeGlob struct {
	basename   bool
	candidates [][]string
}

func compileTreeGlob(pattern string) (*treeGlob, error) {
	if pattern == "" {
		return nil, fmt.Errorf("%w: pattern is empty", ErrInvalidPattern)
	}
	for _, seg := range strings.FieldsFunc(pattern, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return nil, fmt.Errorf("%w: %q contains a \"..\" segment", ErrInvalidPattern, pattern)
		}
	}
	expanded, err := expandBraces(pattern)
	if err != nil {
		return nil, err
	}
	g := &treeGlob{basename: !strings.Contains(pattern, "/")}
	for _, cand := range expanded {
		// A trailing slash asks for directories, and only files are returned.
		if strings.HasSuffix(cand, "/") {
			continue
		}
		var segs []string
		for _, seg := range strings.Split(cand, "/") {
			if seg == "" {
				continue
			}
			seg = strings.ReplaceAll(seg, "[!", "[^")
			if _, err := path.Match(seg, ""); err != nil {
				return nil, fmt.Errorf("%w: %q: %v", ErrInvalidPattern, pattern, err)
			}
			segs = append(segs, seg)
		}
		if len(segs) > 0 {
			g.candidates = append(g.candidates, segs)
		}
	}
	return g, nil
}

func (g *treeGlob) match(rel string) bool {
	parts := strings.Split(rel, "/")
	if g.basename {
		parts = parts[len(parts)-1:]
	}
	for _, cand := range g.candidates {
		if g.basename {
			if len(cand) == 1 && matchSegment(cand[0], parts[0]) {
				return true
			}
		} else if matchSegments(cand, parts) {
			return true
		}
	}
	return false
}

func matchSegment(pattern, name string) bool {
	if strings.HasPrefix(name, ".") && !strings.HasPrefix(pattern, ".") {
		return false
	}
	ok, _ := path.Match(pattern, name)
	return ok
}

// matchSegments matches pattern segments against path segments. It fills a
// table rather than backtracking: "**/*/**/*" is exponential otherwise, and the
// pattern comes from a model.
func matchSegments(pat, parts []string) bool {
	// next[j] answers "does pat[i+1:] match parts[j:]".
	next := make([]bool, len(parts)+1)
	next[len(parts)] = true
	for i := len(pat) - 1; i >= 0; i-- {
		cur := make([]bool, len(parts)+1)
		for j := len(parts); j >= 0; j-- {
			switch {
			case pat[i] == "**" && i == len(pat)-1:
				// A trailing ** needs at least one more segment: a.py/** is
				// not the file a.py.
				cur[j] = j < len(parts) && !strings.HasPrefix(parts[j], ".") && (j == len(parts)-1 || cur[j+1])
			case pat[i] == "**":
				cur[j] = next[j] || (j < len(parts) && !strings.HasPrefix(parts[j], ".") && cur[j+1])
			default:
				cur[j] = j < len(parts) && matchSegment(pat[i], parts[j]) && next[j+1]
			}
		}
		next = cur
	}
	return next[0]
}

// expandBraces expands "{a,b}" groups, nested ones included. A group without a
// top-level comma, or one that never closes, is literal.
func expandBraces(pattern string) ([]string, error) {
	start := strings.IndexByte(pattern, '{')
	if start < 0 {
		return []string{pattern}, nil
	}
	var parts []string
	depth, from, end := 0, start+1, -1
	for i := start; i < len(pattern) && end < 0; i++ {
		switch pattern[i] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				parts = append(parts, pattern[from:i])
				end = i
			}
		case ',':
			if depth == 1 {
				parts = append(parts, pattern[from:i])
				from = i + 1
			}
		}
	}
	if end < 0 {
		return []string{pattern}, nil
	}
	prefix, suffix := pattern[:start], pattern[end+1:]
	if len(parts) < 2 {
		prefix, parts = pattern[:end+1], []string{""}
	}
	var out []string
	for _, part := range parts {
		tails, err := expandBraces(part + suffix)
		if err != nil {
			return nil, err
		}
		if len(out)+len(tails) > globMaxExpansions {
			return nil, fmt.Errorf("%w: brace expansion exceeds %d alternatives", ErrInvalidPattern, globMaxExpansions)
		}
		for _, tail := range tails {
			out = append(out, prefix+tail)
		}
	}
	return out, nil
}
