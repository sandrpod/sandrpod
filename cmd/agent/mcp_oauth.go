// Copyright 2026 SandrPod Contributors
// mcp_oauth.go — agent-side wiring for the bridge's native OAuth flow
// (docs/MCP_AUTH.md). The agent runs in the employee's user session, so it can
// hand the authorization URL straight to the system browser: adding an
// OAuth-protected MCP server (Notion/GitHub/Linear-style) to mcp.json pops the
// consent page; the loopback callback stores the token and the server comes up.

package main

import (
	"fmt"
	"log"
	"net/url"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/sandrpod/sandrpod/pkg/homedir"
	"github.com/sandrpod/sandrpod/pkg/mcpbridge"
)

// buildMCPOAuthOptions assembles the bridge OAuth options from flags/env.
// Returns nil when disabled (-mcp-oauth=false), which makes auth=oauth
// entries fail with a clear error instead of silently hanging.
func buildMCPOAuthOptions() *mcpbridge.OAuthOptions {
	if !*mcpOAuth {
		return nil
	}
	dir := *mcpOAuthTokenDir
	if dir == "" {
		dir = filepath.Join(homedir.DataDir(), "oauth")
	}
	return &mcpbridge.OAuthOptions{
		TokenDir:     dir,
		CallbackAddr: *mcpOAuthCallback,
		OnAuthorizationRequired: func(server, authURL string) {
			log.Printf("MCP bridge: server %q requires authorization — opening browser: %s", server, authURL)
			if err := openBrowser(authURL); err != nil {
				log.Printf("MCP bridge: could not open browser (%v); open this URL manually: %s", err, authURL)
			}
		},
	}
}

// openBrowser opens an OAuth authorization URL in the user's default browser.
//
// The URL comes from the remote MCP server's metadata, so it is untrusted: only
// http(s) is passed on. Anything else (file:, a UNC path, a custom scheme) would
// have the system launcher run a local program or fetch a remote one. On macOS
// an argument starting with "-" is read as an option to `open` (there is an
// option that launches an application), so that shape is refused too.
//
// The child is reaped: os/exec does not wait by itself, and an unwaited child
// stays a zombie until the agent exits.
func openBrowser(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("refusing to open a %q URL (only http/https)", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("refusing to open a URL with no host")
	}
	if strings.HasPrefix(rawURL, "-") {
		return fmt.Errorf("refusing a URL that starts with '-'")
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
