// Copyright 2026 SandrPod Contributors
// File operation interface.
//
// Each method takes a context.Context as its first argument so the permission
// manager (installed via Executor.SetPermissionManager) can:
//   1. Attach a per-request deadline to its consent prompt.
//   2. Read the sandbox-session id stored on the context (see WithSandboxSession).
//
// HTTP handlers in api.go must pass r.Context() through. Tests and tools that
// don't care about cancellation can pass context.Background().

package toolbox

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sandrpod/sandrpod/pkg/homedir"
	"github.com/sandrpod/sandrpod/pkg/permission"
)

// FileInfo describes a file or directory entry.
type FileInfo struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

// GetProjectDir returns the project directory (the executor's working directory).
func (e *Executor) GetProjectDir() string {
	return e.workDir
}

// GetUserHomeDir returns the base directory under which sandrpod's data (incl.
// the personal skills dir the platform reads as <home>/.sandrpod/skills) lives.
//
// This is os.UserHomeDir() on a normal login, but a Windows service account
// (LocalSystem) resolves it under System32\config\systemprofile, which the file
// gate blocks — so pkg/homedir redirects that case to %ProgramData%. See
// pkg/homedir for the full rationale.
func (e *Executor) GetUserHomeDir() string {
	return homedir.DataHome()
}

// GetWorkDir returns the working directory (equivalent to the project directory).
func (e *Executor) GetWorkDir() string {
	return e.workDir
}

// ListFiles returns the entries in the given directory.
func (e *Executor) ListFiles(ctx context.Context, path string) ([]*FileInfo, error) {
	safe, err := e.resolveAndAuthorize(ctx, path, permission.ModeRead, "files.list")
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(safe)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory: %w", err)
	}

	var files []*FileInfo
	for _, entry := range entries {
		info, err := entry.Info()
		size := int64(0)
		if err == nil {
			size = info.Size()
		}
		files = append(files, &FileInfo{
			Name:  entry.Name(),
			Path:  filepath.Join(safe, entry.Name()),
			IsDir: entry.IsDir(),
			Size:  size,
		})
	}
	return files, nil
}

// DeleteFile removes a file or directory (recursively).
func (e *Executor) DeleteFile(ctx context.Context, path string) error {
	if path == "" {
		return fmt.Errorf("path is required")
	}
	safe, err := e.resolveAndAuthorize(ctx, path, permission.ModeWrite, "files.delete")
	if err != nil {
		return err
	}
	if err := os.RemoveAll(safe); err != nil {
		return fmt.Errorf("failed to delete: %w", err)
	}
	return nil
}

// MoveFile moves or renames a file or directory.
func (e *Executor) MoveFile(ctx context.Context, src, dst string) error {
	if src == "" || dst == "" {
		return fmt.Errorf("source and destination are required")
	}
	safeSrc, err := e.resolveAndAuthorize(ctx, src, permission.ModeWrite, "files.move.src")
	if err != nil {
		return err
	}
	safeDst, err := e.resolveAndAuthorize(ctx, dst, permission.ModeWrite, "files.move.dst")
	if err != nil {
		return err
	}
	if err := os.Rename(safeSrc, safeDst); err != nil {
		return fmt.Errorf("failed to move: %w", err)
	}
	return nil
}

// CreateFolder creates a directory (and any missing parents).
func (e *Executor) CreateFolder(ctx context.Context, path string) error {
	if path == "" {
		return fmt.Errorf("path is required")
	}
	safe, err := e.resolveAndAuthorize(ctx, path, permission.ModeWrite, "files.mkdir")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(safe, 0755); err != nil {
		return fmt.Errorf("failed to create folder: %w", err)
	}
	return nil
}

// GetFileInfo returns metadata for the file or directory at path.
func (e *Executor) GetFileInfo(ctx context.Context, path string) (*FileInfo, error) {
	safe, err := e.resolveAndAuthorize(ctx, path, permission.ModeRead, "files.info")
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(safe)
	if err != nil {
		return nil, fmt.Errorf("failed to stat: %w", err)
	}
	return &FileInfo{
		Name:  filepath.Base(safe),
		Path:  safe,
		IsDir: info.IsDir(),
		Size:  info.Size(),
	}, nil
}

