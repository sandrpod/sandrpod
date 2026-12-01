package e2bcompat

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ---- API key ----

func TestAPIKey(t *testing.T) {
	if !IsE2BKey("e2b_0123456789abcdef") {
		t.Error("valid e2b key rejected")
	}
	if IsE2BKey("e2b_XYZ") || IsE2BKey("sk-123") || IsE2BKey("") {
		t.Error("invalid key accepted")
	}
	k, err := GenerateAPIKey()
	if err != nil || !IsE2BKey(k) {
		t.Fatalf("generated key invalid: %q %v", k, err)
	}
	if got := TokenFromKey("e2b_deadbeef"); got != "deadbeef" {
		t.Errorf("TokenFromKey = %q", got)
	}
}

// ---- fakes ----

type fakeSandboxes struct{ created map[string]SandboxDetail }

func newFakeSandboxes() *fakeSandboxes { return &fakeSandboxes{created: map[string]SandboxDetail{}} }

func (f *fakeSandboxes) CreateSandbox(ident string, admin bool, req NewSandbox) (SandboxDetail, error) {
	d := SandboxDetail{
		TemplateID: req.TemplateID, SandboxID: "sbx-" + fmt.Sprint(len(f.created)+1),
		EnvdVersion: DefaultEnvdVersion, State: StateRunning, CPUCount: 2, MemoryMB: 512,
		Metadata: req.Metadata,
	}
	f.created[d.SandboxID] = d
	return d, nil
}
func (f *fakeSandboxes) GetSandbox(_, id string) (SandboxDetail, bool) {
	d, ok := f.created[id]
	return d, ok
}
func (f *fakeSandboxes) ListSandboxes(_ string, _ map[string]string) []ListedSandbox {
	var out []ListedSandbox
	for _, d := range f.created {
		out = append(out, ListedSandbox{SandboxID: d.SandboxID, TemplateID: d.TemplateID, State: d.State, EnvdVersion: d.EnvdVersion})
	}
	return out
}
func (f *fakeSandboxes) KillSandbox(_, id string) bool {
	if _, ok := f.created[id]; !ok {
		return false
	}
	delete(f.created, id)
	return true
}
func (f *fakeSandboxes) SetTimeout(_, id string, _ int32) bool { _, ok := f.created[id]; return ok }
func (f *fakeSandboxes) PauseSandbox(_, id string) bool        { _, ok := f.created[id]; return ok }
func (f *fakeSandboxes) ResumeSandbox(_, id string, _ int32) (SandboxDetail, bool) {
	d, ok := f.created[id]
	return d, ok
}
func (f *fakeSandboxes) GetMetrics(_, id string) ([]SandboxMetric, bool) {
	_, ok := f.created[id]
	return []SandboxMetric{}, ok
}

type fakeEnvd struct{ files map[string][]byte }

func newFakeEnvd() *fakeEnvd { return &fakeEnvd{files: map[string][]byte{}} }

func (f *fakeEnvd) Stat(_, path string) (EntryInfo, error) {
	if _, ok := f.files[path]; !ok {
		return EntryInfo{}, NotFoundError{Msg: "no such file"}
	}
	return EntryInfo{Name: path, Path: path, Type: FileTypeFile, Size: int64(len(f.files[path]))}, nil
}
func (f *fakeEnvd) MakeDir(_, path string) (EntryInfo, error) {
	return EntryInfo{Name: path, Path: path, Type: FileTypeDirectory}, nil
}
func (f *fakeEnvd) Move(_, src, dst string) (EntryInfo, error) {
	f.files[dst] = f.files[src]
	delete(f.files, src)
	return EntryInfo{Name: dst, Path: dst, Type: FileTypeFile}, nil
}
func (f *fakeEnvd) ListDir(_, path string, _ uint32) ([]EntryInfo, error) {
	var out []EntryInfo
	for p := range f.files {
		if strings.HasPrefix(p, path) {
			out = append(out, EntryInfo{Name: p, Path: p, Type: FileTypeFile})
		}
	}
	return out, nil
}
func (f *fakeEnvd) Remove(_, path string) error { delete(f.files, path); return nil }
func (f *fakeEnvd) ReadFile(_, path string) ([]byte, error) {
	d, ok := f.files[path]
	if !ok {
		return nil, NotFoundError{}
	}
	return d, nil
}
func (f *fakeEnvd) WriteFile(_, path string, data []byte) (EntryInfo, error) {
	f.files[path] = data
	return EntryInfo{Name: path, Path: path, Type: FileTypeFile, Size: int64(len(data))}, nil
}
func (f *fakeEnvd) StartProcess(_ string, cfg ProcessConfig) (ProcResult, error) {
	return ProcResult{PID: 42, Stdout: []byte("hello from " + cfg.Cmd), ExitCode: 0}, nil
}

type fakeCode struct{ state map[string]int }

