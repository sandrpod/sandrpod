// Copyright 2026 SandrPod Contributors
// Built-in sandbox tools: run a command, read, write and edit a file. They sit
// beside the desktop tools as the sandbox's own MCP surface, so an agent that
// holds only this sandbox's MCP URL can work in it without a second API.
//
// The bridge does none of the work itself. Every call goes to SandboxOps,
// which the toolbox implements with the same code its HTTP API uses — on an
// employee PC that is the permission gate, the command deny-list, the OS
// sandbox, the egress proxy env and the audit trail. A tool here that ran
// exec.Command directly would be a way around all of them.

package mcpbridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// SandboxOps performs the work behind the built-in sandbox tools.
// toolbox.(*Server).SandboxOps() is the implementation.
type SandboxOps interface {
	// Exec runs command in the platform shell and returns exit code, stdout
	// and stderr. A non-zero exit is a result, not an error.
	Exec(ctx context.Context, command string, timeout time.Duration) (exitCode int, stdout, stderr string, err error)
	// ReadFile returns at most max bytes of the file and the file's size.
	ReadFile(ctx context.Context, path string, max int64) (data []byte, size int64, err error)
	// WriteFile replaces the file's contents, creating parent directories.
	WriteFile(ctx context.Context, path string, data []byte) error
}

const (
	execDefaultTimeout = 60 * time.Second
	execMaxTimeout     = 10 * time.Minute
	execOutputMax      = 64 << 10 // per stream, the tail is kept
	readFileMax        = 8 << 20  // what read_file/edit_file load
	readOutputMax      = 256 << 10
	readBinaryMax      = 1 << 20
	writeFileMax       = 16 << 20
)

