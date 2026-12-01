package mcpbridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// ChildState is the lifecycle state of a single stdio child.
type ChildState string

const (
	StateStarting   ChildState = "starting"
	StateReady      ChildState = "ready"
	StateFailed     ChildState = "failed"
	StateRestarting ChildState = "restarting"
	StateStopped    ChildState = "stopped"
	// StateWaitingAuth parks an auth=oauth child that needs its one-time
	// browser consent. The supervisor deliberately leaves it alone (no restart
	// hammering); the OAuth callback completing moves it on via a restart.
	StateWaitingAuth ChildState = "waiting_auth"
)

// childTransport is the subset of the mcp-go client we actually use. Defined
// as an interface so tests can plug in a fake without spawning a process.
type childTransport interface {
	Start(ctx context.Context) error
	Initialize(ctx context.Context, req mcp.InitializeRequest) (*mcp.InitializeResult, error)
	ListTools(ctx context.Context, req mcp.ListToolsRequest) (*mcp.ListToolsResult, error)
	CallTool(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error)
	// ListResources / ReadResource back the resources surface. Most MCP
	// servers do not implement them and answer -32601; the child only calls
	// them after initialize reports the resources capability.
	ListResources(ctx context.Context, req mcp.ListResourcesRequest) (*mcp.ListResourcesResult, error)
	ReadResource(ctx context.Context, req mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error)
	ListResourceTemplates(ctx context.Context, req mcp.ListResourceTemplatesRequest) (*mcp.ListResourceTemplatesResult, error)
	// Prompts are the third server feature beside tools and resources; the
	// same capability gate applies.
	ListPrompts(ctx context.Context, req mcp.ListPromptsRequest) (*mcp.ListPromptsResult, error)
	GetPrompt(ctx context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error)
	// Ping is used by the supervisor goroutine to detect dead children
	// (stdio child has crashed or hung). MCP defines ping as a no-op
	// JSON-RPC method; if the child can't answer, it's gone.
	Ping(ctx context.Context) error
	Close() error
}

// realChildTransport adapts *client.Client to childTransport.
type realChildTransport struct{ c *client.Client }

func (r *realChildTransport) Start(ctx context.Context) error { return r.c.Start(ctx) }
func (r *realChildTransport) Initialize(ctx context.Context, req mcp.InitializeRequest) (*mcp.InitializeResult, error) {
	return r.c.Initialize(ctx, req)
}
func (r *realChildTransport) ListTools(ctx context.Context, req mcp.ListToolsRequest) (*mcp.ListToolsResult, error) {
	return r.c.ListTools(ctx, req)
}
func (r *realChildTransport) CallTool(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return r.c.CallTool(ctx, req)
}
func (r *realChildTransport) ListResources(ctx context.Context, req mcp.ListResourcesRequest) (*mcp.ListResourcesResult, error) {
	return r.c.ListResources(ctx, req)
}
func (r *realChildTransport) ReadResource(ctx context.Context, req mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	return r.c.ReadResource(ctx, req)
}
func (r *realChildTransport) ListResourceTemplates(ctx context.Context, req mcp.ListResourceTemplatesRequest) (*mcp.ListResourceTemplatesResult, error) {
	return r.c.ListResourceTemplates(ctx, req)
}
func (r *realChildTransport) ListPrompts(ctx context.Context, req mcp.ListPromptsRequest) (*mcp.ListPromptsResult, error) {
	return r.c.ListPrompts(ctx, req)
}
func (r *realChildTransport) GetPrompt(ctx context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	return r.c.GetPrompt(ctx, req)
}
func (r *realChildTransport) Ping(ctx context.Context) error { return r.c.Ping(ctx) }
func (r *realChildTransport) Close() error                   { return r.c.Close() }

// newRealChildTransport builds the MCP client for a server entry: a spawned
// stdio subprocess (Command set) or an HTTP connection (URL set).
// Kept as a package var so tests can override it.
var newRealChildTransport = func(cfg ServerConfig) (childTransport, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.IsHTTP() {
		return newHTTPChildTransport(cfg)
	}

	envSlice := make([]string, 0, len(cfg.Env))
	for k, v := range cfg.Env {
		envSlice = append(envSlice, k+"="+v)
	}
	sort.Strings(envSlice) // deterministic ordering for the child process env

	cli, err := client.NewStdioMCPClient(cfg.Command, envSlice, cfg.Args...)
	if err != nil {
		return nil, fmt.Errorf("spawn stdio child: %w", err)
	}
	return &realChildTransport{c: cli}, nil
}

