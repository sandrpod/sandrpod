package mcpbridge

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// fakeOps is an in-memory SandboxOps that records what the tools asked for.
type fakeOps struct {
	files    map[string]string
	denied   map[string]bool
	commands []string
	timeouts []time.Duration
	writes   int
}

var errDenied = errors.New("access denied: test")

func (f *fakeOps) Exec(_ context.Context, command string, timeout time.Duration) (int, string, string, error) {
	f.commands = append(f.commands, command)
	f.timeouts = append(f.timeouts, timeout)
	if command == "fail" {
		return 2, "", "boom", nil
	}
	return 0, "out:" + command, "", nil
}

func (f *fakeOps) ReadFile(_ context.Context, path string, max int64) ([]byte, int64, error) {
	if f.denied[path] {
		return nil, 0, errDenied
	}
	s, ok := f.files[path]
	if !ok {
		return nil, 0, errors.New("no such file")
	}
	data := []byte(s)
	if int64(len(data)) > max {
		data = data[:max]
	}
	return data, int64(len(s)), nil
}

func (f *fakeOps) WriteFile(_ context.Context, path string, data []byte) error {
	if f.denied[path] {
		return errDenied
	}
	f.writes++
	f.files[path] = string(data)
	return nil
}

func callNative(t *testing.T, tools []server.ServerTool, name string, args map[string]any) (string, bool) {
	t.Helper()
	for _, st := range tools {
		if st.Tool.Name != name {
			continue
		}
		req := mcp.CallToolRequest{}
		req.Params.Name = name
		req.Params.Arguments = args
		res, err := st.Handler(context.Background(), req)
		if err != nil {
			t.Fatalf("%s: handler error %v", name, err)
		}
		var b strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(mcp.TextContent); ok {
				b.WriteString(tc.Text)
			}
		}
		return b.String(), res.IsError
	}
	t.Fatalf("no tool %q", name)
	return "", false
}

func TestSandboxTools_Names(t *testing.T) {
	if SandboxTools(nil) != nil {
		t.Fatal("nil ops must serve no tools")
	}
	var names []string
	for _, st := range SandboxTools(&fakeOps{}) {
		names = append(names, st.Tool.Name)
	}
	if got := strings.Join(names, ","); got != "exec,read_file,write_file,edit_file" {
		t.Fatalf("tools = %s", got)
	}
}

func TestSandboxTools_Exec(t *testing.T) {
	ops := &fakeOps{}
	tools := SandboxTools(ops)

	out, isErr := callNative(t, tools, "exec", map[string]any{"command": "ls"})
	if isErr || !strings.Contains(out, "exit_code: 0") || !strings.Contains(out, "out:ls") {
		t.Fatalf("exec ls: %v %q", isErr, out)
	}
	// A non-zero exit is a result the model reads, not a tool failure.
	out, isErr = callNative(t, tools, "exec", map[string]any{"command": "fail"})
	if isErr || !strings.Contains(out, "exit_code: 2") || !strings.Contains(out, "boom") {
		t.Fatalf("exec fail: %v %q", isErr, out)
	}
	callNative(t, tools, "exec", map[string]any{"command": "x", "timeout": 99999})
	if got := ops.timeouts[len(ops.timeouts)-1]; got != execMaxTimeout {
		t.Fatalf("timeout not capped: %s", got)
	}
	if ops.timeouts[0] != execDefaultTimeout {
		t.Fatalf("default timeout = %s", ops.timeouts[0])
	}
	if _, isErr := callNative(t, tools, "exec", map[string]any{"command": "  "}); !isErr {
		t.Fatal("blank command accepted")
	}
}

func TestSandboxTools_ExecOutputKeepsTail(t *testing.T) {
	long := strings.Repeat("a", execOutputMax) + "END"
	got := tail(long, execOutputMax)
	if !strings.HasSuffix(got, "END") || !strings.HasPrefix(got, "[3 bytes omitted]") {
		t.Fatalf("tail = %q...", got[:40])
	}
}

