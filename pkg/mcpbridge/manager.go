package mcpbridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/yosida95/uritemplate/v3"
)

// RestartPolicy values mirror systemd / Docker conventions.
const (
	RestartAlways    = "always"
	RestartOnFailure = "on-failure"
	RestartNever     = "never"
)

const (
	defaultRestartPolicy    = RestartAlways
	defaultMaxRestartPerMin = 3
	defaultPingInterval     = 20 * time.Second
	defaultPingTimeout      = 5 * time.Second

	// Restart backoff parameters. A child that died once gets back up
	// quickly (1s); each consecutive failure doubles the wait. The cap
	// is below the per-minute restart limit so the rate-limit gate is
	// what ultimately stops a hopelessly-broken child, not the backoff.
	restartBackoffBase = 1 * time.Second
	restartBackoffMax  = 30 * time.Second
)

// ManagerOptions configures a ChildManager.
type ManagerOptions struct {
	ConfigPath string
	Permission PermissionGate
	Audit      AuditSink
	Logger     *log.Logger

	// HotReload enables fsnotify on ConfigPath. The manager will diff the new
	// config against the running set and restart only changed entries.
	HotReload bool

	// SupervisorInterval is the per-child ping interval used to detect dead
	// stdio children. Zero uses defaultPingInterval.
	SupervisorInterval time.Duration

	// OAuth enables the browser OAuth flow for entries with `"auth": "oauth"`.
	// Nil disables it (such entries fail with a clear error). See oauth.go.
	OAuth *OAuthOptions

	// ChildEnv, when set, is the base environment of every stdio child in
	// place of this process's own (the entry's env is applied on top). A host
	// that confines what it spawns passes the environment it gives its other
	// children — the egress proxy, masked credentials — so an MCP server gets
	// the same, not the host's real secrets.
	ChildEnv func() []string
	// WrapCommand, when set, rewrites each stdio child's command before it
	// starts, e.g. to run it inside the host's OS sandbox. An error refuses
	// the spawn rather than starting the child unconfined.
	WrapCommand func(cmd *exec.Cmd) error
}

// ChildManager owns the set of stdio children.
type ChildManager struct {
	opts ManagerOptions

	mu          sync.RWMutex
	children    map[string]*Child
	fqIndex     map[string]fqEntry
	uriIndex    map[string]uriEntry
	promptIndex map[string]fqEntry

	onChange []func()

	// oauth is the shared broker (callback server + pending auth table);
	// nil when OAuth is disabled.
	oauth *oauthBroker

	// supervisor goroutine bookkeeping. Guarded by lifecycleMu: Start sets
	// these, Stop and Shutdown clear them, and the watcher goroutine reads the
	// context — three goroutines, so plain fields are a data race.
	lifecycleMu      sync.Mutex
	supervisorCtx    context.Context
	supervisorCancel context.CancelFunc
	watcher          *fsnotify.Watcher
}

type fqEntry struct {
	childName    string
	originalName string
}

// uriEntry is fqEntry's counterpart for resources: it maps a bridged,
// alias-namespaced URI back to the child that owns it and the URI that
// child actually knows.
type uriEntry struct {
	childName   string
	originalURI string
}

// NewManager constructs a manager but does not start it.
func NewManager(opts ManagerOptions) *ChildManager {
	if opts.Permission == nil {
		opts.Permission = allowAllGate{}
	}
	if opts.Audit == nil {
		opts.Audit = nopAuditSink{}
	}
	if opts.Logger == nil {
		opts.Logger = log.Default()
	}
	if opts.SupervisorInterval <= 0 {
		opts.SupervisorInterval = defaultPingInterval
	}
	return &ChildManager{
		opts:        opts,
		children:    map[string]*Child{},
		fqIndex:     map[string]fqEntry{},
		uriIndex:    map[string]uriEntry{},
		promptIndex: map[string]fqEntry{},
	}
}

// Start loads the config, spawns every enabled child, and (optionally)
// arms the supervisor + fsnotify watcher.
//
// Two failure modes are tolerated by design:
//
//  1. A single child failing to spawn — the others continue, the failed
//     one is marked Failed and shows up in /mcp/manifest with last_error.
//  2. The config file being absent at start time — the manager comes up
//     with zero children, the watcher is still armed on the parent dir,
//     and a later create/write triggers a normal reload. This makes
//     "install sandrpod-agent before creating mcp.json" work the way
//     users actually do it, rather than failing the bridge permanently.
//
// Parse errors (file present but malformed JSON) still surface as a
// hard error — silently swallowing bad JSON would mask configuration
// mistakes that the user wants to fix.
func (m *ChildManager) Start(ctx context.Context) error {
	// OAuth broker binds its loopback callback listener before any child
	// spawns: the redirect URI must be known when the OAuth client is built.
	if m.opts.OAuth != nil && m.oauth == nil {
		b := newOAuthBroker(*m.opts.OAuth, m.opts.Logger)
		if err := b.listen(); err != nil {
			m.opts.Logger.Printf("mcpbridge: %v — OAuth disabled, auth=oauth entries will fail", err)
		} else {
			b.restartChild = func(name string) {
				if err := m.RestartServer(context.Background(), name); err != nil {
					m.opts.Logger.Printf("mcpbridge: restart after oauth %q: %v", name, err)
				}
			}
			b.failChild = func(name, reason string) {
				m.mu.RLock()
				c := m.children[name]
				m.mu.RUnlock()
				if c != nil {
					c.setFailedReason(reason)
				}
			}
			m.lifecycleMu.Lock()
			m.oauth = b
			m.lifecycleMu.Unlock()
		}
	}

	cfg, err := LoadConfig(m.opts.ConfigPath)
	switch {
	case err == nil:
		m.mu.Lock()
		for _, name := range cfg.SortedKeys() {
			sc := cfg.McpServers[name]
			m.spawnLocked(ctx, name, sc)
		}
		m.rebuildIndexLocked()
		m.mu.Unlock()
	case errors.Is(err, os.ErrNotExist):
		m.opts.Logger.Printf("mcpbridge: config %s not present yet — starting with no servers; will pick up on create",
			m.opts.ConfigPath)
	default:
		return err
	}

	// Long-lived supervisor uses a derived context independent of the
	// passed-in ctx so the caller can let ctx outlive a single request.
	supCtx, supCancel := context.WithCancel(context.Background())
	m.lifecycleMu.Lock()
	m.supervisorCtx, m.supervisorCancel = supCtx, supCancel
	m.lifecycleMu.Unlock()
	go m.supervisorLoop(supCtx)

	if m.opts.HotReload {
		if err := m.startWatcher(supCtx); err != nil {
			m.opts.Logger.Printf("mcpbridge: fsnotify watcher failed: %v (hot-reload disabled)", err)
		}
	}
	return nil
}