// newConfinedStdioTransport spawns a stdio child through the host's hooks: its
// environment is built from childEnv (not this process's), and wrap rewrites
// the command — into the OS sandbox — before it starts. The entry's own env is
// applied last, so a server still gets what its mcp.json entry gives it.
func newConfinedStdioTransport(cfg ServerConfig, childEnv func() []string, wrap func(*exec.Cmd) error) (childTransport, error) {
	extra := make([]string, 0, len(cfg.Env))
	for k, v := range cfg.Env {
		extra = append(extra, k+"="+v)
	}
	sort.Strings(extra)
	spawn := func(ctx context.Context, command string, _ []string, args []string) (*exec.Cmd, error) {
		cmd := exec.CommandContext(ctx, command, args...)
		base := os.Environ()
		if childEnv != nil {
			base = childEnv()
		}
		cmd.Env = overlayEnv(base, extra)
		if wrap != nil {
			if err := wrap(cmd); err != nil {
				return nil, err
			}
		}
		return cmd, nil
	}
	cli, err := client.NewStdioMCPClientWithOptions(cfg.Command, nil, cfg.Args, transport.WithCommandFunc(spawn))
	if err != nil {
		return nil, fmt.Errorf("spawn stdio child: %w", err)
	}
	return &realChildTransport{c: cli}, nil
}