func (f *fakeCode) RunCode(_, ctx, code string) (CodeExecution, error) {
	// Minimal stateful stand-in: "inc" bumps a per-context counter, "get"
	// returns it, "boom" errors, anything else echoes to stdout.
	if f.state == nil {
		f.state = map[string]int{}
	}
	switch code {
	case "inc":
		f.state[ctx]++
		return CodeExecution{}, nil
	case "get":
		return CodeExecution{Text: fmt.Sprint(f.state[ctx])}, nil
	case "boom":
		return CodeExecution{Error: "Traceback...\nZeroDivisionError: division by zero"}, nil
	default:
		return CodeExecution{Stdout: code + "\n"}, nil
	}
}

func (f *fakeCode) CreateContext(_, language, cwd string) (CodeContext, error) {
	return CodeContext{ID: "ctx1", Language: language, Cwd: cwd}, nil
}
func (f *fakeCode) ListContexts(_ string) ([]CodeContext, error) {
	return []CodeContext{{ID: "ctx1", Language: "python"}}, nil
}
func (f *fakeCode) RemoveContext(_, _ string) error  { return nil }
func (f *fakeCode) RestartContext(_, _ string) error { return nil }

func testGateway() http.Handler {
	return Handler(Config{
		Auth:      func(k string) (string, bool, bool) { return "user1", false, IsE2BKey(k) },
		Sandboxes: newFakeSandboxes(),
		Envd:      newFakeEnvd(),
		Code:      &fakeCode{},
	})
}

func do(t *testing.T, h http.Handler, method, path string, body any, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("X-API-KEY", "e2b_"+strings.Repeat("a", 40))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// ---- control plane ----

func TestControlPlane_Lifecycle(t *testing.T) {
	h := testGateway()

	// Unauthenticated → 401.
	req := httptest.NewRequest("GET", "/sandboxes", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key: want 401, got %d", rec.Code)
	}

	// Create.
	rec = do(t, h, "POST", "/sandboxes", NewSandbox{TemplateID: "base", Timeout: 60}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d: %s", rec.Code, rec.Body)
	}
	var sb Sandbox
	json.Unmarshal(rec.Body.Bytes(), &sb)
	if sb.SandboxID == "" || sb.TemplateID != "base" || sb.EnvdVersion == "" {
		t.Fatalf("create response missing fields: %+v", sb)
	}

	// Get.
	rec = do(t, h, "GET", "/sandboxes/"+sb.SandboxID, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("get: %d", rec.Code)
	}
	var detail SandboxDetail
	json.Unmarshal(rec.Body.Bytes(), &detail)
	if detail.SandboxID != sb.SandboxID || detail.State != StateRunning {
		t.Errorf("get detail wrong: %+v", detail)
	}

	// List.
	rec = do(t, h, "GET", "/sandboxes", nil, nil)
	var list []ListedSandbox
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 1 {
		t.Errorf("list: want 1, got %d", len(list))
	}

	// Set timeout → 204.
	rec = do(t, h, "POST", "/sandboxes/"+sb.SandboxID+"/timeout", SetTimeoutRequest{Timeout: 30}, nil)
	if rec.Code != http.StatusNoContent {
		t.Errorf("timeout: want 204, got %d", rec.Code)
	}

	// Kill → 204, then get → 404.
	rec = do(t, h, "DELETE", "/sandboxes/"+sb.SandboxID, nil, nil)
	if rec.Code != http.StatusNoContent {
		t.Errorf("kill: want 204, got %d", rec.Code)
	}
	rec = do(t, h, "GET", "/sandboxes/"+sb.SandboxID, nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("get after kill: want 404, got %d", rec.Code)
	}
}

// ---- envd filesystem + files ----

func TestEnvd_FilesystemAndFiles(t *testing.T) {
	h := testGateway()
	sid := map[string]string{"X-Sandbox-ID": "sbx-1"}

	// Write file (HTTP).
	req := httptest.NewRequest("POST", "/files?path=/tmp/a.txt", bytes.NewReader([]byte("data123")))
	req.Header.Set("X-API-KEY", "e2b_"+strings.Repeat("a", 40))
	req.Header.Set("X-Sandbox-ID", "sbx-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("write file: %d %s", rec.Code, rec.Body)
	}

	// Read file back.
	req = httptest.NewRequest("GET", "/files?path=/tmp/a.txt", nil)
	req.Header.Set("X-API-KEY", "e2b_"+strings.Repeat("a", 40))
	req.Header.Set("X-Sandbox-ID", "sbx-1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "data123" {
		t.Fatalf("read file: %d %q", rec.Code, rec.Body.String())
	}

	// Stat via connect.
	rec = do(t, h, "POST", "/filesystem.Filesystem/Stat", statReq{Path: "/tmp/a.txt"}, sid)
	if rec.Code != 200 {
		t.Fatalf("stat: %d %s", rec.Code, rec.Body)
	}
	var sr statResp
	json.Unmarshal(rec.Body.Bytes(), &sr)
	if sr.Entry.Type != FileTypeFile || sr.Entry.Size != 7 {
		t.Errorf("stat entry wrong: %+v", sr.Entry)
	}

	// Stat missing → connect not_found.
	rec = do(t, h, "POST", "/filesystem.Filesystem/Stat", statReq{Path: "/nope"}, sid)
	if rec.Code != http.StatusNotFound {
		t.Errorf("stat missing: want 404, got %d", rec.Code)
	}
	var cerr map[string]string
	json.Unmarshal(rec.Body.Bytes(), &cerr)
	if cerr["code"] != "not_found" {
		t.Errorf("connect error code = %q", cerr["code"])
	}

	// ListDir.
	rec = do(t, h, "POST", "/filesystem.Filesystem/ListDir", listDirReq{Path: "/tmp", Depth: 1}, sid)
	var ld listDirResp
	json.Unmarshal(rec.Body.Bytes(), &ld)
	if len(ld.Entries) != 1 {
		t.Errorf("listdir: %+v", ld.Entries)
	}

	// Remove.
	rec = do(t, h, "POST", "/filesystem.Filesystem/Remove", removeReq{Path: "/tmp/a.txt"}, sid)
	if rec.Code != 200 {
		t.Errorf("remove: %d", rec.Code)
	}
}

// ---- envd process Start (connect server-stream) ----

func TestEnvd_ProcessStartStream(t *testing.T) {
	h := testGateway()
	rec := do(t, h, "POST", "/process.Process/Start",
		startReq{Process: ProcessConfig{Cmd: "echo"}},
		map[string]string{"X-Sandbox-ID": "sbx-1"})
	if rec.Code != 200 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/connect+json" {
		t.Errorf("content-type = %q", ct)
	}
	frames := parseConnectFrames(t, rec.Body.Bytes())
	if len(frames) < 3 {
		t.Fatalf("want >=3 frames (start,data,end + eos), got %d: %v", len(frames), frames)
	}
	// The command must actually reach the backend: a decoder that silently
	// returns an empty ProcessConfig still produces a valid-looking stream.
	// stdout travels base64-encoded; "hello from echo" is aGVsbG8gZnJvbSBlY2hv.
	if raw, _ := json.Marshal(frames); !strings.Contains(string(raw), "aGVsbG8gZnJvbSBlY2hv") {
		t.Fatalf("the start request was not decoded: %s", raw)
	}
	// First frame is a start event with a pid.
	if _, ok := frames[0]["event"].(map[string]any)["start"]; !ok {
		t.Errorf("first frame not a start event: %v", frames[0])
	}
	// The last non-eos frame must be an end event with exitCode 0.
	last := frames[len(frames)-1]
	end, _ := last["event"].(map[string]any)["end"].(map[string]any)
	if end == nil || end["exitCode"].(float64) != 0 {
		t.Errorf("missing/invalid end event: %v", last)
	}
}

