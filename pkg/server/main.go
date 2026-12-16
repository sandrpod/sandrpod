// Copyright 2026 SandrPod Contributors
// API Server - REST API control plane
// Handles incoming requests and creates jobs; does not connect to cloud providers directly

package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sandrpod/sandrpod/pkg/egress"
	"github.com/sandrpod/sandrpod/pkg/logging"
	"github.com/sandrpod/sandrpod/pkg/provider"
	"github.com/sandrpod/sandrpod/pkg/provider/aliyun"
	"github.com/sandrpod/sandrpod/pkg/provider/aws"
	"github.com/sandrpod/sandrpod/pkg/provider/azure"
	"github.com/sandrpod/sandrpod/pkg/provider/digitalocean"
	"github.com/sandrpod/sandrpod/pkg/provider/gcp"
	"github.com/sandrpod/sandrpod/pkg/provider/hetzner"
	"github.com/sandrpod/sandrpod/pkg/provider/oracle"
	"github.com/sandrpod/sandrpod/pkg/provider/tencent"
	podpkg "github.com/sandrpod/sandrpod/pkg/sandpod"
	"github.com/sandrpod/sandrpod/pkg/store"
	sqldbstore "github.com/sandrpod/sandrpod/pkg/store/sqldb"
	"github.com/sandrpod/sandrpod/pkg/tunnel"
)

// Flag-backed settings. The values are ordinary package variables with
// defaults; registerFlags binds them to a *private* FlagSet inside Main().
//
// They are deliberately NOT registered with flag.Int(...) at package init: this
// package is imported by programs that have their own flags, and initialising
// them on the process-wide FlagSet made every embedder panic with
// "flag redefined: port". A program that only calls New() never touches the
// command line, and gets the defaults below.
var (
	port            = ptr(8080)  // API server port
	help            = ptr(false) // Show help
	token           = ptr(os.Getenv("SANDRPOD_TOKEN"))
	offlineTimeout  = ptr(30 * time.Second)
	localPoderGrace = ptr(envDurationOr("SANDRPOD_LOCAL_PODER_GRACE", podpkg.LocalPoderGracePeriod))
	reapTimeout     = ptr(10 * time.Minute)
	dbDSN           = ptr("")
	sandboxIdleTTL  = ptr(envDuration("SANDRPOD_SANDBOX_IDLE_TIMEOUT"))
	// sandboxRetain is how long a STOPPED sandbox keeps its workspace volume
	// before the reaper deletes it. An idle sandbox is stopped, not deleted, so
	// the window between "released resources" and "data gone" is this.
	sandboxRetain = ptr(envDurationOr("SANDRPOD_SANDBOX_RETAIN", 7*24*time.Hour))
	poderIdleTTL  = ptr(envDuration("SANDRPOD_PODER_IDLE_TIMEOUT"))
	publicURL     = ptr(os.Getenv("SANDRPOD_PUBLIC_URL"))
	nodeURL       = ptr(os.Getenv("SANDRPOD_NODE_URL"))
	// -emulate-legacy hides the capability route so the nightly can prove the
	// agent refuses an old control plane without keeping an old binary around.
	// It only *removes* what this build advertises; it cannot widen anything.
	emulateLegacy = ptr(false)
	tokensFile    = ptr(os.Getenv("SANDRPOD_TOKENS_FILE"))
	tlsCert       = ptr(os.Getenv("SANDRPOD_TLS_CERT"))
	tlsKey        = ptr(os.Getenv("SANDRPOD_TLS_KEY"))
	rateLimit     = ptr(float64(envInt("SANDRPOD_RATE_LIMIT")))
	authFails     = ptr(envInt("SANDRPOD_AUTH_FAIL_LIMIT"))
	maxPerOwner   = ptr(envInt("SANDRPOD_MAX_SANDBOXES_PER_OWNER"))
)

// ptr returns a pointer to v, so the settings above keep the pointer shape the
// rest of the package reads while being initialised to a usable default.
// experienceSandboxLimitPerUser caps how many live sandboxes one user may hold on
// a configured platform experience node. The node ids come from
// SANDRPOD_EXPERIENCE_PODER_IDS (comma-separated); empty disables the limit
// entirely — self-hosted installs have no experience node and no limit.
const experienceSandboxLimitPerUser = 1

// experiencePoderIDs lists the platform experience workers (from
// SANDRPOD_EXPERIENCE_PODER_IDS). Empty = no experience node configured; the
// per-user gate is a no-op and unscoped workers are plain shared workers.
// experiencePoderIDs re-reads the env on every call so tests (and a future
// dynamic config) can set it without process restarts.
func experiencePoderIDs() map[string]bool {
	ids := map[string]bool{}
	for _, id := range strings.Split(strings.TrimSpace(os.Getenv("SANDRPOD_EXPERIENCE_PODER_IDS")), ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids[id] = true
		}
	}
	return ids
}

func ptr[T any](v T) *T { return &v }

// registerFlags binds the settings to fs. Called once from Main, so the
// standard binary parses the same command line it always did and an embedding
// program is free to define whatever flags it likes.
func registerFlags(fs *flag.FlagSet) {
	fs.IntVar(port, "port", *port, "API server port")
	fs.BoolVar(help, "help", *help, "Show help")
	fs.StringVar(token, "token", *token, "API token for authentication (env: SANDRPOD_TOKEN)")
	fs.DurationVar(offlineTimeout, "offline-timeout", *offlineTimeout, "Poder offline timeout")
	fs.DurationVar(localPoderGrace, "local-poder-grace", *localPoderGrace,
		"How long to wait for a local/docker poder to register before failing a create (env: SANDRPOD_LOCAL_PODER_GRACE)")
	fs.DurationVar(reapTimeout, "reap-timeout", *reapTimeout, "OFFLINE poder reclamation timeout (terminates cloud VM and deletes record)")
	fs.StringVar(dbDSN, "db", *dbDSN, `persistence backend: empty=in-memory (default); sqlite:<path> (e.g. sqlite:./data/sandrpod.db); postgres://user:pass@host:5432/db?sslmode=require (production)`)
	fs.DurationVar(sandboxIdleTTL, "sandbox-idle-timeout", *sandboxIdleTTL, "Stop sandboxes idle longer than this, e.g. 2h (0 = disabled; env: SANDRPOD_SANDBOX_IDLE_TIMEOUT)")
	fs.DurationVar(sandboxRetain, "sandbox-retain", *sandboxRetain, "Delete a stopped sandbox after this long (default 7d; env: SANDRPOD_SANDBOX_RETAIN)")
	fs.DurationVar(poderIdleTTL, "poder-idle-timeout", *poderIdleTTL, "Reclaim cloud poders with no sandboxes after this, terminating the VM, e.g. 30m (0 = disabled; env: SANDRPOD_PODER_IDLE_TIMEOUT)")
	fs.StringVar(publicURL, "public-url", *publicURL, "Public URL of this API server, used when bootstrapping cloud VMs (e.g. https://api.example.com). Defaults to http://localhost:<port> if not set (env: SANDRPOD_PUBLIC_URL)")
	fs.StringVar(nodeURL, "node-url", *nodeURL, "Internal URL of THIS instance that peer instances reach it at (e.g. http://10.0.1.5:8080). Set on every instance in a load-balanced, PostgreSQL-backed multi-instance deployment so requests can be forwarded to the node holding a poder's tunnel. Empty = single-instance (no forwarding). (env: SANDRPOD_NODE_URL)")
	fs.BoolVar(emulateLegacy, "emulate-legacy", *emulateLegacy, "TEST ONLY: behave like a build that predates the capability route (clients will refuse to start)")
	fs.StringVar(tokensFile, "tokens-file", *tokensFile, "JSON file of named API tokens [{name,token,role}] adding to -token; role admin|user; hot-reloaded on change (env: SANDRPOD_TOKENS_FILE)")
	fs.StringVar(tlsCert, "tls-cert", *tlsCert, "TLS certificate file; with -tls-key serves HTTPS (env: SANDRPOD_TLS_CERT)")
	fs.StringVar(tlsKey, "tls-key", *tlsKey, "TLS private key file (env: SANDRPOD_TLS_KEY)")
	fs.Float64Var(rateLimit, "rate-limit", *rateLimit, "Requests/second per user token, 0 = unlimited (env: SANDRPOD_RATE_LIMIT)")
	fs.IntVar(authFails, "auth-fail-limit", *authFails, "Refuse a client address for 10 minutes after this many wrong credentials in 10 minutes, 0 = off. Keys on the connection address: behind a reverse proxy every client shares the proxy's (env: SANDRPOD_AUTH_FAIL_LIMIT)")
	fs.IntVar(maxPerOwner, "max-sandboxes-per-owner", *maxPerOwner, "Max concurrent sandboxes per user token (0 = unlimited, admins exempt; env: SANDRPOD_MAX_SANDBOXES_PER_OWNER)")
}

// poderTombstones remembers recently-deleted poder IDs so a deleted poder's
// still-dying container can't re-register and leave a ghost OFFLINE record.
// 10 minutes comfortably outlives every cloud's VM-termination window.
var poderTombstones = podpkg.NewTombstones(10 * time.Minute)

// deletedRejectionLog rate-limits the "agent of a deleted sandbox keeps dialling"
// line. An older agent retries every few seconds forever, and one line per minute
// is enough to see it without burying everything else.
var (
	deletedRejectionMu   sync.Mutex
	deletedRejectionLast = map[string]time.Time{}
)

func logDeletedRejection(name string) {
	deletedRejectionMu.Lock()
	defer deletedRejectionMu.Unlock()
	if last, ok := deletedRejectionLast[name]; ok && time.Since(last) < time.Minute {
		return
	}
	deletedRejectionLast[name] = time.Now()
	log.Printf("Agent %s rejected: sandbox was deleted (its agent is retrying; stop the service on that machine)", name)
}

// failJobsFor finishes the pending creates of a sandbox that is being deleted.
//
// It has to happen here, at the delete, because the resumer cannot tell "never
// delivered" from "delivered and then deleted": both leave the same evidence. A
// pending job left behind would be delivered on the next pass and recreate the
// sandbox somebody just removed.
func failJobsFor(jobs podpkg.JobRepository, sandboxKey, reason string) {
	for _, j := range jobs.ListJobs() {
		if jobRoutingKey(j) != sandboxKey || j.Status != podpkg.JobStatusPending {
			continue
		}
		_ = jobs.UpdateJob(j.ID, func(x *podpkg.Job) {
			x.Status = podpkg.JobStatusFailed
			x.ErrorMessage = reason
		})
		log.Printf("sandbox delete: failed pending job %s for %s (%s)", j.ID, sandboxKey, reason)
	}
}

// sandboxTombstones remembers recently-deleted direct (agent) sandboxes. Without
// it, deleting one does not stick: the agent is still running, its tunnel drops, it
// reconnects seconds later and re-registers the record — the delete looks like it
// failed, and the machine keeps answering as a sandbox nobody meant to keep.
//
// Five minutes is short on purpose: an agent restarted by hand after that is a
// person asking for it back.
var sandboxTombstones = podpkg.NewTombstones(5 * time.Minute)

// sandboxTombstoneMax bounds how long a retrying agent can hold its own
// tombstone open. The rejection path re-arms the entry on every attempt so a
// deleted record does not quietly come back; without a cap, though, a machine
// that was deleted and then reinstalled could never register again — its agent
// retries forever. After this long the tombstone is allowed to lapse and the
// agent is admitted.
const sandboxTombstoneMax = 10 * time.Minute

// sandboxTombstoneKey scopes a deletion to one workspace: "macbook" in another
// tenant is a different sandbox and must not be blocked by this one's delete.
func sandboxTombstoneKey(owner, display string) string { return owner + "\x00" + display }

// apiRateLimit, when non-nil, throttles user-role tokens (see -rate-limit).
var apiRateLimit *rateLimiter

// authFailLimit, when non-nil, refuses an address after repeated wrong
// credentials (see -auth-fail-limit).
var authFailLimit *failLimiter

// authFailWindow is both the counting window and how long a refusal lasts.
const authFailWindow = 10 * time.Minute

// peerAddr is the connection's own address, without the port. It is what the
// auth-failure limit keys on: X-Forwarded-For is the client's to write.
func peerAddr(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// presentsCredential reports whether a request carries a token at all. Only
// those count as failures: an anonymous probe of an open route is not a guess.
func presentsCredential(r *http.Request) bool {
	return r.Header.Get("X-Sandrpod-Token") != "" || strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// envInt parses an integer env var, returning 0 when unset or malformed.
func envInt(key string) int {
	v := os.Getenv(key)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Printf("Warning: ignoring invalid %s=%q: %v", key, v, err)
		return 0
	}
	return n
}

// envDurationOr is envDuration for knobs where 0 is a meaningful value rather
// than "disabled" — it falls back to def only when the variable is unset.
func envDurationOr(key string, def time.Duration) time.Duration {
	if os.Getenv(key) == "" {
		return def
	}
	return envDuration(key)
}

// envDuration parses a duration env var, returning 0 (disabled) when unset or
// malformed. Used as the flag default so env and flag configure the same knob.
func envDuration(key string) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("Warning: ignoring invalid %s=%q: %v", key, v, err)
		return 0
	}
	return d
}

// Config holds runtime configuration for the HTTP mux.
type Config struct {
	Token  string // legacy single API bearer token (implicit admin); empty = none
	Tokens []NamedToken
	// Registry, when set, supplies hot-reloadable named tokens (tokens-file).
	Registry *tokenRegistry
	// Keys, when set, is the in-memory index of DB-issued API tokens (matched by
	// hash). Backed by stores.Tokens; loaded at startup, updated on issue/revoke.
	Keys   *apiKeyIndex
	APIURL string // used by scheduler for bootstrapping
	// NodeURL is this instance's internal address for inter-node forwarding in a
	// multi-instance deployment; empty means single-instance (no forwarding).
	NodeURL string
	// TokenStore is the persistent token repository, consulted as a fallback in
	// multi-instance mode so a token issued on a peer instance (absent from this
	// instance's in-memory Keys index) still authenticates.
	TokenStore podpkg.APITokenRepository
	// PreviewSecret signs sandbox preview URLs (desktop, CDP, any exposed port).
	// Empty falls back to the platform token; with neither, previews are refused
	// when auth is on (an exposed sandbox nobody can authenticate to is not a
	// usable preview anyway).
	PreviewSecret string
	// E2BDomain is the wildcard host previews are exposed on (sandbox.example.com).
	// Only needed to build absolute preview URLs.
	E2BDomain string
	// MaxSandboxesPerOwner caps how many sandboxes a user-role token may hold
	// at once (0 = unlimited; admins are exempt).
	MaxSandboxesPerOwner int
	// NotifyTokenChange, when set, announces an issue/revoke to peer instances so
	// their auth index converges immediately (Postgres LISTEN/NOTIFY). nil or a
	// no-op on single-instance / SQLite deployments.
	NotifyTokenChange func()

	// Authenticator decides who a request is. Nil uses the built-in token
	// scheme (Token / Tokens / Registry / Keys above), which is what the
	// standard build runs. Supplying one replaces authentication wholesale —
	// including the "no credential configured means open" legacy behaviour,
	// which an implementation that must never be open simply does not
	// reproduce.
	Authenticator Authenticator

	// E2BAPIKeys resolves a key presented to the E2B-compatible surface
	// (X-API-KEY) into an identity. Nil means "use the token scheme above",
	// which is right for a self-hosted install. A hosted build supplies its
	// own so a workspace's API keys work on both surfaces instead of only one —
	// otherwise /v2/sandboxes answers 401 to every key the portal issued.
	E2BAPIKeys Authenticator

	// Admission gates sandbox creation. Nil keeps the built-in rule
	// (MaxSandboxesPerOwner). A build with quotas, metering or risk checks
	// returns a refusal here instead of growing conditionals in the handler.
	Admission Admission

	// Events receives lifecycle notifications. Nil keeps the built-in webhook
	// (SANDRPOD_WEBHOOK_URL). Billing and audit export plug in here.
	Events EventSink

	// Enrolment, when set, lets a worker exchange a short-lived join token for its
	// own credential (POST /api/v1/poders/enroll). Nil disables the endpoint: a
	// self-hosted server hands out static tokens and needs no exchange.
	Enrolment Enrolment
}

// New constructs and returns the HTTP mux for the API server.
//
// All handler logic is self-contained here so that tests can call it directly
// without starting a real TCP listener, and so that a different program can
// mount the same control plane next to its own routes. Main() is the usual
// caller; anything that wants different auth, admission or event handling
// builds a Config and gets the same handlers.
// registerProviders installs the cloud providers whose configuration is present.
//
// It lives here rather than inline in Main because an embedding build never runs
// Main: the commercial binary calls New() directly, so its factory stayed empty
// and every cloud provider was "not found" — the console offered AWS, Aliyun,
// Azure and five more, and each one failed at create time.
func registerProviders() {
	providerRegistration.Do(func() {
		registrations := []struct {
			name string
			fn   func() error
		}{
			{"AWS", aws.Register},
			{"Aliyun", aliyun.Register},
			{"Azure", azure.Register},
			{"GCP", gcp.Register},
			{"Tencent", tencent.Register},
			{"DigitalOcean", digitalocean.Register},
			{"Hetzner", hetzner.Register},
			{"Oracle", oracle.Register},
		}
		for _, r := range registrations {
			if err := r.fn(); err != nil {
				log.Printf("Warning: Failed to register %s provider: %v", r.name, err)
				continue
			}
			log.Printf("%s provider registered", r.name)
		}
		log.Printf("Registered providers: %v", provider.GetFactory().Names())
	})
}

