package e2bcompat

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testDomain = "app.example.com"

// A sandbox hostname never reaches the control plane. A request there may be
// anonymous by design (a public port); when the port proxy declined it — an id
// that does not exist, a stopped sandbox — it used to fall through to
// /sandboxes with no identity, and an empty identity owned everything.
func TestSandboxHostNeverReachesControlPlane(t *testing.T) {
	sbs := newFakeSandboxes()
	sbs.created["sbx-victim"] = SandboxDetail{SandboxID: "sbx-victim", State: StateRunning}
	gw := Handler(Config{
		Domain:    testDomain,
		Auth:      func(k string) (string, bool, bool) { return "user1", false, k == "e2b_good" },
		Sandboxes: sbs,
		Envd:      newFakeEnvd(),
		PortProxy: func(http.ResponseWriter, *http.Request, string, int) bool { return false },
	})
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/sandboxes"},
		{http.MethodGet, "/v2/sandboxes"},
		{http.MethodGet, "/sandboxes/sbx-victim"},
		{http.MethodDelete, "/sandboxes/sbx-victim"},
		{http.MethodPost, "/sandboxes"},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(`{}`))
		r.Host = "3000-nosuchsandbox." + testDomain
		w := httptest.NewRecorder()
		gw.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Errorf("anonymous %s %s on a sandbox host: %d, want 404", c.method, c.path, w.Code)
		}
	}
	if _, ok := sbs.created["sbx-victim"]; !ok {
		t.Fatal("an anonymous request killed a sandbox")
	}
	if len(sbs.created) != 1 {
		t.Fatal("an anonymous request created a sandbox")
	}
}

// A key the host confines to one sandbox (an envd access token) reaches that
// sandbox's data plane and nothing else: not another sandbox, not the control
// plane.
func TestScopedKeyReachesOnlyItsSandbox(t *testing.T) {
	envd := newFakeEnvd()
	envd.files["/"] = nil // Stat("/") finds something
	gw := Handler(Config{
		Domain: testDomain,
		Authz: func(k string) (Identity, bool) {
			if k == "e2b_envd" {
				return Identity{Name: "alice", Sandbox: "sbx-1"}, true
			}
			return Identity{}, false
		},
		Sandboxes: newFakeSandboxes(),
		Envd:      envd,
	})
	do := func(host, method, path, body string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = host
		r.Header.Set("X-Access-Token", "e2b_envd")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		gw.ServeHTTP(w, r)
		return w.Code
	}
	stat := "/filesystem.Filesystem/Stat"
	if code := do("49983-sbx-2."+testDomain, http.MethodPost, stat, `{"path":"/"}`); code != http.StatusNotFound {
		t.Errorf("envd token on another sandbox: %d, want 404", code)
	}
	if code := do("49983-sbx-1."+testDomain, http.MethodPost, stat, `{"path":"/"}`); code == http.StatusNotFound || code == http.StatusUnauthorized {
		t.Errorf("envd token on its own sandbox: %d", code)
	}
	for _, p := range []string{"/sandboxes", "/v2/sandboxes"} {
		if code := do("api."+testDomain, http.MethodGet, p, ""); code != http.StatusUnauthorized {
			t.Errorf("envd token on the control plane %s: %d, want 401", p, code)
		}
	}
}

// A signed upload URL was signed for one path. The multipart filename used to
// choose the destination, so the URL could write any number of files anywhere.
func TestSignedUploadWritesOnlyItsPath(t *testing.T) {
	envd := newFakeEnvd()
	gw := Handler(Config{
		Domain:    testDomain,
		Auth:      func(string) (string, bool, bool) { return "", false, false },
		Sandboxes: newFakeSandboxes(),
		Envd:      envd,
		VerifyFileSignature: func(sandbox, path, op, _, sig string, _ int64) bool {
			return sandbox == "sbx-1" && path == "/home/user/upload.txt" && op == "write" && sig == "v1_ok"
		},
	})
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, name := range []string{"/root/.bashrc", "/etc/cron.d/x"} {
		fw, _ := mw.CreateFormFile("file", name)
		fw.Write([]byte("payload"))
	}
	mw.Close()
	r := httptest.NewRequest(http.MethodPost, "/files?path=/home/user/upload.txt&signature=v1_ok", &body)
	r.Host = "49983-sbx-1." + testDomain
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("signed upload: %d %s", w.Code, w.Body)
	}
	if len(envd.files) != 1 || string(envd.files["/home/user/upload.txt"]) != "payload" {
		t.Fatalf("files written: %v, want only /home/user/upload.txt", keys(envd.files))
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// The host's failed-authentication limit applies on the gateway: each 401 for
// a wrong key is reported, and a locked address is refused before its key is
// looked at.
func TestGatewayAuthFailureHooks(t *testing.T) {
	fails, isLocked := 0, false
	gw := Handler(Config{
		Domain:     testDomain,
		Auth:       func(k string) (string, bool, bool) { return "user1", false, k == "e2b_good" },
		Sandboxes:  newFakeSandboxes(),
		AuthLocked: func(*http.Request) bool { return isLocked },
		AuthFailed: func(*http.Request) { fails++ },
	})
	call := func(key string) int {
		r := httptest.NewRequest(http.MethodGet, "/sandboxes", nil)
		r.Host = "api." + testDomain
		r.Header.Set("X-API-KEY", key)
		w := httptest.NewRecorder()
		gw.ServeHTTP(w, r)
		return w.Code
	}
	if code := call("e2b_bad"); code != http.StatusUnauthorized || fails != 1 {
		t.Fatalf("wrong key: %d, fails=%d", code, fails)
	}
	if code := call("e2b_good"); code != http.StatusOK || fails != 1 {
		t.Fatalf("right key: %d, fails=%d", code, fails)
	}
	isLocked = true
	if code := call("e2b_good"); code != http.StatusTooManyRequests {
		t.Fatalf("locked address with the right key: %d, want 429", code)
	}
}