func TestSandboxTools_ReadFile(t *testing.T) {
	ops := &fakeOps{files: map[string]string{
		"a.txt":   "one\ntwo\nthree\nfour\n",
		"bin":     "PNG\x00\x01\x02",
		"secret":  "x",
		"big.txt": strings.Repeat("x\n", readFileMax),
	}, denied: map[string]bool{"secret": true}}
	tools := SandboxTools(ops)

	if out, _ := callNative(t, tools, "read_file", map[string]any{"path": "a.txt"}); out != "one\ntwo\nthree\nfour\n" {
		t.Fatalf("whole file: %q", out)
	}
	if out, _ := callNative(t, tools, "read_file", map[string]any{"path": "a.txt", "offset": 2, "limit": 2}); out != "two\nthree\n" {
		t.Fatalf("lines 2-3: %q", out)
	}
	if out, _ := callNative(t, tools, "read_file", map[string]any{"path": "a.txt", "offset": 9}); out != "" {
		t.Fatalf("past the end: %q", out)
	}
	if out, _ := callNative(t, tools, "read_file", map[string]any{"path": "bin"}); !strings.HasPrefix(out, "binary file, 6 bytes") {
		t.Fatalf("binary: %q", out)
	}
	// The gate's refusal reaches the model as a tool error with its reason.
	if out, isErr := callNative(t, tools, "read_file", map[string]any{"path": "secret"}); !isErr || !strings.Contains(out, "access denied") {
		t.Fatalf("denied read: %v %q", isErr, out)
	}
	out, _ := callNative(t, tools, "read_file", map[string]any{"path": "big.txt"})
	if len(out) > readOutputMax+300 || !strings.Contains(out, "only the first") || !strings.Contains(out, "output cut") {
		t.Fatalf("big file: %d bytes, tail %q", len(out), out[len(out)-200:])
	}
}

func TestSandboxTools_WriteFile(t *testing.T) {
	ops := &fakeOps{files: map[string]string{}, denied: map[string]bool{"/etc/x": true}}
	tools := SandboxTools(ops)
	if _, isErr := callNative(t, tools, "write_file", map[string]any{"path": "d/n.txt", "content": "hi"}); isErr || ops.files["d/n.txt"] != "hi" {
		t.Fatalf("write: %v %q", isErr, ops.files["d/n.txt"])
	}
	if _, isErr := callNative(t, tools, "write_file", map[string]any{"path": "d/n.txt", "content": ""}); isErr || ops.files["d/n.txt"] != "" {
		t.Fatal("empty content must truncate, not fail")
	}
	if _, isErr := callNative(t, tools, "write_file", map[string]any{"path": "d/n.txt"}); !isErr {
		t.Fatal("missing content accepted")
	}
	if _, isErr := callNative(t, tools, "write_file", map[string]any{"path": "/etc/x", "content": "y"}); !isErr {
		t.Fatal("denied write reported success")
	}
}

func TestSandboxTools_EditFile(t *testing.T) {
	ops := &fakeOps{files: map[string]string{
		"f.go":  "a := 1\nb := 1\nc := 2\n",
		"bin":   "\x00x",
		"ro.go": "keep",
	}, denied: map[string]bool{}}
	tools := SandboxTools(ops)
	edit := func(args map[string]any) (string, bool) { return callNative(t, tools, "edit_file", args) }

	if out, isErr := edit(map[string]any{"path": "f.go", "old_string": "c := 2", "new_string": "c := 3"}); isErr {
		t.Fatalf("unique edit: %q", out)
	}
	if ops.files["f.go"] != "a := 1\nb := 1\nc := 3\n" {
		t.Fatalf("after edit: %q", ops.files["f.go"])
	}

	writes := ops.writes
	if out, isErr := edit(map[string]any{"path": "f.go", "old_string": ":= 1", "new_string": ":= 9"}); !isErr || !strings.Contains(out, "matches 2 times") {
		t.Fatalf("ambiguous edit: %v %q", isErr, out)
	}
	if out, isErr := edit(map[string]any{"path": "f.go", "old_string": "zzz", "new_string": "y"}); !isErr || !strings.Contains(out, "not found") {
		t.Fatalf("missing old_string: %v %q", isErr, out)
	}
	if _, isErr := edit(map[string]any{"path": "f.go", "old_string": "", "new_string": "y"}); !isErr {
		t.Fatal("empty old_string accepted")
	}
	if _, isErr := edit(map[string]any{"path": "f.go", "old_string": "a", "new_string": "a"}); !isErr {
		t.Fatal("no-op edit accepted")
	}
	if _, isErr := edit(map[string]any{"path": "bin", "old_string": "x", "new_string": "y"}); !isErr {
		t.Fatal("binary edit accepted")
	}
	if ops.writes != writes {
		t.Fatal("a refused edit wrote the file")
	}

	if out, isErr := edit(map[string]any{"path": "f.go", "old_string": ":= 1", "new_string": ":= 9", "replace_all": true}); isErr || !strings.Contains(out, "replaced 2") {
		t.Fatalf("replace_all: %v %q", isErr, out)
	}
	if ops.files["f.go"] != "a := 9\nb := 9\nc := 3\n" {
		t.Fatalf("after replace_all: %q", ops.files["f.go"])
	}

	// The write is checked on its own: a file readable but not writable stays put.
	ro := &roOps{fakeOps: ops, ro: "ro.go"}
	if _, isErr := callNative(t, SandboxTools(ro), "edit_file", map[string]any{"path": "ro.go", "old_string": "keep", "new_string": "gone"}); !isErr || ops.files["ro.go"] != "keep" {
		t.Fatal("edit of a read-only file went through")
	}
}