var providerRegistration sync.Once

// sandboxOwner names the owner of a record registered by ident. A tenant-bearing
// credential (a join token included) owns it as `workspace:<tenant>` — the shape
// the store and the portal filter on. An admin identity owns it by name, which is
// what a self-hosted server has.
func sandboxOwner(ident Identity) string {
	if ident.Tenant != "" {
		return "workspace:" + ident.Tenant
	}
	return ident.Name
}

// providerNames is what a client needs to decide which substrates to offer.
func providerNames() []string {
	names := []string{"local"}
	seen := map[string]bool{"local": true}
	for _, n := range provider.GetFactory().Names() {
		if !seen[n] {
			names = append(names, n)
			seen[n] = true
		}
	}
	return names
}

// startPoderReaper reclaims cloud workers that have had no sandboxes for the
// configured TTL. Shared by Main and New for the same reason registration is: an
// embedding build never runs Main, and without this every cloud VM a customer's
// create provisioned stays up — and billed — after the sandbox is deleted.
func startFleetReapers(ctx context.Context, stores podpkg.Stores, tunnelStore *tunnel.TunnelStore) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Liveness first: a worker that stops heartbeating is marked OFFLINE, and only
	// then eligible for reclamation. Both run from New as well as Main because an
	// embedding build never calls Main — without them a killed agent stays ONLINE
	// forever, holding capacity it does not have and showing up in every placement
	// decision.
	offline := 30 * time.Second
	if offlineTimeout != nil {
		offline = *offlineTimeout
	}
	reap := 10 * time.Minute
	if reapTimeout != nil {
		reap = *reapTimeout
	}
	log.Printf("Fleet reapers: offline after %v, reclaim after %v", offline, reap)
	go cleanupOfflinePoders(ctx, stores.Poders, tunnelStore, offline)
	go reapOfflinePoders(ctx, stores.Poders, reap)
	// Cloud-side reconciliation: a VM can outlive its poder record (deleted by
	// hand, or the create failed after RunInstances), and nothing in the store
	// walk above can see it. This sweep asks the providers and releases what
	// nobody owns. Opt-in: SANDRPOD_CLOUD_SWEEP=alert|delete.
	startCloudSweeper(ctx, stores.Poders)

	ttl := time.Duration(0)
	if poderIdleTTL != nil {
		ttl = *poderIdleTTL
	}
	if ttl <= 0 {
		return
	}
	log.Printf("Idle-poder reaper enabled: ttl=%v (empty cloud poders reclaimed, VMs terminated)", ttl)
	go reapIdlePoders(ctx, ttl, stores.Poders, stores.Sandboxes, tunnelStore)
}

// snapshotRow is one snapshot image as a worker reports it.
type snapshotRow struct {
	Image     string `json:"image"`
	Source    string `json:"source"`
	Owner     string `json:"-"` // for scoping only; not shown to the caller
	PoderID   string `json:"poder_id"`
	CreatedAt int64  `json:"created_at"`
	SizeBytes int64  `json:"size_bytes"`
}