// stopLifecycle cancels the supervisor and closes the watcher and the OAuth
// callback listener. Safe to call twice; every field is cleared once closed.
func (m *ChildManager) stopLifecycle() {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	if m.supervisorCancel != nil {
		m.supervisorCancel()
		m.supervisorCancel = nil
	}
	if m.watcher != nil {
		_ = m.watcher.Close()
		m.watcher = nil
	}
	if m.oauth != nil {
		m.oauth.close()
		m.oauth = nil
	}
}

// Stop is the abrupt-termination path: cancels the supervisor, closes
// the watcher, kills every child. In-flight tools/call invocations are
// abandoned. Prefer Shutdown for graceful termination.
func (m *ChildManager) Stop(ctx context.Context) error {
	m.stopLifecycle()

	m.mu.Lock()
	defer m.mu.Unlock()
	var firstErr error
	for name, c := range m.children {
		if err := c.Stop(ctx); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("stop %s: %w", name, err)
		}
	}
	m.children = map[string]*Child{}
	m.fqIndex = map[string]fqEntry{}
	m.uriIndex = map[string]uriEntry{}
	m.promptIndex = map[string]fqEntry{}
	return firstErr
}

// Shutdown drains in-flight tools/call invocations up to drainTimeout,
// then tears everything down. The supervisor and watcher are stopped
// first so no new restart attempts or reloads kick in during drain.
//
// Returns nil on clean drain; an error describing which children didn't
// finish in time otherwise (but Stop() is still run regardless so the
// caller can ignore the error and exit).
func (m *ChildManager) Shutdown(ctx context.Context, drainTimeout time.Duration) error {
	// Halt anything that might spawn or restart children during drain. The
	// OAuth listener is part of that: a callback arriving during shutdown used
	// to restart a child through the broker.
	m.stopLifecycle()

	// Snapshot children under read lock so we can drain without
	// blocking new ones (there shouldn't be any after the supervisor
	// is stopped, but mid-flight calls keep the WaitGroup busy).
	m.mu.RLock()
	pending := make([]*Child, 0, len(m.children))
	for _, c := range m.children {
		pending = append(pending, c)
	}
	m.mu.RUnlock()

	drainCtx, cancel := context.WithTimeout(ctx, drainTimeout)
	defer cancel()

	var notDrained []string
	for _, c := range pending {
		if !c.WaitDrain(drainCtx) {
			notDrained = append(notDrained, c.Name)
		}
	}

	// Now kill the children — clean or not.
	m.mu.Lock()
	for _, c := range m.children {
		_ = c.Stop(ctx)
	}
	m.children = map[string]*Child{}
	m.fqIndex = map[string]fqEntry{}
	m.uriIndex = map[string]uriEntry{}
	m.promptIndex = map[string]fqEntry{}
	m.mu.Unlock()

	if len(notDrained) > 0 {
		return fmt.Errorf("drain timeout exceeded for: %v", notDrained)
	}
	return nil
}