// roOps lets one path be read but not written.
type roOps struct {
	*fakeOps
	ro string
}

func (r *roOps) WriteFile(ctx context.Context, path string, data []byte) error {
	if path == r.ro {
		return errDenied
	}
	return r.fakeOps.WriteFile(ctx, path, data)
}

func TestSelectLines(t *testing.T) {
	cases := []struct {
		text          string
		offset, limit int
		want          string
		total         int
	}{
		{"", 1, 0, "", 0},
		{"a\nb", 1, 0, "a\nb", 2},
		{"a\nb\n", 2, 0, "b\n", 2},
		{"a\nb\nc\n", 0, 1, "a\n", 3},
		{"a\nb\nc\n", 3, 5, "c\n", 3},
	}
	for _, c := range cases {
		got, total := selectLines(c.text, c.offset, c.limit)
		if got != c.want || total != c.total {
			t.Errorf("selectLines(%q,%d,%d) = %q,%d want %q,%d", c.text, c.offset, c.limit, got, total, c.want, c.total)
		}
	}
}

// Over the wire: /mcp lists the sandbox tools beside the desktop ones and a
// call reaches the ops; a handler built without them (mcp-gateway) lists none.
func TestNewHTTPHandler_ServesSandboxTools(t *testing.T) {
	mgr := NewManager(ManagerOptions{ConfigPath: filepath.Join(t.TempDir(), "mcp.json"), Logger: quietLogger()})
	ops := &fakeOps{}
	list := func(h http.Handler) ([]string, *client.Client, context.Context) {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		c, err := client.NewStreamableHttpClient(srv.URL + "/mcp")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		if err := c.Start(ctx); err != nil {
			t.Fatal(err)
		}
		ireq := mcp.InitializeRequest{}
		ireq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
		ireq.Params.ClientInfo = mcp.Implementation{Name: "t", Version: "1"}
		if _, err := c.Initialize(ctx, ireq); err != nil {
			t.Fatal(err)
		}
		res, err := c.ListTools(ctx, mcp.ListToolsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tl := range res.Tools {
			names = append(names, tl.Name)
		}
		return names, c, ctx
	}

	names, c, ctx := list(NewHTTPHandler(mgr, SandboxTools(ops)...))
	// mcp-go lists tools sorted by name, so check membership, not order.
	for _, want := range []string{"exec", "read_file", "write_file", "edit_file", "desktop_screenshot"} {
		if !slices.Contains(names, want) {
			t.Fatalf("tools = %v, missing %s", names, want)
		}
	}
	req := mcp.CallToolRequest{}
	req.Params.Name = "exec"
	req.Params.Arguments = map[string]any{"command": "uname"}
	if _, err := c.CallTool(ctx, req); err != nil || len(ops.commands) != 1 || ops.commands[0] != "uname" {
		t.Fatalf("exec over HTTP: %v, ops saw %v", err, ops.commands)
	}

	names, _, _ = list(NewHTTPHandler(mgr))
	if slices.Contains(names, "exec") {
		t.Fatalf("a handler without SandboxTools serves exec: %v", names)
	}
}