// listWorkerSnapshots asks every online worker for its snapshots. The same image
// may be reported by several workers (it was committed on one and can be listed
// from each); callers dedupe. A worker that does not answer is skipped: this is
// the console's "create from snapshot" list, not a source of truth.
func listWorkerSnapshots(ctx context.Context, poderStore podpkg.PoderRepository, tunnelStore *tunnel.TunnelStore) []snapshotRow {
	var out []snapshotRow
	for _, pdr := range poderStore.List() {
		if pdr.State != podpkg.PoderStateOnline {
			continue
		}
		t, ok := tunnelStore.Get(pdr.ID)
		if !ok {
			continue
		}
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://poder/snapshots", nil)
		if err != nil {
			cancel()
			continue
		}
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
				SizeBytes int64  `json:"size_bytes"`
			} `json:"snapshots"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		cancel()
		for _, sn := range payload.Snapshots {
			out = append(out, snapshotRow{Image: sn.Image, Source: sn.Source, Owner: sn.Owner, PoderID: pdr.ID, CreatedAt: sn.CreatedAt, SizeBytes: sn.SizeBytes})
		}
	}
	return out
}

func New(cfg Config, stores podpkg.Stores, tunnelStore, directStore *tunnel.TunnelStore) http.Handler {
	return NewWithContext(context.Background(), cfg, stores, tunnelStore, directStore)
}

// NewWithContext is New with a lifetime for the background loops it starts.
//
// The fleet reapers and the job pruner belong to the process, so an embedding
// build needs a handle on them; Main passes the context it cancels on SIGTERM.
// Leaving this as context.Background() (and starting the same loops again in
// Main) gave every process two copies of each reaper, one of which could never
// be stopped.
func NewWithContext(ctx context.Context, cfg Config, stores podpkg.Stores, tunnelStore, directStore *tunnel.TunnelStore) http.Handler {
	if ctx == nil {
		ctx = context.Background()
	}
	// An embedding build (the commercial one) never calls Main, so this is the
	// only place provider registration can happen for it. Idempotent either way.
	registerProviders()
	// Same reason: without these, a worker that stops heartbeating stays ONLINE
	// forever and cloud VMs provisioned on demand are never reclaimed.
	startFleetReapers(ctx, stores, tunnelStore)
	startJobPruner(ctx, stores.Jobs)
	jobStore := stores.Jobs
	sandboxStore := stores.Sandboxes
	poderStore := stores.Poders
	scheduler := podpkg.NewScheduler(poderStore, cfg.APIURL, cfg.Token)
	installProvisionTokens(scheduler, cfg)

	// Admission: the deployment's gate, or the built-in per-owner quota.
	admission := admissionFor(cfg, sandboxStore)
	// Events: the deployment's sink, or the built-in webhook.
	if cfg.Events != nil {
		events = cfg.Events
	}

	mux := http.NewServeMux()

	wsUpgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	// Authentication middleware.
	//
	// Two accepted header schemes:
	//
	//   X-Sandrpod-Token: <cfg.Token>          ← preferred for new clients
	//   Authorization:    Bearer <cfg.Token>   ← legacy fallback
	//
	// Why two? The MCP transport bridge needs the Authorization header
	// to carry a DIFFERENT secret (the agent's --mcp-token) and have it
	// forwarded verbatim through the tunnel. If we kept consuming
	// Authorization for the API token, every MCP client would have to
	// choose between passing API-Server auth or passing agent auth — they
	// can't put two different bearer values in one header. See
	// docs/design/mcp-auth-header-conflict-fix.md for the full case.
	//
	// New behavior:
	//   - X-Sandrpod-Token correct           → next; Authorization untouched
	//   - X-Sandrpod-Token missing/wrong AND
	//     Authorization correct              → next (legacy path)
	//   - Otherwise                          → 401 with both schemes in
	//                                          WWW-Authenticate
	// The credential scheme is a Config field so a different program can supply
	// its own (registration, sessions, OIDC). Nil means the built-in tokens.
	authenticator := cfg.Authenticator
	if authenticator == nil {
		authenticator = cfg
	}

	// Repeated wrong credentials from one address are refused for a while
	// (-auth-fail-limit). Only for the built-in token scheme: an embedding build
	// brings its own authenticator and its own limits, and usually sits behind
	// a proxy whose single address this would lock out for everyone.
	failGate := authFailLimit
	if cfg.Authenticator != nil {
		failGate = nil
	}

	authMiddleware := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			peer := peerAddr(r)
			presented := failGate != nil && presentsCredential(r)
			if presented && failGate.locked(peer) {
				w.Header().Set("Retry-After", strconv.Itoa(int(authFailWindow.Seconds())))
				http.Error(w, "too many failed authentication attempts from this address", http.StatusTooManyRequests)
				return
			}
			id, err := authenticator.Authenticate(r)
			if presented && errors.Is(err, ErrUnauthenticated) {
				failGate.fail(peer)
			}
			if err == nil {
				// A worker credential is a machine's, and a machine has only a
				// few reasons to call this API: enrol, handshake, say it is alive,
				// and (for an agent) probe capabilities and the egress policy it
				// must enforce. Work itself arrives over the tunnel; nothing
				// polls. Everything else on the sandbox API was open to it — a
				// compromised worker could create sandboxes on any node in its
				// tenant. Refuse the rest here, once, rather than trusting each
				// handler to remember.
				if id.IsWorker() && !workerMayReach(r) {
					http.Error(w, "Forbidden: a worker credential may only use its tunnel, its own heartbeat, enrolment and the agent's capability/egress routes",
						http.StatusForbidden)
					return
				}
				next(w, WithIdentity(r, id))
				return
			}
			switch {
			case errors.Is(err, ErrForbidden):
				http.Error(w, "Forbidden", http.StatusForbidden)
			case errors.Is(err, ErrRateLimited):
				http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			case errors.Is(err, ErrUnauthenticated):
				w.Header().Set("WWW-Authenticate",
					`Bearer realm="sandrpod-api", X-Sandrpod-Token realm="sandrpod-api"`)
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
			default:
				// An unrecognised error is a refusal with a server-side reason:
				// log it, answer 500 so the client does not retry as if its
				// credential were fine, and never fall through to next.
				log.Printf("auth: %v", err)
				http.Error(w, "authentication failed", http.StatusInternalServerError)
			}
		}
	}

	// adminOnly gates infrastructure endpoints (poder/agent registration, job
	// polling, poder management) to admin-role tokens. User tokens only get
	// the sandbox API, scoped to their own sandboxes.
	adminOnly := func(next http.HandlerFunc) http.HandlerFunc {
		return authMiddleware(func(w http.ResponseWriter, r *http.Request) {
			if !IdentityFrom(r).IsAdmin() {
				http.Error(w, "Forbidden: admin token required", http.StatusForbidden)
				return
			}
			next(w, r)
		})
	}

	// workerRoute is the gate for the routes a worker (a poder) actually needs:
	// the tunnel handshake and its own heartbeat. Deliberately separate from
	// adminOnly so a worker credential cannot reach the management API — a
	// per-tenant join token must not be able to list or delete other tenants'
	// sandboxes.
	workerRoute := func(next http.HandlerFunc) http.HandlerFunc {
		return authMiddleware(func(w http.ResponseWriter, r *http.Request) {
			id := IdentityFrom(r)
			if !id.IsAdmin() && !id.IsWorker() {
				http.Error(w, "Forbidden: worker or admin token required", http.StatusForbidden)
				return
			}
			next(w, r)
		})
	}

	// Health check endpoint
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"status":    "ok",
			"version":   version,
			"timestamp": time.Now().Unix(),
			"mode":      "control-plane+tunnel",
		})
	})

	// Prometheus metrics (admin-gated; when auth is off it's public like /health).
	mux.HandleFunc("/metrics", adminOnly(metricsHandler(&stores)))

	// Web console (static SPA; it authenticates its own XHRs with a token the
	// operator pastes in, so the page itself is served unauthenticated).
	mux.HandleFunc("/console", consoleHandler)

	// Resume creates whose delivery never completed. Every instance runs this and
	// they coordinate through the database: the one that holds a worker's tunnel
	// delivers, the rest move on.
	deps := resumeDeps{
		jobs: jobStore, sandboxes: sandboxStore, tunnels: tunnelStore,
		cfg: cfg, owners: stores.TunnelOwners,
	}
	deps.deliver = func(job *podpkg.Job, req *podpkg.CreateSandboxRequest) error {
		return deliverCreate(deps, job, req)
	}
	startResumer(deps)

	// === Inter-node: deliver a create through a tunnel this instance holds ===
	mountProvision(mux, cfg, tunnelStore, sandboxStore, jobStore)

	// Workers exchange their invitation for their own credential here. Mounted
	// before the tunnel so a machine can enrol before it ever dials.
	mountEnrolment(mux, authMiddleware, cfg.Enrolment)

	// === Poder tunnel entry point ===
	// Poder dials this endpoint on startup to register and establish a yamux reverse tunnel
	mux.HandleFunc("/ws/poder/connect", workerRoute(func(w http.ResponseWriter, r *http.Request) {
		poderID := r.Header.Get("X-Poder-ID")
		if poderID == "" {
			http.Error(w, "X-Poder-ID header required", http.StatusBadRequest)
			return
		}
		// A deleted poder's container often survives its VM by a few seconds
		// and reconnects, leaving a ghost OFFLINE record. Reject tombstoned IDs.
		if poderTombstones.Contains(poderID) {
			log.Printf("Poder %s rejected: recently deleted (tombstoned)", poderID)
			http.Error(w, "poder was deleted", http.StatusGone)
			return
		}

		// A worker credential carries its tenant; a client-declared workspace must
		// agree with it. The header exists for self-hosted operators whose workers
		// scope themselves explicitly, and for auth-disabled installs. Without the
		// agreement check, any holder of ANY workspace's join token could claim
		// another workspace on the handshake and take placement there.
		ident := IdentityFrom(r)
		existing, exists := poderStore.Get(poderID)
		if err := workerMayClaimPoder(ident, poderID, existing, exists); err != nil {
			log.Printf("Poder %s rejected: %v (credential tenant %q)", poderID, err, ident.Tenant)
			http.Error(w, "Forbidden: this credential may not connect as that poder", http.StatusForbidden)
			return
		}
		claimed := strings.TrimSpace(r.Header.Get("X-Poder-Workspace"))
		if ident.IsWorker() && ident.Tenant != "" && claimed != "" && claimed != ident.Tenant {
			log.Printf("Poder %s rejected: workspace header %q does not match its credential (%q)",
				poderID, claimed, ident.Tenant)
			http.Error(w, "Forbidden: workspace does not match credential", http.StatusForbidden)
			return
		}

		ws, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			log.Printf("Poder %s WebSocket upgrade failed: %v", poderID, err)
			return
		}

		// Parse registration info from headers
		cpuCores, _ := strconv.Atoi(r.Header.Get("X-Poder-CPU-Cores"))
		memBytes, _ := strconv.ParseInt(r.Header.Get("X-Poder-Memory-Bytes"), 10, 64)
		maxContainers, _ := strconv.Atoi(r.Header.Get("X-Poder-Max-Containers"))
		if cpuCores == 0 {
			cpuCores = 4
		}
		if memBytes == 0 {
			memBytes = 8 * 1024 * 1024 * 1024
		}
		if maxContainers == 0 {
			maxContainers = 10
		}

		poderStore.Register(&podpkg.RegisterPoderRequest{
			ID:           poderID,
			Name:         r.Header.Get("X-Poder-Name"),
			URL:          "tunnel://" + poderID, // Marks this as tunnel mode; not used for direct HTTP
			Region:       r.Header.Get("X-Poder-Region"),
			ProviderType: r.Header.Get("X-Poder-Provider-Type"),
			VMID:         r.Header.Get("X-Poder-VM-ID"),
			// A worker that does not say what it can enforce can enforce
			// nothing; the empty list is the honest default.
			Capabilities: splitCapabilities(r.Header.Get("X-Poder-Capabilities")),
			// Who owns this worker. A worker credential carries its tenant in
			// the identity, so a hosted build does not need the header; a
			// self-hosted fleet sends neither and stays unscoped.
			Workspace: poderWorkspaceOrProvisioner(r),
			Resources: podpkg.PoderResources{
				CPUCores:      cpuCores,
				MemoryBytes:   memBytes,
				MaxContainers: maxContainers,
				Arch:          r.Header.Get("X-Poder-Arch"),
				OS:            r.Header.Get("X-Poder-OS"),
				OSVersion:     r.Header.Get("X-Poder-OS-Version"),
				KernelVersion: r.Header.Get("X-Poder-Kernel-Version"),
			},
		})

		t, err := tunnel.NewPoderTunnel(poderID, ws)
		if err != nil {
			log.Printf("Poder %s tunnel creation failed: %v", poderID, err)
			ws.Close()
			return
		}
		tunnelStore.Add(t)
		// Multi-instance: record that this node holds the poder's tunnel so peer
		// instances can forward requests here.
		if cfg.NodeURL != "" {
			_ = stores.TunnelOwners.Claim(poderID, cfg.NodeURL)
		}
		log.Printf("Poder %s connected via tunnel", poderID)
		notifyEvent("poder.registered", map[string]any{"poder_id": poderID, "provider": r.Header.Get("X-Poder-Provider-Type"), "vm_id": r.Header.Get("X-Poder-VM-ID"), "capabilities": splitCapabilities(r.Header.Get("X-Poder-Capabilities"))})
		// Reconciliation now happens via heartbeat (reconcileByHeartbeat).
		// The first heartbeat from Poder (≤10 s) will carry ContainerNames and
		// mark any stale RUNNING sandboxes as ERROR — no tunnel-HTTP probe needed.

		// Disconnect cleanup: only remove from store if it is still this tunnel (not overwritten by a reconnect)
		defer func() {
			if cur, ok := tunnelStore.Get(poderID); ok && cur == t {
				tunnelStore.Remove(poderID)
				if cfg.NodeURL != "" {
					_ = stores.TunnelOwners.Release(poderID, cfg.NodeURL)
				}
				poderStore.SetOffline(poderID)
				// Mark surviving sandboxes as ERROR — the tunnel is gone so we
				// cannot reach the containers; callers will get a meaningful
				// state rather than a stale RUNNING record.
				for _, sb := range sandboxStore.ListByPoderID(poderID) {
					if sb.State == podpkg.StateRunning || sb.State == podpkg.StateStarting {
						_ = sandboxStore.Update(sb.Name, func(s *podpkg.SandboxInfo) {
							s.State = podpkg.StateError
						})
					}
				}
			}
			t.Close()
			log.Printf("Poder %s tunnel disconnected", poderID)
		}()

		// Block until the yamux session closes (internal ping every 3s; returns on failure)
		t.Wait()
	}))

	// === Local agent direct-connect entry point (end-user scenario) ===
	// sandrpod-agent dials this endpoint on startup to register the local machine as a direct sandbox
	mux.HandleFunc("/ws/sandbox/connect", workerRoute(func(w http.ResponseWriter, r *http.Request) {
		displayName := r.Header.Get("X-Sandbox-Name")
		if displayName == "" {
			http.Error(w, "X-Sandbox-Name header required", http.StatusBadRequest)
			return
		}
		ident := IdentityFrom(r)
		// A worker credential with no tenant would register a sandbox that belongs
		// to nobody — and an ownerless record is visible to every token on the
		// server. Refuse rather than create one; a self-hosted server uses its
		// admin token here, which is not a worker.
		if ident.IsWorker() && ident.Tenant == "" {
			http.Error(w, "Forbidden: worker credential without a tenant", http.StatusForbidden)
			return
		}
		owner := sandboxOwner(ident)
		// Tombstones are keyed by workspace + display name: two tenants may both
		// have a "macbook", and deleting one must not block the other.
		tombKey := sandboxTombstoneKey(owner, displayName)
		// Deleted while this agent was attached: tell it to stop rather than let it
		// recreate the record it was just removed with.
		//
		// The window is refreshed on every rejected attempt, because the agent on
		// the other side may be a release that predates this and retries forever.
		// Without the refresh it would come back after the window closed, and the
		// delete would appear to have failed five minutes later — which is worse
		// than appearing to fail immediately, because nobody is watching by then.
		// The refresh is bounded by sandboxTombstoneMax: a machine that was
		// deleted and then deliberately reinstalled is allowed back in.
		if sandboxTombstones.Contains(tombKey) {
			sandboxTombstones.Extend(tombKey, sandboxTombstoneMax)
			logDeletedRejection(displayName)
			http.Error(w, "sandbox was deleted", http.StatusGone)
			return
		}
		// The display name is tenant-scoped; the tunnel/container/host below use
		// the record's routing key so a second workspace may reuse the name.
		sandboxName := ""
		existing, exists := sandboxStore.GetByName(owner, displayName)
		if exists {
			sandboxName = existing.Name
		} else {
			sandboxName = podpkg.NewRoutingID()
		}

		ws, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			log.Printf("Agent %s WebSocket upgrade failed: %v", sandboxName, err)
			return
		}

		// Establish a yamux tunnel (API Server acts as yamux client; Agent acts as server)
		t, err := tunnel.NewPoderTunnel(sandboxName, ws)
		if err != nil {
			log.Printf("Agent %s tunnel creation failed: %v", sandboxName, err)
			ws.Close()
			return
		}
		directStore.Set(sandboxName, t)
		if cfg.NodeURL != "" {
			_ = stores.TunnelOwners.Claim(sandboxName, cfg.NodeURL)
		}

		// Register or update sandbox metadata
		now := time.Now()
		// Arch/OS/OS-Version come from untrusted, locale-dependent agent headers
		// and land in the sandbox row. Postgres enforces valid UTF-8 (SQLite did
		// not), so a non-UTF-8 value — e.g. a Chinese Windows `cmd /c ver`
		// emitting GBK bytes in X-Sandbox-OS-Version — makes the INSERT fail.
		// Sanitize at this boundary so the row always persists.
		// Owner is the workspace that registered the agent. Without it the record
		// is Owner=="" — which canAccessSandbox treats as world-visible, letting
		// ANY authenticated token reach the employee's machine. Empty only when
		// auth is disabled (single-tenant).
		sb := &podpkg.SandboxInfo{
			ID:           sandboxName,
			Name:         sandboxName,
			DisplayName:  displayName,
			Region:       sanitizeUTF8(r.Header.Get("X-Sandbox-Region")),
			ProviderType: "local-agent",
			State:        podpkg.StateRunning,
			ProxyURL:     "direct://" + sandboxName,
			Owner:        owner,
			Arch:         sanitizeUTF8(r.Header.Get("X-Sandbox-Arch")),
			OS:           sanitizeUTF8(r.Header.Get("X-Sandbox-OS")),
			OSVersion:    sanitizeUTF8(r.Header.Get("X-Sandbox-OS-Version")),
			CreatedAt:    now,
			LastActivity: now,
		}
		// Update if it already exists (agent reconnect), otherwise add. Never
		// swallow the persist error: a silent failure here (as when the bad-UTF-8
		// INSERT was rejected) leaves the agent "connected" but absent from the
		// store — forever offline — with nothing in the logs.
		if exists {
			if err := sandboxStore.Update(sandboxName, func(s *podpkg.SandboxInfo) {
				s.State = podpkg.StateRunning
				s.ProxyURL = "direct://" + sandboxName
				s.Owner = owner // backfill ownerless legacy records on reconnect
				s.Arch = sb.Arch
				s.OS = sb.OS
				s.OSVersion = sb.OSVersion
				s.LastActivity = now
			}); err != nil {
				log.Printf("ERROR: agent %s reconnect: persist update failed: %v", sandboxName, err)
			}
		} else if err := sandboxStore.Add(sb); err != nil {
			log.Printf("ERROR: agent %s connect: persist sandbox failed (%v) — will appear OFFLINE despite a live tunnel", sandboxName, err)
		}
		log.Printf("Agent %s connected as direct sandbox %s", displayName, sandboxName)

		defer func() {
			// Only mark offline if we are still the active tunnel (guards against
			// a reconnect that registered a new tunnel before this one closed).
			if current, ok := directStore.Get(sandboxName); ok && current == t {
				directStore.Remove(sandboxName)
				if cfg.NodeURL != "" {
					_ = stores.TunnelOwners.Release(sandboxName, cfg.NodeURL)
				}
				sandboxStore.Update(sandboxName, func(s *podpkg.SandboxInfo) {
					s.State = podpkg.StateError
				})
			}
			t.Close()
			log.Printf("Agent %s disconnected", sandboxName)
		}()

		// Block until the tunnel dies. Wait() is driven by the yamux ping, so
		// the disconnect is noticed in seconds rather than at the next poll —
		// and a polling loop per connected agent is thousands of wakeups per
		// second at fleet scale for no information the session does not already
		// have.
		t.Wait()
	}))

	// === Poder API ===
	// GET /api/v1/poders - list all Poder nodes
	mux.HandleFunc("/api/v1/poders", adminOnly(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		poders := poderStore.List()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"poders": poders})
	}))

	// /api/v1/tokens - issue (POST) / list (GET) API tokens; admin only.
	// Issued keys are e2b_<hex> so they drop straight into E2B_API_KEY.
	mux.HandleFunc("/api/v1/tokens", adminOnly(handleTokens(cfg, stores.Tokens)))
	// /api/v1/tokens/{prefix} - revoke a token by its display prefix; admin only.
	mux.HandleFunc("/api/v1/tokens/", adminOnly(handleTokenDelete(cfg, stores.Tokens)))

	// /api/v1/poders/* - Poder details, heartbeat, and direct sandbox operations
	mux.HandleFunc("/api/v1/poders/", authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path[len("/api/v1/poders/"):]

		// A worker may heartbeat exactly one record — its own. Everything else
		// on this prefix is the operator's view of the fleet, and a join token
		// (RoleWorker) must not reach it. Without this exception a worker
		// authenticated by a join token loses its lease and goes stale while
		// still connected, which looks like a networking problem.
		if ident := IdentityFrom(r); !ident.IsAdmin() {
			allowed := false
			if r.Method == http.MethodPost && strings.HasSuffix(path, "/heartbeat") && ident.IsWorker() {
				id := strings.TrimSuffix(path, "/heartbeat")
				if p, ok := poderStore.Get(id); ok && workerMayClaimPoder(ident, id, p, ok) == nil {
					allowed = true
				}
			}
			if !allowed {
				http.Error(w, "Forbidden: admin token required", http.StatusForbidden)
				return
			}
		}

		// DELETE /api/v1/poders/{id} — delete a Poder record
		if !strings.Contains(path, "/") && r.Method == http.MethodDelete {
			pID := path
			poder, ok := poderStore.Get(pID)
			if !ok {
				http.Error(w, "poder not found", http.StatusNotFound)
				return
			}
			// Clean up sandboxes that belonged to this Poder.
			// If the tunnel is still alive, ask Poder to delete each container
			// first, then remove the store record. If the tunnel is gone (or
			// the delete request fails), we still remove the record so it
			// doesn't linger as a stale RUNNING entry.
			sandboxes := sandboxStore.ListByPoderID(pID)
			t, tunnelAlive := tunnelStore.Get(pID)
			for _, sb := range sandboxes {
				if tunnelAlive {
					delReq, _ := http.NewRequestWithContext(r.Context(), http.MethodDelete,
						"http://poder/sandboxes/"+sb.Name, nil)
					if resp, err := t.Client.Do(delReq); err != nil {
						log.Printf("DELETE poder %s: failed to delete container %s: %v", pID, sb.Name, err)
					} else {
						resp.Body.Close()
					}
				}
				_ = sandboxStore.Delete(sb.Name)
			}
			// Tombstone BEFORE closing the tunnel: the dying poder container
			// often reconnects within seconds and would re-register a ghost
			// record. Skipped for keep_vm — a kept VM's poder legitimately
			// reconnects.
			keepVM := r.URL.Query().Get("keep_vm") == "true"
			if !keepVM {
				poderTombstones.Add(pID)
			}
			if tunnelAlive {
				t.Close()
			}
			if err := poderStore.Delete(pID); err != nil {
				http.Error(w, fmt.Sprintf("failed to delete poder: %v", err), http.StatusInternalServerError)
				return
			}
			// Terminate the underlying cloud VM for aws/aliyun poders unless the
			// caller opted out with ?keep_vm=true. Failures are logged only.
			vmTerminated := false
			if isCloudProvider(poder.ProviderType) && poder.VMID != "" && !keepVM {
				if p, err := provider.GetFactory().Get(poder.ProviderType); err == nil {
					// VM termination can take minutes (e.g. a GCP instance delete
					// waits ~90s for the operation). Use a detached context so a
					// client disconnect doesn't cancel the delete mid-flight —
					// otherwise the VM leaks and the log shows "context canceled".
					delCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
					err := p.DeleteVM(delCtx, poder.VMID)
					cancel()
					if err != nil {
						log.Printf("DELETE poder %s: failed to terminate VM %s: %v", pID, poder.VMID, err)
					} else {
						vmTerminated = true
						log.Printf("DELETE poder %s: terminated VM %s", pID, poder.VMID)
					}
				} else {
					log.Printf("DELETE poder %s: provider %q unavailable, VM %s not terminated: %v", pID, poder.ProviderType, poder.VMID, err)
				}
			}
			notifyEvent("poder.deleted", map[string]any{"poder_id": pID, "vm_terminated": vmTerminated})
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "vm_terminated": vmTerminated})
			return
		}

		// POST /api/v1/poders/{id}/heartbeat
		if pID, ok := strings.CutSuffix(path, "/heartbeat"); ok && r.Method == http.MethodPost {
			var req podpkg.HeartbeatRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := poderStore.Heartbeat(pID, &req); err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			// Reconcile sandbox states using the authoritative container list.
			// Only act when Poder sends a non-nil list (empty list is valid and
			// means all containers are gone; nil/absent means old Poder version).
			if req.ContainerNames != nil {
				reconcileByHeartbeat(pID, req.ContainerNames, sandboxStore)
				cleanupPendingContainers(r.Context(), pID, req.ContainerNames, tunnelStore, sandboxStore)
			}
			// Multi-instance ownership refresh. The claim written when the tunnel
			// connected expires after ownerTTL (90 s), and the refresher that
			// renews it lives in Main() — which an embedding build never calls, so
			// in the commercial binary a peer could only forward to this instance
			// for the first 90 seconds after a worker connected. Heartbeats arrive
			// every 10 s, which is exactly the signal needed to keep the claim
			// alive, and it costs one write per worker per heartbeat.
			if cfg.NodeURL != "" && stores.TunnelOwners != nil {
				if _, local := tunnelStore.Get(pID); local {
					_ = stores.TunnelOwners.Claim(pID, cfg.NodeURL)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
			return
		}

		// /api/v1/poders/{id}/sandboxes routes
		if strings.Contains(path, "/sandboxes") {
			who := IdentityFrom(r)
			parts := strings.SplitN(path, "/", 2)
			if len(parts) < 2 {
				http.NotFound(w, r)
				return
			}
			pID := parts[0]
			rest := parts[1]

			t, ok := tunnelStore.Get(pID)
			if !ok {
				http.Error(w, "poder tunnel not available", http.StatusServiceUnavailable)
				return
			}

			sbParts := strings.SplitN(rest, "/", 2)
			if sbParts[0] != "sandboxes" {
				http.NotFound(w, r)
				return
			}

			// POST /api/v1/poders/{id}/sandboxes - create a sandbox on a specific Poder
			if len(sbParts) == 1 && r.Method == http.MethodPost {
				var req podpkg.CreateSandboxRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if reason := validateSandboxName(req.Name); reason != "" {
					http.Error(w, reason, http.StatusBadRequest)
					return
				}
				req.ApplyResourceDefaults()
				if err := req.ValidateRuntime(); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				// Persistence is the default on the scheduled path; the pinned
				// path (the console always pins the chosen node) must apply the
				// same rule or a stop/start loses /workspace.
				if os.Getenv("SANDRPOD_SANDBOX_PERSIST") != "false" {
					req.PersistData = true
				}
				// This pinned-create path predates tenant-scoped names and used
				// to keep the display name as the routing key. That made a name
				// collision across workspaces possible here even though the
				// scheduled path had already separated them.
				displayName := req.Name
				owner := sandboxOwner(who)
				if _, ok := sandboxStore.GetByName(owner, displayName); ok {
					http.Error(w, fmt.Sprintf("sandbox name %q is already taken in this workspace", displayName), http.StatusConflict)
					return
				}
				req.DisplayName = displayName
				req.Name = podpkg.NewRoutingID()
				// A policy on a worker that cannot enforce it would produce a
				// sandbox the records call walled and that runs unwalled.
				if req.Network != nil {
					if pi, ok := poderStore.Get(pID); ok && !pi.HasCapability(podpkg.CapabilityEgress) {
						http.Error(w, fmt.Sprintf(
							"poder %s does not support an egress policy (it does not advertise %q); "+
								"upgrade it or create the sandbox without a policy",
							pID, podpkg.CapabilityEgress), http.StatusConflict)
						return
					}
				}
				if req.Runtime == podpkg.SandboxRuntimeGVisor {
					if pi, ok := poderStore.Get(pID); ok && !pi.HasCapability(podpkg.CapabilityGVisor) {
						http.Error(w, fmt.Sprintf(
							"poder %s does not support the gVisor runtime (it does not advertise %q); "+
								"install runsc on it or create the sandbox without --runtime=gvisor",
							pID, podpkg.CapabilityGVisor), http.StatusConflict)
						return
					}
				}
				// Keep the pinned-create path tenant-scoped too: the poder uses
				// this to choose the per-tenant network.
				if who.Tenant != "" {
					req.Tenant = who.Tenant
				}
				body, _ := json.Marshal(req)
				proxyReq, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://poder/sandboxes", bytes.NewReader(body))
				proxyReq.Header.Set("Content-Type", "application/json")
				resp, err := t.Client.Do(proxyReq)
				if err != nil {
					http.Error(w, fmt.Sprintf("Failed to create sandbox: %v", err), http.StatusInternalServerError)
					return
				}
				defer resp.Body.Close()
				respBody, _ := io.ReadAll(resp.Body)
				if resp.StatusCode != http.StatusCreated {
					http.Error(w, fmt.Sprintf("Poder error: %s", string(respBody)), resp.StatusCode)
					return
				}
				var poderResp struct {
					ID    string `json:"id"`
					IP    string `json:"ip"`
					Name  string `json:"name"`
					State string `json:"state"`
				}
				json.Unmarshal(respBody, &poderResp)
				poderArch, poderOS, poderOSVersion := "", "", ""
				// The sandbox runs on this poder, so the poder's provider type is
				// authoritative — prefer it over the request's (which may carry a
				// client default like "local"). Fall back to the request only when
				// the poder has no provider type recorded.
				providerType := req.ProviderType
				if pi, ok := poderStore.Get(pID); ok {
					poderArch = pi.Resources.Arch
					poderOS = pi.Resources.OS
					poderOSVersion = pi.Resources.OSVersion
					if pi.ProviderType != "" {
						providerType = pi.ProviderType
					}
				}
				sandbox := &podpkg.SandboxInfo{
					ID:           poderResp.ID,
					Name:         req.Name,
					DisplayName:  displayName,
					Region:       req.Region,
					ProviderType: providerType,
					InstanceType: req.InstanceType,
					State:        podpkg.StateRunning,
					IP:           poderResp.IP,
					PoderID:      pID,
					ProxyURL:     "tunnel://" + pID,
					// Owner scopes access to the creating Identity; without it the
					// record is world-visible to every authenticated token (see
					// the agent-connect path). This route is adminOnly.
					Owner:        owner,
					CPUCores:     req.CPUCores,
					MemoryMB:     req.MemoryMB,
					StorageMB:    req.StorageMB,
					PrivatePorts: req.PrivatePorts,
					Runtime:      req.Runtime,
					GPU:          req.GPU,
					Labels:       req.Labels,
					Network:      req.Network,
					Arch:         poderArch,
					OS:           poderOS,
					OSVersion:    poderOSVersion,
					CreatedAt:    time.Now(),
					LastActivity: time.Now(),
				}
				if err := sandboxStore.Add(sandbox); err != nil {
					// The container exists on the poder; a failed record would
					// leave it unaddressed. Surface it rather than answering 201.
					log.Printf("pinned create %s: store.Add: %v", req.Name, err)
					http.Error(w, fmt.Sprintf("sandbox created but not recorded: %v", err), http.StatusInternalServerError)
					return
				}
				poderStore.UpdateUsage(pID, func(u *podpkg.PoderUsage) { u.Containers++ })
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				json.NewEncoder(w).Encode(sandbox)
				return
			}

			// Parse sandbox name and action
			if len(sbParts) < 2 {
				http.NotFound(w, r)
				return
			}
			nameParts := strings.SplitN(sbParts[1], "/", 2)
			sandboxName := nameParts[0]
			sbAction := ""
			if len(nameParts) > 1 {
				sbAction = nameParts[1]
			}

			switch {
			case sbAction == "" && r.Method == http.MethodGet:
				proxyHTTP(t, r, "http://poder/sandboxes/"+sandboxName, w)
			case sbAction == "start" && r.Method == http.MethodPost:
				sb, ok := sandboxStore.Get(sandboxName)
				if !ok {
					http.Error(w, "Sandbox not found", http.StatusNotFound)
					return
				}
				proxyHTTP(t, r, "http://poder/sandboxes/"+sandboxName+"/start", w)
				transitionState(sandboxStore, sb.Name, podpkg.StateRunning)
			case sbAction == "stop" && r.Method == http.MethodPost:
				sb, ok := sandboxStore.Get(sandboxName)
				if !ok {
					http.Error(w, "Sandbox not found", http.StatusNotFound)
					return
				}
				proxyHTTP(t, r, "http://poder/sandboxes/"+sandboxName+"/stop", w)
				transitionState(sandboxStore, sb.Name, podpkg.StateStopped)
			case sbAction == "" && r.Method == http.MethodDelete:
				sb, ok := sandboxStore.Get(sandboxName)
				if !ok {
					http.Error(w, "Sandbox not found", http.StatusNotFound)
					return
				}
				if err := proxyHTTPErr(t, r, "http://poder/sandboxes/"+sandboxName, w); err == nil {
					sandboxStore.Delete(sb.Name)
					poderStore.UpdateUsage(pID, func(u *podpkg.PoderUsage) {
						if u.Containers > 0 {
							u.Containers--
						}
					})
				}
			default:
				http.NotFound(w, r)
			}
			return
		}

		// GET /api/v1/poders/{id} - get a single Poder
		if r.Method == http.MethodGet {
			poder, ok := poderStore.Get(path)
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(poder)
			return
		}

		http.NotFound(w, r)
	}))

	// === Policy API ===
	//
	// The per-connection decision point for a control-plane-decided sandbox:
	// an agent with `-egress-mode=decider` asks here for every destination
	// instead of holding a copy of the rules, so a policy change applies to the
	// next connection and the server sees every decision as it happens.
	//
	// It answers 200 with a verdict in both the allow and the deny case: an
	// HTTP error would reach the proxy as "decider unavailable", which is a
	// different fact from "the policy says no" and the proxy reports it
	// differently on purpose.
	mux.HandleFunc("/api/v1/policy/decide", authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		var req struct {
			Sandbox string `json:"sandbox"`
			Host    string `json:"host"`
			Port    int    `json:"port"`
			Kind    string `json:"kind,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Sandbox == "" || req.Host == "" || req.Port <= 0 {
			http.Error(w, "sandbox, host and port are required", http.StatusBadRequest)
			return
		}
		ident := IdentityFrom(r)
		sb, ok := resolveSandboxRefWorker(sandboxStore, ident, req.Sandbox)
		if !ok {
			// Unknown or not owned: decide against a nil policy, which denies.
			sb = nil
		}

		verdict := decideForSandbox(sb, ok, req.Host, req.Port)
		if verdict.Code != egress.CodeAllowed {
			log.Printf("policy: deny egress %s:%d for %s (%s)", req.Host, req.Port, req.Sandbox, verdict.Code)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"allow":  verdict.Allow,
			"code":   verdict.Code,
			"rule":   verdict.Rule,
			"reason": verdict.Reason,
		})
	}))

	// === Sandbox API ===
	// GET /api/v1/capabilities — what this control plane can do, so a client can
	// refuse to start in a mode the server cannot serve instead of discovering
	// it per request. 404 on an older server is the signal, which is why the
	// endpoint exists at all: an absent route is unambiguous.
	// GET /api/v1/snapshots — every snapshot image on every online worker, so the
	// console can offer "create from snapshot" instead of asking the user to
	// remember image tags.
	mux.HandleFunc("/api/v1/snapshots", authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		ident := IdentityFrom(r)
		if r.Method == http.MethodDelete {
			image := r.URL.Query().Get("image")
			poderID := r.URL.Query().Get("poder_id")
			if image == "" {
				http.Error(w, "image is required", http.StatusBadRequest)
				return
			}
			// A snapshot is a copy of a sandbox's filesystem, so deleting one is
			// scoped like the sandbox it was committed from. The source is only
			// recorded on the worker, so ask the fleet before removing anything.
			// The same tag can exist on several tenants' workers, so the delete
			// is narrowed to the workers whose copy belongs to this caller —
			// deleting by tag on every online worker would remove another
			// tenant's image with the same name. 404 (not 403) for someone
			// else's image: whether it exists is the owner's information too.
			var targets []string
			if !ident.IsAdmin() {
				allowed := map[string]bool{}
				for _, sn := range listWorkerSnapshots(r.Context(), poderStore, tunnelStore) {
					if sn.Image == image && canAccessSnapshot(ident, sn.Source, sn.Owner, sandboxStore) {
						allowed[sn.PoderID] = true
					}
				}
				if len(allowed) == 0 || (poderID != "" && !allowed[poderID]) {
					http.Error(w, "snapshot not found", http.StatusNotFound)
					return
				}
				if poderID != "" {
					targets = []string{poderID}
				} else {
					for id := range allowed {
						targets = append(targets, id)
					}
				}
			} else {
				// The image lives on one worker; senza a poder_id, ask every online
				// worker that holds it (the same image may exist on several).
				targets = []string{poderID}
				if poderID == "" {
					targets = nil
					for _, pdr := range poderStore.List() {
						if pdr.State == podpkg.PoderStateOnline {
							targets = append(targets, pdr.ID)
						}
					}
				}
			}
			removed := 0
			var lastErr error
			for _, id := range targets {
				t, ok := tunnelStore.Get(id)
				if !ok {
					continue
				}
				reqCtx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
				req, _ := http.NewRequestWithContext(reqCtx, http.MethodDelete,
					"http://poder/snapshots?image="+url.QueryEscape(image), nil)
				resp, err := t.Client.Do(req)
				cancel()
				if err != nil {
					lastErr = err
					continue
				}
				resp.Body.Close()
				if resp.StatusCode/100 == 2 {
					removed++
				} else if lastErr == nil {
					lastErr = fmt.Errorf("worker %s answered %d", id, resp.StatusCode)
				}
			}
			if removed == 0 {
				msg := "no worker removed the image"
				if lastErr != nil {
					msg += ": " + lastErr.Error()
				}
				http.Error(w, msg, http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"removed": removed, "image": image})
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		out := make([]snapshotRow, 0)
		// The same image can live on several workers (it was committed on one,
		// listed from each). Dedupe by image: a user thinks in snapshots, not in
		// copies, and a duplicate row invites deleting "one of them" that is
		// actually the same tag twice.
		seen := map[string]bool{}
		for _, sn := range listWorkerSnapshots(r.Context(), poderStore, tunnelStore) {
			if seen[sn.Image] {
				continue
			}
			// Scope by the sandbox that produced the image: its filesystem, its
			// owner. Without this every authenticated tenant saw — and the DELETE
			// above removed — every snapshot on the fleet.
			if !canAccessSnapshot(ident, sn.Source, sn.Owner, sandboxStore) {
				continue
			}
			seen[sn.Image] = true
			out = append(out, sn)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"snapshots": out})
	}))

	mux.HandleFunc("/api/v1/capabilities", authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if *emulateLegacy {
			// Exactly what an older server does: the route is not there.
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"version": version,
			// Capability names are stable identifiers: a client asks for the
			// one it needs and fails loudly when it is not there.
			"capabilities": []string{
				podpkg.CapabilityEgressPolicy,  // GET/PUT/DELETE /sandboxes/{name}/egress
				podpkg.CapabilityEgressDecider, // POST /policy/decide
			},
			// Which substrates this deployment can actually provision on. A client
			// that offers a provider the server cannot reach produces a create that
			// fails after the customer has filled in a form; "local" is the docker
			// worker fleet and is always offered.
			"providers": providerNames(),
		})
	}))

	if *emulateLegacy {
		log.Printf("WARNING: -emulate-legacy is set — this server reports no capabilities. " +
			"Agents using -egress-mode=server|decider will refuse to start; it is meant for tests")
	}

	mux.HandleFunc("/api/v1/sandboxes", authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		ident := IdentityFrom(r)
		switch r.Method {
		case http.MethodGet:
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			if limit < 0 {
				limit = 0
			}
			if limit > 500 {
				limit = 500
			}
			if offset < 0 {
				offset = 0
			}
			type pagedSandboxes interface {
				ListPage(limit, offset int) []*podpkg.SandboxInfo
				ListByOwnerPage(owner string, limit, offset int) []*podpkg.SandboxInfo
			}
			// Ask for one row beyond the page: its presence is the only accurate
			// answer to "is there a next page?". Deriving has_more from
			// len(page)==limit reports a next page whenever the last page happens
			// to be full, which shows the console a blank page.
			fetchLimit := limit
			if limit > 0 {
				fetchLimit = limit + 1
			}
			var sandboxes []*podpkg.SandboxInfo
			if limit > 0 {
				if paged, ok := sandboxStore.(pagedSandboxes); ok {
					if ident.IsAdmin() {
						sandboxes = paged.ListPage(fetchLimit, offset)
					} else {
						sandboxes = paged.ListByOwnerPage(ident.Name, fetchLimit, offset)
					}
				}
			}
			if sandboxes == nil {
				sandboxes = sandboxStore.List()
				if !ident.IsAdmin() {
					visible := make([]*podpkg.SandboxInfo, 0, len(sandboxes))
					for _, sb := range sandboxes {
						if canAccessSandbox(ident, sb) {
							visible = append(visible, sb)
						}
					}
					sandboxes = visible
				}
			}
			if sandboxes == nil {
				sandboxes = []*podpkg.SandboxInfo{}
			}
			hasMore := limit > 0 && len(sandboxes) > limit
			if hasMore {
				sandboxes = sandboxes[:limit]
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"sandboxes": sandboxes,
				"limit":     limit,
				"offset":    offset,
				"has_more":  hasMore,
			})

		case http.MethodPost:
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1 MiB
			var req podpkg.CreateSandboxRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if req.ProviderType == "" {
				req.ProviderType = "local"
			}
			if reason := validateSandboxName(req.Name); reason != "" {
				http.Error(w, reason, http.StatusBadRequest)
				return
			}
			req.ApplyResourceDefaults()
			if err := req.ValidateRuntime(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// The user's name is tenant-scoped; everything below the API uses the
			// generated routing key so two workspaces can both have "mysandbox".
			// A client-supplied display_name/routing_id is overwritten here.
			displayName := req.Name
			req.DisplayName = displayName
			req.Name = podpkg.NewRoutingID()
			// A policy that does not parse is a 400 here, not a sandbox that
			// provisions and then denies everything: the operator sees the
			// typo while they still have the create call in front of them.
			if req.Network != nil {
				if err := validateEgressPolicy(req.Network); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
			}

			// A cloud provider with "local" as its region fails at the SDK with a
			// DNS error about a hostname that does not exist. Answer here, while
			// the caller still has the request in front of them.
			if err := validateCreateRegion(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			// Hosted deployments run the control plane only: a tenant must not
			// provision cloud VMs on the operator's provider accounts. Provisioning
			// stays an operator action (admin credential, or an auth-disabled
			// self-hosted install). Tenants bring nodes (添加节点) or use the
			// platform experience node. Admission is not enough for this one — the
			// default admission is quota-oriented and deployments may not install
			// one at all.
			ident := IdentityFrom(r)
			if isCloudProviderName(req.ProviderType) && !ident.IsAdmin() && !cfg.authDisabled() {
				http.Error(w, "cloud VM provisioning is operator-only in this deployment; "+
					"add your own node (节点 → 添加节点) or use the platform experience node",
					http.StatusForbidden)
				return
			}

			// Node pinning: a tenant may pin only to its own workspace's workers,
			// or to a configured platform experience node (one sandbox per user on
			// those — the scheduler enforces the workspace match; the count gate
			// lives here where the identity is known).
			if pin := req.PoderID; pin != "" && !ident.IsAdmin() && experiencePoderIDs()[pin] {
				if p, ok := poderStore.Get(pin); ok && p.Workspace == "" {
					existing := 0
					for _, s := range sandboxStore.ListByPoderID(pin) {
						if s.Owner == ident.Name && s.State != podpkg.StateTerminated && s.State != podpkg.StateError {
							existing++
						}
					}
					if existing >= experienceSandboxLimitPerUser {
						http.Error(w, fmt.Sprintf(
							"the platform experience node allows one running sandbox per user; "+
								"you already have %d (stop or delete it first, or register your own node)",
							existing), http.StatusForbidden)
						return
					}
				}
			}

			// GPU guardrails: a GPU sandbox costs 10-30x a CPU one, so cap how
			// many one user may hold and clamp its idle TTL. Both are configurable
			// (SANDRPOD_GPU_MAX_PER_OWNER / SANDRPOD_GPU_MAX_TTL); zero disables.
			if req.GPU > 0 {
				q := gpuQuotaFromEnv()
				if refusal := checkGPUQuota(q, &req, ident.Name, sandboxStore.List()); refusal != "" {
					http.Error(w, refusal, http.StatusForbidden)
					return
				}
				if clamped, asked, capped := clampGPUTTL(q, &req); clamped {
					askedDesc := asked.String()
					if asked <= 0 {
						askedDesc = "no ttl"
					}
					log.Printf("create %s: GPU sandbox asked for ttl %s, clamped to %v", req.Name, askedDesc, capped)
				}
			}

			if _, exists := sandboxStore.GetByName(ident.Name, displayName); exists {
				http.Error(w, fmt.Sprintf("sandbox %s already exists in this workspace", displayName), http.StatusConflict)
				return
			}

			// Admission, early: quota by default, anything the deployment adds
			// on top of it. runSandboxCreate calls it again at the choke point.
			if err := admission.Admit(r.Context(), ident, &req); err != nil {
				if errors.Is(err, ErrQuotaExceeded) {
					http.Error(w, fmt.Sprintf("sandbox quota reached (%d)", cfg.MaxSandboxesPerOwner), http.StatusTooManyRequests)
				} else {
					http.Error(w, err.Error(), http.StatusForbidden)
				}
				return
			}

			// Async path: register a job + PENDING record, provision in the
			// background, return immediately. Poll GET /api/v1/jobs/{id} or the
			// sandbox state. Cloud provisioning takes minutes and long
			// synchronous responses are routinely killed by intermediate proxies.
			if req.Async {
				job := &podpkg.Job{
					ID:           podpkg.GenerateJobID(),
					Type:         podpkg.JobTypeCreateSandbox,
					Status:       podpkg.JobStatusPending,
					SandboxName:  displayName,
					RoutingID:    req.Name,
					Region:       req.Region,
					ProviderType: req.ProviderType,
					InstanceType: req.InstanceType,
					ImageID:      req.ImageID,
					Owner:        ident.Name,
					CreatedAt:    time.Now(),
					UpdatedAt:    time.Now(),
				}
				// The payload goes on the row *now*, not later in runSandboxCreate:
				// a control-plane restart between the two leaves a job that no other
				// process can deliver and a sandbox stuck at PENDING forever
				// ("delivery payload was not recorded; cannot resume").
				if payload, perr := json.Marshal(req); perr == nil {
					job.Request = payload
				}
				if err := jobStore.AddJob(job); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				sandbox := &podpkg.SandboxInfo{
					ID:           job.ID,
					Name:         req.Name,
					DisplayName:  displayName,
					Region:       req.Region,
					ProviderType: req.ProviderType,
					InstanceType: req.InstanceType,
					// The row a client polls while the job runs: it needs the image
					// and the desktop flag, or the sandbox shows no image and the
					// console offers no desktop button until something else fills
					// them in (that "something else" never existed).
					ImageID:      req.ImageID,
					Desktop:      req.Desktop || looksLikeDesktopImage(req.ImageID),
					State:        podpkg.StatePending,
					Owner:        ident.Name,
					TTLSeconds:   req.TTLSeconds,
					CPUCores:     req.CPUCores,
					MemoryMB:     req.MemoryMB,
					StorageMB:    req.StorageMB,
					PrivatePorts: req.PrivatePorts,
					Runtime:      req.Runtime,
					GPU:          req.GPU,
					Labels:       req.Labels,
					Network:      req.Network,
					CreatedAt:    time.Now(),
					LastActivity: time.Now(),
				}
				if err := sandboxStore.Add(sandbox); err != nil {
					// The job was written first. Leaving it PENDING beside no
					// record means the resumer (and the client's poll) goes on
					// waiting for a create the store already refused.
					_ = jobStore.UpdateJob(job.ID, func(j *podpkg.Job) {
						j.Status = podpkg.JobStatusFailed
						j.ErrorMessage = "sandbox record could not be written: " + err.Error()
					})
					http.Error(w, err.Error(), http.StatusConflict)
					return
				}
				// Pass the caller's full identity, not a reconstruction: the
				// tenant rides on it, and it is what confines placement. Dropping
				// it here let one workspace's sandbox land on another's worker.
				go func(req podpkg.CreateSandboxRequest, jobID, owner string, requester Identity) {
					if _, _, err := runSandboxCreate(scheduler, sandboxStore, poderStore, jobStore, tunnelStore, cfg, stores.TunnelOwners, &req, jobID, owner, admission, requester); err != nil {
						log.Printf("async create %s: %v", req.Name, err)
						// A create whose chosen worker is tunneled to a peer cannot
						// be completed here. Say so on the record: PENDING forever
						// is a worse answer than ERROR with a reason a human can
						// read. (Execute and the proxy paths forward; create needs
						// the request to land on the owning node.)
						// Whatever went wrong, a record left PENDING is the one
						// answer nobody can act on: the caller polls, sees
						// "provisioning", and waits for a sandbox that is never
						// coming. The create paths do mark ERROR themselves; this is
						// the belt for the ones that return without doing so (a
						// provider that failed after the record was written, for
						// example).
						_ = sandboxStore.Update(req.Name, func(sb *podpkg.SandboxInfo) {
							if sb.State == podpkg.StatePending {
								sb.State = podpkg.StateError
							}
						})
					}
				}(req, job.ID, ident.Name, ident)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				json.NewEncoder(w).Encode(map[string]any{
					"job_id":  job.ID,
					"status":  "provisioning",
					"sandbox": sandbox,
				})
				return
			}

			// Synchronous path (legacy default): same flow, inline.
			sandbox, jobID, err := runSandboxCreate(scheduler, sandboxStore, poderStore, jobStore, tunnelStore, cfg, stores.TunnelOwners, &req, "", ident.Name, admission, ident)
			if err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, podpkg.ErrPoderCapability) {
					// Fixable by the caller (upgrade the worker or drop the
					// policy), so it is a conflict, not a server fault.
					status = http.StatusConflict
				}
				if errors.Is(err, errSandboxNameTaken) {
					status = http.StatusConflict
				}
				http.Error(w, err.Error(), status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{
				"job_id":  jobID,
				"status":  "created",
				"sandbox": sandbox,
			})

		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	}))

	// /api/v1/sandboxes/* - per-sandbox operations and proxy
	mux.HandleFunc("/api/v1/sandboxes/", authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		ident := IdentityFrom(r)
		path := r.URL.Path[len("/api/v1/sandboxes/"):]
		if path == "" {
			http.NotFound(w, r)
			return
		}

		// GET /api/v1/sandboxes/{name}/preview/{port} — the signed URL a browser
		// or agent should open against the wildcard host.
		if strings.Contains(path, "/preview/") {
			handlePreviewURL(w, r, cfg, sandboxStore)
			return
		}

		// POST /api/v1/sandboxes/execute - execute code in a sandbox
		if path == "execute" {
			if r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			sandboxName := r.URL.Query().Get("sandbox")
			if sandboxName == "" {
				http.Error(w, "sandbox name is required", http.StatusBadRequest)
				return
			}
			sb, ok := resolveSandboxRef(sandboxStore, ident, sandboxName)
			if !ok {
				http.Error(w, "sandbox not found", http.StatusNotFound)
				return
			}
			sandboxName = sb.Name
			_, t, ok := sandboxTunnel(sandboxName, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
			if !ok {
				return
			}
			proxyHTTP(t, r, "http://poder/execute?sandbox="+sandboxName, w)
			return
		}

		// GET|POST /api/v1/sandboxes/stream - stream execution output
		if path == "stream" {
			if r.Method != http.MethodGet && r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			sandboxName := r.URL.Query().Get("sandbox")
			if sandboxName == "" {
				http.Error(w, "sandbox name is required", http.StatusBadRequest)
				return
			}
			sb, ok := resolveSandboxRef(sandboxStore, ident, sandboxName)
			if !ok {
				http.Error(w, "sandbox not found", http.StatusNotFound)
				return
			}
			sandboxName = sb.Name
			_, t, ok := sandboxTunnel(sandboxName, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
			if !ok {
				return
			}
			// The worker addresses the container by routing key; the query the
			// client sent may carry a display name, so rebuild it.
			q := r.URL.Query()
			q.Set("sandbox", sandboxName)
			targetURL := "http://poder/stream?" + q.Encode()
			var body []byte
			if r.Method == http.MethodPost {
				body, _ = io.ReadAll(r.Body)
			}
			req, _ := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(body))
			// Same rule as every other tunnel proxy: the worker authenticates on
			// the tunnel, and in employee-PC mode the worker binary belongs to a
			// semi-trusted end user — a platform token forwarded here is one they
			// can replay against the control plane.
			copyProxyHeaders(req.Header, r.Header, false)
			resp, err := t.StreamClient().Do(req)
			if err != nil {
				http.Error(w, "failed to stream", http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			maps.Copy(w.Header(), resp.Header)
			w.WriteHeader(resp.StatusCode)
			// Flush each chunk so streamed output reaches the client in real time
			// — a plain io.Copy here would re-buffer the toolbox/poder stream.
			flushCopy(w, resp.Body)
			return
		}

		// Parse {name} and action from the path. The name may be a routing key
		// (old links, console URLs) or a display name within the caller's
		// workspace; everything below this point uses the routing key.
		parts := splitPath(path)
		// Everything after {name} is spliced into a URL the worker routes again
		// (toolbox/…, mcp/…, session/…). A decoded "." or ".." segment — "%2e%2e"
		// arrives here as ".." — is cleaned by the worker's mux into a redirect
		// to another sandbox's toolbox or a poder route, so refuse it outright.
		if hasDotSegment(path) {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		name := parts[0]
		action := ""
		if len(parts) > 1 {
			action = parts[1]
		}

		sb, ok := resolveSandboxRefOpt(sandboxStore, ident, name, action == "egress")
		if !ok {
			http.Error(w, "sandbox not found", http.StatusNotFound)
			return
		}
		name = sb.Name

		// Egress policy of this sandbox: what its enforcing agent is allowed
		// to reach. GET is served to the owning Identity *and* to the sandbox
		// itself (the agent polls it); PUT lets an operator tighten or widen a
		// running sandbox without recreating it.
		if action == "egress" {
			if sb, ok := sandboxStore.Get(name); !ok {
				http.Error(w, "sandbox not found", http.StatusNotFound)
				return
			} else {
				switch r.Method {
				case http.MethodGet:
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]any{
						"sandbox":    sb.DisplayNameOf(),
						"routing_id": sb.Name,
						"policy":     sb.Network,
					})
					return
				case http.MethodPut, http.MethodPost:
					r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
					var policy egress.Policy
					if err := json.NewDecoder(r.Body).Decode(&policy); err != nil {
						http.Error(w, "invalid egress policy: "+err.Error(), http.StatusBadRequest)
						return
					}
					if err := validateEgressPolicy(&policy); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					if err := sandboxStore.Update(name, func(s *podpkg.SandboxInfo) {
						s.Network = &policy
						s.LastActivity = time.Now()
					}); err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					notifyEvent("sandbox.egress.updated", map[string]any{
						"name": name, "allowed": policy.AllowedDomains, "denied": policy.DeniedDomains,
					})
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]any{"sandbox": name, "policy": policy})
					return
				case http.MethodDelete:
					// Remove the policy, back to "unconfigured". Distinct from
					// PUT {} — an empty policy allows nothing, which is a wall
					// with no allow-list, not the absence of one.
					if err := sandboxStore.Update(name, func(s *podpkg.SandboxInfo) {
						s.Network = nil
						s.LastActivity = time.Now()
					}); err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					notifyEvent("sandbox.egress.cleared", map[string]any{"name": name})
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]any{"sandbox": name, "policy": nil})
					return
				default:
					http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
					return
				}
			}
		}

		// Detect session sub-path. Use the caller's path segment: after name
		// resolution `name` is the routing key, which is not necessarily what
		// the request URL carries.
		sessionPath := ""
		sessionPrefix := parts[0] + "/session"
		if trimmed, ok := strings.CutPrefix(path, sessionPrefix); ok {
			sessionPath = trimmed
			if sessionPath == "" {
				sessionPath = "/"
			}
		}

		// MCP transport bridge proxy: any method, any sub-path under /mcp.
		// The bridge (pkg/mcpbridge) runs inside every sandbox's toolbox and
		// exposes MCP Streamable HTTP, which negotiates SSE on the same endpoint,
		// so we route through the streaming proxy to preserve real-time flushes.
		// See docs/design/mcp-transport-bridge.md §七.
		if action == "mcp" || strings.HasPrefix(action, "mcp/") {
			sb, t, ok := sandboxTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
			if !ok {
				return
			}
			// subPath is "mcp", "mcp/manifest", "mcp/sse", … A direct-agent embeds
			// the bridge at /mcp; a poder serves it behind /toolbox/<name>/mcp.
			// `path` still begins with the reference the caller used (display
			// name or routing id); `name` is the resolved routing key and may
			// differ, so strip the caller's segment rather than the resolved one.
			subPath := strings.TrimPrefix(path, parts[0]+"/")
			// ?admin=1 reaches the bridge's manifest with the pending OAuth
			// authorization URL included (the public payload redacts it). The
			// URL is a credential handoff — whoever opens it consents — so only
			// the sandbox's owner may fetch it. The bridge honors the param on
			// its public mount; the ownership gate here is what makes that safe.
			if r.URL.Query().Get("admin") == "1" {
				if !canAccessSandbox(IdentityFrom(r), sb) {
					http.Error(w, "Forbidden", http.StatusForbidden)
					return
				}
			}
			targetURL := "http://poder/toolbox/" + name + "/" + subPath
			if strings.HasPrefix(sb.ProxyURL, "direct://") {
				targetURL = "http://agent/" + subPath
			}
			if r.URL.RawQuery != "" {
				targetURL += "?" + r.URL.RawQuery
			}
			proxyHTTPStreaming(t, r, targetURL, w, platformCredentialCheck(r.Context(), cfg))
			return
		}

		switch r.Method {
		case http.MethodGet:
			if sessionPath != "" {
				sb, t, ok := sandboxTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				_ = sb
				var targetURL string
				if sessionPath == "/" {
					targetURL = "http://poder/process/session/" + name
				} else {
					targetURL = "http://poder/process/session/" + name + sessionPath
				}
				if r.URL.RawQuery != "" {
					targetURL += "?" + r.URL.RawQuery
				}
				proxyHTTP(t, r, targetURL, w)
				return
			}

			if action == "logs" {
				_, t, ok := sandboxPoderTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				params := url.Values{}
				params.Set("sandbox", name)
				if tail := r.URL.Query().Get("tail"); tail != "" {
					params.Set("tail", tail)
				}
				proxyHTTP(t, r, "http://poder/logs?"+params.Encode(), w)
				return
			}

			if action == "toolbox" || strings.HasPrefix(action, "toolbox/") {
				_, t, ok := sandboxTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				targetURL := "http://poder/toolbox/" + name + "/" + toolboxSubPath(r.URL.Path, name)
				if r.URL.RawQuery != "" {
					targetURL += "?" + r.URL.RawQuery
				}
				proxyHTTP(t, r, targetURL, w)
				return
			}

			if strings.HasPrefix(action, "session/") {
				_, t, ok := sandboxTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				targetURL := "http://poder/process/session/" + action
				if r.URL.RawQuery != "" {
					targetURL += "?" + r.URL.RawQuery
				}
				proxyHTTP(t, r, targetURL, w)
				return
			}

			// PTY WebSocket: must be GET (WebSocket upgrade starts with HTTP GET)
			if action == "pty" {
				sb, t, ok := sandboxTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				conn, err := wsUpgrader.Upgrade(w, r, nil)
				if err != nil {
					log.Printf("WebSocket upgrade failed: %v", err)
					return
				}
				defer conn.Close()

				var workerConn *websocket.Conn
				if strings.HasPrefix(sb.ProxyURL, "direct://") {
					// Direct agent: toolbox has no /pty/{name}/connect.
					// Do the two-step manually: POST /pty/create → WS /pty/{sessionId}
					createResp, err := t.Client.Post("http://agent/pty/create?width=80&height=24", "", nil)
					if err != nil || createResp.StatusCode != http.StatusOK {
						log.Printf("PTY create failed for direct agent %s: %v", name, err)
						conn.WriteMessage(websocket.TextMessage, []byte("Failed to create PTY session"))
						return
					}
					defer createResp.Body.Close()
					var ptyResp struct {
						SessionID string `json:"session_id"`
					}
					if err := json.NewDecoder(createResp.Body).Decode(&ptyResp); err != nil || ptyResp.SessionID == "" {
						log.Printf("PTY create bad response for %s: %v", name, err)
						conn.WriteMessage(websocket.TextMessage, []byte("Failed to create PTY session"))
						return
					}
					workerConn, _, err = t.WSDialer.Dial("ws://agent/pty/"+ptyResp.SessionID, nil)
					if err != nil {
						log.Printf("Failed to connect to direct agent PTY session %s: %v", ptyResp.SessionID, err)
						conn.WriteMessage(websocket.TextMessage, []byte("Failed to connect to PTY session"))
						return
					}
				} else {
					// Poder tunnel: Poder handles the two-step internally via /pty/{name}/connect
					workerConn, _, err = t.WSDialer.Dial("ws://poder/pty/"+name+"/connect", nil)
					if err != nil {
						log.Printf("Failed to connect to worker PTY: %v", err)
						conn.WriteMessage(websocket.TextMessage, []byte("Failed to connect to PTY session"))
						return
					}
				}
				defer workerConn.Close()
				proxyWS(conn, workerConn)
				return
			}

			// Return sandbox info
			sb, ok := sandboxStore.Get(name)
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(sb)

		case http.MethodPost:
			if sessionPath != "" {
				_, t, ok := sandboxTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				body, _ := io.ReadAll(r.Body)
				var targetURL string
				if sessionPath == "/" {
					targetURL = "http://poder/process/session/" + name
				} else {
					cleanPath := strings.TrimPrefix(sessionPath, "/")
					targetURL = "http://poder/process/session/" + name + "/" + cleanPath
				}
				req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL, bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				resp, err := t.Client.Do(req)
				if err != nil {
					http.Error(w, "failed to proxy session", http.StatusBadGateway)
					return
				}
				defer resp.Body.Close()
				maps.Copy(w.Header(), resp.Header)
				w.WriteHeader(resp.StatusCode)
				io.Copy(w, resp.Body)
				return
			}

			if action == "toolbox" || strings.HasPrefix(action, "toolbox/") {
				_, t, ok := sandboxTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				subPath := toolboxSubPath(r.URL.Path, name)
				targetURL := "http://poder/toolbox/" + name + "/" + subPath
				if r.URL.RawQuery != "" {
					targetURL += "?" + r.URL.RawQuery
				}
				proxyHTTP(t, r, targetURL, w)
				return
			}

			if action == "start" {
				sb, t, ok := sandboxPoderTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				if strings.HasPrefix(sb.ProxyURL, "direct://") {
					// Local agent is always running; start is a no-op
					transitionState(sandboxStore, name, podpkg.StateRunning)
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]any{"status": "running"})
					return
				}
				// STARTING is transient: the transition that matters to a
				// metering sink is from what the sandbox was before it.
				before := sb.State
				sandboxStore.Update(name, func(s *podpkg.SandboxInfo) { s.State = podpkg.StateStarting })
				if err := proxyHTTPErr(t, r, "http://poder/sandboxes/"+name+"/start", w); err != nil {
					sandboxStore.Update(name, func(s *podpkg.SandboxInfo) { s.State = podpkg.StateError })
					return
				}
				sandboxStore.Update(name, func(s *podpkg.SandboxInfo) { s.State = podpkg.StateRunning })
				emitTransition(sandboxStore, name, before, podpkg.StateRunning)
				return
			}

			if action == "stop" {
				sb, t, ok := sandboxPoderTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				if strings.HasPrefix(sb.ProxyURL, "direct://") {
					// Local agent cannot be paused; stop is a no-op
					transitionState(sandboxStore, name, podpkg.StateStopped)
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]any{"status": "stopped"})
					return
				}
				sandboxStore.Update(name, func(s *podpkg.SandboxInfo) { s.State = podpkg.StateStopping })
				if err := proxyHTTPErr(t, r, "http://poder/sandboxes/"+name+"/stop", w); err != nil {
					sandboxStore.Update(name, func(s *podpkg.SandboxInfo) { s.State = podpkg.StateError })
					return
				}
				transitionState(sandboxStore, name, podpkg.StateStopped)
				return
			}

			if action == "snapshot" {
				if sb.Runtime == podpkg.SandboxRuntimeGVisor {
					http.Error(w, "snapshot is not supported for gVisor sandboxes: Docker commit does not capture the sandbox's writes", http.StatusConflict)
					return
				}
				_, t, ok := sandboxPoderTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				// The owner rides along so the image stays attributable once the
				// sandbox is deleted; it is set here, overriding anything the
				// caller put in the query.
				q := r.URL.Query()
				q.Set("owner", sb.Owner)
				targetURL := "http://poder/sandboxes/" + name + "/snapshot?" + q.Encode()
				proxyHTTP(t, r, targetURL, w)
				return
			}

			http.Error(w, "Action not allowed", http.StatusMethodNotAllowed)

		case http.MethodDelete:
			if sessionPath != "" {
				_, t, ok := sandboxTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				cleanPath := strings.TrimPrefix(sessionPath, "/")
				targetURL := "http://poder/process/session/" + name + "/" + cleanPath
				proxyHTTP(t, r, targetURL, w)
				return
			}

			if strings.HasPrefix(action, "session/") {
				_, t, ok := sandboxTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				targetURL := "http://poder/process/session/" + name + "/" + strings.TrimPrefix(action, "session/")
				proxyHTTP(t, r, targetURL, w)
				return
			}

			if action == "toolbox" || strings.HasPrefix(action, "toolbox/") {
				_, t, ok := sandboxTunnel(name, r, sandboxStore, tunnelStore, directStore, stores.TunnelOwners, cfg.NodeURL, w)
				if !ok {
					return
				}
				subPath := toolboxSubPath(r.URL.Path, name)
				targetURL := "http://poder/toolbox/" + name + "/" + subPath
				if r.URL.RawQuery != "" {
					targetURL += "?" + r.URL.RawQuery
				}
				proxyHTTP(t, r, targetURL, w)
				return
			}

			// Look up sandbox record first; 404 if not found.
			sb, ok := sandboxStore.Get(name)
			if !ok {
				http.Error(w, "sandbox not found", http.StatusNotFound)
				return
			}

			if strings.HasPrefix(sb.ProxyURL, "direct://") {
				// Direct-agent sandbox: remove the record AND actually disconnect.
				//
				// Removing the tunnel from the store only drops a pointer — the
				// connection stays open, the agent keeps believing it is serving a
				// sandbox, and a reconnect recreates the record. This is the path a
				// console delete takes, so it has to do both: close the tunnel and
				// remember the deletion (the reconnect answers 410 and the agent
				// stops).
				failJobsFor(jobStore, name, "sandbox was deleted before its delivery completed")
				sandboxTombstones.Add(sandboxTombstoneKey(sb.Owner, sb.DisplayNameOf()))
				if t, ok := directStore.Get(name); ok {
					if cerr := t.Close(); cerr != nil {
						log.Printf("sandbox delete: closing agent tunnel for %s: %v", name, cerr)
					}
				}
				if cfg.NodeURL != "" {
					_ = stores.TunnelOwners.Release(name, cfg.NodeURL)
				}
				sandboxStore.Delete(name)
				directStore.Remove(name)
				notifyEvent("sandbox.deleted", sandboxEvent(sb, nil))
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{"status": "deleted"})
				return
			}

			// Best-effort: delete the DB record unconditionally so the name is
			// freed even when the poder tunnel is gone (e.g. after a restart).
			pID := sb.PoderID
			// Belt and braces: a record with no poder that is not marked direct://
			// (an agent that registered before the proxy URL was stamped). The
			// normal agent path returns above.
			if pID == "" {
				sandboxTombstones.Add(sandboxTombstoneKey(sb.Owner, sb.DisplayNameOf()))
				if t, ok := directStore.Get(name); ok {
					t.Close()
				}
			}
			failJobsFor(jobStore, name, "sandbox was deleted before its delivery completed")
			sandboxStore.Delete(name)
			poderStore.UpdateUsage(pID, func(u *podpkg.PoderUsage) {
				if u.Containers > 0 {
					u.Containers--
				}
			})

			// Attempt to tear down the container via the poder tunnel.
			// Log but do not fail the HTTP response if the tunnel is unavailable.
			t, tunnelOK := tunnelStore.Get(pID)
			if tunnelOK {
				req, _ := http.NewRequestWithContext(r.Context(), http.MethodDelete, "http://poder/sandboxes/"+name, nil)
				if resp, err := t.Client.Do(req); err != nil {
					log.Printf("sandbox delete: poder cleanup error for %s: %v", name, err)
				} else {
					resp.Body.Close()
				}
			} else {
				log.Printf("sandbox delete: poder tunnel %s unavailable, deferring container cleanup for %s", pID, name)
				markPendingContainerCleanup(pID, name)
			}

			// The record is gone by now — it was removed above — so the event
			// has to be built from what was captured before the delete. A
			// metering sink needs owner and reserved resources here more than
			// anywhere else: this is the event that closes a billing period.
			ev := map[string]any{"name": name}
			if sb != nil {
				ev = sandboxEvent(sb, nil)
			}
			notifyEvent("sandbox.deleted", ev)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"status": "deleted"})
		}
	}))

	// === Job API ===
	//
	// There is no job poll. Creates are pushed to the worker down its tunnel and
	// re-delivered by the outbox resumer (resume.go); no binary polls. The poll
	// route that used to live here was a leftover of the first design, and it
	// was harmful: any worker credential could call it and receive every
	// tenant's pending create requests (env vars included), while each call
	// flipped job statuses under the resumer, which only re-delivers PENDING jobs.

	mux.HandleFunc("/api/v1/jobs/", authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		jobID := r.URL.Path[len("/api/v1/jobs/"):]
		if jobID == "" {
			http.NotFound(w, r)
			return
		}
		// GET /api/v1/jobs/{id} — user-facing job status (async create polling).
		if r.Method == http.MethodGet {
			job, ok := jobStore.GetJob(jobID)
			if !ok || !canAccessJob(IdentityFrom(r), job) {
				http.Error(w, "job not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(job)
			return
		}
		if r.Method != http.MethodPatch {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// PATCH is the poder agent's job-status report — admin tokens only.
		if !IdentityFrom(r).IsAdmin() {
			http.Error(w, "Forbidden: admin token required", http.StatusForbidden)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1 MiB
		var req podpkg.UpdateJobStatusRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		// Phase 1: update the job under the job store's lock.
		// Do NOT touch sandboxStore here to avoid cross-store lock ordering.
		var sandboxName string
		var jobType podpkg.JobType
		err := jobStore.UpdateJob(jobID, func(job *podpkg.Job) {
			job.Status = req.Status
			if req.ErrorMessage != "" {
				job.ErrorMessage = req.ErrorMessage
			}
			if req.Result != nil {
				job.Result = req.Result
			}
			// The sandbox row is keyed by its routing id; SandboxName is the
			// tenant-scoped display name and only matches for legacy rows. Updating
			// by the display name silently missed every sandbox whose display name
			// differs from its routing key, leaving it PENDING while the job said
			// COMPLETED.
			sandboxName = jobRoutingKey(job)
			jobType = job.Type
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}

		// Phase 2: update sandbox state under the sandbox store's own lock.
		if req.Status == podpkg.JobStatusCompleted || req.Status == podpkg.JobStatusFailed {
			var from, to podpkg.State
			sandboxStore.Update(sandboxName, func(sb *podpkg.SandboxInfo) {
				from = sb.State
				defer func() { to = sb.State }()
				switch jobType {
				case podpkg.JobTypeCreateSandbox:
					if req.Status == podpkg.JobStatusCompleted {
						sb.State = podpkg.StateRunning
						if req.Result != nil {
							sb.IP = req.Result.IP
							if req.Result.SandboxID != "" {
								sb.ID = req.Result.SandboxID
							}
						}
					} else {
						sb.State = podpkg.StateError
					}
				case podpkg.JobTypeDeleteSandbox:
					if req.Status == podpkg.JobStatusCompleted {
						sb.State = podpkg.StateTerminated
					} else {
						sb.State = podpkg.StateError
					}
				case podpkg.JobTypeStartSandbox:
					if req.Status == podpkg.JobStatusCompleted {
						sb.State = podpkg.StateRunning
						if req.Result != nil && req.Result.IP != "" {
							sb.IP = req.Result.IP
						}
					} else {
						sb.State = podpkg.StateError
					}
				case podpkg.JobTypeStopSandbox:
					if req.Status == podpkg.JobStatusCompleted {
						sb.State = podpkg.StateStopped
					} else {
						sb.State = podpkg.StateError
					}
				}
			})
			emitTransition(sandboxStore, sandboxName, from, to)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
	}))

	// MCP: agents call the sandbox through the protocol instead of an SDK. Each
	// tool re-dispatches into this same mux, so authorization, validation and
	// the persistence semantics are the ones the REST API already enforces.
	mux.Handle("/mcp", authMiddleware(newMCPHandler(func(r *http.Request) *captureWriter {
		rec := newCaptureWriter()
		mux.ServeHTTP(rec, r)
		return rec
	}).ServeHTTP))

	return mux
}

// version is stamped at release time:
//
//	-ldflags "-X github.com/sandrpod/sandrpod/pkg/server.version=v…"
//
// (see .github/workflows/release.yml and docker/Dockerfile.server). The symbol
// moved with this package: a stale `-X main.version` compiles fine and stamps
// nothing, which is how a release ends up reporting "dev".
var version = "dev"

// poderWorkspace decides which tenant a joining worker belongs to: an explicit
// header wins, otherwise the worker identity's tenant (how a hosted build's
// join token reports it). Empty means an unscoped, single-tenant fleet.
// poderWorkspaceOrProvisioner is poderWorkspace plus the case a cloud VM creates:
// the worker on it dials in with the platform token, which has no tenant, but the
// scheduler recorded which workspace asked for that VM. Inheriting it is what makes
// a provisioned machine visible in the workspace that paid for it — and keeps it
// out of every other workspace's placement.
func poderWorkspaceOrProvisioner(r *http.Request) string {
	if ws := poderWorkspace(r); ws != "" {
		return ws
	}
	vmID := strings.TrimSpace(r.Header.Get("X-Poder-VM-ID"))
	if vmID == "" {
		return ""
	}
	if tenant, ok := podpkg.VMTenant(vmID); ok {
		log.Printf("Poder %s on VM %s inherits workspace %s from the create that provisioned it",
			r.Header.Get("X-Poder-ID"), vmID, tenant)
		return tenant
	}
	return ""
}

func poderWorkspace(r *http.Request) string {
	// The credential's tenant wins. The header remains only as the self-hosted
	// escape hatch for operators running with auth disabled (identity empty) — a
	// hosted worker's own credential always carries the right tenant.
	if t := IdentityFrom(r).Tenant; t != "" {
		return t
	}
	if h := strings.TrimSpace(r.Header.Get("X-Poder-Workspace")); h != "" {
		return h
	}
	return ""
}

// splitCapabilities parses the comma-separated capability header a worker sends
// on connect. Whitespace and empty entries are dropped so a malformed header
// degrades to "no capabilities" rather than to a bogus one.
func splitCapabilities(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if c := strings.TrimSpace(part); c != "" {
			out = append(out, c)
		}
	}
	return out
}

func Main() {
	// A private FlagSet: registering on flag.CommandLine is what made this
	// package impossible to import from a program with its own flags.
	fs := flag.NewFlagSet("sandrpod-server", flag.ExitOnError)
	registerFlags(fs)
	_ = fs.Parse(os.Args[1:])

	// The scheduler holds this as a package var so the create path can read it
	// without threading config through every call site. Assigned unconditionally:
	// an explicit 0 means "do not wait", which is a legitimate choice.
	podpkg.LocalPoderGracePeriod = *localPoderGrace

	if *help {
		fs.Usage()
		os.Exit(0)
	}

	// Structured logging (JSON for aggregators, text for humans) driven by
	// SANDRPOD_LOG_FORMAT / SANDRPOD_LOG_LEVEL. Also routes legacy log.Printf
	// through slog so the whole process shares one format and level.
	logging.Setup()

	log.Printf("Starting SandrPod API Server %s (Control Plane)", version)

	registerProviders()

	// ── Store construction ────────────────────────────────────────────────────
	var stores podpkg.Stores
	var tokenDB *sqldbstore.DB // non-nil for SQL backends; drives token LISTEN/NOTIFY
	switch {
	case *dbDSN == "":
		stores = store.NewMemoryStores()
		log.Printf("Using in-memory store (data will be lost on restart)")
	case strings.HasPrefix(*dbDSN, "sqlite:"),
		strings.HasPrefix(*dbDSN, "postgres://"),
		strings.HasPrefix(*dbDSN, "postgresql://"):
		db, err := sqldbstore.Open(*dbDSN)
		if err != nil {
			log.Fatalf("Failed to open DB: %v", err)
		}
		defer db.Close()
		tokenDB = db
		stores = podpkg.Stores{
			Sandboxes:    sqldbstore.NewSandboxRepo(db),
			Poders:       sqldbstore.NewPoderRepo(db),
			Jobs:         sqldbstore.NewJobRepo(db),
			Tokens:       sqldbstore.NewTokenRepo(db),
			TunnelOwners: sqldbstore.NewTunnelOwnerRepo(db),
		}
		kind := "SQLite"
		if !strings.HasPrefix(*dbDSN, "sqlite:") {
			kind = "PostgreSQL"
		}
		log.Printf("Using %s store", kind)
	default:
		log.Fatalf("Unknown -db value %q (supported: sqlite:<path>, postgres://...)", *dbDSN)
	}

	tunnelStore := tunnel.NewTunnelStore()
	directStore := tunnel.NewDirectTunnelStore() // direct sandbox agent tunnels (toC)
	apiURL := *publicURL
	if apiURL == "" {
		apiURL = fmt.Sprintf("http://localhost:%d", *port)
	}
	cfg := Config{Token: *token, APIURL: apiURL, MaxSandboxesPerOwner: *maxPerOwner, NodeURL: *nodeURL}
	if *nodeURL != "" {
		log.Printf("Multi-instance mode: this node = %s (inter-node forwarding enabled)", *nodeURL)
	}
	if tokenDB != nil {
		cfg.NotifyTokenChange = func() { _ = tokenDB.NotifyTokensChanged() }
	}
	if *tokensFile != "" {
		toks, err := loadTokensFile(*tokensFile)
		if err != nil {
			log.Fatalf("Failed to load tokens file %q: %v", *tokensFile, err)
		}
		reg := &tokenRegistry{}
		reg.set(toks)
		cfg.Registry = reg
		log.Printf("Loaded %d named token(s) from %s (hot-reload enabled)", len(toks), *tokensFile)
	}
	if *authFails > 0 {
		authFailLimit = newFailLimiter(*authFails, authFailWindow)
		log.Printf("Auth-failure limit enabled: %d wrong credentials per %v per address", *authFails, authFailWindow)
	}
	if *token != "" && len(*token) < 24 {
		log.Printf("WARNING: the -token / SANDRPOD_TOKEN credential is %d characters long; an admin credential that short can be guessed. Use at least 32 random characters (e.g. `openssl rand -hex 32`).", len(*token))
	}
	if *rateLimit > 0 {
		apiRateLimit = newRateLimiter(*rateLimit)
		log.Printf("Rate limiting enabled: %.1f req/s per user token", *rateLimit)
	}
	// Load DB-issued API tokens into the in-memory auth index (hot path).
	if stores.Tokens != nil {
		cfg.TokenStore = stores.Tokens
		keys := newAPIKeyIndex()
		if toks, err := stores.Tokens.List(); err != nil {
			log.Printf("Warning: failed to load API tokens from store: %v", err)
		} else {
			keys.load(toks)
			if len(toks) > 0 {
				log.Printf("Loaded %d issued API token(s) from store", len(toks))
			}
		}
		cfg.Keys = keys
	}
	if cfg.PreviewSecret == "" {
		if v := os.Getenv("SANDRPOD_PREVIEW_SECRET"); v != "" {
			cfg.PreviewSecret = v
		}
	}
	if cfg.authDisabled() {
		log.Printf("WARNING: authentication is DISABLED — no token of any kind is configured, so every request runs as an anonymous admin. Set SANDRPOD_TOKEN (or -token / -tokens-file, or issue a key with `sandrpod-cli token create`) before exposing this server beyond localhost.")
	}
	// Set the preview domain before New: the native handlers capture Config by
	// value, and assigning it afterwards left GET .../preview/{port} without a
	// wildcard host even though SANDRPOD_E2B_DOMAIN was set.
	if dom := os.Getenv("SANDRPOD_E2B_DOMAIN"); dom != "" {
		cfg.E2BDomain = dom
	}
	// One cancellable context owns every process-lifetime loop (reapers, job
	// pruner, the file watchers below); SIGTERM cancels it.
	rootCtx, rootCancel := context.WithCancel(context.Background())
	handler := NewWithContext(rootCtx, cfg, stores, tunnelStore, directStore)

	// E2B-compatible gateway (opt-in). Two ways to enable:
	//   SANDRPOD_E2B_DOMAIN — production: host-routed on the main port
	//     (api.<domain> + <port>-<sandboxID>.<domain>); needs wildcard DNS/TLS.
	//   SANDRPOD_E2B_DEBUG_PORT — a plain-HTTP listener that serves ONLY the
	//     gateway in path mode, for pointing the unmodified E2B SDK at over
	//     http (E2B_API_URL + E2B_SANDBOX_URL = http://host:<port>,
	//     E2B_VALIDATE_API_KEY=false). No DNS/TLS required. See docs/E2B_COMPAT.md.
	if dom := cfg.E2BDomain; dom != "" {
		handler = e2bHostRouter(dom, NewE2BGateway(dom, cfg, stores, tunnelStore, directStore), handler)
		log.Printf("E2B-compatible gateway enabled: api.%s (control plane) + <port>-<id>.%s (envd)", dom, dom)
	}
	if dbg := os.Getenv("SANDRPOD_E2B_DEBUG_PORT"); dbg != "" {
		gw := NewE2BGateway("", cfg, stores, tunnelStore, directStore) // path mode
		if os.Getenv("SANDRPOD_E2B_DEBUG_LOG") != "" {
			inner := gw
			gw = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				lw := &statusRecorder{ResponseWriter: w, status: 200}
				inner.ServeHTTP(lw, r)
				log.Printf("E2B %s %s?%s -> %d | apikey=%q auth=%q keys=%v", r.Method, r.URL.Path, r.URL.RawQuery, lw.status,
					r.Header.Get("X-API-KEY"), r.Header.Get("Authorization"), headerNames(r))
			})
		}
		// Bind the control-plane port plus the fixed envd (49983) and jupyter
		// (49999) ports so E2B_DEBUG=true clients — which target localhost:<port>
		// per get_host — reach the same gateway. Path routing (/sandboxes vs
		// /filesystem.* vs /execute) does the dispatch regardless of port.
		for _, addr := range []string{":" + dbg, ":49983", ":49999"} {
			addr := addr
			go func() {
				log.Printf("E2B-compatible gateway (HTTP debug) listening on %s", addr)
				if err := http.ListenAndServe(addr, gw); err != nil {
					log.Printf("E2B debug gateway %s error: %v", addr, err)
				}
			}()
		}
		log.Printf("E2B debug: set E2B_DEBUG=true + E2B_API_URL=http://localhost:%s (envd/jupyter auto on :49983/:49999)", dbg)
	}

	// Start the HTTP server
	addr := fmt.Sprintf(":%d", *port)
	server := &http.Server{
		Addr:              addr,
		Handler:           accessLog(handler), // structured per-request log (outermost)
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		// No global write deadline: this server holds long-lived responses —
		// tunnelled toolbox streams, PTY sessions, SSE, and the E2B drop-in's
		// synchronous Sandbox.create() which blocks minutes while a cloud VM
		// provisions. A 120s WriteTimeout silently truncated all of them (a
		// cold GCP create → 502 at the reverse proxy). Per-request bounds come
		// from ReadTimeout + each handler's own context (create uses a 20-min
		// detached context; proxies set their own deadlines).
		WriteTimeout: 0,
	}

	go func() {
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
		<-sigChan
		log.Println("Shutting down...")
		rootCancel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		server.Shutdown(ctx)
	}()

	// Idle reclamation (cost safety). The sandbox reaper always runs so
	// per-sandbox ttl_seconds work; the global default stays opt-in (0 = only
	// sandboxes that set their own TTL are reaped).
	if *sandboxIdleTTL > 0 {
		log.Printf("Idle-sandbox reaper enabled: default ttl=%v", *sandboxIdleTTL)
	}
	go reapIdleSandboxes(rootCtx, *sandboxIdleTTL, *sandboxRetain, stores.Sandboxes, stores.Poders, tunnelStore)

	if cfg.Registry != nil && *tokensFile != "" {
		go watchTokensFile(rootCtx, *tokensFile, cfg.Registry)
	}

	// Multi-instance: LISTEN for token issue/revoke announced by a peer and reload
	// the index the moment it happens — this makes cross-instance revocation
	// near-instant (bounded by NOTIFY latency) instead of ≤30s. The periodic
	// reload below is the backstop while the listener reconnects. No-op on SQLite.
	if *nodeURL != "" && tokenDB != nil && cfg.Keys != nil && stores.Tokens != nil {
		go func() {
			_ = tokenDB.ListenTokensChanged(rootCtx, func() {
				if toks, err := stores.Tokens.List(); err == nil {
					cfg.Keys.replace(toks)
				}
			})
		}()
	}

	// Multi-instance: periodically re-sync the token index from the shared store
	// as a backstop (a missed NOTIFY, or the window while the listener reconnects)
	// so tokens issued OR revoked on peer instances always converge here.
	if *nodeURL != "" && cfg.Keys != nil && stores.Tokens != nil {
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-rootCtx.Done():
					return
				case <-ticker.C:
					if toks, err := stores.Tokens.List(); err == nil {
						cfg.Keys.replace(toks)
					}
				}
			}
		}()
	}

	// Multi-instance: refresh ownership of tunnels held on this node so peers
	// keep routing here. A crashed node stops refreshing; its rows expire
	// (ownerTTL) and routing recovers as the poders reconnect elsewhere.
	if *nodeURL != "" && stores.TunnelOwners != nil {
		go func() {
			ticker := time.NewTicker(20 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-rootCtx.Done():
					return
				case <-ticker.C:
					for _, k := range tunnelStore.Keys() {
						_ = stores.TunnelOwners.Claim(k, *nodeURL)
					}
					for _, k := range directStore.Keys() {
						_ = stores.TunnelOwners.Claim(k, *nodeURL)
					}
				}
			}
		}()
	}

	if *tlsCert != "" && *tlsKey != "" {
		log.Printf("API server listening on %s (HTTPS, Control Plane + Tunnel Mode)", addr)
		if err := server.ListenAndServeTLS(*tlsCert, *tlsKey); err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
		return
	}
	log.Printf("API server listening on %s (Control Plane + Tunnel Mode)", addr)
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatalf("Server error: %v", err)
	}
}

