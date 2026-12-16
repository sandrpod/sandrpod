// Copyright 2026 SandrPod Contributors
// Wires the E2B-compatible gateway (pkg/e2bcompat) into the SandrPod server:
// implements its SandboxBackend over the scheduler/store and its EnvdBackend by
// proxying filesystem/process ops to the sandbox's toolbox over the tunnel.
//
// Activated by SANDRPOD_E2B_DOMAIN. When set, requests whose Host matches the
// E2B hostnames (api.<domain> and <port>-<sandboxID>.<domain>) are served by
// the gateway; everything else falls through to the normal SandrPod mux.

package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/sandrpod/sandrpod/pkg/e2bcompat"
	"github.com/sandrpod/sandrpod/pkg/egress"
	podpkg "github.com/sandrpod/sandrpod/pkg/sandpod"
	"github.com/sandrpod/sandrpod/pkg/tunnel"
)

// e2bDeps bundles what the gateway backends need from the server.
type e2bDeps struct {
	cfg         Config
	scheduler   *podpkg.Scheduler
	sandboxes   podpkg.SandboxRepository
	poders      podpkg.PoderRepository
	jobs        podpkg.JobRepository
	tunnelStore *tunnel.TunnelStore
	directStore *tunnel.TunnelStore
	owners      podpkg.TunnelOwnerRepository
	// admission is the same gate the native API uses; the E2B surface maps its
	// refusal onto E2B's own error type instead of inventing a second policy.
	admission Admission
	// anonymous limits public-port traffic that carries no credential, keyed
	// by client IP and sandbox. Nil disables the limit.
	anonymous *rateLimiter
}

// forwardE2B backs e2bcompat's Forwarder hook. In multi-instance load mode a
// sandbox's tunnel terminates on one node; if this envd/code request landed on a
// different node, reverse-proxy it to the owner and report handled. It mirrors
// sandboxTunnel's ownership resolution so both surfaces route identically.
// Returns false (serve locally) for the single-instance case, an already-
// forwarded request, a local tunnel, or no known peer owner.
func (d e2bDeps) forwardE2B(w http.ResponseWriter, r *http.Request, sandbox string) bool {
	if d.cfg.NodeURL == "" || d.owners == nil || r == nil || r.Header.Get(forwardedHeader) != "" {
		return false
	}
	sb, ok := d.sandboxes.Get(sandbox)
	if !ok {
		return false // unknown sandbox: let the normal path emit its 404
	}
	key, local := sb.PoderID, d.tunnelStore
	if strings.HasPrefix(sb.ProxyURL, "direct://") {
		key, local = sandbox, d.directStore
	}
	if _, ok := local.Get(key); ok {
		return false // tunnel is on this instance — serve locally
	}
	owner, found := d.owners.NodeFor(key)
	if !found || owner == d.cfg.NodeURL {
		return false // no live peer owner — serve locally (yields the normal offline error)
	}
	forwardToNode(owner, w, r)
	return true
}

// portProxy backs e2bcompat's PortProxy hook. A request to a generic host-port
// (<port>-<sandboxID>.<domain>/<path>, where the port is neither envd nor the
// code interpreter) is proxied through the sandbox's tunnel to the toolbox's
// /proxy/<port>/ mount, which reverse-proxies to 127.0.0.1:<port> inside the
// sandbox. This is how E2B exposes in-sandbox HTTP services — most importantly
// the MCP gateway on :50005 (Sandbox.getMcpUrl()). The streaming client is used
// so MCP Streamable HTTP (a POST that upgrades into a long-lived SSE response)
// flushes in real time. Cross-node forwarding is handled by the gateway calling
// forwardE2B first, so by here the tunnel is local. Returns true when handled.
func (d e2bDeps) portProxy(w http.ResponseWriter, r *http.Request, sandbox string, port int) bool {
	// Port 8080 is the toolbox control plane, not a user service. Its API has
	// no per-sandbox credential (TOOLBOX_TOKEN is empty by default), so routing
	// the public E2B host to it would turn the unguessable sandbox hostname into
	// unauthenticated code execution. Never proxy it.
	if e2bInternalPort(port) {
		http.Error(w, "port is not a previewable in-sandbox service", http.StatusNotFound)
		return true
	}
	// Ordinary in-sandbox services are capability-based, as on E2B: possession
	// of the unguessable <port>-<sandboxID>.<domain> hostname is the credential,
	// and a browser cannot attach a header. Keep the one exception that matters
	// for safety: a desktop (KasmVNC/noVNC) or a browser debugger (CDP) is a
	// whole interactive machine, so those ports still need the console's signed
	// URL or an API key. Config.PrivateSandboxPorts remains the opt-in that
	// requires a key on every port.
	private := false
	if sb, ok := d.sandboxes.Get(sandbox); ok {
		private = sb.PrivatePorts
	}
	if (e2bSensitivePort(port) || private) && !d.previewAuthorized(w, r, sandbox, port) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, "this port exposes a desktop or debugger and requires a signed URL token.\n\n"+
			"Open it from the console (沙箱详情 → 打开桌面), call GET /api/v1/sandboxes/%s/preview/%d\n"+
			"with your API key, or pass Authorization: Bearer <key>.\n", sandbox, port)
		return true
	}
	// The path is spliced behind proxy/<port>/ and routed again by the worker;
	// a ".." segment would be cleaned into a redirect to the toolbox control
	// plane on :8080 or to another sandbox, so refuse it.
	if hasDotSegment(r.URL.Path) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return true
	}
	subpath := "proxy/" + strconv.Itoa(port) + r.URL.Path
	t, target, err := d.toolboxTarget(sandbox, subpath)
	if err != nil {
		return false // unknown/offline sandbox — the gateway answers 404
	}
	r = d.withoutPlatformCredentials(r, sandbox, port)
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	proxyHTTPStreaming(t, r, target, w, d.isPlatformCredential)
	return true
}

// withoutPlatformCredentials returns a copy of r with this platform's own
// credentials removed, for handing to a service inside the sandbox. That
// service runs whatever code the sandbox runs; it must not receive the API key,
// envd token or preview token a caller used to reach it. An Authorization
// header that is not ours — the MCP gateway's bearer, say — is kept: the
// service needs it.
func (d e2bDeps) withoutPlatformCredentials(r *http.Request, sandbox string, port int) *http.Request {
	r = r.Clone(r.Context())
	r.Header.Del("X-API-KEY")
	r.Header.Del("X-Access-Token")
	r.Header.Del("X-Sandrpod-Token")
	if k, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && d.isPlatformCredential(k) {
		r.Header.Del("Authorization")
	}
	if cookies := r.Cookies(); len(cookies) > 0 {
		r.Header.Del("Cookie")
		for _, c := range cookies {
			if c.Name != PreviewCookie {
				r.AddCookie(c)
			}
		}
	}
	if q := r.URL.Query(); q.Has("token") && verifyPreviewToken(d.cfg.previewSecret(), q.Get("token"), sandbox, port) {
		q.Del("token")
		r.URL.RawQuery = q.Encode()
	}
	return r
}

