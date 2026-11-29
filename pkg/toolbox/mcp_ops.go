package toolbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/sandrpod/sandrpod/pkg/permission"
)

// SandboxOps is what the MCP bridge's built-in exec/read_file/write_file tools
// call. Every method goes through the same code path as the HTTP API — the
// permission gate, the command deny-list, the OS sandbox wrap, the child
// environment (egress proxy, credential sentinels) and the audit trail — so an
// MCP caller gets exactly what a /process or /files caller gets, and nothing
// more. The bridge must never run a command or touch a file itself.
//
// The method set matches mcpbridge.SandboxOps structurally; this package does
// not import mcpbridge.
type SandboxOps struct{ s *Server }

// SandboxOps returns the operations the MCP bridge's built-in tools use.
func (s *Server) SandboxOps() SandboxOps { return SandboxOps{s: s} }

// Exec runs a shell command (bash on Unix, PowerShell on Windows) in the work
// dir. A timeout yields exit code 124 with a note on stderr, like /process.
func (o SandboxOps) Exec(ctx context.Context, command string, timeout time.Duration) (int, string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := o.s.executor.Execute(ctx, "bash", command)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return 124, "", fmt.Sprintf("command timed out after %s", timeout), nil
		}
		return 0, "", "", err
	}
	return res.ExitCode, res.Stdout, res.Stderr, nil
}

// ReadFile returns up to max bytes of the file and its full size. A relative
// path resolves against the work dir.
func (o SandboxOps) ReadFile(ctx context.Context, path string, max int64) ([]byte, int64, error) {
	safe, err := o.s.executor.resolveAndAuthorize(ctx, path, permission.ModeRead, "mcp.read_file")
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(safe)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if fi.IsDir() {
		return nil, 0, fmt.Errorf("%s is a directory", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, max))
	if err != nil {
		return nil, 0, err
	}
	return data, fi.Size(), nil
}

// WriteFile replaces the file's contents, creating parent directories. An
// existing file keeps its permission bits.
func (o SandboxOps) WriteFile(ctx context.Context, path string, data []byte) error {
	safe, err := o.s.executor.resolveAndAuthorize(ctx, path, permission.ModeWrite, "mcp.write_file")
	if err != nil {
		return err
	}
	if fi, err := os.Stat(safe); err == nil && fi.IsDir() {
		return fmt.Errorf("%s is a directory", path)
	}
	if err := os.MkdirAll(filepath.Dir(safe), 0o755); err != nil {
		return err
	}
	return os.WriteFile(safe, data, 0o644)
}