// sandboxTunnel looks up a sandbox and its Poder tunnel together.
// Writes an appropriate HTTP error and returns false if either is missing.
// sandboxTunnel resolves a sandbox to the reverse tunnel that reaches its
// container (or direct agent), and records activity for the idle reaper — the
// single choke point every proxy path funnels through.
//
// Multi-instance: the yamux tunnel lives on exactly one instance. When it isn't
// on this one, the request r is forwarded to the peer node that owns it
// (owners.NodeFor); this returns ok=false with the response already written. A
// request already forwarded once (forwardedHeader) is not forwarded again, so a
// stale owner map degrades to a clean 503 instead of a loop.
// sandboxTunnel resolves the tunnel for a request that reaches the toolbox
// INSIDE the sandbox — execute, stream, files, sessions, the PTY. Those cannot
// succeed unless the container is up, and proxying into a stopped one does not
// fail: it hangs until the caller gives up, with no response at all. The state
// is already in hand, so answer with it.
//
// Operations that talk to the poder ABOUT a sandbox — logs, start, stop,
// snapshot — are legitimate while it is stopped and use sandboxPoderTunnel.
// The checked form is the default so a new call site gets it by omission.
func sandboxTunnel(name string, r *http.Request, ss podpkg.SandboxRepository, ts, ds *tunnel.TunnelStore, owners podpkg.TunnelOwnerRepository, nodeURL string, w http.ResponseWriter) (*podpkg.SandboxInfo, *tunnel.PoderTunnel, bool) {
	sb, t, ok := sandboxPoderTunnel(name, r, ss, ts, ds, owners, nodeURL, w)
	if !ok {
		return nil, nil, false
	}
	if sb.State != podpkg.StateRunning {
		http.Error(w, fmt.Sprintf("sandbox %s is %s, not RUNNING", name, sb.State), http.StatusConflict)
		return nil, nil, false
	}
	return sb, t, true
}