// DownloadFile reads and returns the contents of a file.
func (e *Executor) DownloadFile(ctx context.Context, path string) ([]byte, error) {
	if path == "" {
		return nil, fmt.Errorf("path is required")
	}
	safe, err := e.resolveAndAuthorize(ctx, path, permission.ModeRead, "files.download")
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(safe)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}
	return data, nil
}

// SearchFilesResult holds the list of files matched by a glob search.
type SearchFilesResult struct {
	Files []string `json:"files"`
}

// FindMatch represents a single line match from a content search.
type FindMatch struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Content string `json:"content"`
}

// SearchFiles finds files matching a glob pattern within a directory.
func (e *Executor) SearchFiles(ctx context.Context, path, pattern string) (*SearchFilesResult, error) {
	safe, err := e.resolveAndAuthorize(ctx, path, permission.ModeRead, "files.search")
	if err != nil {
		return nil, err
	}
	if pattern == "" {
		return nil, fmt.Errorf("pattern is required")
	}

	matches, err := filepath.Glob(filepath.Join(safe, pattern))
	if err != nil {
		return nil, fmt.Errorf("failed to search: %w", err)
	}
	// Only the root was authorized. A pattern can climb out of it ("../*") or
	// through a symlink, and a match can sit under a hardlock inside it, so
	// every match is re-checked against the root it was granted under.
	allowed := e.treeReadFilter(safe)
	files := make([]string, 0, len(matches))
	for _, m := range matches {
		resolved, err := filepath.EvalSymlinks(m)
		if err != nil || !allowed(resolved) {
			continue
		}
		files = append(files, m)
	}
	return &SearchFilesResult{Files: files}, nil
}

// treeReadFilter returns a predicate for paths reached beneath root, an
// already-authorized directory. The argument must be symlink-resolved. A path
// is allowed when it is still inside root, outside the read blacklist, and
// under no hardlock: authorizing root (say ~) does not authorize a hardlock
// nested in it (~/.ssh), and checking each file through the permission gate
// would prompt the human once per file.
func (e *Executor) treeReadFilter(root string) func(resolved string) bool {
	e.mu.RLock()
	mgr := e.permMgr
	e.mu.RUnlock()
	var locked func(string) bool
	if mgr != nil {
		locked = mgr.HardlockMatcher()
	}
	return func(resolved string) bool {
		if !permission.PathInside(resolved, root) {
			return false
		}
		if isBlacklisted(resolved, readBlacklist) {
			return false
		}
		return locked == nil || !locked(resolved)
	}
}