// overlayEnv applies extra (KEY=VALUE) on top of base, replacing a key rather
// than appending a duplicate that getenv(3) would never return.
func overlayEnv(base, extra []string) []string {
	keys := make(map[string]bool, len(extra))
	for _, kv := range extra {
		if k, _, ok := strings.Cut(kv, "="); ok {
			keys[k] = true
		}
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		if k, _, _ := strings.Cut(kv, "="); keys[k] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

// newHTTPChildTransport connects to a remote MCP server over Streamable-HTTP
// (default) or SSE. Header values support ${ENV} / $ENV expansion so secrets
// can be referenced from the environment rather than stored in mcp.json.
func newHTTPChildTransport(cfg ServerConfig) (childTransport, error) {
	url := expandEnv(cfg.URL, cfg.Env)
	headers := make(map[string]string, len(cfg.Headers))
	for k, v := range cfg.Headers {
		headers[k] = expandEnv(v, cfg.Env)
	}

	var (
		cli *client.Client
		err error
	)
	switch strings.ToLower(strings.TrimSpace(cfg.Type)) {
	case "sse":
		var opts []transport.ClientOption
		if len(headers) > 0 {
			opts = append(opts, transport.WithHeaders(headers))
		}
		cli, err = client.NewSSEMCPClient(url, opts...)
	case "", "http", "streamable-http", "streamable_http", "streamablehttp":
		var opts []transport.StreamableHTTPCOption
		if len(headers) > 0 {
			opts = append(opts, transport.WithHTTPHeaders(headers))
		}
		cli, err = client.NewStreamableHttpClient(url, opts...)
	default:
		return nil, fmt.Errorf("unknown transport type %q (use streamable-http|http|sse)", cfg.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("create http MCP client: %w", err)
	}
	return &realChildTransport{c: cli}, nil
}

// expandEnv expands ${VAR} / $VAR in s, preferring the per-server env map and
// falling back to the process environment.
func expandEnv(s string, env map[string]string) string {
	return os.Expand(s, func(k string) string {
		if v, ok := env[k]; ok {
			return v
		}
		return os.Getenv(k)
	})
}

// Child wraps a single stdio MCP server subprocess.
type Child struct {
	Name  string // mcp.json key (e.g. "github")
	Alias string // namespace prefix (defaults to Name)
	Cfg   ServerConfig

	// oauth is the bridge's OAuth machinery, set by the manager when enabled.
	// Nil means OAuth is unavailable (entries with auth=oauth fail clearly).
	oauth oauthRuntime

	// childEnv / wrapCommand are the manager's spawn hooks (ManagerOptions).
	// Both nil means a stdio child is spawned the plain way.
	childEnv    func() []string
	wrapCommand func(cmd *exec.Cmd) error

	mu           sync.RWMutex
	transport    childTransport
	tools        []mcp.Tool
	resources    []mcp.Resource
	templates    []mcp.ResourceTemplate
	prompts      []mcp.Prompt
	state        ChildState
	lastError    string
	authURL      string // set while state == StateWaitingAuth
	startedAt    time.Time
	restarts     int
	restartTimes []time.Time // sliding window for MaxRestartPerMin
	configHash   string      // set by manager for Reload diff

	// inFlight tracks tools/call invocations currently waiting on the
	// child. Used by Stop to drain gracefully — without it, SIGTERM
	// arriving mid-call leaves the caller hanging on an EOF read after
	// the subprocess is killed.
	inFlight sync.WaitGroup
}

func newChild(name string, cfg ServerConfig) *Child {
	return &Child{
		Name:  name,
		Alias: cfg.AliasOr(name),
		Cfg:   cfg,
		state: StateStopped,
	}
}

// Start spawns the child process, performs the MCP handshake, and caches the
// tools/list result. Filters via tool_allowlist / tool_denylist are applied
// before caching, so the bridge never exposes filtered tools.
func (c *Child) Start(ctx context.Context) error {
	c.mu.Lock()
	c.state = StateStarting
	c.lastError = ""
	c.authURL = ""
	c.mu.Unlock()

	t, err := c.newTransport()
	if err != nil {
		c.setFailed(err)
		return err
	}

	startupTimeout := 30 * time.Second
	if c.Cfg.Sandrpod != nil && c.Cfg.Sandrpod.StartupTimeoutSec > 0 {
		startupTimeout = time.Duration(c.Cfg.Sandrpod.StartupTimeoutSec) * time.Second
	}
	hsCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()

	if err := t.Start(hsCtx); err != nil {
		_ = t.Close()
		if c.awaitAuthorization(err) {
			return err
		}
		c.setFailed(fmt.Errorf("start transport: %w", err))
		return err
	}

	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{
		Name:    "sandrpod-mcp-bridge",
		Version: "0.1.0",
	}
	initResp, err := t.Initialize(hsCtx, initReq)
	if err != nil {
		_ = t.Close()
		if c.awaitAuthorization(err) {
			return err
		}
		c.setFailed(fmt.Errorf("initialize: %w", err))
		return err
	}

	listResp, err := t.ListTools(hsCtx, mcp.ListToolsRequest{})
	if err != nil {
		_ = t.Close()
		c.setFailed(fmt.Errorf("tools/list: %w", err))
		return err
	}

	tools := filterTools(listResp.Tools, c.Cfg.Sandrpod)

	// Resources are optional. Ask only when initialize advertised the
	// capability — most servers do not, and calling anyway earns a -32601
	// on every start. A server that advertises it but then fails the list
	// is degraded to "no resources", never to StateFailed: its tools still
	// work, and MCP Apps is the only thing that misses out.
	var resources []mcp.Resource
	var templates []mcp.ResourceTemplate
	if initResp != nil && initResp.Capabilities.Resources != nil {
		if rr, rerr := t.ListResources(hsCtx, mcp.ListResourcesRequest{}); rerr == nil && rr != nil {
			resources = filterResources(rr.Resources, c.Cfg.Sandrpod)
		}
		// Templates ride on the same capability. A server may declare
		// resources and implement only one of the two lists, so this is
		// tolerated separately.
		if tr, terr := t.ListResourceTemplates(hsCtx, mcp.ListResourceTemplatesRequest{}); terr == nil && tr != nil {
			// Templates go through the same allow/deny lists as concrete
			// resources: a denied template used to stay readable through any
			// expansion of it.
			templates = filterResourceTemplates(tr.ResourceTemplates, c.Cfg.Sandrpod)
		}
	}

	// Prompts, likewise gated on the declared capability.
	var prompts []mcp.Prompt
	if initResp != nil && initResp.Capabilities.Prompts != nil {
		if pr, perr := t.ListPrompts(hsCtx, mcp.ListPromptsRequest{}); perr == nil && pr != nil {
			prompts = filterPrompts(pr.Prompts, c.Cfg.Sandrpod)
		}
	}

	c.mu.Lock()
	c.transport = t
	c.tools = tools
	c.resources = resources
	c.templates = templates
	c.prompts = prompts
	c.state = StateReady
	c.startedAt = time.Now()
	c.mu.Unlock()

	return nil
}

// Stop closes the underlying transport (which SIGTERMs the subprocess).
// Safe to call multiple times.
func (c *Child) Stop(_ context.Context) error {
	c.mu.Lock()
	t := c.transport
	c.transport = nil
	c.tools = nil
	c.resources = nil
	c.templates = nil
	c.prompts = nil
	c.state = StateStopped
	c.mu.Unlock()
	if t == nil {
		return nil
	}
	return t.Close()
}

// Tools returns a copy of the cached tools slice. Safe for concurrent use.
func (c *Child) Tools() []mcp.Tool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]mcp.Tool, len(c.tools))
	copy(out, c.tools)
	return out
}