// sandboxPoderTunnel resolves a sandbox's tunnel without requiring the
// container to be running. See sandboxTunnel.
func sandboxPoderTunnel(name string, r *http.Request, ss podpkg.SandboxRepository, ts, ds *tunnel.TunnelStore, owners podpkg.TunnelOwnerRepository, nodeURL string, w http.ResponseWriter) (*podpkg.SandboxInfo, *tunnel.PoderTunnel, bool) {
	sb, ok := ss.Get(name)
	if !ok {
		http.Error(w, "sandbox not found", http.StatusNotFound)
		return nil, nil, false
	}
	// Tenant isolation lives here, not in each route: every sandbox-scoped proxy
	// (toolbox, files, pty, session, exec) resolves through this function, so one
	// check covers the ones that exist and the ones somebody adds next. Answering
	// 404 rather than 403 is deliberate — the caller must not learn that a sandbox
	// it cannot touch exists.
	//
	// r == nil marks an internal call (the caller already authorized); a request
	// with no identity is denied, matching IdentityFrom's contract.
	if r != nil && !canAccessSandbox(IdentityFrom(r), sb) {
		http.Error(w, "sandbox not found", http.StatusNotFound)
		return nil, nil, false
	}
	// Throttle the activity write: at 10k+ rps a DB write per request would
	// swamp the store, so persist at most once per sandbox per interval.
	if now := time.Now(); shouldPersistActivity(name, now) {
		_ = ss.Update(name, func(s *podpkg.SandboxInfo) { s.LastActivity = now })
	}

	// Pick the local tunnel store + ownership key by path: a direct-agent
	// sandbox is keyed by its own name, a poder-backed one by its poder id.
	key, local := sb.PoderID, ts
	if strings.HasPrefix(sb.ProxyURL, "direct://") {
		key, local = name, ds
	}
	if t, ok := local.Get(key); ok {
		return sb, t, true // tunnel is on this instance (the common case)
	}
	// Not local: forward to the peer instance holding it (multi-instance only).
	if nodeURL != "" && owners != nil && r != nil && r.Header.Get(forwardedHeader) == "" {
		if owner, found := owners.NodeFor(key); found && owner != nodeURL {
			forwardToNode(owner, w, r)
			return nil, nil, false // response written by the forward
		}
	}
	http.Error(w, "sandbox tunnel not available", http.StatusServiceUnavailable)
	return nil, nil, false
}