// Reload re-reads the config file and applies the diff: new entries are
// spawned, removed entries are stopped, modified entries (different
// command/args/env/sandrpod opts) are restarted. Unchanged entries keep
// their existing subprocess.
//
// File-absent is handled like an empty config (all children torn down),
// so `rm ~/.sandrpod/mcp.json` is a valid "shut down all my MCP servers"
// gesture and a later recreate brings them back.
func (m *ChildManager) Reload(ctx context.Context) error {
	cfg, err := LoadConfig(m.opts.ConfigPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		cfg = &Config{McpServers: map[string]ServerConfig{}}
	}
	wantKeys := map[string]struct{}{}
	for _, k := range cfg.SortedKeys() {
		wantKeys[k] = struct{}{}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Stop removed.
	for name, c := range m.children {
		if _, keep := wantKeys[name]; !keep {
			m.opts.Logger.Printf("mcpbridge: reload — removing %q", name)
			_ = c.Stop(ctx)
			delete(m.children, name)
		}
	}
	// Add or restart-on-change.
	for _, name := range cfg.SortedKeys() {
		sc := cfg.McpServers[name]
		if existing, ok := m.children[name]; ok {
			if existing.configHash == hashServerConfig(sc) {
				continue // unchanged
			}
			m.opts.Logger.Printf("mcpbridge: reload — restarting %q (config changed)", name)
			_ = existing.Stop(ctx)
			delete(m.children, name)
		}
		m.spawnLocked(ctx, name, sc)
	}
	m.rebuildIndexLocked()
	return nil
}

// RestartServer forcibly restarts a single named child (e.g. tray UI button).
func (m *ChildManager) RestartServer(ctx context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.children[name]
	if !ok {
		return fmt.Errorf("server %q not found", name)
	}
	cfg := c.Cfg
	_ = c.Stop(ctx)
	delete(m.children, name)
	m.spawnLocked(ctx, name, cfg)
	m.rebuildIndexLocked()
	return nil
}

// DisableServer stops a server in-memory without writing back to mcp.json.
// Survives until the next Reload.
func (m *ChildManager) DisableServer(ctx context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.children[name]
	if !ok {
		return fmt.Errorf("server %q not found", name)
	}
	_ = c.Stop(ctx)
	delete(m.children, name)
	m.rebuildIndexLocked()
	return nil
}

// spawnLocked launches a single child and stores it in m.children. Caller
// must hold m.mu. Permission denials and spawn failures are recorded but
// never panic.
func (m *ChildManager) spawnLocked(ctx context.Context, name string, sc ServerConfig) {
	if !sc.IsEnabled() {
		m.opts.Logger.Printf("mcpbridge: server %q disabled, skipping", name)
		return
	}

	envKeys := make([]string, 0, len(sc.Env))
	for k := range sc.Env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	dec, gateErr := m.opts.Permission.Check(ctx, PermissionEvent{
		Source:      "mcp.spawn",
		Server:      name,
		Command:     sc.Target(),
		Args:        sc.Args,
		EnvKeys:     envKeys,
		SpawnDigest: spawnDigest(sc),
	})
	if gateErr != nil || dec != DecisionAllow {
		reason := "permission denied"
		if gateErr != nil {
			reason = gateErr.Error()
		}
		m.opts.Logger.Printf("mcpbridge: skipping %q: %s", name, reason)
		m.opts.Audit.Record(AuditEvent{
			Source:   "mcp.spawn",
			Decision: DecisionDeny,
			Server:   name,
			Reason:   reason,
		})
		// Store a denied placeholder so manifest reflects what was skipped.
		c := newChild(name, sc)
		c.setFailedReason("permission denied: " + reason)
		m.children[name] = c
		return
	}

	child := newChild(name, sc)
	m.lifecycleMu.Lock()
	oauth := m.oauth
	m.lifecycleMu.Unlock()
	if oauth != nil {
		child.oauth = oauth
	}
	child.childEnv, child.wrapCommand = m.opts.ChildEnv, m.opts.WrapCommand
	child.configHash = hashServerConfig(sc)
	if err := child.Start(ctx); err != nil {
		m.opts.Logger.Printf("mcpbridge: start %q failed: %v", name, err)
		m.opts.Audit.Record(AuditEvent{
			Source:   "mcp.spawn",
			Decision: DecisionAllow,
			Server:   name,
			Reason:   fmt.Sprintf("spawn failed: %v", err),
		})
	}
	m.children[name] = child
}

// AggregatedTools returns the union of all ready children's tools, with
// names rewritten to alias__tool form.
func (m *ChildManager) AggregatedTools() []mcp.Tool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]mcp.Tool, 0)
	names := make([]string, 0, len(m.children))
	for k := range m.children {
		names = append(names, k)
	}
	sort.Strings(names)

	seen := map[string]bool{}
	for _, name := range names {
		c := m.children[name]
		if c.State() != StateReady {
			continue
		}
		for _, t := range c.Tools() {
			fqName := qualifyName(seen, c.Alias, t.Name, c.Name)
			cloned := t
			cloned.Name = fqName
			if cloned.Description != "" {
				cloned.Description = "[" + c.Alias + "] " + cloned.Description
			} else {
				cloned.Description = "[" + c.Alias + "]"
			}
			cloned.Meta = rewriteUIResourceURI(t.Meta, c.Alias)
			out = append(out, cloned)
		}
	}
	return out
}

// rewriteUIResourceURI points an MCP Apps tool at the bridged URI.
//
// A tool declares its interface with _meta.ui.resourceUri; the host reads that
// from tools/list and fetches it with resources/read. Left alone it still says
// ui://form — the upstream URI — which the bridge's resource index does not
// know, so the read 404s, or worse, silently lands on whichever other server
// also exposes ui://form. That second failure needs two UI-bearing servers to
// appear at all, which is exactly why it survives single-server testing.
//
// The copy is deliberate and has to go two levels deep. AggregatedTools clones
// the Tool by assignment, which copies the *Meta pointer, not the Meta — and
// AdditionalFields under it is a map, another reference. Writing through
// either reaches the child's own c.tools and corrupts the upstream record for
// every later caller.
func rewriteUIResourceURI(meta *mcp.Meta, alias string) *mcp.Meta {
	if meta == nil || meta.AdditionalFields == nil {
		return meta
	}
	ui, ok := meta.AdditionalFields["ui"].(map[string]any)
	if !ok {
		return meta
	}
	uri, ok := ui["resourceUri"].(string)
	if !ok || uri == "" {
		return meta
	}

	fields := make(map[string]any, len(meta.AdditionalFields))
	maps.Copy(fields, meta.AdditionalFields)
	uiCopy := make(map[string]any, len(ui))
	maps.Copy(uiCopy, ui)
	uiCopy["resourceUri"] = fullyQualifiedURI(alias, uri)
	fields["ui"] = uiCopy

	return &mcp.Meta{ProgressToken: meta.ProgressToken, AdditionalFields: fields}
}

