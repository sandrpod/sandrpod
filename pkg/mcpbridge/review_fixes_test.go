// Copyright 2026 SandrPod Contributors
// Regression tests for the bridge review: long-alias template routing,
// duplicate-alias disambiguation, parentDir, template filtering, and the
// sandbox-tool limits.

package mcpbridge

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/yosida95/uritemplate/v3"
)

// A server whose alias is longer than aliasMaxLen embeds the shortened alias in
// every bridged URI; the reverse lookup must compare against the same form.
func TestResourceTemplate_LongAliasRoutes(t *testing.T) {
	const alias = "google-workspace-mcp" // 20 chars, longer than aliasMaxLen
	tpl, err := uritemplate.New("doc://{section}/body")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeTransport{
		tools:     []mcp.Tool{mkTool("t", "")},
		resources: []mcp.Resource{},
		templates: []mcp.ResourceTemplate{{Name: "doc", URITemplate: &mcp.URITemplate{Template: tpl}}},
		readResp: &mcp.ReadResourceResult{Contents: []mcp.ResourceContents{
			mcp.TextResourceContents{URI: "any", MIMEType: "text/plain", Text: "served"},
		}},
	}
	m := startManager(t,
		`{"mcpServers":{"gws":{"command":"g-bin","sandrpod":{"alias":"`+alias+`"}}}}`,
		map[string]*fakeTransport{"g-bin": f})

	bridged := fullyQualifiedURI(alias, "doc://intro/body")
	if _, err := m.DispatchResource(context.Background(), bridged); err != nil {
		t.Fatalf("a template expansion of a long-aliased server was rejected: %v", err)
	}
	if f.lastReadURI != "doc://intro/body" {
		t.Fatalf("upstream saw %q, want the un-namespaced URI", f.lastReadURI)
	}
}

// Two servers sharing one alias produce colliding tool names. The advertised
// list and the dispatch index must agree on the disambiguated names, or the
// second server is unreachable.
func TestDuplicateAlias_ToolsAdvertisedAndRoutable(t *testing.T) {
	mk := func(text string) *fakeTransport {
		return &fakeTransport{
			tools:    []mcp.Tool{mkTool("same", "")},
			callResp: &mcp.CallToolResult{Content: []mcp.Content{mcp.TextContent{Type: "text", Text: text}}},
		}
	}
	m := startManager(t,
		`{"mcpServers":{"a":{"command":"a-bin","sandrpod":{"alias":"dup"}},"b":{"command":"b-bin","sandrpod":{"alias":"dup"}}}}`,
		map[string]*fakeTransport{"a-bin": mk("from-a"), "b-bin": mk("from-b")})
	ctx := context.Background()

	names := []string{}
	for _, tool := range m.AggregatedTools() {
		names = append(names, tool.Name)
	}
	if len(names) != 2 || names[0] == names[1] {
		t.Fatalf("advertised names = %v, want two distinct entries", names)
	}
	for _, name := range names {
		res, err := m.Dispatch(ctx, name, map[string]any{})
		if err != nil {
			t.Fatalf("%s is advertised but not routable: %v", name, err)
		}
		if res == nil || len(res.Content) == 0 {
			t.Fatalf("%s returned nothing", name)
		}
		if txt, ok := res.Content[0].(mcp.TextContent); !ok || txt.Text == "" {
			t.Fatalf("%s returned %+v", name, res.Content[0])
		}
	}
	// Both servers were reached.
	seen := map[string]bool{}
	for _, name := range names {
		res, _ := m.Dispatch(ctx, name, map[string]any{})
		seen[res.Content[0].(mcp.TextContent).Text] = true
	}
	if !seen["from-a"] || !seen["from-b"] {
		t.Fatalf("only one server answered: %v", seen)
	}
}