// ── hot-path activity throttle ────────────────────────────────────────────────

const activityPersistEvery = 30 * time.Second

var (
	activityMu   sync.Mutex
	activitySeen = map[string]time.Time{}
)

// shouldPersistActivity reports whether name's LastActivity is due for a DB
// write, rate-limiting persistence to once per interval per sandbox. Keeps the
// idle reaper fed without a write on every proxied request at scale. The map is
// bounded by the active sandbox count on this instance; a stale entry for a
// deleted sandbox is harmless and reused if the name recurs.
func shouldPersistActivity(name string, now time.Time) bool {
	activityMu.Lock()
	defer activityMu.Unlock()
	if last, ok := activitySeen[name]; ok && now.Sub(last) < activityPersistEvery {
		return false
	}
	activitySeen[name] = now
	return true
}

// forwardedHeader marks a request already forwarded once between instances, so
// the receiving node won't forward again (guards against a stale owner map).
const forwardedHeader = "X-Sandrpod-Forwarded"

// forwardToNode reverse-proxies r to the peer instance that holds the target
// poder's tunnel. The peer serves the same endpoint, finds the tunnel locally,
// and proxies through it. FlushInterval=-1 streams chunks immediately so exec
// stream / SSE stay real-time across the hop.
func forwardToNode(nodeURL string, w http.ResponseWriter, r *http.Request) {
	target, err := url.Parse(nodeURL)
	if err != nil {
		http.Error(w, "invalid owner node url", http.StatusBadGateway)
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	base := proxy.Director
	proxy.Director = func(req *http.Request) {
		base(req)
		req.Header.Set(forwardedHeader, "1")
		// Preserve the client's Host header — do NOT rewrite it to target.Host.
		// The peer's E2B gateway routes envd/code by the original Host
		// (<port>-<id>.<domain>); overwriting it would misroute to the normal
		// mux. The dial target is req.URL.Host (set by base(req)), independent of
		// the Host header, and native API routes ignore Host, so this is safe for
		// both surfaces.
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, e error) {
		log.Printf("inter-node forward to %s failed: %v", nodeURL, e)
		http.Error(w, "owner node unreachable", http.StatusBadGateway)
	}
	proxy.ServeHTTP(w, r)
}

// proxyHTTP forwards an HTTP request through the tunnel and copies the response.
// copyProxyHeaders forwards the client's headers to the worker, minus the
// platform credentials the server already consumed. The worker (toolbox/agent)
// authenticates via the tunnel, not the platform token, and in employee-PC mode
// the worker binary is controlled by the (semi-trusted) end user — so shipping
// X-Sandrpod-Token / a legacy Authorization: Bearer <platform-token> into it
// would hand that user a credential they can replay against the control plane.
// Both are dropped. Authorization is preserved ONLY on the MCP path, where it
// carries the per-sandbox mcp_token the in-sandbox bridge must see (the two-tier
// auth split; see docs/design/mcp-auth-header-conflict-fix.md).
func copyProxyHeaders(dst, src http.Header, keepAuthorization bool) {
	for k, v := range src {
		switch k {
		case "Host", "X-Sandrpod-Token":
			continue
		case "Authorization":
			if !keepAuthorization {
				continue
			}
		}
		dst[k] = v
	}
}

// isPlatformBearer reports whether an Authorization header value carries one of
// this server's own credentials (as opposed to a token meant for the service
// inside the sandbox).
func isPlatformBearer(v string, isPlatform func(string) bool) bool {
	if isPlatform == nil || len(v) < 8 {
		return false
	}
	if !strings.EqualFold(v[:7], "Bearer ") {
		return false
	}
	return isPlatform(strings.TrimSpace(v[7:]))
}

// platformCredentialCheck returns a predicate that reports whether a raw token
// is a credential this server accepted. Used only to decide what NOT to forward
// into a sandbox.
//
// ctx is the request being proxied. The probe below carries it because an
// embedding authenticator may decide from what earlier middleware attached to
// the request: the hosted build accepts an OAuth access token only when its
// gate has put the checked grant on the context, so a context-less probe was
// told "not a credential" and the token went into the sandbox.
func platformCredentialCheck(ctx context.Context, cfg Config) func(string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	return func(tok string) bool {
		if tok == "" {
			return false
		}
		if _, ok := resolveToken(cfg, tok); ok {
			return true
		}
		// An embedding build supplies its own scheme, which resolveToken knows
		// nothing about. Ask it the one question that matters — "would this
		// Authorization value authenticate?" — with a synthetic request carrying
		// exactly that header. Requiring a named identity keeps a permissive
		// scheme (open mode returns an empty Identity) from swallowing the
		// sandbox's own MCP token, which must reach the bridge.
		if cfg.Authenticator == nil {
			return false
		}
		probe := (&http.Request{
			Method: http.MethodGet,
			URL:    &url.URL{},
			Header: http.Header{"Authorization": []string{"Bearer " + tok}},
		}).WithContext(ctx)
		id, err := cfg.Authenticator.Authenticate(probe)
		return err == nil && id.Name != ""
	}
}

// dropPlatformAuthorization removes Authorization values that are this server's
// own credentials, keeping any other bearer (the per-sandbox MCP token).
func dropPlatformAuthorization(h http.Header, isPlatform func(string) bool) {
	if isPlatform == nil {
		return
	}
	vals := h.Values("Authorization")
	if len(vals) == 0 {
		return
	}
	kept := make([]string, 0, len(vals))
	for _, v := range vals {
		if !isPlatformBearer(v, isPlatform) {
			kept = append(kept, v)
		}
	}
	if len(kept) == 0 {
		h.Del("Authorization")
		return
	}
	h["Authorization"] = kept
}

func proxyHTTP(t *tunnel.PoderTunnel, r *http.Request, targetURL string, w http.ResponseWriter) {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, r.Body)
	if err != nil {
		http.Error(w, "failed to create request", http.StatusInternalServerError)
		return
	}
	copyProxyHeaders(req.Header, r.Header, false)
	resp, err := t.Client.Do(req)
	if err != nil {
		log.Printf("tunnel proxy %s error: %v", targetURL, err)
		http.Error(w, "failed to proxy request", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	maps.Copy(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// flushCopy relays a streaming response body to w, flushing after every chunk
// so streamed output (SSE execution output, MCP event streams) reaches the
// client in real time instead of being re-buffered by a plain io.Copy.
func flushCopy(w http.ResponseWriter, r io.Reader) {
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			if _, wErr := w.Write(buf[:n]); wErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			return
		}
	}
}

// proxyHTTPStreaming forwards an HTTP request through the tunnel like
// proxyHTTP, but uses the tunnel's streaming client (no buffering, no idle
// timeout) and flushes the response writer after every chunk so SSE events
// reach the caller in real time. Used for MCP Streamable HTTP, which can
// upgrade a single POST into a long-lived text/event-stream response.

// isWebSocketUpgrade reports whether the request asks to switch protocols.
func isWebSocketUpgrade(r *http.Request) bool {
	if !strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

// proxyWebSocket relays a WebSocket upgrade over the pode tunnel. The tunnel
// transport is an HTTP client; a websocket needs a raw stream, so we open one,
// replay the request head, wait for the peer's 101, then become a dumb pipe in
// both directions. Anything that is not a 101 is forwarded as a normal response
// so the caller still sees the peer's error.
func proxyWebSocket(t *tunnel.PoderTunnel, r *http.Request, targetURL string, w http.ResponseWriter, isPlatformCredential func(string) bool) {
	log.Printf("ws relay start: %s conn=%q upgrade=%q", targetURL, r.Header.Get("Connection"), r.Header.Get("Upgrade"))
	conn, err := t.OpenRaw(r.Context())
	if err != nil {
		http.Error(w, "tunnel unavailable", http.StatusBadGateway)
		return
	}
	defer conn.Close()

	u, err := url.Parse(targetURL)
	if err != nil {
		http.Error(w, "bad tunnel target", http.StatusInternalServerError)
		return
	}
	var head strings.Builder
	head.WriteString(r.Method + " " + u.RequestURI() + " HTTP/1.1\r\n")
	head.WriteString("Host: " + u.Host + "\r\n")
	for k, vals := range r.Header {
		// The raw head used to replay every header, including the platform
		// token the caller authenticated with. The peer is a service inside the
		// sandbox, which runs the sandbox owner's code: a platform credential
		// handed to it is a credential they can replay against the control
		// plane. X-Sandrpod-Token always goes; an Authorization bearer goes only
		// when it is this server's own credential (a per-sandbox MCP token is
		// the service's, and must reach it).
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, "X-Sandrpod-Token") {
			continue
		}
		for _, v := range vals {
			if strings.EqualFold(k, "Authorization") && isPlatformBearer(v, isPlatformCredential) {
				continue
			}
			head.WriteString(k + ": " + v + "\r\n")
		}
	}
	head.WriteString("\r\n")
	if _, err := io.WriteString(conn, head.String()); err != nil {
		http.Error(w, "tunnel write failed", http.StatusBadGateway)
		return
	}

	br := bufio.NewReader(conn)
	respHead, statusLine, err := readResponseHead(br)
	if err != nil {
		http.Error(w, "tunnel read failed", http.StatusBadGateway)
		return
	}
	switching := strings.Contains(statusLine, " 101 ")

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "proxying upgrades requires a hijackable connection", http.StatusInternalServerError)
		return
	}
	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer clientConn.Close()

	if _, err := clientBuf.Write(respHead); err != nil {
		return
	}
	if err := clientBuf.Flush(); err != nil {
		return
	}
	if !switching {
		_, _ = io.Copy(clientConn, br)
		return
	}

	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(conn, clientBuf); done <- struct{}{} }()
	go func() { _, _ = io.Copy(clientConn, br); done <- struct{}{} }()
	<-done
}