// AggregatedPrompts returns every ready child's prompts under alias__name,
// the same namespace scheme tools use — a prompt is identified by name, so
// unlike resources it needs no URI surgery.
func (m *ChildManager) AggregatedPrompts() []mcp.Prompt {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]mcp.Prompt, 0)
	seen := map[string]bool{}
	for _, name := range m.sortedChildNamesLocked() {
		c := m.children[name]
		if c.State() != StateReady {
			continue
		}
		for _, p := range c.Prompts() {
			cloned := p
			cloned.Name = qualifyName(seen, c.Alias, p.Name, c.Name)
			if cloned.Description != "" {
				cloned.Description = "[" + c.Alias + "] " + cloned.Description
			} else {
				cloned.Description = "[" + c.Alias + "]"
			}
			out = append(out, cloned)
		}
	}
	return out
}

// AggregatedResourceTemplates namespaces templates the same way concrete
// resources are namespaced. A template URI carries RFC 6570 expressions
// (db://{table}/rows); injecting the alias into the authority leaves those
// untouched, and DispatchResource recovers the child by reversing the
// rewrite rather than matching the pattern.
func (m *ChildManager) AggregatedResourceTemplates() []mcp.ResourceTemplate {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]mcp.ResourceTemplate, 0)
	seen := map[string]bool{}
	for _, name := range m.sortedChildNamesLocked() {
		c := m.children[name]
		if c.State() != StateReady {
			continue
		}
		for _, tpl := range c.ResourceTemplates() {
			if tpl.URITemplate == nil || tpl.URITemplate.Template == nil {
				continue // malformed upstream entry; nothing to namespace
			}
			// A template is only advertised, never indexed, so a collision
			// cannot be disambiguated by a suffix — the suffix would name a
			// pattern no upstream declares. Two servers with the same alias and
			// the same template URI offer the same thing; show it once.
			base := fullyQualifiedURI(c.Alias, tpl.URITemplate.Raw())
			if seen[base] {
				continue
			}
			seen[base] = true
			rewritten, err := uritemplate.New(base)
			if err != nil {
				// The alias only ever adds a literal path segment, so this
				// means the upstream template was already invalid. Drop it
				// rather than serve one that cannot expand.
				continue
			}
			cloned := tpl
			cloned.URITemplate = &mcp.URITemplate{Template: rewritten}
			if cloned.Description != "" {
				cloned.Description = "[" + c.Alias + "] " + cloned.Description
			} else {
				cloned.Description = "[" + c.Alias + "]"
			}
			out = append(out, cloned)
		}
	}
	return out
}

func (m *ChildManager) sortedChildNamesLocked() []string {
	names := make([]string, 0, len(m.children))
	for k := range m.children {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// AggregatedResources returns every ready child's resources under their
// bridged URIs, mirroring AggregatedTools.
func (m *ChildManager) AggregatedResources() []mcp.Resource {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]mcp.Resource, 0)
	names := make([]string, 0, len(m.children))
	for k := range m.children {
		names = append(names, k)
	}
	sort.Strings(names)

	seen := map[string]bool{}
	for _, name := range names {
		c := m.children[name]
		if c.State() != StateReady {
			continue
		}
		for _, r := range c.Resources() {
			cloned := r
			cloned.URI = qualifyURI(seen, c.Alias, r.URI, c.Name)
			if cloned.Description != "" {
				cloned.Description = "[" + c.Alias + "] " + cloned.Description
			} else {
				cloned.Description = "[" + c.Alias + "]"
			}
			out = append(out, cloned)
		}
	}
	return out
}

// Dispatch routes a tools/call by fully-qualified name to the owning child.
func (m *ChildManager) Dispatch(ctx context.Context, fqName string, args any) (*mcp.CallToolResult, error) {
	m.mu.RLock()
	entry, ok := m.fqIndex[fqName]
	c := m.children[entry.childName]
	m.mu.RUnlock()
	if !ok || c == nil {
		return nil, fmt.Errorf("unknown tool %q", fqName)
	}

	dec, gateErr := m.opts.Permission.Check(ctx, PermissionEvent{
		Source: "mcp.call",
		Server: c.Name,
		Tool:   entry.originalName,
	})
	if gateErr != nil || dec != DecisionAllow {
		reason := "permission denied"
		if gateErr != nil {
			reason = gateErr.Error()
		}
		m.opts.Audit.Record(AuditEvent{
			Source:   "mcp.call",
			Decision: DecisionDeny,
			Server:   c.Name,
			Tool:     entry.originalName,
			Reason:   reason,
		})
		return nil, fmt.Errorf("tool %q denied: %s", fqName, reason)
	}

	started := time.Now()
	res, err := c.CallTool(ctx, entry.originalName, args)
	status := "ok"
	if err != nil {
		status = "error"
	} else if res != nil && res.IsError {
		status = "tool_error"
	}
	m.opts.Audit.Record(AuditEvent{
		Source:       "mcp.call",
		Decision:     DecisionAllow,
		Server:       c.Name,
		Tool:         entry.originalName,
		ResultStatus: status,
		DurationMs:   time.Since(started).Milliseconds(),
	})
	return res, err
}

// DispatchPrompt resolves a bridged prompt name and proxies prompts/get,
// with the same gate-then-audit sequence as Dispatch.
func (m *ChildManager) DispatchPrompt(ctx context.Context, fqName string, args map[string]string) (*mcp.GetPromptResult, error) {
	m.mu.RLock()
	entry, ok := m.promptIndex[fqName]
	c := m.children[entry.childName]
	m.mu.RUnlock()
	if !ok || c == nil {
		return nil, fmt.Errorf("unknown prompt %q", fqName)
	}

	dec, gateErr := m.opts.Permission.Check(ctx, PermissionEvent{
		Source: "mcp.prompt",
		Server: c.Name,
		Prompt: entry.originalName,
	})
	if gateErr != nil || dec != DecisionAllow {
		reason := "permission denied"
		if gateErr != nil {
			reason = gateErr.Error()
		}
		m.opts.Audit.Record(AuditEvent{
			Source:   "mcp.prompt",
			Decision: DecisionDeny,
			Server:   c.Name,
			Prompt:   entry.originalName,
			Reason:   reason,
		})
		return nil, fmt.Errorf("prompt %q denied: %s", fqName, reason)
	}

	started := time.Now()
	res, err := c.GetPrompt(ctx, entry.originalName, args)
	status := "ok"
	if err != nil {
		status = "error"
	}
	m.opts.Audit.Record(AuditEvent{
		Source:       "mcp.prompt",
		Decision:     DecisionAllow,
		Server:       c.Name,
		Prompt:       entry.originalName,
		ResultStatus: status,
		DurationMs:   time.Since(started).Milliseconds(),
	})
	return res, err
}