// Resources returns a copy of the cached resource slice. Empty for the
// majority of servers, which expose no resources at all.
func (c *Child) Resources() []mcp.Resource {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]mcp.Resource, len(c.resources))
	copy(out, c.resources)
	return out
}

// ResourceTemplates returns a copy of the cached template slice.
func (c *Child) ResourceTemplates() []mcp.ResourceTemplate {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]mcp.ResourceTemplate, len(c.templates))
	copy(out, c.templates)
	return out
}

// Prompts returns a copy of the cached prompt slice.
func (c *Child) Prompts() []mcp.Prompt {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]mcp.Prompt, len(c.prompts))
	copy(out, c.prompts)
	return out
}

// State returns the current lifecycle state.
func (c *Child) State() ChildState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state
}

// LastError returns the most recent failure reason, if any.
func (c *Child) LastError() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastError
}

// CallTool proxies a call to the child. Returns an error if the child is not
// ready or the tool was filtered out.
//
// The in-flight WaitGroup is incremented while the call is outstanding so
// Stop / WaitDrain can wait for it to complete before killing the child.
func (c *Child) CallTool(ctx context.Context, name string, args any) (*mcp.CallToolResult, error) {
	c.mu.RLock()
	t := c.transport
	state := c.state
	tools := c.tools
	c.mu.RUnlock()

	if state != StateReady || t == nil {
		return nil, fmt.Errorf("child %s not ready (state=%s)", c.Name, state)
	}
	if !toolKnown(tools, name) {
		return nil, fmt.Errorf("tool %s not exposed by child %s", name, c.Name)
	}

	c.inFlight.Add(1)
	defer c.inFlight.Done()

	req := mcp.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	return t.CallTool(ctx, req)
}

// ReadResource proxies a resources/read to the child, with the same readiness
// check and in-flight accounting as CallTool — a read outstanding when Stop
// arrives must be drained too, or the caller hangs on an EOF after the
// subprocess dies.
func (c *Child) ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error) {
	c.mu.RLock()
	t := c.transport
	state := c.state
	resources := c.resources
	templates := c.templates
	c.mu.RUnlock()

	if state != StateReady || t == nil {
		return nil, fmt.Errorf("child %s not ready (state=%s)", c.Name, state)
	}
	// A template expansion is never in the concrete list — the host built
	// doc://intro/body out of doc://{section}/body. Fall back to matching
	// the declared templates rather than waving every URI through, so a
	// child that publishes one template does not become readable at any
	// address the caller invents.
	if !resourceKnown(resources, uri) && !templateMatches(templates, uri) {
		return nil, fmt.Errorf("resource %s not exposed by child %s", uri, c.Name)
	}

	c.inFlight.Add(1)
	defer c.inFlight.Done()

	req := mcp.ReadResourceRequest{}
	req.Params.URI = uri
	return t.ReadResource(ctx, req)
}