// FindInFiles searches file contents for lines containing pattern, walking the directory tree.
func (e *Executor) FindInFiles(ctx context.Context, path, pattern string) ([]*FindMatch, error) {
	safe, err := e.resolveAndAuthorize(ctx, path, permission.ModeRead, "files.find")
	if err != nil {
		return nil, err
	}
	if pattern == "" {
		return nil, fmt.Errorf("pattern is required")
	}

	// Bounds so a walk over a huge tree (or `/`) can't exhaust memory: skip
	// oversized/binary files instead of slurping them whole, and stop once
	// enough matches are collected.
	const (
		findMaxFileSize = 5 << 20 // 5 MiB per file
		findMaxMatches  = 5000
	)
	allowed := e.treeReadFilter(safe)
	var results []*FindMatch
	err = filepath.Walk(safe, func(filePath string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // skip files that cannot be accessed
		}
		// Walk does not descend through symlinked directories, so every
		// component above a leaf is a real directory; only the leaf may be a link,
		// and os.ReadFile would follow it anywhere.
		resolved := filePath
		if info.Mode()&os.ModeSymlink != 0 {
			r, err := filepath.EvalSymlinks(filePath)
			if err != nil {
				return nil
			}
			resolved = r
		}
		if !allowed(resolved) {
			if info.IsDir() && filePath != safe {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			st, err := os.Stat(resolved)
			if err != nil || !st.Mode().IsRegular() || st.Size() > findMaxFileSize {
				return nil
			}
		} else if !info.Mode().IsRegular() || info.Size() > findMaxFileSize {
			return nil
		}

		content, err := os.ReadFile(resolved)
		if err != nil {
			return nil
		}

		for i, line := range strings.Split(string(content), "\n") {
			if strings.Contains(line, pattern) {
				results = append(results, &FindMatch{
					File:    filePath,
					Line:    i + 1,
					Content: line,
				})
				if len(results) >= findMaxMatches {
					return filepath.SkipAll // enough — stop the walk
				}
			}
		}
		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("failed to find: %w", err)
	}
	return results, nil
}

// ReplaceResult reports the outcome of a text replacement operation on a single file.
type ReplaceResult struct {
	File    string `json:"file"`
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
}

// ReplaceInFiles replaces all occurrences of pattern with newValue across the given files.
func (e *Executor) ReplaceInFiles(ctx context.Context, files []string, pattern, newValue string) ([]*ReplaceResult, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("files is required")
	}
	if pattern == "" {
		return nil, fmt.Errorf("pattern is required")
	}

	var results []*ReplaceResult
	for _, file := range files {
		// Validate that each file path is within an allowed write location.
		// The operation reads the file and writes it back: authorizing only the
		// write half let a read-only grant be used to rewrite a file.
		safe, err := e.resolveAndAuthorize(ctx, file, permission.ModeReadWrite, "files.replace")
		if err != nil {
			results = append(results, &ReplaceResult{File: file, Success: false, Error: err.Error()})
			continue
		}

		content, err := os.ReadFile(safe)
		if err != nil {
			results = append(results, &ReplaceResult{File: safe, Success: false, Error: err.Error()})
			continue
		}

		newContent := strings.ReplaceAll(string(content), pattern, newValue)
		if err := os.WriteFile(safe, []byte(newContent), 0644); err != nil {
			results = append(results, &ReplaceResult{File: safe, Success: false, Error: err.Error()})
			continue
		}

		results = append(results, &ReplaceResult{File: safe, Success: true})
	}
	return results, nil
}

// SetFilePermissions sets the mode bits (when mode is non-nil) and the owner
// and group (when given, by name or numeric id) of a file.
//
// It used to report success for things it had not done: an owner given by name
// was parsed as a number and dropped, a failed chown was ignored, and a call
// that only meant to change the owner also reset the mode to 0644.
func (e *Executor) SetFilePermissions(ctx context.Context, path, owner, group string, mode *os.FileMode) error {
	if path == "" {
		return fmt.Errorf("path is required")
	}
	// Resolve the names before touching the file, so a bad name changes nothing.
	uid, gid := -1, -1
	if owner != "" {
		id, err := lookupID(owner, func(n string) (string, error) {
			u, err := user.Lookup(n)
			if err != nil {
				return "", err
			}
			return u.Uid, nil
		})
		if err != nil {
			return fmt.Errorf("unknown owner %q: %w", owner, err)
		}
		uid = id
	}
	if group != "" {
		id, err := lookupID(group, func(n string) (string, error) {
			g, err := user.LookupGroup(n)
			if err != nil {
				return "", err
			}
			return g.Gid, nil
		})
		if err != nil {
			return fmt.Errorf("unknown group %q: %w", group, err)
		}
		gid = id
	}
	safe, err := e.resolveAndAuthorize(ctx, path, permission.ModeWrite, "files.chmod")
	if err != nil {
		return err
	}

	if mode != nil {
		if err := os.Chmod(safe, *mode); err != nil {
			return fmt.Errorf("failed to set permissions: %w", err)
		}
	}
	if uid >= 0 || gid >= 0 {
		if err := os.Chown(safe, uid, gid); err != nil {
			return fmt.Errorf("failed to set owner: %w", err)
		}
	}
	return nil
}

// lookupID accepts a numeric id as is and resolves anything else by name.
func lookupID(s string, byName func(string) (string, error)) (int, error) {
	if n, err := strconv.Atoi(s); err == nil {
		if n < 0 {
			return 0, fmt.Errorf("negative id")
		}
		return n, nil
	}
	idStr, err := byName(s)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(idStr)
	if err != nil {
		return 0, fmt.Errorf("non-numeric id %q", idStr) // e.g. a Windows SID
	}
	return n, nil
}