// ---- code interpreter (run_code) ----

func TestCodeInterpreter_RunCode(t *testing.T) {
	h := testGateway()
	sid := map[string]string{"X-Sandbox-ID": "sbx-1"}

	// Stateful: inc twice, then get → "2" as a result message.
	do(t, h, "POST", "/execute", map[string]string{"code": "inc", "context_id": "c"}, sid)
	do(t, h, "POST", "/execute", map[string]string{"code": "inc", "context_id": "c"}, sid)
	rec := do(t, h, "POST", "/execute", map[string]string{"code": "get", "context_id": "c"}, sid)
	if rec.Code != 200 {
		t.Fatalf("run_code: %d %s", rec.Code, rec.Body)
	}
	msgs := parseNDJSON(t, rec.Body.Bytes())
	var gotResult bool
	for _, m := range msgs {
		if m["type"] == "result" && m["text"] == "2" && m["is_main_result"] == true {
			gotResult = true
		}
	}
	if !gotResult {
		t.Errorf("expected result text=2, got %v", msgs)
	}
	if msgs[len(msgs)-1]["type"] != "end_of_execution" {
		t.Errorf("stream must end with end_of_execution: %v", msgs[len(msgs)-1])
	}

	// Error path → an error message, no result.
	rec = do(t, h, "POST", "/execute", map[string]string{"code": "boom"}, sid)
	msgs = parseNDJSON(t, rec.Body.Bytes())
	var gotErr bool
	for _, m := range msgs {
		if m["type"] == "error" && m["value"] == "ZeroDivisionError: division by zero" {
			gotErr = true
		}
	}
	if !gotErr {
		t.Errorf("expected error message with the exception summary, got %v", msgs)
	}
}