// readResponseHead reads one HTTP response head without touching the bytes that
// follow it, so a websocket upgrade can stream the framing untouched.
func readResponseHead(br *bufio.Reader) (head []byte, statusLine string, err error) {
	var buf bytes.Buffer
	first := true
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, "", err
		}
		if first {
			statusLine = strings.TrimSpace(line)
			first = false
		}
		buf.WriteString(line)
		if line == "\r\n" || line == "\n" {
			return buf.Bytes(), statusLine, nil
		}
	}
}

func proxyHTTPStreaming(t *tunnel.PoderTunnel, r *http.Request, targetURL string, w http.ResponseWriter, isPlatformCredential func(string) bool) {
	// A WebSocket upgrade is not an HTTP request/response: client.Do() would see
	// the 101 and hand back a body it cannot read, leaving the browser's socket
	// half-open forever ("connecting..." in the KasmVNC viewer). Copy bytes on a
	// hijacked connection instead.
	if isWebSocketUpgrade(r) {
		proxyWebSocket(t, r, targetURL, w, isPlatformCredential)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, r.Body)
	if err != nil {
		http.Error(w, "failed to create request", http.StatusInternalServerError)
		return
	}
	// Streaming proxy is used only for the MCP endpoint, whose Authorization
	// header carries the mcp_token the in-sandbox bridge must receive — keep it.
	copyProxyHeaders(req.Header, r.Header, true)
	// …but only that. A client that authenticated with its platform key in
	// Authorization (the legacy scheme) must not have it forwarded into the
	// sandbox, where the owner's code can read and replay it.
	dropPlatformAuthorization(req.Header, isPlatformCredential)
	resp, err := t.StreamClient().Do(req)
	if err != nil {
		log.Printf("tunnel streaming proxy %s error: %v", targetURL, err)
		http.Error(w, "failed to proxy request", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	maps.Copy(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	flushCopy(w, resp.Body)
}

// proxyHTTPErr is like proxyHTTP but returns an error if the upstream failed.
func proxyHTTPErr(t *tunnel.PoderTunnel, r *http.Request, targetURL string, w http.ResponseWriter) error {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, r.Body)
	if err != nil {
		http.Error(w, "failed to create request", http.StatusInternalServerError)
		return err
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		http.Error(w, "failed to proxy request", http.StatusBadGateway)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		http.Error(w, string(body), resp.StatusCode)
		return fmt.Errorf("upstream %d", resp.StatusCode)
	}
	maps.Copy(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
	return nil
}

// proxyWS bidirectionally proxies two WebSocket connections until either closes.
func proxyWS(client, upstream *websocket.Conn) {
	done := make(chan struct{}, 2)
	relay := func(dst, src *websocket.Conn) {
		defer func() { done <- struct{}{} }()
		for {
			mt, msg, err := src.ReadMessage()
			if err != nil {
				return
			}
			if err := dst.WriteMessage(mt, msg); err != nil {
				return
			}
		}
	}
	go relay(upstream, client)
	go relay(client, upstream)
	<-done
}

// toolboxSubPath extracts the toolbox sub-path from a request URL path.
// e.g. "/api/v1/sandboxes/my-box/toolbox/files/foo" → "files/foo"
func toolboxSubPath(fullPath, sandboxName string) string {
	// Anchor on the fixed "/toolbox/" segment instead of the sandbox ref in the
	// path. By the time this runs the ref has been resolved to the routing key,
	// while the URL may still carry the workspace-scoped display name; matching
	// the resolved key against the unresolved path dropped the whole sub-path
	// (POST /files/upload became POST /files, and every write answered 405).
	if i := strings.Index(fullPath, "/toolbox/"); i >= 0 {
		if sub := fullPath[i+len("/toolbox/"):]; sub != "" {
			return sub
		}
	}
	// No sub-path (or a non-standard route): the toolbox's file listing is the
	// historical fallback.
	return "files"
}

// splitPath splits a URL path by "/".
func splitPath(path string) []string {
	if path == "" {
		return nil
	}
	return strings.Split(strings.Trim(path, "/"), "/")
}

// reconcileByHeartbeat reconciles sandbox states for a Poder node using the
// authoritative container-name list from the heartbeat payload.
//
//   - RUNNING/STARTING not in list  → ERROR   (container gone)
//   - ERROR but container IS in list → RUNNING (Poder reconnected; container survived)
//
// The second case handles the common upgrade scenario: the tunnel disconnect handler
// marks sandboxes ERROR when Poder temporarily disconnects, but the containers may
// still be running. The first heartbeat after reconnect restores their state.
func reconcileByHeartbeat(poderID string, containerNames []string, ss podpkg.SandboxRepository) {
	// Build a fast lookup set.
	alive := make(map[string]struct{}, len(containerNames))
	for _, name := range containerNames {
		alive[name] = struct{}{}
	}

	for _, sb := range ss.ListByPoderID(poderID) {
		_, isAlive := alive[sb.Name]

		switch sb.State {
		case podpkg.StateRunning, podpkg.StateStarting:
			if !isAlive {
				log.Printf("reconcile %s/%s: container not in heartbeat list → marking ERROR", poderID, sb.Name)
				transitionState(ss, sb.Name, podpkg.StateError)
			}
		case podpkg.StateError:
			if isAlive {
				// Container survived the Poder restart — restore to RUNNING.
				log.Printf("reconcile %s/%s: container alive after reconnect → restoring RUNNING", poderID, sb.Name)
				transitionState(ss, sb.Name, podpkg.StateRunning)
			}
		}
	}
}

// Pending container cleanup covers the one case the normal delete path cannot
// reach: the sandbox record is gone but the worker's tunnel was down, so the
// container was left running. The worker heartbeat carries the authoritative
// container list; when it reappears, delete the named container through the
// tunnel. Keeping the name (not a blanket "delete everything not in the store")
// avoids deleting a live container during a transient database error.
var pendingContainerCleanup = struct {
	sync.Mutex
	byPoder map[string]map[string]time.Time
}{byPoder: make(map[string]map[string]time.Time)}

const pendingCleanupTTL = 24 * time.Hour

func markPendingContainerCleanup(poderID, name string) {
	pendingContainerCleanup.Lock()
	defer pendingContainerCleanup.Unlock()
	m := pendingContainerCleanup.byPoder[poderID]
	if m == nil {
		m = make(map[string]time.Time)
		pendingContainerCleanup.byPoder[poderID] = m
	}
	m[name] = time.Now()
}

func clearPendingContainerCleanup(poderID, name string) {
	pendingContainerCleanup.Lock()
	defer pendingContainerCleanup.Unlock()
	if m := pendingContainerCleanup.byPoder[poderID]; m != nil {
		delete(m, name)
		if len(m) == 0 {
			delete(pendingContainerCleanup.byPoder, poderID)
		}
	}
}

func cleanupPendingContainers(ctx context.Context, poderID string, present []string, tunnels *tunnel.TunnelStore, sandboxes podpkg.SandboxRepository) {
	pendingContainerCleanup.Lock()
	names := make(map[string]time.Time)
	for name, at := range pendingContainerCleanup.byPoder[poderID] {
		names[name] = at
	}
	pendingContainerCleanup.Unlock()
	if len(names) == 0 {
		return
	}
	alive := make(map[string]struct{}, len(present))
	for _, name := range present {
		alive[name] = struct{}{}
	}
	t, ok := tunnels.Get(poderID)
	if !ok {
		return
	}
	for name, at := range names {
		if time.Since(at) > pendingCleanupTTL {
			clearPendingContainerCleanup(poderID, name)
			continue
		}
		if _, exists := alive[name]; !exists {
			// The worker no longer has it: nothing to delete.
			clearPendingContainerCleanup(poderID, name)
			continue
		}
		if _, exists := sandboxes.Get(name); exists {
			// The display name was re-created before the worker returned; this
			// container belongs to the new record, not the deleted one.
			clearPendingContainerCleanup(poderID, name)
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
			"http://poder/sandboxes/"+url.PathEscape(name), nil)
		if err != nil {
			continue
		}
		resp, err := t.Client.Do(req)
		if err != nil {
			log.Printf("orphan cleanup %s/%s: %v", poderID, name, err)
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode < 300 || resp.StatusCode == http.StatusNotFound {
			clearPendingContainerCleanup(poderID, name)
			log.Printf("orphan cleanup %s/%s: container removed (status %d)", poderID, name, resp.StatusCode)
		} else {
			log.Printf("orphan cleanup %s/%s: status %d, retrying next heartbeat", poderID, name, resp.StatusCode)
		}
	}
}

// startJobPruner removes terminal job records after a retention window. Job
// rows carry the full create request; without this the table grows forever on
// every create/delete. Pending/in-progress rows are never touched.
func startJobPruner(ctx context.Context, jobs podpkg.JobRepository) {
	pruner, ok := jobs.(interface {
		PruneJobs(before time.Time) (int64, error)
	})
	if !ok {
		return
	}
	hours := 168 // 7 days
	if raw := strings.TrimSpace(os.Getenv("SANDRPOD_JOB_RETENTION_HOURS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			hours = n
		}
	}
	retention := time.Duration(hours) * time.Hour
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				n, err := pruner.PruneJobs(time.Now().Add(-retention))
				if err != nil {
					log.Printf("job pruner: %v", err)
				} else if n > 0 {
					log.Printf("job pruner: removed %d terminal jobs older than %s", n, retention)
				}
			}
		}
	}()
}

// cleanupOfflinePoders marks Poder nodes as offline when heartbeats stop.
// Serves as a safety net alongside the tunnel disconnect handler.
// Exits when ctx is cancelled.
func cleanupOfflinePoders(ctx context.Context, ps podpkg.PoderRepository, ts *tunnel.TunnelStore, timeout time.Duration) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweepBody(ps, ts, timeout, time.Now())
		}
	}
}