// GetPrompt proxies a prompts/get, with the readiness check and in-flight
// accounting CallTool and ReadResource use.
func (c *Child) GetPrompt(ctx context.Context, name string, args map[string]string) (*mcp.GetPromptResult, error) {
	c.mu.RLock()
	t := c.transport
	state := c.state
	prompts := c.prompts
	c.mu.RUnlock()

	if state != StateReady || t == nil {
		return nil, fmt.Errorf("child %s not ready (state=%s)", c.Name, state)
	}
	if !promptKnown(prompts, name) {
		return nil, fmt.Errorf("prompt %s not exposed by child %s", name, c.Name)
	}

	c.inFlight.Add(1)
	defer c.inFlight.Done()

	req := mcp.GetPromptRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	return t.GetPrompt(ctx, req)
}

// WaitDrain blocks until all in-flight CallTool invocations on this child
// have returned, or ctx is cancelled. Returns true on clean drain, false
// if the context deadline fired first.
func (c *Child) WaitDrain(ctx context.Context) bool {
	done := make(chan struct{})
	go func() {
		c.inFlight.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// newTransport builds the MCP client for this child. Entries that opted into
// OAuth get the OAuth-aware client (token attach + refresh from the store);
// everything else takes the plain path. Deliberately NOT auto-detected: the
// OAuth transport refuses to send requests before a token exists, which would
// break ordinary no-auth remote servers.
func (c *Child) newTransport() (childTransport, error) {
	if !c.Cfg.WantsOAuth() {
		if !c.Cfg.IsHTTP() && (c.childEnv != nil || c.wrapCommand != nil) {
			if err := c.Cfg.Validate(); err != nil {
				return nil, err
			}
			return newConfinedStdioTransport(c.Cfg, c.childEnv, c.wrapCommand)
		}
		return newRealChildTransport(c.Cfg)
	}
	if err := c.Cfg.Validate(); err != nil {
		return nil, err
	}
	if c.oauth == nil {
		return nil, fmt.Errorf("server %q requests auth=oauth but OAuth is not enabled on this bridge", c.Name)
	}
	return c.oauth.transportFor(c.Name, c.Cfg)
}

// awaitAuthorization inspects a startup error: when it is mcp-go's
// authorization-required signal (no token stored yet, or the server rejected
// the stored one), it kicks off the OAuth flow — discovery, dynamic client
// registration, authorization URL — parks the child in waiting_auth, and
// notifies the operator hook (e.g. browser open). Reports whether the error
// was consumed as an auth handoff.
func (c *Child) awaitAuthorization(err error) bool {
	if c.oauth == nil || !client.IsOAuthAuthorizationRequiredError(err) {
		return false
	}
	handler := client.GetOAuthHandler(err)
	if handler == nil {
		return false
	}
	// Fresh context: the handshake context may be near (or past) its deadline,
	// and discovery+DCR are quick HTTP calls to the authorization server.
	actx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	authURL, aerr := c.oauth.begin(actx, c.Name, handler)
	if aerr != nil {
		c.setFailed(fmt.Errorf("oauth authorization setup: %w", aerr))
		return true
	}
	c.setWaitingAuth(authURL)
	c.oauth.notify(c.Name, authURL)
	return true
}

func (c *Child) setWaitingAuth(authURL string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = StateWaitingAuth
	c.authURL = authURL
	c.lastError = "authorization required — approve in the browser"
}

// AuthURL returns the pending authorization URL ("" unless waiting_auth).
func (c *Child) AuthURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.authURL
}

func (c *Child) setFailed(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = StateFailed
	if err != nil {
		c.lastError = err.Error()
	}
}

// setFailedReason marks the child failed with a free-form reason string.
// Used when the cause isn't a wrapped error (e.g. permission denial).
func (c *Child) setFailedReason(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = StateFailed
	c.lastError = reason
}

// Ping probes the child via the MCP ping method. Returns error if the
// child is not ready or the ping fails (transport dead / timeout).
func (c *Child) Ping(ctx context.Context) error {
	c.mu.RLock()
	t := c.transport
	state := c.state
	c.mu.RUnlock()
	if state != StateReady || t == nil {
		return ErrChildNotReady
	}
	return t.Ping(ctx)
}

// recordRestartAttempt returns true if a restart is allowed under the
// per-minute rate limit and bumps the sliding-window counter; false if
// the limit was already hit.
func (c *Child) recordRestartAttempt(maxPerMin int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	kept := c.restartTimes[:0]
	for _, ts := range c.restartTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	c.restartTimes = kept
	if len(c.restartTimes) >= maxPerMin {
		return false
	}
	c.restartTimes = append(c.restartTimes, now)
	return true
}

// restartState returns the restart counter and a copy of the sliding window,
// under the lock: both are also read while a child is being replaced, and a
// shared slice would race with recordRestartAttempt.
func (c *Child) restartState() (int, []time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.restarts, append([]time.Time(nil), c.restartTimes...)
}

func toolKnown(tools []mcp.Tool, name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

// templateMatches reports whether uri is an expansion of one of the child's
// declared templates. uritemplate compiles each to a regexp, so this is the
// library's own notion of "matches", not a prefix guess.
func templateMatches(templates []mcp.ResourceTemplate, uri string) bool {
	for _, t := range templates {
		if t.URITemplate == nil || t.URITemplate.Template == nil {
			continue
		}
		if re := t.URITemplate.Regexp(); re != nil && re.MatchString(uri) {
			return true
		}
	}
	return false
}

func resourceKnown(resources []mcp.Resource, uri string) bool {
	for _, r := range resources {
		if r.URI == uri {
			return true
		}
	}
	return false
}

func promptKnown(prompts []mcp.Prompt, name string) bool {
	for _, p := range prompts {
		if p.Name == name {
			return true
		}
	}
	return false
}

// filterPrompts is filterTools keyed on prompt name, with its own lists for
// the same reason resources have theirs: a name that identifies a tool does
// not identify a prompt.
func filterPrompts(in []mcp.Prompt, opts *SandrpodOpts) []mcp.Prompt {
	if opts == nil {
		return in
	}
	allow := opts.PromptAllowlist
	deny := opts.PromptDenylist
	if len(allow) == 0 && len(deny) == 0 {
		return in
	}
	out := make([]mcp.Prompt, 0, len(in))
	for _, p := range in {
		if len(allow) > 0 && !slices.Contains(allow, p.Name) {
			continue
		}
		if slices.Contains(deny, p.Name) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// filterResources applies the same allow/deny discipline as filterTools, but
// against its own pair of lists — see the note on SandrpodOpts for why they
// cannot be shared with the tool lists.
func filterResources(in []mcp.Resource, opts *SandrpodOpts) []mcp.Resource {
	if opts == nil {
		return in
	}
	allow := opts.ResourceAllowlist
	deny := opts.ResourceDenylist
	if len(allow) == 0 && len(deny) == 0 {
		return in
	}
	out := make([]mcp.Resource, 0, len(in))
	for _, r := range in {
		if len(allow) > 0 && !slices.Contains(allow, r.URI) {
			continue
		}
		if slices.Contains(deny, r.URI) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// filterResourceTemplates applies the resource allow/deny lists to resource
// templates. The template URI is what an operator names in the lists, so that
// is what is compared; an expansion of a filtered-out template then no longer
// matches anything in Child.ReadResource.
func filterResourceTemplates(in []mcp.ResourceTemplate, opts *SandrpodOpts) []mcp.ResourceTemplate {
	if opts == nil {
		return in
	}
	allow := opts.ResourceAllowlist
	deny := opts.ResourceDenylist
	if len(allow) == 0 && len(deny) == 0 {
		return in
	}
	out := make([]mcp.ResourceTemplate, 0, len(in))
	for _, tpl := range in {
		uri := ""
		if tpl.URITemplate != nil {
			uri = tpl.URITemplate.Raw()
		}
		if len(allow) > 0 && !slices.Contains(allow, uri) {
			continue
		}
		if slices.Contains(deny, uri) {
			continue
		}
		out = append(out, tpl)
	}
	return out
}

func filterTools(in []mcp.Tool, opts *SandrpodOpts) []mcp.Tool {
	if opts == nil {
		return in
	}
	allow := opts.ToolAllowlist
	deny := opts.ToolDenylist
	if len(allow) == 0 && len(deny) == 0 {
		return in
	}
	out := make([]mcp.Tool, 0, len(in))
	for _, t := range in {
		if len(allow) > 0 && !slices.Contains(allow, t.Name) {
			continue
		}
		if slices.Contains(deny, t.Name) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// ErrChildNotReady is returned by methods called on a non-ready child.
var ErrChildNotReady = errors.New("mcp child not ready")