func parseNDJSON(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad ndjson line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// parseConnectFrames decodes the 5-byte-prefixed connect stream, skipping the
// terminal end-of-stream frame (flag 0x02).
func parseConnectFrames(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for len(b) >= 5 {
		flag := b[0]
		n := binary.BigEndian.Uint32(b[1:5])
		payload := b[5 : 5+n]
		b = b[5+n:]
		if flag&0x02 != 0 {
			break // end-of-stream
		}
		var m map[string]any
		if err := json.Unmarshal(payload, &m); err != nil {
			t.Fatalf("bad frame json: %v", err)
		}
		out = append(out, m)
	}
	return out
}

// ---- auth: code-interpreter debug relaxation ----

// TestCodePathAuthRelaxation locks in the gateway rule that lets the E2B
// code-interpreter (which talks to the local Jupyter kernel *without* any
// X-API-KEY/token under E2B_DEBUG=true) reach the code handler in path/debug
// mode, while every other path — and production domain mode — stays strict.
func TestCodePathAuthRelaxation(t *testing.T) {
	newGW := func(domain string) http.Handler {
		return Handler(Config{
			Domain:    domain,
			Auth:      func(k string) (string, bool, bool) { return "user1", false, IsE2BKey(k) },
			Sandboxes: newFakeSandboxes(),
			Envd:      newFakeEnvd(),
			Code:      &fakeCode{},
		})
	}
	post := func(h http.Handler, path, key string) int {
		body, _ := json.Marshal(map[string]string{"code": "echo"})
		req := httptest.NewRequest("POST", path, bytes.NewReader(body))
		req.RemoteAddr = "127.0.0.1:50000" // an E2B_DEBUG client is local
		if key != "" {
			req.Header.Set("X-API-KEY", key)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	debug := newGW("")
	// The tolerance is for a local debug client only: the debug listeners
	// bind every interface.
	remote := httptest.NewRequest("POST", "/execute", strings.NewReader(`{"code":"echo"}`))
	remoteRec := httptest.NewRecorder()
	debug.ServeHTTP(remoteRec, remote)
	if remoteRec.Code != http.StatusUnauthorized {
		t.Errorf("/execute no-key from a remote address (debug): want 401, got %d", remoteRec.Code)
	}
	// Code path, no credential, debug mode → must NOT 401 (reaches handler).
	if code := post(debug, "/execute", ""); code == http.StatusUnauthorized {
		t.Errorf("/execute no-key (debug): want non-401, got 401")
	}
	// A *present but invalid* key is still rejected — the relaxation is only
	// for the no-credential case the SDK actually produces.
	if code := post(debug, "/execute", "not-an-e2b-key"); code != http.StatusUnauthorized {
		t.Errorf("/execute bad key (debug): want 401, got %d", code)
	}
	// Non-code paths keep requiring auth.
	if code := post(debug, "/sandboxes", ""); code != http.StatusUnauthorized {
		t.Errorf("/sandboxes no-key (debug): want 401, got %d", code)
	}
	// Production domain mode never relaxes (the SDK sends the envd token there).
	if code := post(newGW("app.example.com"), "/execute", ""); code != http.StatusUnauthorized {
		t.Errorf("/execute no-key (domain): want 401, got %d", code)
	}
}

// TestPortProxy_GenericPortRouting locks in the generic in-sandbox-service route:
// <port>-<id>.<domain>/<path> for a non-envd, non-code port (e.g. the MCP gateway
// on :50005) must invoke the PortProxy hook with the parsed sandbox + port, while
// the code port and envd paths keep their existing handlers.
func TestPortProxy_GenericPortRouting(t *testing.T) {
	var gotSandbox, gotPath string
	var gotPort int
	gw := Handler(Config{
		Domain:    "app.example.com",
		Auth:      func(k string) (string, bool, bool) { return "user1", false, IsE2BKey(k) },
		Sandboxes: newFakeSandboxes(),
		Envd:      newFakeEnvd(),
		Code:      &fakeCode{},
		PortProxy: func(w http.ResponseWriter, r *http.Request, sandbox string, port int) bool {
			gotSandbox, gotPort, gotPath = sandbox, port, r.URL.Path
			w.WriteHeader(http.StatusTeapot) // sentinel: PortProxy handled it
			return true
		},
	})
	key := "e2b_" + strings.Repeat("a", 40)
	call := func(host, path string) int {
		req := httptest.NewRequest("POST", "http://"+host+path, nil)
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		return rec.Code
	}

	// Generic port 50005 + /mcp → PortProxy handles it.
	if code := call("50005-sbx1.app.example.com", "/mcp"); code != http.StatusTeapot {
		t.Fatalf("50005 /mcp: want PortProxy sentinel 418, got %d", code)
	}
	if gotSandbox != "sbx1" || gotPort != 50005 || gotPath != "/mcp" {
		t.Fatalf("PortProxy args wrong: sandbox=%q port=%d path=%q", gotSandbox, gotPort, gotPath)
	}

	// Code port (49999) with a non-code path must NOT be treated as a port proxy.
	gotSandbox, gotPort, gotPath = "", 0, ""
	if code := call("49999-sbx1.app.example.com", "/mcp"); code == http.StatusTeapot {
		t.Errorf("code port /mcp should not hit PortProxy")
	}
	if gotPort != 0 {
		t.Errorf("code port must not invoke PortProxy, got port=%d", gotPort)
	}

	// An envd path on a generic port goes to envd, not the port proxy.
	gotSandbox, gotPort, gotPath = "", 0, ""
	if code := call("50005-sbx1.app.example.com", "/files"); code == http.StatusTeapot {
		t.Errorf("envd path should not hit PortProxy")
	}
}

// TestDataPlane_OwnershipEnforced guards the cross-tenant IDOR fix: the data
// plane derives its target sandbox from a caller-controlled header/Host, so a
// caller authenticated as one identity must NOT reach a sandbox owned by
// another. Covers all three data-plane branches (envd, code-interpreter, and
// the generic port proxy) plus the owner-allowed control.
func TestDataPlane_OwnershipEnforced(t *testing.T) {
	// user1 owns sbx1; "victim" belongs to someone else.
	owners := map[string]string{"sbx1": "user1", "victim": "user2"}
	portHit := false
	gw := Handler(Config{
		Domain:    "app.example.com",
		Auth:      func(k string) (string, bool, bool) { return "user1", false, IsE2BKey(k) },
		Authorize: func(ident, sandbox string) bool { return owners[sandbox] == ident },
		Sandboxes: newFakeSandboxes(),
		Envd:      newFakeEnvd(),
		Code:      &fakeCode{},
		PortProxy: func(w http.ResponseWriter, _ *http.Request, _ string, _ int) bool {
			portHit = true
			w.WriteHeader(http.StatusTeapot)
			return true
		},
	})
	key := "e2b_" + strings.Repeat("a", 40)
	call := func(host, method, path string) int {
		req := httptest.NewRequest(method, "http://"+host+path, nil)
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		return rec.Code
	}

	// Cross-tenant: every data-plane branch must 404 before touching the backend.
	if code := call("49982-victim.app.example.com", "GET", "/files"); code != http.StatusNotFound {
		t.Errorf("cross-tenant envd: got %d, want 404", code)
	}
	if code := call("49999-victim.app.example.com", "POST", "/execute"); code != http.StatusNotFound {
		t.Errorf("cross-tenant code: got %d, want 404", code)
	}
	if code := call("50005-victim.app.example.com", "POST", "/mcp"); code != http.StatusNotFound {
		t.Errorf("cross-tenant port proxy: got %d, want 404", code)
	}
	if portHit {
		t.Error("PortProxy was invoked for a sandbox the caller does not own")
	}

	// Owner is still allowed through to the port proxy (sentinel 418).
	if code := call("50005-sbx1.app.example.com", "POST", "/mcp"); code != http.StatusTeapot {
		t.Errorf("owner port proxy wrongly denied: got %d, want 418", code)
	}
}

// TestEnvdHealth locks in Sandbox.is_running(): the SDK probes GET /health on
// the envd host and treats 502 as "not running", anything else as running.
// The bug this guards against is subtle — /health is not an envd RPC path, so
// it used to fall through to the generic port proxy, which dials
// 127.0.0.1:49983 inside the container, finds nothing there and returns 502.
// A perfectly healthy sandbox reported is_running() == False, and only in
// domain mode: the debug/path-mode tests never route through that host.
func TestEnvdHealth(t *testing.T) {
	const domain = "example.com"
	envd := newFakeEnvd()
	envd.files["/"] = []byte{} // Stat("/") succeeds → sandbox reachable

	newGW := func(authorize func(string, string) bool, e EnvdBackend) http.Handler {
		return Handler(Config{
			Domain:    domain,
			Auth:      func(k string) (string, bool, bool) { return "user1", false, IsE2BKey(k) },
			Authorize: authorize,
			Sandboxes: newFakeSandboxes(),
			Envd:      e,
			Code:      &fakeCode{},
		})
	}
	get := func(h http.Handler, host string) int {
		req := httptest.NewRequest("GET", "/health", nil)
		req.Host = host
		req.Header.Set("X-Access-Token", "e2b_"+strings.Repeat("a", 40))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	envdHost := "49983-sb1." + domain
	allow := func(string, string) bool { return true }
	deny := func(string, string) bool { return false }

	// Reachable sandbox → 200, so is_running() reports True.
	if code := get(newGW(allow, envd), envdHost); code != http.StatusOK {
		t.Errorf("healthy sandbox: want 200, got %d", code)
	}
	// Someone else's (or a killed) sandbox → 502, the SDK's "not running".
	if code := get(newGW(deny, envd), envdHost); code != http.StatusBadGateway {
		t.Errorf("unauthorized sandbox: want 502, got %d", code)
	}
	// Alive record but the tunnel is dead → also 502.
	if code := get(newGW(allow, newFakeEnvd()), envdHost); code != http.StatusBadGateway {
		t.Errorf("unreachable sandbox: want 502, got %d", code)
	}
	// Killed sandbox: its per-sandbox envd token dies with it, so the SDK's
	// probe now fails auth. That must still read as 502, not 401 — a 401 makes
	// is_running() raise instead of returning False.
	req := httptest.NewRequest("GET", "/health", nil)
	req.Host = envdHost // no X-Access-Token at all
	rec := httptest.NewRecorder()
	newGW(allow, envd).ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("dead credential: want 502, got %d", rec.Code)
	}

	// api.<domain>/health stays the control plane's own 200 probe, not envd's.
	if code := get(newGW(deny, newFakeEnvd()), "api."+domain); code != http.StatusOK {
		t.Errorf("control-plane health: want 200, got %d", code)
	}
}

// TestCodeContextsHostScoped locks in the /contexts tolerance. The
// code-interpreter SDK sends X-Access-Token on /execute but nothing at all on
// /contexts, so a strict gate makes create/list/restart/remove unusable against
// the unmodified SDK. The tolerance must stay pinned to what E2B itself relies
// on — the unguessable <codePort>-<sandboxID>.<domain> hostname — and must not
// widen into a way to reach a sandbox named by a caller-supplied header.
func TestCodeContextsHostScoped(t *testing.T) {
	const domain = "example.com"
	gw := Handler(Config{
		Domain:    domain,
		Auth:      func(k string) (string, bool, bool) { return "user1", false, IsE2BKey(k) },
		Authorize: func(string, string) bool { return false }, // nobody "owns" it
		Sandboxes: newFakeSandboxes(),
		Envd:      newFakeEnvd(),
		Code:      &fakeCode{},
	})
	get := func(host, path string, hdr map[string]string) int {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = host
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		return rec.Code
	}
	codeHost := fmt.Sprintf("%d-sb1.%s", DefaultCodeInterpreterPort, domain)

	// The exact shape the SDK sends: code port host, /contexts, no credential.
	if code := get(codeHost, "/contexts", nil); code == http.StatusUnauthorized {
		t.Errorf("/contexts on the code host: want non-401, got 401")
	}
	// Same path, but the sandbox named only by a header — that identifier is
	// caller-controlled, so it must NOT buy anonymous access.
	if code := get("api."+domain, "/contexts",
		map[string]string{"E2b-Sandbox-Id": "sb1"}); code != http.StatusUnauthorized {
		t.Errorf("/contexts via header only: want 401, got %d", code)
	}
	// The tolerance is for /contexts alone: envd RPCs on the same host stay shut.
	if code := get(codeHost, "/files", nil); code != http.StatusUnauthorized {
		t.Errorf("/files unauthenticated: want 401, got %d", code)
	}
	// And it does not extend to the non-code envd port.
	if code := get("49983-sb1."+domain, "/contexts", nil); code != http.StatusUnauthorized {
		t.Errorf("/contexts on the envd port: want 401, got %d", code)
	}
}

// TestPublicSandboxPorts pins the get_host(port) capability model: an in-sandbox
// service is fetchable with no credential (a browser cannot send one), while the
// envd RPC surface on the same domain still is not. PrivateSandboxPorts turns
// the first half off without touching the second.
func TestPublicSandboxPorts(t *testing.T) {
	const domain = "example.com"
	newGW := func(private bool) http.Handler {
		return Handler(Config{
			Domain:              domain,
			Auth:                func(k string) (string, bool, bool) { return "user1", false, IsE2BKey(k) },
			Sandboxes:           newFakeSandboxes(),
			Envd:                newFakeEnvd(),
			Code:                &fakeCode{},
			PrivateSandboxPorts: private,
			PortProxy: func(w http.ResponseWriter, _ *http.Request, _ string, _ int) bool {
				w.WriteHeader(http.StatusOK)
				return true
			},
		})
	}
	get := func(h http.Handler, host, path string) int {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	userPort := "8000-sb1." + domain

	// Default: a plain fetch of the user's dev server works, like E2B.
	if code := get(newGW(false), userPort, "/index.html"); code != http.StatusOK {
		t.Errorf("public port, no key: want 200, got %d", code)
	}
	// The envd RPC surface is NOT part of that — it stays authenticated even
	// though it lives on the same wildcard domain.
	if code := get(newGW(false), "49983-sb1."+domain, "/files"); code != http.StatusUnauthorized {
		t.Errorf("envd /files, no key: want 401, got %d", code)
	}
	// A service's own bearer token is not an API key. It must reach the proxy,
	// not turn into a 401 before the in-sandbox server (the E2B MCP gateway
	// sends its GATEWAY_ACCESS_TOKEN this way).
	req := httptest.NewRequest("GET", "/index.html", nil)
	req.Host = userPort
	req.Header.Set("Authorization", "Bearer in-sandbox-service-token")
	rec := httptest.NewRecorder()
	newGW(false).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("public port with a service bearer: want 200, got %d", rec.Code)
	}
	// Opting in flips only the first case back to requiring a key.
	if code := get(newGW(true), userPort, "/index.html"); code != http.StatusUnauthorized {
		t.Errorf("private ports, no key: want 401, got %d", code)
	}
}

// TestAnonymousPublicPortThrottle pins the abuse control on credential-less
// public ports: the gateway consults the host's per-IP limiter only for
// anonymous traffic, and an authenticated request is not charged to it.
func TestAnonymousPublicPortThrottle(t *testing.T) {
	const domain = "example.com"
	throttled := 0
	gw := Handler(Config{
		Domain:    domain,
		Auth:      func(k string) (string, bool, bool) { return "user1", false, IsE2BKey(k) },
		Sandboxes: newFakeSandboxes(),
		Envd:      newFakeEnvd(),
		Code:      &fakeCode{},
		AnonymousThrottle: func(_ *http.Request, sandbox string) bool {
			throttled++
			return sandbox == "sb1" && throttled == 1
		},
		PortProxy: func(w http.ResponseWriter, _ *http.Request, _ string, _ int) bool {
			w.WriteHeader(http.StatusOK)
			return true
		},
	})
	do := func(headers map[string]string) int {
		req := httptest.NewRequest("GET", "/index.html", nil)
		req.Host = "8000-sb1." + domain
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := do(nil); code != http.StatusOK {
		t.Fatalf("first anonymous request: want 200, got %d", code)
	}
	if code := do(nil); code != http.StatusTooManyRequests {
		t.Fatalf("second anonymous request: want 429, got %d", code)
	}
	// A valid API key authenticates the request before the anonymous path, so
	// the limiter must not see it (or be able to break it).
	before := throttled
	if code := do(map[string]string{"X-API-KEY": "e2b_0123456789abcdef"}); code != http.StatusOK {
		t.Fatalf("authenticated request: want 200, got %d", code)
	}
	if throttled != before {
		t.Fatalf("authenticated request consulted the anonymous limiter")
	}
}

// quotaSandboxes records the admin bit it was handed and can refuse.
type quotaSandboxes struct {
	*fakeSandboxes
	refuse   bool
	gotAdmin bool
	calls    int
}

func (q *quotaSandboxes) CreateSandbox(ident string, admin bool, req NewSandbox) (SandboxDetail, error) {
	q.calls++
	q.gotAdmin = admin
	if q.refuse {
		return SandboxDetail{}, fmt.Errorf("%w (2)", ErrQuotaExceeded)
	}
	return q.fakeSandboxes.CreateSandbox(ident, admin, req)
}

// A backend at its per-owner limit must be distinguishable from a broken one:
// 500 makes an SDK look like the server fell over, and E2B clients treat 429 as
// backpressure.
func TestCreateSandbox_QuotaRefusalIs429(t *testing.T) {
	backend := &quotaSandboxes{fakeSandboxes: newFakeSandboxes(), refuse: true}
	gw := Handler(Config{
		Domain:    "app.example.com",
		Auth:      func(k string) (string, bool, bool) { return "user1", false, IsE2BKey(k) },
		Sandboxes: backend,
		Envd:      newFakeEnvd(),
	})
	req := httptest.NewRequest("POST", "http://api.app.example.com/sandboxes", strings.NewReader("{}"))
	req.Host = "api.app.example.com"
	req.Header.Set("Authorization", "Bearer e2b_"+strings.Repeat("a", 40))
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("quota refusal answered %d, want 429", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "quota") {
		t.Errorf("body %q does not say why", rec.Body.String())
	}
}

// The admin bit has to survive the trip from Auth to the backend, or the
// backend cannot honour the documented admin exemption.
func TestCreateSandbox_AdminBitReachesBackend(t *testing.T) {
	for _, admin := range []bool{true, false} {
		backend := &quotaSandboxes{fakeSandboxes: newFakeSandboxes()}
		gw := Handler(Config{
			Domain:    "app.example.com",
			Auth:      func(k string) (string, bool, bool) { return "user1", admin, IsE2BKey(k) },
			Sandboxes: backend,
			Envd:      newFakeEnvd(),
		})
		req := httptest.NewRequest("POST", "http://api.app.example.com/sandboxes", strings.NewReader("{}"))
		req.Host = "api.app.example.com"
		req.Header.Set("Authorization", "Bearer e2b_"+strings.Repeat("a", 40))
		gw.ServeHTTP(httptest.NewRecorder(), req)

		if backend.calls != 1 {
			t.Fatalf("admin=%v: backend called %d times", admin, backend.calls)
		}
		if backend.gotAdmin != admin {
			t.Errorf("Auth reported admin=%v but the backend was told %v", admin, backend.gotAdmin)
		}
	}
}

// A limiter installed only on the host's native middleware never sees E2B
// traffic — e2bHostRouter dispatches here first. The hook must therefore run on
// this surface, answer 429, and exempt the identities the host says to exempt.
func TestThrottle_RejectsWith429AndCarriesIdentity(t *testing.T) {
	var gotIdent string
	var gotAdmin, allow bool
	backend := newFakeSandboxes()
	gw := Handler(Config{
		Domain:    "app.example.com",
		Auth:      func(k string) (string, bool, bool) { return "user1", gotAdmin, IsE2BKey(k) },
		Throttle:  func(id string, admin bool) bool { gotIdent = id; return allow },
		Sandboxes: backend,
		Envd:      newFakeEnvd(),
	})
	call := func() int {
		req := httptest.NewRequest("POST", "http://api.app.example.com/sandboxes", strings.NewReader("{}"))
		req.Host = "api.app.example.com"
		req.Header.Set("Authorization", "Bearer e2b_"+strings.Repeat("a", 40))
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		return rec.Code
	}

	allow = false
	if code := call(); code != http.StatusTooManyRequests {
		t.Errorf("throttled request answered %d, want 429", code)
	}
	if gotIdent != "user1" {
		t.Errorf("throttle saw identity %q, want user1", gotIdent)
	}
	if n := len(backend.created); n != 0 {
		t.Errorf("throttled request still created %d sandbox(es)", n)
	}

	allow = true
	if code := call(); code != http.StatusCreated {
		t.Errorf("allowed request answered %d, want 201", code)
	}
}

// Signed download_url/upload_url must work without X-Access-Token: a browser
// or curl fetching the URL cannot send one. The signature is verified against
// the sandbox's envd token by the host callback.
func TestSignedFileURLIsAnonymous(t *testing.T) {
	const domain = "example.com"
	env := newFakeEnvd()
	env.files["/tmp/a.txt"] = []byte("signed-ok")
	gw := Handler(Config{
		Domain: domain,
		Auth:   func(string) (string, bool, bool) { return "", false, false },
		Envd:   env,
		VerifyFileSignature: func(sandbox, path, operation, user, signature string, expiration int64) bool {
			return sandbox == "sb1" && path == "/tmp/a.txt" && operation == "read" &&
				user == "" && signature == "v1_good" && expiration == 0
		},
	})
	get := func(sig string) int {
		req := httptest.NewRequest("GET", "/files?path=%2Ftmp%2Fa.txt&signature="+sig, nil)
		req.Host = "49983-sb1." + domain
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := get("v1_good"); code != http.StatusOK {
		t.Fatalf("valid signature: want 200, got %d", code)
	}
	if code := get("v1_bad"); code != http.StatusUnauthorized {
		t.Fatalf("bad signature: want 401, got %d", code)
	}
}

// The current SDK's Sandbox.connect calls POST /v2/sandboxes/{id}/connect.
// The version prefix used to be left on the path, so the control plane saw
// sandbox "v2" with an unknown action and answered 405.
func TestControlPlaneV2Connect(t *testing.T) {
	box := newFakeSandboxes()
	box.created["sb1"] = SandboxDetail{SandboxID: "sb1", State: StateRunning}
	gw := Handler(Config{
		Domain:    "example.com",
		Auth:      func(k string) (string, bool, bool) { return "user1", false, IsE2BKey(k) },
		Sandboxes: box,
	})
	req := httptest.NewRequest("POST", "/v2/sandboxes/sb1/connect", strings.NewReader("{}"))
	req.Host = "api.example.com"
	req.Header.Set("X-API-KEY", "e2b_"+strings.Repeat("a", 40))
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("v2 connect: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"sandboxID":"sb1"`) {
		t.Fatalf("v2 connect body: %s", rec.Body.String())
	}
}

func TestNewSandboxNetworkAcceptsSDKCamelCase(t *testing.T) {
	var req NewSandbox
	if err := json.Unmarshal([]byte(`{"network":{"allowOut":["example.com"],"denyOut":["bad.example"]}}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.Network == nil || len(req.Network.AllowOut) != 1 || req.Network.AllowOut[0] != "example.com" {
		t.Fatalf("camelCase allowOut was not decoded: %+v", req.Network)
	}
	if len(req.Network.DenyOut) != 1 || req.Network.DenyOut[0] != "bad.example" {
		t.Fatalf("camelCase denyOut was not decoded: %+v", req.Network)
	}

	var snake NewSandbox
	if err := json.Unmarshal([]byte(`{"network":{"allow_out":["example.org"]}}`), &snake); err != nil {
		t.Fatal(err)
	}
	if snake.Network == nil || len(snake.Network.AllowOut) != 1 || snake.Network.AllowOut[0] != "example.org" {
		t.Fatalf("snake_case allow_out broke: %+v", snake.Network)
	}
}