// SandboxTools builds exec, read_file, write_file and edit_file over ops.
// A nil ops returns no tools.
func SandboxTools(ops SandboxOps) []server.ServerTool {
	if ops == nil {
		return nil
	}
	fail := func(err error) (*mcp.CallToolResult, error) { return mcp.NewToolResultError(err.Error()), nil }
	return []server.ServerTool{
		{
			Tool: mcp.NewTool("exec",
				mcp.WithDescription("Run a shell command in the sandbox (bash; PowerShell on Windows) from the work directory. Returns the exit code, stdout and stderr; each stream keeps its last 64 KiB."),
				mcp.WithString("command", mcp.Required(), mcp.Description("command or script")),
				mcp.WithNumber("timeout", mcp.Description("seconds (default 60, max 600)")),
			),
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				command, err := req.RequireString("command")
				if err != nil || strings.TrimSpace(command) == "" {
					return mcp.NewToolResultError("command is required"), nil
				}
				timeout := execDefaultTimeout
				if secs := req.GetFloat("timeout", 0); secs > 0 {
					// Clamp before converting: a huge float times 1e9 overflows
					// time.Duration and wraps negative, which used to slip past
					// the upper-bound check below.
					if secs > execMaxTimeout.Seconds() {
						secs = execMaxTimeout.Seconds()
					}
					timeout = time.Duration(secs * float64(time.Second))
				}
				code, stdout, stderr, err := ops.Exec(ctx, command, timeout)
				if err != nil {
					return fail(err)
				}
				var b strings.Builder
				fmt.Fprintf(&b, "exit_code: %d\n", code)
				fmt.Fprintf(&b, "--- stdout ---\n%s\n", tail(stdout, execOutputMax))
				fmt.Fprintf(&b, "--- stderr ---\n%s", tail(stderr, execOutputMax))
				return mcp.NewToolResultText(b.String()), nil
			},
		},
		{
			Tool: mcp.NewTool("read_file",
				mcp.WithDescription("Read a text file from the sandbox. A relative path is taken from the work directory. offset/limit select lines (1-based); output stops at 256 KiB. A binary file comes back as base64 (first 1 MiB)."),
				mcp.WithString("path", mcp.Required(), mcp.Description("file path")),
				mcp.WithNumber("offset", mcp.Description("first line to return, 1-based (default 1)")),
				mcp.WithNumber("limit", mcp.Description("number of lines to return (default: to the end)")),
			),
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				path, err := req.RequireString("path")
				if err != nil || path == "" {
					return mcp.NewToolResultError("path is required"), nil
				}
				data, size, err := ops.ReadFile(ctx, path, readFileMax)
				if err != nil {
					return fail(err)
				}
				if isBinary(data) {
					n := min(len(data), readBinaryMax)
					return mcp.NewToolResultText(fmt.Sprintf("binary file, %d bytes; base64 of the first %d bytes:\n%s",
						size, n, base64.StdEncoding.EncodeToString(data[:n]))), nil
				}
				text, total := selectLines(string(data), int(req.GetFloat("offset", 1)), int(req.GetFloat("limit", 0)))
				var notes []string
				if size > int64(len(data)) {
					notes = append(notes, fmt.Sprintf("file is %d bytes; only the first %d were read", size, len(data)))
				}
				if len(text) > readOutputMax {
					cut := readOutputMax
					for cut > 0 && !utf8.RuneStart(text[cut]) {
						cut--
					}
					text = text[:cut]
					notes = append(notes, fmt.Sprintf("output cut at %d bytes; use offset/limit", readOutputMax))
				}
				if len(notes) > 0 {
					text += fmt.Sprintf("\n[%s; %d lines loaded]", strings.Join(notes, "; "), total)
				}
				return mcp.NewToolResultText(text), nil
			},
		},
		{
			Tool: mcp.NewTool("write_file",
				mcp.WithDescription("Write a file in the sandbox, replacing its contents and creating parent directories. Prefer edit_file to change part of an existing file."),
				mcp.WithString("path", mcp.Required(), mcp.Description("file path")),
				mcp.WithString("content", mcp.Required(), mcp.Description("the complete new contents")),
			),
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				path, err := req.RequireString("path")
				if err != nil || path == "" {
					return mcp.NewToolResultError("path is required"), nil
				}
				content, err := req.RequireString("content")
				if err != nil {
					return mcp.NewToolResultError("content is required (an empty string truncates the file)"), nil
				}
				if len(content) > writeFileMax {
					return mcp.NewToolResultError(fmt.Sprintf("content is %d bytes; the limit is %d", len(content), writeFileMax)), nil
				}
				if err := ops.WriteFile(ctx, path, []byte(content)); err != nil {
					return fail(err)
				}
				return mcp.NewToolResultText(fmt.Sprintf("wrote %d bytes to %s", len(content), path)), nil
			},
		},
		{
			Tool: mcp.NewTool("edit_file",
				mcp.WithDescription("Replace old_string with new_string in a sandbox file. old_string must match exactly (whitespace included) and, unless replace_all is set, exactly once — add surrounding lines to make it unique."),
				mcp.WithString("path", mcp.Required(), mcp.Description("file path")),
				mcp.WithString("old_string", mcp.Required(), mcp.Description("exact text to replace")),
				mcp.WithString("new_string", mcp.Required(), mcp.Description("replacement text")),
				mcp.WithBoolean("replace_all", mcp.Description("replace every occurrence (default false)")),
			),
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				path, err := req.RequireString("path")
				if err != nil || path == "" {
					return mcp.NewToolResultError("path is required"), nil
				}
				oldS, err := req.RequireString("old_string")
				if err != nil || oldS == "" {
					return mcp.NewToolResultError("old_string is required and must not be empty"), nil
				}
				newS, err := req.RequireString("new_string")
				if err != nil {
					return mcp.NewToolResultError("new_string is required"), nil
				}
				if oldS == newS {
					return mcp.NewToolResultError("old_string and new_string are the same"), nil
				}
				data, size, err := ops.ReadFile(ctx, path, readFileMax)
				if err != nil {
					return fail(err)
				}
				if size > int64(len(data)) {
					return mcp.NewToolResultError(fmt.Sprintf("file is %d bytes; edit_file handles up to %d", size, readFileMax)), nil
				}
				if isBinary(data) {
					return mcp.NewToolResultError("binary file; edit_file only edits text"), nil
				}
				text := string(data)
				n := strings.Count(text, oldS)
				switch {
				case n == 0:
					return mcp.NewToolResultError("old_string was not found in " + path), nil
				case n > 1 && !req.GetBool("replace_all", false):
					return mcp.NewToolResultError(fmt.Sprintf("old_string matches %d times in %s; include more context to make it unique, or set replace_all", n, path)), nil
				}
				if n > 1 {
					text = strings.ReplaceAll(text, oldS, newS)
				} else {
					text = strings.Replace(text, oldS, newS, 1)
				}
				if len(text) > writeFileMax {
					return mcp.NewToolResultError(fmt.Sprintf(
						"the result would be %d bytes; the limit is %d — use write_file or a smaller replacement",
						len(text), writeFileMax)), nil
				}
				if err := ops.WriteFile(ctx, path, []byte(text)); err != nil {
					return fail(err)
				}
				return mcp.NewToolResultText(fmt.Sprintf("replaced %d occurrence(s) in %s", n, path)), nil
			},
		},
	}
}

// tail keeps the last max bytes of s (on a rune boundary), noting the cut.
func tail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := len(s) - max
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return fmt.Sprintf("[%d bytes omitted]\n%s", cut, s[cut:])
}

// isBinary uses the usual heuristic: a NUL byte in the first 8000 bytes.
func isBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
}

// selectLines returns lines [offset, offset+limit) (1-based; limit <= 0 means
// to the end) and the number of lines in text.
func selectLines(text string, offset, limit int) (string, int) {
	if text == "" {
		return "", 0
	}
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	total := len(lines)
	if offset < 1 {
		offset = 1
	}
	if offset > total {
		return "", total
	}
	end := total
	if limit > 0 && offset-1+limit < total {
		end = offset - 1 + limit
	}
	return strings.Join(lines[offset-1:end], ""), total
}