func TestParentDir(t *testing.T) {
	cases := map[string]string{
		"/home/x/.sandrpod/mcp.json": "/home/x/.sandrpod",
		"mcp.json":                   ".",
		"./mcp.json":                 ".",
	}
	if runtime.GOOS == "windows" {
		// The separator is the platform's: filepath.Dir is the fix, and this
		// case is what a Windows agent actually passes.
		cases[`C:\Users\x\AppData\Roaming\sandrpod\mcp.json`] = `C:\Users\x\AppData\Roaming\sandrpod`
	}
	for in, want := range cases {
		if got := parentDir(in); got != want {
			t.Errorf("parentDir(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFilterResourceTemplates(t *testing.T) {
	mk := func(uri string) mcp.ResourceTemplate {
		tpl, err := uritemplate.New(uri)
		if err != nil {
			t.Fatal(err)
		}
		return mcp.ResourceTemplate{Name: uri, URITemplate: &mcp.URITemplate{Template: tpl}}
	}
	in := []mcp.ResourceTemplate{mk("doc://{s}/body"), mk("secret://{s}/raw")}
	got := filterResourceTemplates(in, &SandrpodOpts{ResourceDenylist: []string{"secret://{s}/raw"}})
	if len(got) != 1 || got[0].URITemplate.Raw() != "doc://{s}/body" {
		t.Fatalf("denylist did not drop the template: %+v", got)
	}
	got = filterResourceTemplates(in, &SandrpodOpts{ResourceAllowlist: []string{"doc://{s}/body"}})
	if len(got) != 1 || got[0].URITemplate.Raw() != "doc://{s}/body" {
		t.Fatalf("allowlist did not keep only the named template: %+v", got)
	}
	if got := filterResourceTemplates(in, nil); len(got) != 2 {
		t.Fatalf("no options must filter nothing: %+v", got)
	}
}

// A huge timeout used to overflow time.Duration into a negative value, which
// slipped past the cap.
func TestSandboxTools_ExecTimeoutCannotOverflow(t *testing.T) {
	ops := &fakeOps{}
	tools := SandboxTools(ops)
	callNative(t, tools, "exec", map[string]any{"command": "x", "timeout": 1e15})
	if got := ops.timeouts[len(ops.timeouts)-1]; got != execMaxTimeout {
		t.Fatalf("timeout = %s, want the cap %s", got, execMaxTimeout)
	}
}

// edit_file grew a file without limit; it now honours the write_file cap.
func TestSandboxTools_EditFileRefusesOversizeResult(t *testing.T) {
	ops := &fakeOps{files: map[string]string{"/w/a.txt": "small"}}
	tools := SandboxTools(ops)
	huge := strings.Repeat("x", writeFileMax+1)
	out, isErr := callNative(t, tools, "edit_file", map[string]any{
		"path": "/w/a.txt", "old_string": "small", "new_string": huge,
	})
	if !isErr || !strings.Contains(out, "limit") {
		t.Fatalf("oversize edit accepted: %v %q", isErr, out)
	}
	if ops.writes != 0 {
		t.Fatal("the oversized result was written")
	}
}

// Two servers with the same alias and the same template URI offer one thing.
// The advertised list names it once; a suffixed variant would describe a
// pattern no upstream can serve.
func TestAggregatedResourceTemplates_DuplicateAliasSameURIShownOnce(t *testing.T) {
	tpl, err := uritemplate.New("doc://{s}/body")
	if err != nil {
		t.Fatal(err)
	}
	mk := func() *fakeTransport {
		return &fakeTransport{
			tools:     []mcp.Tool{mkTool("t", "")},
			resources: []mcp.Resource{},
			templates: []mcp.ResourceTemplate{{Name: "doc", URITemplate: &mcp.URITemplate{Template: tpl}}},
		}
	}
	m := startManager(t,
		`{"mcpServers":{"a":{"command":"a-bin","sandrpod":{"alias":"dup"}},"b":{"command":"b-bin","sandrpod":{"alias":"dup"}}}}`,
		map[string]*fakeTransport{"a-bin": mk(), "b-bin": mk()})

	got := m.AggregatedResourceTemplates()
	if len(got) != 1 {
		t.Fatalf("advertised %d templates, want 1", len(got))
	}
	if raw := got[0].URITemplate.Raw(); strings.Contains(raw, "__from_") {
		t.Fatalf("a duplicate template was suffixed into an unroutable pattern: %q", raw)
	}
}