// sweepBody is one liveness pass, split out so tests can run it without a ticker.
func sweepBody(ps podpkg.PoderRepository, ts *tunnel.TunnelStore, timeout time.Duration, now time.Time) {
	for _, p := range ps.List() {
		// An open tunnel outranks a missed heartbeat. The heartbeat is a
		// second connection that can fail on its own — a local proxy, a
		// reset path — while the worker is demonstrably alive: it is serving
		// sandboxes over that tunnel and its terminal works. Marking such a
		// worker OFFLINE hides it from placement and from its operator for a
		// reason that has nothing to do with the worker.
		tunnelUp := false
		if ts != nil {
			if t, ok := ts.Get(p.ID); ok && t != nil && !t.Closed() {
				tunnelUp = true
			}
		}
		if tunnelUp {
			if p.State != podpkg.PoderStateOnline {
				if err := ps.SetOnline(p.ID); err == nil {
					log.Printf("Poder %s marked ONLINE: its tunnel is up (heartbeats were missing)", p.ID)
				}
			}
			continue
		}
		if p.State == podpkg.PoderStateOnline && now.Sub(p.LastHeartbeat) > timeout {
			ps.SetOffline(p.ID)
			log.Printf("Poder %s marked OFFLINE (no heartbeat for %v, no tunnel)", p.ID, now.Sub(p.LastHeartbeat))
		}
	}
}

// isCloudProvider reports whether a provider type backs each Poder with a
// dedicated cloud VM that should be terminated on reclamation.
func isCloudProvider(providerType string) bool {
	switch providerType {
	case "aws", "aliyun", "azure", "gcp", "tencent", "digitalocean", "hetzner", "oracle":
		return true
	default:
		return false
	}
}

// reapOfflinePoders reclaims poders that have been OFFLINE longer than timeout.
// Cloud poders (aws/aliyun) with a known VM ID have their VM terminated before
// the record is deleted; if termination fails the record is kept so the next
// tick retries. Local/docker poders have no VM and are deleted directly.
// Exits when ctx is cancelled.
func reapOfflinePoders(ctx context.Context, ps podpkg.PoderRepository, timeout time.Duration) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reapOfflinePodersOnce(ctx, time.Now(), timeout, ps, factoryVMTerminator)
		}
	}
}

// reapOfflinePodersOnce runs one liveness sweep: it reclaims any poder that has
// been OFFLINE (no heartbeat) longer than timeout — terminating the cloud VM
// (only for cloud poders with a VM; local/docker poders have none), tombstoning
// the ID, and deleting the record. This is liveness cleanup of dead poders, not
// idle/cost reclamation: an ONLINE poder is never touched here, and a local
// poder loses only its stale record (there is no VM to terminate). Pure w.r.t.
// time and the cloud API so it is directly unit-testable.
func reapOfflinePodersOnce(ctx context.Context, now time.Time, timeout time.Duration, ps podpkg.PoderRepository, terminate vmTerminator) {
	for _, p := range ps.List() {
		if p.State != podpkg.PoderStateOffline || now.Sub(p.LastHeartbeat) <= timeout {
			continue
		}
		if isCloudProvider(p.ProviderType) && p.VMID != "" {
			if err := terminate(ctx, p.ProviderType, p.VMID); err != nil {
				log.Printf("reap poder %s: failed to terminate VM %s, retrying next tick: %v", p.ID, p.VMID, err)
				continue
			}
			log.Printf("reap poder %s: terminated VM %s", p.ID, p.VMID)
		}
		// Tombstone so a lingering container can't re-register a ghost.
		poderTombstones.Add(p.ID)
		if err := ps.Delete(p.ID); err != nil {
			log.Printf("reap poder %s: failed to delete record: %v", p.ID, err)
			continue
		}
		log.Printf("reap poder %s: reclaimed (OFFLINE for %v)", p.ID, now.Sub(p.LastHeartbeat))
	}
}