// DispatchResource resolves a bridged URI to its child and proxies the read.
// It runs the same gate-then-audit sequence as Dispatch: a resource read is
// read-only, but it still reaches an upstream server on the user's machine, so
// it is not exempt from the permission gate — hosts that want UI templates to
// load without a prompt key off PermissionEvent.Source == "mcp.resource".
func (m *ChildManager) DispatchResource(ctx context.Context, fqURI string) (*mcp.ReadResourceResult, error) {
	m.mu.RLock()
	entry, ok := m.uriIndex[fqURI]
	c := m.children[entry.childName]
	if !ok {
		// Not a concrete resource. It may be a template expansion — the host
		// turned db://alias/{table}/rows into db://alias/users/rows, a string
		// no index ever held. The alias is the first authority segment by
		// construction, so reverse the rewrite instead of matching patterns.
		if alias, original, split := splitQualifiedURI(fqURI); split {
			for _, name := range m.sortedChildNamesLocked() {
				ch := m.children[name]
				if ch.State() != StateReady || shortAlias(ch.Alias) != alias || len(ch.ResourceTemplates()) == 0 {
					continue
				}
				entry, c, ok = uriEntry{childName: ch.Name, originalURI: original}, ch, true
				break
			}
		}
	}
	m.mu.RUnlock()
	if !ok || c == nil {
		return nil, fmt.Errorf("unknown resource %q", fqURI)
	}

	dec, gateErr := m.opts.Permission.Check(ctx, PermissionEvent{
		Source:   "mcp.resource",
		Server:   c.Name,
		Resource: entry.originalURI,
	})
	if gateErr != nil || dec != DecisionAllow {
		reason := "permission denied"
		if gateErr != nil {
			reason = gateErr.Error()
		}
		m.opts.Audit.Record(AuditEvent{
			Source:   "mcp.resource",
			Decision: DecisionDeny,
			Server:   c.Name,
			Resource: entry.originalURI,
			Reason:   reason,
		})
		return nil, fmt.Errorf("resource %q denied: %s", fqURI, reason)
	}

	started := time.Now()
	res, err := c.ReadResource(ctx, entry.originalURI)
	status := "ok"
	if err != nil {
		status = "error"
	}
	m.opts.Audit.Record(AuditEvent{
		Source:       "mcp.resource",
		Decision:     DecisionAllow,
		Server:       c.Name,
		Resource:     entry.originalURI,
		ResultStatus: status,
		DurationMs:   time.Since(started).Milliseconds(),
	})
	return res, err
}

// Snapshot returns a read-only view of children for /mcp/manifest.
func (m *ChildManager) Snapshot() []ChildSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ChildSnapshot, 0, len(m.children))
	for _, c := range m.children {
		c.mu.RLock()
		out = append(out, ChildSnapshot{
			Name:          c.Name,
			Alias:         c.Alias,
			State:         string(c.state),
			Command:       c.Cfg.Target(),
			ToolCount:     len(c.tools),
			ResourceCount: len(c.resources),
			PromptCount:   len(c.prompts),
			StartedAt:     c.startedAt,
			Restarts:      c.restarts,
			LastError:     c.lastError,
			AuthURL:       c.authURL,
		})
		c.mu.RUnlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ConfigPath returns the mcp.json path this manager reads (and hot-reloads).
// Surfaced in the manifest so out-of-sandbox callers (e.g. sandrpod-cli mcp)
// know which file to read/modify — it differs by substrate (toolbox image uses
// /workspace/.sandrpod/mcp.json; a bare agent uses the XDG/home default).
func (m *ChildManager) ConfigPath() string { return m.opts.ConfigPath }

// ChildSnapshot is a read-only view of a Child for /mcp/manifest.
type ChildSnapshot struct {
	Name      string `json:"name"`
	Alias     string `json:"alias"`
	State     string `json:"state"`
	Command   string `json:"command"`
	ToolCount int    `json:"tool_count"`
	// ResourceCount is how the desktop host tells "this server ships an
	// interface" from "this server is tools only" without a resources/list.
	ResourceCount int       `json:"resource_count"`
	PromptCount   int       `json:"prompt_count"`
	StartedAt     time.Time `json:"started_at,omitzero"`
	Restarts      int       `json:"restart_count"`
	LastError     string    `json:"last_error,omitempty"`
	// AuthURL is the pending OAuth authorization URL while state ==
	// waiting_auth. Redacted from the public /mcp/manifest — only the
	// local-only admin surface exposes it (the browser handoff is a
	// local, user-session concern).
	AuthURL string `json:"auth_url,omitempty"`
}

// OnChange registers a callback fired whenever the aggregated tool set may
// have changed.
func (m *ChildManager) OnChange(fn func()) {
	m.mu.Lock()
	m.onChange = append(m.onChange, fn)
	m.mu.Unlock()
}

func (m *ChildManager) notifyChange() {
	m.mu.RLock()
	cbs := append([]func(){}, m.onChange...)
	m.mu.RUnlock()
	for _, fn := range cbs {
		go fn()
	}
}

func (m *ChildManager) rebuildIndexLocked() {
	idx := map[string]fqEntry{}
	uris := map[string]uriEntry{}
	prompts := map[string]fqEntry{}
	names := make([]string, 0, len(m.children))
	for k := range m.children {
		names = append(names, k)
	}
	sort.Strings(names)
	// Conflict resolution: first writer (alphabetical) wins; later collisions
	// get a deterministic per-child suffix. The advertised lists use the same
	// helper, so what a client sees is what Dispatch can route.
	seenTools := map[string]bool{}
	seenURIs := map[string]bool{}
	seenPrompts := map[string]bool{}
	for _, name := range names {
		c := m.children[name]
		if c.State() != StateReady {
			continue
		}
		for _, t := range c.Tools() {
			fq := qualifyName(seenTools, c.Alias, t.Name, c.Name)
			idx[fq] = fqEntry{childName: c.Name, originalName: t.Name}
		}
		for _, r := range c.Resources() {
			fq := qualifyURI(seenURIs, c.Alias, r.URI, c.Name)
			uris[fq] = uriEntry{childName: c.Name, originalURI: r.URI}
		}
		for _, pr := range c.Prompts() {
			fq := qualifyName(seenPrompts, c.Alias, pr.Name, c.Name)
			prompts[fq] = fqEntry{childName: c.Name, originalName: pr.Name}
		}
	}
	m.fqIndex = idx
	m.uriIndex = uris
	m.promptIndex = prompts
	// Notify outside the lock to avoid deadlock if a callback re-enters.
	go m.notifyChange()
}

// supervisorLoop pings ready children to detect crashes, and applies the
// restart policy. Runs until ctx is cancelled.
func (m *ChildManager) supervisorLoop(ctx context.Context) {
	tick := time.NewTicker(m.opts.SupervisorInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.healthSweep(ctx)
		}
	}
}