// e2bHostRouter sends the E2B compatibility layer exactly what the E2B SDK
// addresses, and everything else to next (the native API).
//
//	<port>-<sandboxID>.<domain>   → gateway, whole host (envd, code, port proxy)
//	api.<domain>, E2B paths       → gateway (/sandboxes, /templates, …)
//	api.<domain>, anything else   → native API (/api/v1/*, /health, /metrics, /ws)
//	any other host                → native API
//
// The point of the path split is that api.<domain> stays *the* API host for
// both audiences. The E2B SDK hardcodes that name, but its control-plane
// namespaces do not overlap the native ones, so there is no reason to exile
// sandrpod-cli and the SDKs to a second hostname — the native API is the
// primary surface, and switching on compatibility for existing E2B users
// should cost nothing.
func e2bHostRouter(domain string, gateway, next http.Handler) http.Handler {
	apiHost := strings.ToLower("api." + domain)
	sandboxHost := e2bcompat.EnvdHostPattern(domain)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// DNS names are case-insensitive (RFC 4343); the patterns are lowercase.
		host := strings.ToLower(r.Host)
		if i := strings.IndexByte(host, ':'); i >= 0 {
			host = host[:i]
		}
		toE2B := sandboxHost.MatchString(host) ||
			(host == apiHost && e2bcompat.IsControlPlanePath(r.URL.Path))
		if toE2B {
			gateway.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// newE2BGateway builds the E2B-compatible handler.
// NewE2BGateway returns the E2B-compatible gateway for a domain, or in path
// mode when domain is empty.
//
// Exported so a program that embeds this package can mount the gateway without
// running Main(): the commercial build serves /v2/sandboxes next to its own
// portal API, and its isolation tests exercise both surfaces.
func NewE2BGateway(domain string, cfg Config, stores podpkg.Stores,
	tunnelStore, directStore *tunnel.TunnelStore) http.Handler {
	scheduler := podpkg.NewScheduler(stores.Poders, cfg.APIURL, cfg.Token)
	installProvisionTokens(scheduler, cfg)
	return newE2BGateway(domain, e2bDeps{
		cfg:         cfg,
		scheduler:   scheduler,
		sandboxes:   stores.Sandboxes,
		poders:      stores.Poders,
		jobs:        stores.Jobs,
		tunnelStore: tunnelStore,
		directStore: directStore,
		owners:      stores.TunnelOwners,
		admission:   admissionFor(cfg, stores.Sandboxes),
		anonymous:   newAnonymousPortLimiter(),
	})
}

func newE2BGateway(domain string, d e2bDeps) http.Handler {
	// The failed-authentication limit (-auth-fail-limit), applied here too: the
	// gateway is dispatched to ahead of the native middleware, so without this
	// a key could be guessed on the E2B surface without limit. Same scope as
	// there: the built-in token scheme only.
	var locked func(*http.Request) bool
	var failed func(*http.Request)
	if gate := authFailLimit; gate != nil && d.cfg.Authenticator == nil {
		locked = func(r *http.Request) bool { return gate.locked(peerAddr(r)) }
		failed = func(r *http.Request) { gate.fail(peerAddr(r)) }
	}
	return e2bcompat.Handler(e2bcompat.Config{
		Domain:              domain,
		Authz:               d.authz(),
		AuthLocked:          locked,
		AuthFailed:          failed,
		Throttle:            d.throttle,
		AnonymousThrottle:   d.anonymousThrottle,
		Authorize:           d.authorizeSandbox,
		VerifyFileSignature: d.verifyFileSignature,
		Sandboxes:           &e2bSandboxBackend{d},
		Envd:                &e2bEnvdBackend{d},
		Code:                &e2bCodeBackend{d},
		SandboxResolver:     d.resolveSingleSandbox,
		Forwarder:           d.forwardE2B,
		PortProxy:           d.portProxy,
		// Opt in to requiring an API key on get_host(port) URLs. Off by default
		// so they behave like E2B's — see Config.PrivateSandboxPorts.
		PrivateSandboxPorts: os.Getenv("SANDRPOD_E2B_PRIVATE_PORTS") != "",
	})
}

// resolveSingleSandbox returns the Identity's sole running sandbox. Used in
// HTTP debug mode, where the SDK is pointed at a fixed E2B_SANDBOX_URL and the
// sandbox ID can't be read from the Host. Returns "" when there is not exactly
// one candidate (ambiguous → let the envd call 404 clearly).
func (d e2bDeps) resolveSingleSandbox(ident string) string {
	var match string
	for _, sb := range d.sandboxes.List() {
		if ident != "" && sb.Owner != ident {
			continue
		}
		if !strings.HasPrefix(sb.Name, "e2b") {
			continue // only sandboxes created via this gateway
		}
		if match != "" {
			return "" // ambiguous
		}
		match = sb.Name
	}
	return match
}

// authorizeSandbox is the data-plane ownership gate (e2bcompat.Config.Authorize):
// the authenticated Identity may act on the sandbox only if it owns it.
// ident=="" passes: on the data plane the gateway yields it only when auth is
// off or when the sandbox was named by its unguessable hostname (a public
// port, code contexts, a signed file URL) — never for a caller-chosen id. The
// control plane does not get the same pass (see e2bSandboxBackend.owns). An
// unknown sandbox is allowed through so the downstream toolbox call returns
// its normal not-found.
func (d e2bDeps) authorizeSandbox(ident, sandbox string) bool {
	sb, ok := d.sandboxes.Get(sandbox)
	if !ok {
		return true
	}
	return ident == "" || sb.Owner == ident
}

// e2bCodeBackend implements the stateful run_code surface by proxying to the
// sandbox's toolbox /code-interpreter/execute endpoint.
type e2bCodeBackend struct{ d e2bDeps }

func (b *e2bCodeBackend) RunCode(name, contextID, code string) (e2bcompat.CodeExecution, error) {
	reqBody := map[string]string{"code": code, "context_id": contextID}
	var res struct {
		Stdout  string           `json:"stdout"`
		Stderr  string           `json:"stderr"`
		Text    string           `json:"text"`
		Error   string           `json:"error"`
		Images  []string         `json:"images"`
		Results []map[string]any `json:"results"`
	}
	if err := b.d.toolboxJSON(name, http.MethodPost, "code-interpreter/execute", nil, reqBody, &res); err != nil {
		return e2bcompat.CodeExecution{}, err
	}
	return e2bcompat.CodeExecution{
		Stdout: res.Stdout, Stderr: res.Stderr, Text: res.Text, Error: res.Error,
		Images: res.Images, Results: res.Results,
	}, nil
}

func (b *e2bCodeBackend) CreateContext(name, language, cwd string) (e2bcompat.CodeContext, error) {
	var ctx e2bcompat.CodeContext
	err := b.d.toolboxJSON(name, http.MethodPost, "code-interpreter/contexts",
		nil, map[string]string{"language": language, "cwd": cwd}, &ctx)
	return ctx, err
}

func (b *e2bCodeBackend) ListContexts(name string) ([]e2bcompat.CodeContext, error) {
	var out []e2bcompat.CodeContext
	err := b.d.toolboxJSON(name, http.MethodGet, "code-interpreter/contexts", nil, nil, &out)
	return out, err
}

func (b *e2bCodeBackend) RemoveContext(name, contextID string) error {
	return b.d.toolboxJSON(name, http.MethodDelete, "code-interpreter/contexts/"+contextID, nil, nil, nil)
}

func (b *e2bCodeBackend) RestartContext(name, contextID string) error {
	return b.d.toolboxJSON(name, http.MethodPost, "code-interpreter/contexts/"+contextID+"/restart", nil, nil, nil)
}

// authenticator maps a presented E2B key to a SandrPod Identity. When auth is
// disabled it accepts any e2b_<hex>-shaped key anonymously.
// throttle applies the same per-Identity rate limit the native API uses
// (-rate-limit). e2bHostRouter dispatches to the gateway ahead of the native
// auth middleware, so without this the limiter does not exist on this surface —
// which is the one deployments actually expose. Anonymous callers (public
// sandbox ports) are exempt here because they share one Identity; they are
// limited separately, per client IP and sandbox, by anonymousThrottle.
func (d e2bDeps) throttle(ident string, admin bool) bool {
	if apiRateLimit == nil || admin || ident == "" {
		return true
	}
	return apiRateLimit.allow(ident)
}

// defaultAnonymousPortRate is requests/second per (client IP, sandbox) on a
// public in-sandbox port. A browser loads a page's assets in bursts, so the
// bucket's capacity is twice this; an abuser cannot turn an unauthenticated
// wildcard hostname into an unbounded request amplifier.
const defaultAnonymousPortRate = 50

// newAnonymousPortLimiter reads SANDRPOD_E2B_ANON_RATE (requests/second; 0 or
// negative disables) and otherwise uses defaultAnonymousPortRate.
func newAnonymousPortLimiter() *rateLimiter {
	perSecond := float64(defaultAnonymousPortRate)
	if raw := strings.TrimSpace(os.Getenv("SANDRPOD_E2B_ANON_RATE")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil {
			perSecond = v
		}
	}
	if perSecond <= 0 {
		return nil
	}
	return newRateLimiter(perSecond)
}

// anonymousThrottle keys the public-port bucket by client and sandbox: one
// noisy preview must not spend another sandbox's budget, and a caller behind a
// shared NAT still gets its own budget. clientIP ignores a spoofed
// X-Forwarded-For from a non-proxy peer.
func (d e2bDeps) anonymousThrottle(r *http.Request, sandbox string) bool {
	if d.anonymous == nil {
		return true
	}
	if sandbox == "" {
		sandbox = r.Host
	}
	return d.anonymous.allow(clientIP(r) + "|" + sandbox)
}

// open reports a deployment with no authentication at all: no built-in
// credential and no authenticator brought by an embedding build. Only then
// does an empty identity mean "anyone may do anything"; everywhere else it is
// an anonymous caller and owns nothing.
func (d e2bDeps) open() bool {
	return d.cfg.Authenticator == nil && d.cfg.E2BAPIKeys == nil && d.cfg.authDisabled()
}

// authz resolves a presented key for the gateway. An API key resolves to its
// identity (tenant-aware when the host supplied E2BAPIKeys, so placement is
// scoped exactly as on the native API). A per-sandbox envd access token
// resolves to the owner but confined to that one sandbox's data plane: the SDK
// hands it to whatever talks to envd, often a browser, and it must not double
// as the owner's API key.
func (d e2bDeps) authz() func(key string) (e2bcompat.Identity, bool) {
	keys := d.authenticator()
	return func(key string) (e2bcompat.Identity, bool) {
		if d.cfg.E2BAPIKeys != nil {
			r, _ := http.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set("X-Sandrpod-Token", key)
			if id, err := d.cfg.E2BAPIKeys.Authenticate(r); err == nil {
				return e2bcompat.Identity{Name: id.Name, Tenant: id.Tenant, Admin: id.IsAdmin()}, true
			}
		} else if name, admin, ok := keys(key); ok {
			return e2bcompat.Identity{Name: name, Admin: admin}, true
		}
		if sb, ok := d.envdTokenSandbox(key); ok {
			return e2bcompat.Identity{Name: sb.Owner, Sandbox: sb.Name}, true
		}
		return e2bcompat.Identity{}, false
	}
}

// authenticator resolves API keys (never envd tokens; authz adds those, scoped).
func (d e2bDeps) authenticator() e2bcompat.Authenticator {
	return func(key string) (string, bool, bool) {
		if d.open() {
			// Auth disabled: accept anything, and match the native surface,
			// whose middleware stores an anonymous *admin* — so per-owner
			// limits stay off here too rather than capping an open server.
			return "", true, true
		}
		if key == "" {
			return "", false, false
		}
		// A deployment that issues its own keys (a workspace-scoped API key,
		// say) resolves them here; without this, every key the portal hands out
		// is valid on /api/v1 and 401 on /v2/sandboxes.
		if d.cfg.E2BAPIKeys != nil {
			r, _ := http.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set("X-Sandrpod-Token", key)
			if id, err := d.cfg.E2BAPIKeys.Authenticate(r); err == nil {
				return id.Name, id.IsAdmin(), true
			}
		}
		if id, ok := resolveToken(d.cfg, key); ok {
			return id.Name, id.IsAdmin(), true
		}
		return "", false, false
	}
}

// envdTokenSandbox returns the sandbox whose envd access token equals key.
// Tokens are minted as E2B keys, so anything else is not looked up: every
// unrecognised credential would otherwise cost a scan of every sandbox.
// Constant-time compare avoids leaking the token via timing.
func (d e2bDeps) envdTokenSandbox(key string) (*podpkg.SandboxInfo, bool) {
	if !e2bcompat.IsE2BKey(key) || d.sandboxes == nil {
		return nil, false
	}
	for _, sb := range d.sandboxes.List() {
		tok := sb.Labels[e2bEnvdTokenLabel]
		if tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(key)) == 1 {
			return sb, true
		}
	}
	return nil, false
}

// isPlatformCredential reports whether key is one of this platform's own
// credentials (an API key or an envd token) rather than something an
// in-sandbox service issued, like the MCP gateway's bearer.
func (d e2bDeps) isPlatformCredential(key string) bool {
	if key == "" || d.open() {
		return false
	}
	_, ok := d.authz()(key)
	return ok
}

// ─── toolbox call helper ──────────────────────────────────────────────────────

// toolboxDo performs an HTTP call to a sandbox's toolbox over the tunnel and
// returns the response. subpath is the toolbox path (e.g. "files/info").
// toolboxTarget resolves the tunnel and URL for a sandbox's toolbox subpath,
// choosing the direct-agent or poder route by the sandbox's proxy URL.
func (d e2bDeps) toolboxTarget(name, subpath string) (*tunnel.PoderTunnel, string, error) {
	sb, ok := d.sandboxes.Get(name)
	if !ok {
		return nil, "", e2bcompat.NotFoundError{Msg: "sandbox not found"}
	}
	// envd lives inside the container. Proxying into a stopped or paused one
	// does not fail, it hangs with no response at all, so report the state
	// instead — 404 is what an E2B client expects for a sandbox that is not
	// running, and it comes back immediately.
	if sb.State != podpkg.StateRunning {
		return nil, "", e2bcompat.NotFoundError{
			Msg: fmt.Sprintf("sandbox %s is %s, not running", name, sb.State)}
	}
	if strings.HasPrefix(sb.ProxyURL, "direct://") {
		dt, ok := d.directStore.Get(name)
		if !ok {
			return nil, "", e2bcompat.NotFoundError{Msg: "agent offline"}
		}
		return dt, "http://agent/" + subpath, nil
	}
	pt, ok := d.tunnelStore.Get(sb.PoderID)
	if !ok {
		return nil, "", e2bcompat.NotFoundError{Msg: "poder offline"}
	}
	return pt, "http://poder/toolbox/" + name + "/" + subpath, nil
}

// poderPodAction invokes a pod lifecycle action on the sandbox's poder
// ("stop" = pause, "start" = resume). Only poder-backed sandboxes support it.
func (d e2bDeps) poderPodAction(sb *podpkg.SandboxInfo, action string) error {
	pt, ok := d.tunnelStore.Get(sb.PoderID)
	if !ok {
		return e2bcompat.NotFoundError{Msg: "poder offline"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://poder/sandboxes/"+sb.Name+"/"+action, nil)
	if err != nil {
		return err
	}
	resp, err := pt.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("poder %s: %s", action, strings.TrimSpace(string(b)))
	}
	return nil
}

func (d e2bDeps) toolboxDo(name, method, subpath string, query url.Values, body io.Reader, contentType string) (*http.Response, error) {
	t, target, err := d.toolboxTarget(name, subpath)
	if err != nil {
		return nil, err
	}
	if q := query.Encode(); q != "" {
		target += "?" + q
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		cancel()
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// toolboxStream opens a long-lived streaming request to the toolbox (e.g. the
// process event stream). Unlike toolboxDo it uses no request timeout; the
// returned ReadCloser cancels the underlying context on Close, tearing down the
// tunnel stream promptly when the client disconnects.
func (d e2bDeps) toolboxStream(name, method, subpath string, query url.Values) (io.ReadCloser, error) {
	t, target, err := d.toolboxTarget(name, subpath)
	if err != nil {
		return nil, err
	}
	if q := query.Encode(); q != "" {
		target += "?" + q
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if resp.StatusCode == http.StatusNotFound {
			return nil, e2bcompat.NotFoundError{Msg: "process not found"}
		}
		return nil, fmt.Errorf("toolbox %s: %s", subpath, strings.TrimSpace(string(b)))
	}
	return &cancelBody{ReadCloser: resp.Body, cancel: cancel}, nil
}

// cancelBody cancels a request context when the response body is closed.
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelBody) Close() error {
	c.cancel()
	return c.ReadCloser.Close()
}

// toolboxJSON does a toolbox call and decodes a JSON response into out.
func (d e2bDeps) toolboxJSON(name, method, subpath string, query url.Values, reqBody, out any) error {
	var body io.Reader
	ct := ""
	if reqBody != nil {
		b, _ := json.Marshal(reqBody)
		body, ct = bytes.NewReader(b), "application/json"
	}
	resp, err := d.toolboxDo(name, method, subpath, query, body, ct)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return e2bcompat.NotFoundError{Msg: "not found"}
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("toolbox %s: %s", subpath, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// ─── SandboxBackend ───────────────────────────────────────────────────────────

type e2bSandboxBackend struct{ d e2bDeps }

// e2bSubstrate reports which SandrPod substrate E2B-created sandboxes land on.
// Defaults to the local docker poder; set SANDRPOD_E2B_PROVIDER (+ _REGION,
// _INSTANCE_TYPE) to route the unmodified E2B SDK's Sandbox.create() onto a
// cloud provider (e.g. gcp / asia-east1-a / e2-medium) so it provisions real
// cloud VMs. Region/instance type are only consulted for non-local providers.
// e2bNetworkPolicy translates E2B's network options into the egress policy the
// container worker enforces. An empty policy means "no egress"; an absent one
// means the sandbox was created without a network restriction.
//
// E2B's allow_internet_access=false is a deny-all policy. allow_out maps to
// AllowedDomains; deny_out alone becomes "*" minus the denied entries. The
// per-method `rules` shape has no SandrPod equivalent yet — refusing it is the
// only honest answer, because accepting it would run the sandbox wide open.
func e2bNetworkPolicy(req e2bcompat.NewSandbox) (*egress.Policy, bool, error) {
	privatePorts := false
	if req.Network != nil {
		if req.Network.AllowPublicTraffic != nil && !*req.Network.AllowPublicTraffic {
			// E2B's allowPublicTraffic=false means every public port needs
			// authentication, not just the desktop/debugger set.
			privatePorts = true
		}
		if len(req.Network.Rules) > 0 || req.Network.MaskRequestHost != "" {
			return nil, privatePorts, e2bcompat.InvalidError{Msg: "E2B per-method network rules and mask_request_host are not supported by this deployment; use allow_out/deny_out"}
		}
		allow := append([]string(nil), req.Network.AllowOut...)
		deny := append([]string(nil), req.Network.DenyOut...)
		if len(allow) == 0 && len(deny) > 0 {
			allow = []string{"*"}
		}
		if len(allow) == 0 && len(deny) == 0 {
			return nil, privatePorts, nil // an empty network object means "no restriction"
		}
		return &egress.Policy{AllowedDomains: allow, DeniedDomains: deny, StrictAllowlist: true}, privatePorts, nil
	}
	if req.AllowInternetAccess != nil && !*req.AllowInternetAccess {
		return &egress.Policy{}, privatePorts, nil // allow-list empty = no egress
	}
	return nil, privatePorts, nil
}

func e2bSubstrate() (provider, region, instanceType string) {
	provider = os.Getenv("SANDRPOD_E2B_PROVIDER")
	if provider == "" {
		return "local", "local", ""
	}
	region = os.Getenv("SANDRPOD_E2B_REGION")
	if region == "" {
		region = "local"
	}
	return provider, region, os.Getenv("SANDRPOD_E2B_INSTANCE_TYPE")
}

func (b *e2bSandboxBackend) CreateSandbox(ident string, admin bool, req e2bcompat.NewSandbox) (e2bcompat.SandboxDetail, error) {
	if req.AutoPauseMemory != nil && *req.AutoPauseMemory {
		return e2bcompat.SandboxDetail{}, e2bcompat.InvalidError{Msg: "autoPauseMemory is not supported: a stopped sandbox preserves /workspace but not process memory"}
	}
	name := "e2b" + randToken(8)
	provider, region, instanceType := e2bSubstrate()
	create := &podpkg.CreateSandboxRequest{
		Name: name,
		// E2B has no user-chosen name; the sandbox id is the display name too.
		// The id stays the routing key, which is what the SDK puts in the Host.
		DisplayName:  name,
		Region:       region,
		ProviderType: provider,
		InstanceType: instanceType,
		TTLSeconds:   int64(req.Timeout),
		EnvVars:      req.EnvVars,
		// E2B has no per-create CPU/memory fields (the template defines them);
		// this deployment reports 2 vCPU/512 MiB in SandboxDetail, so enforce
		// the same values instead of silently running unbounded containers.
		CPUCores:  2,
		MemoryMB:  512,
		StorageMB: int64(e2bcompat.DefaultDiskSizeMB),
		PoderID:   req.PoderID,
		Labels: map[string]string{
			// Our idle reaper stops a sandbox and keeps /workspace. That is the
			// safe half of autoPause; memory is not preserved, so the label
			// records the client's intent without pretending otherwise.
			"e2b/auto_pause": strconv.FormatBool(req.AutoPause),
		},
	}
	if req.CPUCount > 0 {
		create.CPUCores = float64(req.CPUCount)
	}
	// An E2B templateID that looks like a container image is used directly.
	if strings.ContainsAny(req.TemplateID, "/:") {
		create.ImageID = req.TemplateID
	}
	policy, privatePorts, err := e2bNetworkPolicy(req)
	if err != nil {
		return e2bcompat.SandboxDetail{}, err
	}
	create.Network = policy
	create.PrivatePorts = privatePorts
	// The E2B client is identified by a name plus an admin flag; the admission
	// gate takes an Identity, so build the equivalent one.
	requester := Identity{Name: ident, Role: RoleUser, Tenant: req.Tenant}
	if admin {
		requester.Role = RoleAdmin
	}
	// New supplies this, but an E2B gateway built directly (tests, embedding)
	// can leave it unset — fall back to the same gate New would have built, so
	// the quota rule does not depend on which constructor was used.
	admission := b.d.admission
	if admission == nil {
		admission = admissionFor(b.d.cfg, b.d.sandboxes)
	}
	sb, _, err := runSandboxCreate(b.d.scheduler, b.d.sandboxes, b.d.poders, b.d.jobs, b.d.tunnelStore, b.d.cfg, b.d.owners, create, "", ident, admission, requester)
	if err != nil {
		// The gate runs once, at the choke point, with the real request in
		// hand; this boundary only translates its refusal into E2B's error
		// vocabulary so an E2B client sees a quota error rather than a 500.
		if errors.Is(err, ErrQuotaExceeded) {
			return e2bcompat.SandboxDetail{}, fmt.Errorf("%w (%d)",
				e2bcompat.ErrQuotaExceeded, b.d.cfg.MaxSandboxesPerOwner)
		}
		if errors.Is(err, errSandboxNameTaken) {
			return e2bcompat.SandboxDetail{}, fmt.Errorf("%w: %s",
				e2bcompat.ErrAlreadyExists, create.Name)
		}
		return e2bcompat.SandboxDetail{}, err
	}
	// Persist E2B metadata + template as labels so get/list round-trip them.
	if len(req.Metadata) > 0 || req.TemplateID != "" {
		_ = b.d.sandboxes.Update(name, func(s *podpkg.SandboxInfo) {
			if s.Labels == nil {
				s.Labels = map[string]string{}
			}
			for k, v := range req.Metadata {
				s.Labels[e2bMetaPrefix+k] = v
			}
			if req.TemplateID != "" {
				s.Labels[e2bTemplateLabel] = req.TemplateID
			}
		})
		sb, _ = b.d.sandboxes.Get(name)
	}
	return b.detailFromInfo(sb), nil
}

func (b *e2bSandboxBackend) GetSandbox(ident, sandboxID string) (e2bcompat.SandboxDetail, bool) {
	sb, ok := b.d.sandboxes.Get(sandboxID)
	if !ok || !b.owns(ident, sb) {
		return e2bcompat.SandboxDetail{}, false
	}
	return b.detailFromInfo(sb), true
}

func e2bCPU(sb *podpkg.SandboxInfo) int32 {
	if sb.CPUCores > 0 {
		return int32(sb.CPUCores)
	}
	return 2
}

func e2bMem(sb *podpkg.SandboxInfo) int32 {
	if sb.MemoryMB > 0 {
		return int32(sb.MemoryMB)
	}
	return 512
}

func e2bDisk(sb *podpkg.SandboxInfo) int32 {
	if sb.StorageMB > 0 {
		return int32(sb.StorageMB)
	}
	return e2bcompat.DefaultDiskSizeMB
}

func (b *e2bSandboxBackend) ListSandboxes(ident string, filter map[string]string) []e2bcompat.ListedSandbox {
	var out []e2bcompat.ListedSandbox
	for _, sb := range b.d.sandboxes.List() {
		if !b.owns(ident, sb) {
			continue
		}
		meta := e2bMetaFromLabels(sb.Labels)
		if !metaMatches(meta, filter) {
			continue
		}
		out = append(out, e2bcompat.ListedSandbox{
			TemplateID: e2bTemplateFromLabels(sb.Labels), SandboxID: sb.Name, StartedAt: sb.CreatedAt,
			CPUCount: e2bCPU(sb), MemoryMB: e2bMem(sb), DiskSizeMB: e2bDisk(sb), State: stateFor(sb),
			EnvdVersion: e2bcompat.DefaultEnvdVersion, Metadata: meta,
		})
	}
	return out
}

func (b *e2bSandboxBackend) KillSandbox(ident, sandboxID string) bool {
	sb, ok := b.d.sandboxes.Get(sandboxID)
	if !ok || !b.owns(ident, sb) {
		return false
	}
	teardownSandbox(context.Background(), sb, b.d.sandboxes, b.d.poders, b.d.tunnelStore)
	return true
}

func (b *e2bSandboxBackend) SetTimeout(ident, sandboxID string, seconds int32) bool {
	sb, ok := b.d.sandboxes.Get(sandboxID)
	if !ok || !b.owns(ident, sb) {
		return false
	}
	_ = b.d.sandboxes.Update(sandboxID, func(s *podpkg.SandboxInfo) {
		s.TTLSeconds = int64(seconds)
		s.LastActivity = time.Now()
	})
	return true
}

// PauseSandbox freezes the sandbox container (docker pause via the poder),
// preserving its state. Direct-agent sandboxes (a user's own machine) can't be
// paused. E2B's pause is a VM snapshot; SandrPod freezes in place, which keeps
// the sandbox ID valid for a later resume/connect.
func (b *e2bSandboxBackend) PauseSandbox(ident, sandboxID string) bool {
	sb, ok := b.d.sandboxes.Get(sandboxID)
	if !ok || !b.owns(ident, sb) || strings.HasPrefix(sb.ProxyURL, "direct://") {
		return false
	}
	if err := b.d.poderPodAction(sb, "stop"); err != nil {
		return false
	}
	transitionState(b.d.sandboxes, sandboxID, podpkg.StateStopped)
	return true
}

// ResumeSandbox unfreezes a paused sandbox and refreshes its idle timeout.
func (b *e2bSandboxBackend) ResumeSandbox(ident, sandboxID string, seconds int32) (e2bcompat.SandboxDetail, bool) {
	sb, ok := b.d.sandboxes.Get(sandboxID)
	if !ok || !b.owns(ident, sb) || strings.HasPrefix(sb.ProxyURL, "direct://") {
		return e2bcompat.SandboxDetail{}, false
	}
	if err := b.d.poderPodAction(sb, "start"); err != nil {
		return e2bcompat.SandboxDetail{}, false
	}
	transitionState(b.d.sandboxes, sandboxID, podpkg.StateRunning)
	if seconds > 0 {
		b.SetTimeout(ident, sandboxID, seconds)
	}
	sb, _ = b.d.sandboxes.Get(sandboxID)
	return b.detailFromInfo(sb), true
}

// GetMetrics returns a single current resource sample for the sandbox, wrapped
// in the E2B list shape.
func (b *e2bSandboxBackend) GetMetrics(ident, sandboxID string) ([]e2bcompat.SandboxMetric, bool) {
	sb, ok := b.d.sandboxes.Get(sandboxID)
	if !ok || !b.owns(ident, sb) {
		return nil, false
	}
	var m struct {
		CPUCount   int     `json:"cpu_count"`
		CPUUsedPct float64 `json:"cpu_used_pct"`
		MemTotal   uint64  `json:"mem_total"`
		MemUsed    uint64  `json:"mem_used"`
		DiskTotal  uint64  `json:"disk_total"`
		DiskUsed   uint64  `json:"disk_used"`
	}
	if err := b.d.toolboxJSON(sandboxID, http.MethodGet, "metrics", nil, nil, &m); err != nil {
		// E2B's get_metrics returns a sample, not an error, while the daemon is
		// starting. Report the declared size rather than an empty array: the SDK
		// callers use it to size work, and an empty list looks like "no limit".
		m.CPUCount, m.MemTotal, m.DiskTotal = int(e2bCPU(sb)), uint64(e2bMem(sb))<<20, uint64(e2bDisk(sb))<<20
	}
	m.CPUCount = int(e2bCPU(sb))
	m.MemTotal = uint64(e2bMem(sb)) << 20
	// The toolbox's disk numbers describe the host/root filesystem, not the
	// sandbox's workspace volume. Report the declared size instead: it is what
	// SandboxDetail says and what the plan reserves.
	m.DiskTotal = uint64(e2bDisk(sb)) << 20
	if m.DiskUsed > m.DiskTotal {
		m.DiskUsed = m.DiskTotal
	}
	now := time.Now().UTC()
	return []e2bcompat.SandboxMetric{{
		CPUCount: m.CPUCount, CPUUsedPct: m.CPUUsedPct,
		MemTotal: m.MemTotal, MemUsed: m.MemUsed,
		DiskTotal: m.DiskTotal, DiskUsed: m.DiskUsed,
		Timestamp: now.Format(time.RFC3339), TimestampUnix: now.Unix(),
	}}, true
}

// ── E2B snapshots ───────────────────────────────────────────────────────────

func sanitizeSnapshotName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "latest"
	}
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, s)
}

// snapshotSandbox commits a sandbox on its worker and returns the image name.
func (d e2bDeps) snapshotSandbox(sb *podpkg.SandboxInfo, image string) (string, error) {
	if strings.HasPrefix(sb.ProxyURL, "direct://") {
		return "", fmt.Errorf("snapshots are not supported for a directly-connected agent")
	}
	t, ok := d.tunnelStore.Get(sb.PoderID)
	if !ok {
		return "", fmt.Errorf("worker %s is offline", sb.PoderID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	url := "http://poder/sandboxes/" + url.PathEscape(sb.Name) + "/snapshot?image=" + url.QueryEscape(image) +
		"&owner=" + url.QueryEscape(sb.Owner)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("worker snapshot failed: %s", strings.TrimSpace(string(body)))
	}
	var out struct {
		Image string `json:"image"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Image == "" {
		return image, nil
	}
	return out.Image, nil
}

// ownsSource reports whether ident may see a snapshot committed from source.
// When the source sandbox is gone (deleted after the snapshot, the usual case),
// the owner the worker recorded on the image decides; an image with no owner
// recorded is visible to an admin/operator identity only.
func (b *e2bSandboxBackend) ownsSource(ident, source, owner string) bool {
	sb, ok := b.d.sandboxes.Get(source)
	if !ok {
		return ident == "" || (owner != "" && owner == ident)
	}
	return b.owns(ident, sb)
}

type e2bSnapshotRow struct {
	Image     string `json:"image"`
	Source    string `json:"source"`
	PoderID   string `json:"poder_id"`
	CreatedAt int64  `json:"created_at"`
}

func (b *e2bSandboxBackend) snapshotRows(ident string) []e2bSnapshotRow {
	var rows []e2bSnapshotRow
	seen := map[string]bool{}
	for _, p := range b.d.poders.List() {
		if p.State != podpkg.PoderStateOnline {
			continue
		}
		t, ok := b.d.tunnelStore.Get(p.ID)
		if !ok {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://poder/snapshots", nil)
		resp, err := t.Client.Do(req)
		if err != nil {
			cancel()
			continue
		}
		var payload struct {
			Snapshots []struct {
				Image     string `json:"image"`
				Source    string `json:"source"`
				Owner     string `json:"owner"`
				CreatedAt int64  `json:"created_at"`
			} `json:"snapshots"`
		}
		err = json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		cancel()
		if err != nil {
			continue
		}
		for _, s := range payload.Snapshots {
			if !b.ownsSource(ident, s.Source, s.Owner) || seen[s.Image] {
				continue
			}
			seen[s.Image] = true
			rows = append(rows, e2bSnapshotRow{Image: s.Image, Source: s.Source,
				PoderID: p.ID, CreatedAt: s.CreatedAt})
		}
	}
	return rows
}

func (b *e2bSandboxBackend) CreateSnapshot(ident, sandboxID, name string) (e2bcompat.SnapshotInfo, error) {
	sb, ok := b.d.sandboxes.Get(sandboxID)
	if !ok || !b.owns(ident, sb) {
		return e2bcompat.SnapshotInfo{}, e2bcompat.NotFoundError{Msg: "sandbox not found"}
	}
	image := "sandrpod-snapshot/" + sanitizeSnapshotName(sb.Name) + ":" + sanitizeSnapshotName(name)
	got, err := b.d.snapshotSandbox(sb, image)
	if err != nil {
		return e2bcompat.SnapshotInfo{}, err
	}
	return e2bcompat.SnapshotInfo{SnapshotID: got, Names: []string{got}}, nil
}

func (b *e2bSandboxBackend) ListSnapshots(ident, sandboxID string, limit int) []e2bcompat.SnapshotInfo {
	if sandboxID != "" {
		sb, ok := b.d.sandboxes.Get(sandboxID)
		if !ok || !b.owns(ident, sb) {
			return []e2bcompat.SnapshotInfo{}
		}
	}
	rows := b.snapshotRows(ident)
	out := make([]e2bcompat.SnapshotInfo, 0, len(rows))
	for _, r := range rows {
		if sandboxID != "" && r.Source != sandboxID {
			continue
		}
		out = append(out, e2bcompat.SnapshotInfo{SnapshotID: r.Image, Names: []string{r.Image}})
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (b *e2bSandboxBackend) DeleteSnapshot(ident, snapshotID string) bool {
	rows := b.snapshotRows(ident)
	// One snapshot can exist as a local tag and as the registry-pushed copy.
	// They share a base name, so delete every matching copy rather than leaving
	// the other one behind under a different repository path.
	base := path.Base(snapshotID)
	var images []string
	for _, r := range rows {
		if r.Image == snapshotID || path.Base(r.Image) == base {
			images = append(images, r.Image)
		}
	}
	if len(images) == 0 {
		return false
	}
	removed := false
	for _, image := range images {
		for _, p := range b.d.poders.List() {
			if p.State != podpkg.PoderStateOnline {
				continue
			}
			t, ok := b.d.tunnelStore.Get(p.ID)
			if !ok {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			req, _ := http.NewRequestWithContext(ctx, http.MethodDelete,
				"http://poder/snapshots?image="+url.QueryEscape(image), nil)
			resp, err := t.Client.Do(req)
			cancel()
			if err != nil {
				continue
			}
			resp.Body.Close()
			if resp.StatusCode/100 == 2 {
				removed = true
			}
		}
	}
	return removed
}

// ForkSandbox snapshots the source and starts count sandboxes from that image.
// E2B returns per-item failures in-band, so one quota refusal does not hide the
// successful forks.
func (b *e2bSandboxBackend) ForkSandbox(ident, sandboxID string, timeout, count int32, admin bool) ([]e2bcompat.ForkResult, error) {
	sb, ok := b.d.sandboxes.Get(sandboxID)
	if !ok || !b.owns(ident, sb) {
		return nil, e2bcompat.NotFoundError{Msg: "sandbox not found"}
	}
	if timeout <= 0 {
		timeout = e2bcompat.DefaultTimeoutSeconds
	}
	if count <= 0 {
		count = 1
	}
	if count > 10 {
		count = 10
	}
	image := "sandrpod-snapshot/" + sanitizeSnapshotName(sb.Name) + ":fork-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	got, err := b.d.snapshotSandbox(sb, image)
	if err != nil {
		return nil, err
	}
	tenant := ""
	if strings.HasPrefix(sb.Owner, "workspace:") {
		tenant = strings.TrimPrefix(sb.Owner, "workspace:")
	}
	out := make([]e2bcompat.ForkResult, 0, count)
	for i := int32(0); i < count; i++ {
		detail, err := b.CreateSandbox(ident, admin, e2bcompat.NewSandbox{
			TemplateID: got,
			Timeout:    timeout,
			Tenant:     tenant,
			PoderID:    sb.PoderID,
		})
		if err != nil {
			code := int32(500)
			if errors.Is(err, e2bcompat.ErrQuotaExceeded) {
				code = 429
			}
			out = append(out, e2bcompat.ForkResult{Error: &e2bcompat.ForkError{Code: code, Message: err.Error()}})
			continue
		}
		resp := e2bcompat.SandboxFromDetail(detail)
		out = append(out, e2bcompat.ForkResult{Sandbox: &resp})
	}
	return out, nil
}

// updateEgress pushes a new policy to a running sandbox's sidecar.
func (d e2bDeps) updateEgress(sb *podpkg.SandboxInfo, policy *egress.Policy) error {
	if strings.HasPrefix(sb.ProxyURL, "direct://") {
		return e2bcompat.ConflictError{Msg: "a directly-connected agent cannot change its egress policy at runtime"}
	}
	t, ok := d.tunnelStore.Get(sb.PoderID)
	if !ok {
		return e2bcompat.ConflictError{Msg: "worker is offline"}
	}
	body, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		"http://poder/sandboxes/"+url.PathEscape(sb.Name)+"/egress", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.Client.Do(req)
	if err != nil {
		return e2bcompat.ConflictError{Msg: "worker update failed: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(resp.Body)
		return e2bcompat.ConflictError{Msg: strings.TrimSpace(string(msg))}
	}
	return nil
}

// UpdateNetwork applies E2B's PUT /sandboxes/{id}/network to a running
// sandbox. Adding an egress policy to a sandbox that never had one would
// require recreating its container (Docker cannot change a live container's
// network); the poder answers 409 and the SDK sees a clear refusal.
func (b *e2bSandboxBackend) UpdateNetwork(ident, sandboxID string, network *e2bcompat.E2BNetwork, allowInternet *bool) error {
	sb, ok := b.d.sandboxes.Get(sandboxID)
	if !ok || !b.owns(ident, sb) {
		return e2bcompat.NotFoundError{Msg: "sandbox not found"}
	}
	policy, private, err := e2bNetworkPolicy(e2bcompat.NewSandbox{
		Network:             network,
		AllowInternetAccess: allowInternet,
	})
	if err != nil {
		return err
	}
	if policy == nil {
		return e2bcompat.InvalidError{Msg: "removing an egress policy requires recreating the sandbox"}
	}
	if err := b.d.updateEgress(sb, policy); err != nil {
		return err
	}
	b.d.sandboxes.Update(sandboxID, func(s *podpkg.SandboxInfo) {
		s.Network = policy
		s.PrivatePorts = private
	})
	return nil
}

// owns is the control-plane ownership rule. An empty identity owns everything
// only on a server with no authentication at all; anywhere else it is an
// anonymous caller, and owns nothing.
func (b *e2bSandboxBackend) owns(ident string, sb *podpkg.SandboxInfo) bool {
	if ident == "" {
		return b.d.open()
	}
	return sb.Owner == ident
}

func (b *e2bSandboxBackend) detailFromInfo(sb *podpkg.SandboxInfo) e2bcompat.SandboxDetail {
	return e2bcompat.SandboxDetail{
		TemplateID: e2bTemplateFromLabels(sb.Labels), SandboxID: sb.Name, EnvdVersion: e2bcompat.DefaultEnvdVersion,
		StartedAt: sb.CreatedAt, CPUCount: e2bCPU(sb), MemoryMB: e2bMem(sb), DiskSizeMB: e2bDisk(sb), State: stateFor(sb),
		Metadata: e2bMetaFromLabels(sb.Labels),
		// The SDK authenticates envd calls with this token (Authorization:
		// Bearer). Return the sandbox's envd token so it round-trips and the
		// gateway's authenticator accepts the subsequent envd requests.
		EnvdAccessToken: b.d.envdToken(sb),
	}
}

// e2bInternalPort reports ports that belong to the sandbox's control plane and
// must never be reachable through the generic E2B port proxy.
func e2bInternalPort(port int) bool {
	switch port {
	case 8080: // toolbox API (execute/files/process)
		return true
	}
	return false
}

// e2bSensitivePort reports ports that expose an interactive desktop or a
// debugger, which must not be anonymous even on the capability-based E2B host.
func e2bSensitivePort(port int) bool {
	switch port {
	case 5900, 6080, 6901, 9222, 9223:
		return true
	}
	return false
}

// verifyFileSignature checks the v1 signature the official SDK puts on
// download_url/upload_url. The signature is
//
//	v1_ base64raw(sha256("<path>:<operation>:<user>:<envdToken>[:<expiration>]"))
//
// over the sandbox's own envd token, so possession of the URL is the capability
// while an unrelated sandbox's token cannot forge it.
func (d e2bDeps) verifyFileSignature(sandbox, path, operation, user, signature string, expiration int64) bool {
	if sandbox == "" || path == "" || signature == "" {
		return false
	}
	sb, ok := d.sandboxes.Get(sandbox)
	if !ok {
		return false
	}
	token := sb.Labels[e2bEnvdTokenLabel]
	if token == "" {
		return false
	}
	if expiration > 0 && time.Now().Unix() > expiration {
		return false
	}
	raw := path + ":" + operation + ":" + user + ":" + token
	if expiration > 0 {
		raw += ":" + strconv.FormatInt(expiration, 10)
	}
	sum := sha256.Sum256([]byte(raw))
	want := "v1_" + base64.RawStdEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(want), []byte(signature)) == 1
}

// envdToken returns (creating if needed) a stable per-sandbox envd access
// token, stored in the sandbox labels so it survives and the authenticator can
// recognise it.
func (d e2bDeps) envdToken(sb *podpkg.SandboxInfo) string {
	if tok := sb.Labels[e2bEnvdTokenLabel]; tok != "" {
		return tok
	}
	tok, _ := e2bcompat.GenerateAPIKey()
	_ = d.sandboxes.Update(sb.Name, func(s *podpkg.SandboxInfo) {
		if s.Labels == nil {
			s.Labels = map[string]string{}
		}
		s.Labels[e2bEnvdTokenLabel] = tok
	})
	return tok
}

const e2bEnvdTokenLabel = "e2b.envd-token"

// E2B metadata + template are stored in SandboxInfo.Labels under a namespace so
// they don't collide with SandrPod's own labels.
const (
	e2bMetaPrefix    = "e2b.meta/"
	e2bTemplateLabel = "e2b.template"
)

func e2bMetaFromLabels(labels map[string]string) map[string]string {
	var out map[string]string
	for k, v := range labels {
		if suffix, ok := strings.CutPrefix(k, e2bMetaPrefix); ok {
			if out == nil {
				out = map[string]string{}
			}
			out[suffix] = v
		}
	}
	return out
}

func e2bTemplateFromLabels(labels map[string]string) string {
	if t := labels[e2bTemplateLabel]; t != "" {
		return t
	}
	return "base"
}

// metaMatches reports whether meta contains every key=value in filter.
func metaMatches(meta, filter map[string]string) bool {
	for k, v := range filter {
		if meta[k] != v {
			return false
		}
	}
	return true
}

func stateFor(sb *podpkg.SandboxInfo) e2bcompat.SandboxState {
	if sb.State == podpkg.StateStopped {
		return e2bcompat.StatePaused
	}
	return e2bcompat.StateRunning
}

// ─── EnvdBackend (toolbox proxy) ──────────────────────────────────────────────

type e2bEnvdBackend struct{ d e2bDeps }

func (b *e2bEnvdBackend) Stat(name, path string) (e2bcompat.EntryInfo, error) {
	var fi toolboxFileInfo
	if err := b.d.toolboxJSON(name, http.MethodGet, "files/info", url.Values{"path": {path}}, nil, &fi); err != nil {
		return e2bcompat.EntryInfo{}, err
	}
	return fi.toEntry(), nil
}

func (b *e2bEnvdBackend) ListDir(name, path string, _ uint32) ([]e2bcompat.EntryInfo, error) {
	var resp struct {
		Files []toolboxFileInfo `json:"files"`
	}
	if err := b.d.toolboxJSON(name, http.MethodGet, "files", url.Values{"path": {path}}, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]e2bcompat.EntryInfo, 0, len(resp.Files))
	for _, fi := range resp.Files {
		out = append(out, fi.toEntry())
	}
	return out, nil
}

func (b *e2bEnvdBackend) MakeDir(name, path string) (e2bcompat.EntryInfo, error) {
	if err := b.d.toolboxJSON(name, http.MethodPost, "files/folder", url.Values{"path": {path}}, nil, nil); err != nil {
		return e2bcompat.EntryInfo{}, err
	}
	return e2bcompat.EntryInfo{Name: baseName(path), Path: path, Type: e2bcompat.FileTypeDirectory}, nil
}

func (b *e2bEnvdBackend) Move(name, src, dst string) (e2bcompat.EntryInfo, error) {
	q := url.Values{"source": {src}, "destination": {dst}}
	if err := b.d.toolboxJSON(name, http.MethodPost, "files/move", q, nil, nil); err != nil {
		return e2bcompat.EntryInfo{}, err
	}
	return e2bcompat.EntryInfo{Name: baseName(dst), Path: dst, Type: e2bcompat.FileTypeFile}, nil
}

func (b *e2bEnvdBackend) Remove(name, path string) error {
	return b.d.toolboxJSON(name, http.MethodDelete, "files/delete", url.Values{"path": {path}}, nil, nil)
}

func (b *e2bEnvdBackend) ReadFile(name, path string) ([]byte, error) {
	resp, err := b.d.toolboxDo(name, http.MethodGet, "files/download", url.Values{"path": {path}}, nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, e2bcompat.NotFoundError{Msg: "file not found"}
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("read %s: status %d", path, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func (b *e2bEnvdBackend) WriteFile(name, path string, data []byte) (e2bcompat.EntryInfo, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", baseName(path))
	fw.Write(data)
	mw.Close()
	resp, err := b.d.toolboxDo(name, http.MethodPost, "files/upload", url.Values{"path": {path}}, &buf, mw.FormDataContentType())
	if err != nil {
		return e2bcompat.EntryInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return e2bcompat.EntryInfo{}, fmt.Errorf("write %s: %s", path, strings.TrimSpace(string(body)))
	}
	return e2bcompat.EntryInfo{Name: baseName(path), Path: path, Type: e2bcompat.FileTypeFile, Size: int64(len(data))}, nil
}

func (b *e2bEnvdBackend) StartProcess(name string, cfg e2bcompat.ProcessConfig) (e2bcompat.ProcResult, error) {
	// E2B commands.run sends an argv (often cmd="/bin/bash", args=["-l","-c",
	// "<script>"]). Extract the actual script after a "-c" flag; otherwise run
	// the reconstructed command line.
	code := cfg.Cmd
	if len(cfg.Args) > 0 {
		code = strings.TrimSpace(cfg.Cmd + " " + strings.Join(cfg.Args, " "))
		for i, a := range cfg.Args {
			if a == "-c" && i+1 < len(cfg.Args) {
				code = cfg.Args[i+1]
				break
			}
		}
	}
	reqBody := map[string]any{"language": "bash", "code": code, "timeout": 120}
	var res struct {
		ExitCode int    `json:"exit_code"`
		Stdout   string `json:"stdout"`
		Stderr   string `json:"stderr"`
	}
	if err := b.d.toolboxJSON(name, http.MethodPost, "process", nil, reqBody, &res); err != nil {
		return e2bcompat.ProcResult{}, err
	}
	return e2bcompat.ProcResult{
		PID: 1, Stdout: []byte(res.Stdout), Stderr: []byte(res.Stderr), ExitCode: int32(res.ExitCode),
	}, nil
}

// ─── EnvdProcBackend: pid-addressed process table (toolbox /procmgr/*) ─────────

// StartProc spawns a process via the managed table and returns its live event
// stream. E2B's argv (e.g. /bin/bash -l -c "<script>") is run verbatim.
func (b *e2bEnvdBackend) StartProc(name string, cfg e2bcompat.ProcessConfig, pty *e2bcompat.PTYSize, stdin bool) (io.ReadCloser, error) {
	reqBody := map[string]any{"cmd": cfg.Cmd, "args": cfg.Args, "envs": cfg.Envs}
	if cfg.Cwd != nil {
		reqBody["cwd"] = *cfg.Cwd
	}
	if pty != nil {
		reqBody["pty"] = true
		reqBody["rows"] = pty.Rows
		reqBody["cols"] = pty.Cols
	}
	var sr struct {
		PID uint32 `json:"pid"`
	}
	if err := b.d.toolboxJSON(name, http.MethodPost, "procmgr/start", nil, reqBody, &sr); err != nil {
		return nil, err
	}
	return b.d.toolboxStream(name, http.MethodGet, "procmgr/stream", url.Values{"pid": {strconv.FormatUint(uint64(sr.PID), 10)}})
}

// ConnectProc re-attaches to a running process's output stream by pid.
func (b *e2bEnvdBackend) ConnectProc(name string, pid uint32) (io.ReadCloser, error) {
	return b.d.toolboxStream(name, http.MethodGet, "procmgr/stream", url.Values{"pid": {strconv.FormatUint(uint64(pid), 10)}})
}

// ListProcs returns the running processes.
func (b *e2bEnvdBackend) ListProcs(name string) ([]e2bcompat.ProcInfo, error) {
	var raw []struct {
		PID  uint32   `json:"pid"`
		Tag  string   `json:"tag"`
		Cmd  string   `json:"cmd"`
		Args []string `json:"args"`
		Cwd  string   `json:"cwd"`
	}
	if err := b.d.toolboxJSON(name, http.MethodGet, "procmgr/list", nil, nil, &raw); err != nil {
		return nil, err
	}
	out := make([]e2bcompat.ProcInfo, 0, len(raw))
	for _, p := range raw {
		out = append(out, e2bcompat.ProcInfo{PID: p.PID, Tag: p.Tag, Cmd: p.Cmd, Args: p.Args, Cwd: p.Cwd})
	}
	return out, nil
}

// SendProcInput writes to a process's stdin (or PTY master when isPTY).
func (b *e2bEnvdBackend) SendProcInput(name string, pid uint32, data []byte, isPTY bool) error {
	return b.d.toolboxJSON(name, http.MethodPost, "procmgr/input", nil,
		map[string]any{"pid": pid, "data": data, "pty": isPTY}, nil)
}

// SignalProc sends a signal (kill) to a process.
func (b *e2bEnvdBackend) SignalProc(name string, pid uint32, signal int32) error {
	return b.d.toolboxJSON(name, http.MethodPost, "procmgr/signal", nil,
		map[string]any{"pid": pid, "signal": signal}, nil)
}

// ResizeProc resizes a PTY process's window.
func (b *e2bEnvdBackend) ResizeProc(name string, pid uint32, rows, cols uint32) error {
	return b.d.toolboxJSON(name, http.MethodPost, "procmgr/resize", nil,
		map[string]any{"pid": pid, "rows": rows, "cols": cols}, nil)
}

// CloseProcStdin closes a process's stdin.
func (b *e2bEnvdBackend) CloseProcStdin(name string, pid uint32) error {
	return b.d.toolboxJSON(name, http.MethodPost, "procmgr/stdin-close", nil,
		map[string]any{"pid": pid}, nil)
}

// ─── EnvdWatchBackend: directory watch (toolbox /watch/*) ──────────────────────

// CreateWatcher starts watching a directory and returns a watcher id.
func (b *e2bEnvdBackend) CreateWatcher(name, path string, recursive bool) (string, error) {
	var res struct {
		WatcherID string `json:"watcher_id"`
	}
	err := b.d.toolboxJSON(name, http.MethodPost, "watch/create", nil,
		map[string]any{"path": path, "recursive": recursive}, &res)
	return res.WatcherID, err
}

// GetWatcherEvents drains the events accrued for a watcher.
func (b *e2bEnvdBackend) GetWatcherEvents(name, watcherID string) ([]e2bcompat.WatchEvent, error) {
	var res struct {
		Events []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"events"`
	}
	if err := b.d.toolboxJSON(name, http.MethodGet, "watch/events",
		url.Values{"id": {watcherID}}, nil, &res); err != nil {
		return nil, err
	}
	out := make([]e2bcompat.WatchEvent, 0, len(res.Events))
	for _, ev := range res.Events {
		out = append(out, e2bcompat.WatchEvent{Name: ev.Name, Type: watchTypeToE2B(ev.Type)})
	}
	return out, nil
}

// RemoveWatcher stops a watcher.
func (b *e2bEnvdBackend) RemoveWatcher(name, watcherID string) error {
	return b.d.toolboxJSON(name, http.MethodPost, "watch/remove", nil,
		map[string]any{"watcher_id": watcherID}, nil)
}

// watchTypeToE2B maps the toolbox event-type name to the E2B EventType enum name.
func watchTypeToE2B(t string) string {
	switch t {
	case "create":
		return "EVENT_TYPE_CREATE"
	case "write":
		return "EVENT_TYPE_WRITE"
	case "remove":
		return "EVENT_TYPE_REMOVE"
	case "rename":
		return "EVENT_TYPE_RENAME"
	case "chmod":
		return "EVENT_TYPE_CHMOD"
	}
	return "EVENT_TYPE_UNSPECIFIED"
}

// toolboxFileInfo mirrors pkg/toolbox FileInfo ({name,path,is_dir,size}).
type toolboxFileInfo struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

func (fi toolboxFileInfo) toEntry() e2bcompat.EntryInfo {
	t := e2bcompat.FileTypeFile
	if fi.IsDir {
		t = e2bcompat.FileTypeDirectory
	}
	return e2bcompat.EntryInfo{Name: fi.Name, Path: fi.Path, Type: t, Size: fi.Size}
}

func baseName(p string) string {
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

// randToken returns n hex bytes of randomness for a sandbox name.
func randToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failing is catastrophic and should never happen.
		panic("crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// statusRecorder captures the response status for debug logging.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) { s.status = code; s.ResponseWriter.WriteHeader(code) }

// headerNames lists request header keys for debug logging.
func headerNames(r *http.Request) []string {
	names := make([]string, 0, len(r.Header))
	for k := range r.Header {
		names = append(names, k)
	}
	return names
}