func (m *ChildManager) healthSweep(ctx context.Context) {
	m.mu.RLock()
	probes := make([]*Child, 0, len(m.children))
	var failed []*Child
	for _, c := range m.children {
		switch c.State() {
		case StateReady:
			probes = append(probes, c)
		case StateFailed:
			failed = append(failed, c)
		}
	}
	m.mu.RUnlock()

	for _, c := range probes {
		pctx, cancel := context.WithTimeout(ctx, defaultPingTimeout)
		err := c.Ping(pctx)
		cancel()
		if err == nil {
			continue
		}
		m.opts.Logger.Printf("mcpbridge: child %q ping failed: %v", c.Name, err)
		m.handleChildDeath(ctx, c, err)
	}

	// Retry children stuck in StateFailed — e.g. an HTTP upstream that wasn't
	// listening yet at first start, or a stdio server whose package was still
	// downloading. Without this, a child that fails its initial start stays
	// down until the config changes. Honors restart_policy (never = stay down)
	// and the per-minute rate limit; the sweep interval spaces the attempts.
	for _, c := range failed {
		m.recoverFailedChild(ctx, c)
	}
}

// recoverFailedChild re-attempts a child currently in StateFailed. Honors
// restart_policy and the per-minute restart limit. Safe against a concurrent
// Reload: it only respawns if the same Child instance is still registered.
func (m *ChildManager) recoverFailedChild(ctx context.Context, c *Child) {
	policy, limit := resolveRestartPolicy(c)
	if policy == RestartNever {
		return
	}
	if !c.recordRestartAttempt(limit) {
		return // over the per-minute limit; try again on a later sweep
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.children[c.Name]; !ok || cur != c {
		return // removed or replaced by a reload; nothing to recover
	}
	restarts, restartTimes := c.restartState()
	m.opts.Logger.Printf("mcpbridge: retrying failed %q (attempt %d)", c.Name, restarts+1)
	delete(m.children, c.Name)
	m.spawnLocked(ctx, c.Name, c.Cfg)
	if next, ok := m.children[c.Name]; ok {
		next.mu.Lock()
		next.restarts = restarts + 1
		next.restartTimes = append([]time.Time(nil), restartTimes...)
		next.mu.Unlock()
	}
	m.rebuildIndexLocked()
}

// resolveRestartPolicy returns the effective restart policy + per-minute limit
// for a child, applying defaults when the sandrpod options are unset.
func resolveRestartPolicy(c *Child) (policy string, limit int) {
	policy, limit = defaultRestartPolicy, defaultMaxRestartPerMin
	if c.Cfg.Sandrpod != nil {
		if c.Cfg.Sandrpod.RestartPolicy != "" {
			policy = c.Cfg.Sandrpod.RestartPolicy
		}
		if c.Cfg.Sandrpod.MaxRestartPerMin > 0 {
			limit = c.Cfg.Sandrpod.MaxRestartPerMin
		}
	}
	return
}

func (m *ChildManager) handleChildDeath(ctx context.Context, c *Child, cause error) {
	policy, limit := resolveRestartPolicy(c)

	// Tear down the dead one.
	_ = c.Stop(ctx)
	c.setFailedReason(fmt.Sprintf("died: %v", cause))
	m.rebuildIndexAfterChange()

	switch policy {
	case RestartNever:
		m.opts.Logger.Printf("mcpbridge: %q died, restart_policy=never, leaving down", c.Name)
		return
	case RestartOnFailure, RestartAlways:
		// fall through
	default:
		m.opts.Logger.Printf("mcpbridge: %q unknown restart_policy %q, defaulting to always", c.Name, policy)
	}

	// Rate-limit restarts.
	if !c.recordRestartAttempt(limit) {
		m.opts.Logger.Printf("mcpbridge: %q exceeded %d restarts/min, marking failed", c.Name, limit)
		m.opts.Audit.Record(AuditEvent{
			Source:   "mcp.restart",
			Decision: DecisionDeny,
			Server:   c.Name,
			Reason:   "rate limit exceeded",
		})
		return
	}

	// Exponential backoff before the actual respawn. Without this, a
	// child that crashes on startup (e.g. waiting on a slow API that
	// times out) will burn its entire per-minute restart budget in a
	// fraction of a second. Backoff turns "thrash then give up" into
	// "wait and try again with growing patience".
	restarts, restartTimes := c.restartState()
	backoff := computeBackoff(restarts)
	if backoff > 0 {
		m.opts.Logger.Printf("mcpbridge: %q died, waiting %s before restart attempt %d", c.Name, backoff, restarts+1)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
	}

	// The wait is long enough for a Reload or DisableServer to have replaced or
	// removed this child. Only replace the instance that actually died: spawning
	// unconditionally here resurrected disabled servers and overwrote (without
	// stopping) a fresh child started by a reload.
	m.mu.Lock()
	if cur, ok := m.children[c.Name]; !ok || cur != c {
		m.mu.Unlock()
		m.opts.Logger.Printf("mcpbridge: %q was replaced or removed while waiting to restart; not restarting it", c.Name)
		return
	}
	m.opts.Logger.Printf("mcpbridge: restarting %q (attempt %d)", c.Name, restarts+1)
	delete(m.children, c.Name)
	m.spawnLocked(ctx, c.Name, c.Cfg)
	// Preserve the restart count across the new Child instance.
	if next, ok := m.children[c.Name]; ok {
		next.mu.Lock()
		next.restarts = restarts + 1
		next.restartTimes = append([]time.Time(nil), restartTimes...)
		next.mu.Unlock()
	}
	m.rebuildIndexLocked()
	m.mu.Unlock()

	m.opts.Audit.Record(AuditEvent{
		Source:   "mcp.restart",
		Decision: DecisionAllow,
		Server:   c.Name,
	})
}

// computeBackoff returns the wait before attempt #(consecutiveFailures+1).
// Doubles per failure, capped at restartBackoffMax. The first failure
// (consecutiveFailures == 0) waits restartBackoffBase.
func computeBackoff(consecutiveFailures int) time.Duration {
	if consecutiveFailures < 0 {
		consecutiveFailures = 0
	}
	d := restartBackoffBase
	for i := 0; i < consecutiveFailures && d < restartBackoffMax; i++ {
		d *= 2
	}
	if d > restartBackoffMax {
		d = restartBackoffMax
	}
	return d
}

func (m *ChildManager) rebuildIndexAfterChange() {
	m.mu.Lock()
	m.rebuildIndexLocked()
	m.mu.Unlock()
}

// startWatcher arms fsnotify on the config file's parent dir and hands the
// supervisor context to the loop, so a shutdown unblocks it.
//
// We watch the DIR rather than the file so that:
//   - atomic-replace saves (editor) don't lose the watcher on inode swap
//   - the file being absent at start time is no obstacle — fsnotify is
//     happy watching an empty dir, and a later Create on the dir fires
//     a normal event
//
// If the parent dir doesn't exist yet, we create it (0700) — this is
// the canonical $HOME/.sandrpod dir that other sandrpod subsystems
// also create on demand.
func (m *ChildManager) startWatcher(ctx context.Context) error {
	dir := parentDir(m.opts.ConfigPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir watch dir %s: %w", dir, err)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	if err := w.Add(dir); err != nil {
		_ = w.Close()
		return err
	}
	m.lifecycleMu.Lock()
	m.watcher = w
	m.lifecycleMu.Unlock()
	go m.watchLoop(ctx, w)
	return nil
}

func (m *ChildManager) watchLoop(ctx context.Context, w *fsnotify.Watcher) {
	target := filepath.Clean(m.opts.ConfigPath)
	// Coalesce bursts (atomic save = Rename+Create+Write) into one Reload.
	debounce := time.NewTimer(time.Hour)
	debounce.Stop()
	// All four ops are interesting:
	//   Write   — in-place edit
	//   Create  — file freshly created (first-time install or post-rm)
	//   Rename  — atomic-save: old inode renamed away, new one appears
	//   Remove  — user deleted the file → Reload sees ENOENT, tears children
	const interestingOps = fsnotify.Write | fsnotify.Create | fsnotify.Rename | fsnotify.Remove
	for {
		select {
		case ev, ok := <-w.Events:
			if !ok {
				return
			}
			if filepath.Clean(ev.Name) != target {
				continue
			}
			if ev.Op&interestingOps == 0 {
				continue
			}
			debounce.Reset(250 * time.Millisecond)
		case <-ctx.Done():
			return
		case <-debounce.C:
			m.opts.Logger.Printf("mcpbridge: config changed, reloading")
			if err := m.Reload(ctx); err != nil {
				m.opts.Logger.Printf("mcpbridge: reload failed: %v", err)
			}
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			m.opts.Logger.Printf("mcpbridge: watcher error: %v", err)
		}
	}
}

// parentDir is filepath.Dir: a hardcoded "/" found nothing in a Windows path
// (%APPDATA%\sandrpod\mcp.json) and returned "" for a file at the root.
func parentDir(p string) string {
	return filepath.Dir(filepath.Clean(p))
}

// hashServerConfig produces a stable digest of the per-server config used
// by Reload to detect changes worth restarting for.
// spawnDigest hashes what a spawn would run — everything in hashServerConfig
// but the bridge-side options (tool filters, restart policy), which change what
// is exposed, not what is executed.
func spawnDigest(sc ServerConfig) string {
	sc.Sandrpod = nil
	return hashServerConfig(sc)
}

func hashServerConfig(sc ServerConfig) string {
	type stable struct {
		Command  string
		Args     []string
		EnvKV    [][2]string // sorted
		URL      string
		Type     string
		HeaderKV [][2]string // sorted
		Auth     string
		OAuth    *OAuthServerOpts
		Sandrpod *SandrpodOpts
	}
	kv := make([][2]string, 0, len(sc.Env))
	for k, v := range sc.Env {
		kv = append(kv, [2]string{k, v})
	}
	sort.Slice(kv, func(i, j int) bool { return kv[i][0] < kv[j][0] })

	hkv := make([][2]string, 0, len(sc.Headers))
	for k, v := range sc.Headers {
		hkv = append(hkv, [2]string{k, v})
	}
	sort.Slice(hkv, func(i, j int) bool { return hkv[i][0] < hkv[j][0] })

	b, _ := json.Marshal(stable{
		Command:  sc.Command,
		Args:     sc.Args,
		EnvKV:    kv,
		URL:      sc.URL,
		Type:     sc.Type,
		HeaderKV: hkv,
		Auth:     sc.Auth,
		OAuth:    sc.OAuth,
		Sandrpod: sc.Sandrpod,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

const aliasMaxLen = 16

// shortAlias is the alias as it appears in a qualified name or URI: long
// aliases are truncated with a content-hash suffix. Everything that writes or
// reads a qualified name goes through it — the reverse lookup used to compare
// against the untruncated alias, so every resource template of a server with a
// long name was unroutable.
func shortAlias(alias string) string {
	if len(alias) <= aliasMaxLen {
		return alias
	}
	return alias[:aliasMaxLen-7] + "_" + shortHash(alias)
}

// fullyQualifiedName builds alias__tool.
func fullyQualifiedName(alias, tool string) string {
	return shortAlias(alias) + "__" + tool
}

// qualifyName resolves the outward name for a child's tool or prompt,
// disambiguating one an earlier child (alphabetically) already claimed with the
// same stable per-child suffix the dispatch index uses. Both sides go through
// it: the index alone used to disambiguate, so a client was shown the same name
// twice and the second server was unreachable.
func qualifyName(seen map[string]bool, alias, original, childName string) string {
	fq := fullyQualifiedName(alias, original)
	if seen[fq] {
		fq = fq + "__from_" + childName
	}
	seen[fq] = true
	return fq
}

// qualifyURI is qualifyName for bridged resource URIs.
func qualifyURI(seen map[string]bool, alias, uri, childName string) string {
	fq := fullyQualifiedURI(alias, uri)
	if seen[fq] {
		fq = fq + "__from_" + childName
	}
	seen[fq] = true
	return fq
}

// fullyQualifiedURI namespaces a resource URI under the child's alias. Tool
// names take an alias__ prefix, but a URI cannot: ui://form from two servers
// would collide, and prefixing the whole string destroys the scheme that MCP
// Apps hosts check for. So the alias goes in the authority instead, leaving
// the scheme where it was:
//
//	ui://form         →  ui://<alias>/form
//	file:///etc/hosts →  file://<alias>//etc/hosts
//	urn:x:thing       →  sandrpod://<alias>/urn:x:thing
//
// The result is an opaque identifier, not something a host dereferences — it
// comes back to the bridge on resources/read and splitQualifiedURI maps it
// home. Only injectivity and reversibility matter.
//
// Hierarchical URIs keep their scheme, because an MCP Apps host looks for
// ui://. Opaque ones (urn:, mailto:, no scheme at all) are wrapped in the
// synthetic sandrpod:// instead of being given a "://" they never had —
// rewriting urn:x as urn://alias/x reads back as urn://x, quietly changing
// the URI. Wrapping keeps the original verbatim after the alias, so the
// reverse is exact.
func fullyQualifiedURI(alias, uri string) string {
	a := shortAlias(alias)
	if scheme, rest, ok := strings.Cut(uri, "://"); ok && scheme != "sandrpod" {
		return scheme + "://" + a + "/" + rest
	}
	return "sandrpod://" + a + "/" + uri
}

// splitQualifiedURI is fullyQualifiedURI in reverse: bridged URI back to the
// alias and the URI the upstream knows.
//
// uriIndex answers this for concrete resources, but a resource *template*
// cannot be indexed — the host expands db://alias/{table}/rows into
// db://alias/users/rows and reads that, a string no index ever held. Because
// the alias is always the first authority segment, the mapping is reversible
// by construction and no RFC 6570 matching is needed to route the read.
//
// Returns ok=false when the URI does not have the shape this bridge produces.
// Aliases longer than aliasMaxLen were hashed on the way out and cannot be
// recovered, so the caller must confirm the alias against a live child rather
// than trusting it.
func splitQualifiedURI(fq string) (alias, original string, ok bool) {
	scheme, rest, found := strings.Cut(fq, "://")
	if !found {
		return "", "", false
	}
	alias, remainder, found := strings.Cut(rest, "/")
	if !found || alias == "" {
		return "", "", false
	}
	if scheme == "sandrpod" {
		// The synthetic scheme given to URIs that arrived without one.
		return alias, remainder, true
	}
	return alias, scheme + "://" + remainder, true
}

func shortHash(s string) string {
	const (
		offset uint32 = 2166136261
		prime  uint32 = 16777619
	)
	h := offset
	for i := range len(s) {
		h ^= uint32(s[i])
		h *= prime
	}
	const hex = "0123456789abcdef"
	b := make([]byte, 6)
	for i := range 6 {
		b[5-i] = hex[h&0xF]
		h >>= 4
	}
	return string(b)
}

// SplitFQName is exposed for tests / aggregator round-trips.
func SplitFQName(fq string) (alias, tool string, ok bool) {
	return strings.Cut(fq, "__")
}
