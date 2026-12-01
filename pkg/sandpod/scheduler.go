// Copyright 2026 SandrPod Contributors
// Scheduler - sandbox creation scheduling and orchestration logic
// Dispatches by provider type: prefers existing Poder resources and creates a new VM when none are available

package sandpod

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sandrpod/sandrpod/pkg/provider"
)

// DefaultAPIURL is the default API Server URL (used for local development)
var DefaultAPIURL = "http://localhost:8080"

// Scheduler dispatches sandbox creation requests to available Poder nodes
type Scheduler struct {
	poderStore PoderRepository
	apiURL     string
	token      string // API bearer token, forwarded to provisioned Poders
	// tokenMinter, when set, produces the per-VM credential a provisioned Poder
	// authenticates with instead of token. The platform token is an
	// administrator key; leaving a copy on every machine the scheduler boots is
	// what this replaces (see server.MintProvisionToken).
	tokenMinter func(vmID, tenant string) string
}

// SetTokenMinter installs the per-VM credential factory. nil keeps the old
// behaviour (the platform token, or none when auth is off), which is what a
// self-hosted build without a signing secret does.
func (s *Scheduler) SetTokenMinter(f func(vmID, tenant string) string) {
	s.tokenMinter = f
}

// workerTokenFor is what a provisioned Poder on vmID authenticates with: the
// minted per-VM credential when a minter is installed and produced one, else the
// platform token (or nothing, when auth is off).
func (s *Scheduler) workerTokenFor(vmID string) string {
	if s.tokenMinter != nil {
		tenant, _ := VMTenant(vmID)
		if minted := s.tokenMinter(vmID, tenant); minted != "" {
			return minted
		}
	}
	return s.token
}

// NewScheduler creates a new Scheduler. token is the API Server bearer token
// (empty = no auth); it is forwarded to Poders started on provisioned VMs so
// they can authenticate to the tunnel endpoint.
func NewScheduler(poderStore PoderRepository, apiURL, token string) *Scheduler {
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	return &Scheduler{
		poderStore: poderStore,
		apiURL:     apiURL,
		token:      token,
	}
}

// LocalPoderGracePeriod is how long ScheduleSandboxCreation waits for a
// local/docker worker to register before giving up. Overridable by the server
// via -local-poder-grace.
//
// The default is a compromise: long enough to cover a cold `docker compose up`
// on a slow machine, short enough that a genuinely missing worker still
// reports quickly. The create API's synchronous path holds the request open
// for the duration, but that path already blocks for minutes when a cloud
// provider provisions a VM, so this is not a new class of behaviour.
var LocalPoderGracePeriod = 30 * time.Second

// localPoderPollInterval is deliberately much tighter than the cloud path's:
// a worker that is already starting usually appears within a second or two,
// and polling every 5s would turn a 1s wait into a 5s one.
const localPoderPollInterval = 500 * time.Millisecond

// ScheduleSandboxCreation schedules sandbox creation.
// Flow:
// 1. Find an available Poder of the requested provider type
// 2. If one exists, create the sandbox on it directly
// 3. Otherwise, provision a new VM via the provider, wait for Poder to register, then create
// ErrPoderCapability marks a refusal that is the caller's to fix: the fleet
// cannot enforce what the request asks for. The HTTP layer answers 409 rather
// than 500 so a client can tell "your configuration needs a newer worker" from
// "the server broke".
var ErrPoderCapability = errors.New("worker capability unavailable")

func (s *Scheduler) ScheduleSandboxCreation(ctx context.Context, req *CreateSandboxRequest) (*Job, error) {
	providerType := req.ProviderType
	if providerType == "" {
		providerType = "local"
	}

	// 1. Find an available Poder. A sandbox with an egress policy needs a
	//    worker that advertises the capability; scheduling it onto an older one
	//    would produce a sandbox reported as walled and running unwalled.
	require := capabilityRequirement(req)

	// A pinned worker skips placement entirely: "put it on the node I chose".
	// The pin must name a worker this tenant may use — its own (workspace
	// match) or an unscoped platform node. Everything else is a refusal, not a
	// silent re-route onto a different node.
	if req.PoderID != "" {
		poder, ok := s.poderStore.Get(req.PoderID)
		if !ok {
			return nil, fmt.Errorf("worker %q does not exist — check the node id or pick another node", req.PoderID)
		}
		// Same rule as SelectBestFor: an empty tenant is the operator, who may
		// use any worker; a tenant may use its own worker or an unscoped one.
		// A stricter check here would refuse to pin a fork back onto the worker
		// that already holds the source snapshot.
		if req.Workspace != "" && poder.Workspace != "" && poder.Workspace != req.Workspace {
			return nil, fmt.Errorf("worker %q belongs to another workspace", req.PoderID)
		}
		for _, cap := range capabilityRequirement(req) {
			if !poder.HasCapability(cap) {
				return nil, fmt.Errorf("%w: worker %q does not support %q required by this sandbox's policy",
					ErrPoderCapability, poder.ID, cap)
			}
		}
		log.Printf("[Scheduler] Pinned placement on poder %s (requested by tenant %q)", poder.ID, req.Workspace)
		return s.createJobForPoder(req, poder)
	}

	poder, err := s.poderStore.SelectBestFor(req.Region, providerType, require, req.Workspace)
	if err == nil && poder != nil {
		log.Printf("[Scheduler] Found available poder %s for provider %s", poder.ID, providerType)
		return s.createJobForPoder(req, poder)
	}

	// 2. No available Poder — must provision a VM first (cloud providers only)
	if providerType == "local" || providerType == "docker" {
		// A worker that is registered but full will never pass SelectBest, and
		// no amount of waiting changes that. Say so now: spending the grace
		// period first and then reporting "no worker registered" sends the
		// reader to `docker compose ps`, where they find the worker online and
		// learn nothing. Under load this also cost 30s on every rejected create.
		if len(require) > 0 {
			// Every online worker of this type predates the capability. Say so
			// plainly: "no available poder" would send someone to
			// `docker compose ps`, where the worker is online and fine.
			if n := s.onlineWithoutCapability(providerType, req.Region, require, req.Workspace); n > 0 {
				return nil, fmt.Errorf("%w: this sandbox needs %s, but %d online %s "+
					"worker(s) do not advertise %q (upgrade the poder to a build that has it, "+
					"or drop the requirement)", ErrPoderCapability, capabilityDescription(require), n,
					providerType, require[0])
			}
		}
		if n := s.atCapacity(providerType, req.Region, req.Workspace); n > 0 {
			return nil, fmt.Errorf(
				"no available %s poder found — %d worker(s) online but at their container "+
					"limit; stop idle sandboxes, raise the worker's limit, or add a worker",
				providerType, n)
		}

		// Nothing registered at all. It may simply not have registered yet: the
		// control plane answers /health as soon as it binds, seconds before the
		// poder container has dialled in. Someone following the quickstart hits
		// that window, and a hard error there reads as "this product is broken"
		// rather than "wait a moment".
		//
		// Poll rather than fail. This costs nothing when a poder is already
		// present — the first check happens before the first sleep.
		if p := s.waitForPoderRegistration(ctx, providerType, req.Region, LocalPoderGracePeriod, localPoderPollInterval, require, req.Workspace); p != nil {
			log.Printf("[Scheduler] Poder %s registered during the grace period, scheduling on it", p.ID)
			return s.createJobForPoder(req, p)
		}
		return nil, fmt.Errorf(
			"no available %s poder found — the control plane is running but no worker "+
				"registered within %s; check `docker compose ps` and the poder logs",
			providerType, LocalPoderGracePeriod)
	}

	// Someone else may already be bringing a worker up for this provider and
	// region. Wait for it rather than provisioning a second machine: a VM takes
	// minutes to register, so two creates seconds apart otherwise both see an empty
	// fleet and both provision — measured on a real deployment.
	key := provisioningKey(providerType, req.Region, req.Workspace)
	for !provisioning.reserve(key) {
		log.Printf("[Scheduler] Another create is provisioning a %s worker in %s; waiting for it instead of starting a second VM",
			providerType, orDefault(req.Region, "the default region"))
		if p := s.waitForPoderRegistration(ctx, providerType, req.Region, provisioningTTL, 5*time.Second, require, req.Workspace); p != nil {
			log.Printf("[Scheduler] Poder %s came up while waiting, scheduling on it", p.ID)
			return s.createJobForPoder(req, p)
		}
		// The attempt we waited for did not produce a worker. Loop: reserve now
		// grants the claim — unless another waiter won that race first, in which
		// case waiting for it is exactly the policy. The old code ignored
		// reserve's answer, so two waiters could both believe they owned the
		// claim and one's deferred release dropped the other's.
		log.Printf("[Scheduler] No worker appeared within %s; provisioning one for %s in %s",
			provisioningTTL, providerType, orDefault(req.Region, "the default region"))
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	// The reservation is ours now: release it however this attempt ends, so a
	// failed provision does not make the next create wait for nothing.
	defer provisioning.release(key)

	log.Printf("[Scheduler] No available poder for %s, creating new VM", providerType)

	// 3. Create VM via provider
	vm, err := s.createVMWithProvider(ctx, providerType, req)
	if err != nil {
		// Last-resort cleanup. Each provider tries to terminate an instance
		// whose create failed after launch, but a provider that could not (its
		// own cleanup timed out, or it returned before implementing that) must
		// not leave a billable orphan: the ID came back with the error.
		if vm != nil && vm.ID != "" {
			return nil, fmt.Errorf("failed to create VM: %w (%s)", err, s.terminateOrphanVM(providerType, vm.ID))
		}
		return nil, fmt.Errorf("failed to create VM: %w", err)
	}

	// From here the VM exists and is being billed for. Every failure below has
	// to give it back: a VM that never finishes bootstrapping never registers a
	// poder, and every reaper works off the poder store — nothing reconciles
	// against the provider's own VM list. Left behind it runs until somebody
	// notices it in the cloud console. Missing AWS_IAM_INSTANCE_PROFILE puts a
	// first-time AWS user on exactly this path.

	// 4. Wait for VM to be ready
	log.Printf("[Scheduler] Waiting for VM %s to be ready", vm.ID)
	if err := s.waitForVMReady(ctx, providerType, vm.ID); err != nil {
		return nil, fmt.Errorf("VM not ready: %w (%s)", err, s.terminateOrphanVM(providerType, vm.ID))
	}

	// 5. Install Docker and start Poder on the VM
	log.Printf("[Scheduler] Setting up poder on VM %s", vm.ID)
	if err := s.setupPoderOnVM(ctx, providerType, req.Region, vm); err != nil {
		return nil, fmt.Errorf("failed to setup poder: %w (%s)", err, s.terminateOrphanVM(providerType, vm.ID))
	}

	// 6. Wait for Poder to register and come online
	log.Printf("[Scheduler] Waiting for poder registration for VM %s", vm.ID)
	poder = s.waitForPoderRegistration(ctx, providerType, req.Region, 5*time.Minute, 5*time.Second, require, req.Workspace)
	if poder == nil {
		// Ask the machine before it is taken away. A pode that started and never
		// dialled is either a wrong token, an unreachable control plane, or a
		// crash-looping container — and the VM is about to stop existing, so this
		// is the last chance to find out.
		if p, perr := provider.GetFactory().Get(providerType); perr == nil {
			probe := `docker ps -a --format '{{.Names}} {{.Status}}'; echo '--- logs ---'; docker logs --tail 30 sandrpod-poder 2>&1`
			if out, cerr := p.ExecuteCommand(ctx, vm.ID, probe); cerr == nil {
				log.Printf("[Scheduler] pode on VM %s never registered; what it said:\n%s", vm.ID, execOutput(out))
			} else {
				log.Printf("[Scheduler] pode on VM %s never registered, and the probe failed: %v", vm.ID, cerr)
			}
		}
		return nil, fmt.Errorf("poder registration timeout (%s)", s.terminateOrphanVM(providerType, vm.ID))
	}

	log.Printf("[Scheduler] Poder %s registered successfully", poder.ID)

	// 7. Create the job
	return s.createJobForPoder(req, poder)
}

// orphanVMTerminateTimeout bounds the cleanup call. Short: the caller is
// already reporting a failure and should not be held up further.
const orphanVMTerminateTimeout = 2 * time.Minute

// terminateOrphanVM gives back a VM that was created but never became a usable
// poder, and reports what happened in a form fit to append to the failure the
// caller is already returning — the API caller cannot see the log, and "was I
// charged for a machine I never got?" is the first thing they will ask.
//
// It builds its own context: the caller's is frequently already cancelled or
// past its deadline by the failure that got us here, and reusing it would make
// the cleanup fail exactly when it is needed.
func (s *Scheduler) terminateOrphanVM(providerType, vmID string) string {
	p, err := provider.GetFactory().Get(providerType)
	if err != nil {
		log.Printf("[Scheduler] WARNING: orphan VM %s (%s) left running — provider unavailable: %v", vmID, providerType, err)
		return fmt.Sprintf("VM %s left running, terminate it by hand", vmID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), orphanVMTerminateTimeout)
	defer cancel()
	if err := p.DeleteVM(ctx, vmID); err != nil {
		log.Printf("[Scheduler] WARNING: orphan VM %s (%s) left running, terminate it by hand: %v", vmID, providerType, err)
		return fmt.Sprintf("VM %s left running, terminate it by hand", vmID)
	}
	log.Printf("[Scheduler] Terminated orphan VM %s (%s)", vmID, providerType)
	return fmt.Sprintf("VM %s terminated", vmID)
}

// createVMWithProvider provisions a VM through the specified cloud provider
func (s *Scheduler) createVMWithProvider(ctx context.Context, providerType string, req *CreateSandboxRequest) (*provider.VMInfo, error) {
	p, err := provider.GetFactory().Get(providerType)
	if err != nil {
		return nil, err
	}

	createReq := &provider.CreateVMRequest{
		Name:         fmt.Sprintf("sandrpod-%s", req.Name),
		Region:       req.Region,
		InstanceType: req.InstanceType,
		ImageID:      req.ImageID,
		Tags: map[string]string{
			"CreatedBy": "sandrpod",
			"Sandbox":   req.Name,
		},
		NetworkConfig: vmNetworkConfig(providerType),
		RunnerConfig: &provider.RunnerBootstrapConfig{
			APIURL: s.apiURL,
		},
		// Preemptible capacity, when the deployment asks for it. Off by default:
		// a spot machine can vanish, and that should be a choice. The price is a
		// separate knob because Tencent rejects a spot request without one
		// (MaxPrice is mandatory there; AWS bids the market by default).
		Spot:           providerEnvBool("SANDRPOD_SPOT", providerType, false),
		SpotPriceLimit: providerEnvFloat("SANDRPOD_SPOT_MAX_PRICE", providerType),
	}

	vm, err := p.CreateVM(ctx, createReq)
	if err != nil {
		// A provider that launched an instance and then failed should have
		// given it back itself, but the ID is the only thing that can find it
		// again: hand it to the caller rather than dropping it here.
		return vm, err
	}
	// The worker this VM will run dials in with the platform token, which has no
	// tenant. Remember who asked, so registration can scope it.
	RecordVMTenant(vm.ID, req.Workspace)

	// Contract check: when a public IP was requested, an empty PublicIP must
	// fail here rather than propagate — it would silently become PROXY_HOST=''
	// in the Poder bootstrap. (Providers return their last-seen state when the
	// IP-assignment poll times out, which can legitimately lack an IP.)
	if createReq.NetworkConfig != nil && createReq.NetworkConfig.PublicIP && vm.PublicIP == "" {
		// The machine exists and is billing. It is not reachable, so nothing
		// below can use it: give it back before returning. Leaving it to the
		// cloud console is how an hourly VM with no worker became permanent.
		return nil, fmt.Errorf("provider %s created VM %s but reported no public IP before timeout — %s",
			providerType, vm.ID, s.terminateOrphanVM(providerType, vm.ID))
	}

	log.Printf("[Scheduler] VM %s created with IP %s", vm.ID, vm.PublicIP)
	return vm, nil
}

// waitForVMReady polls until the VM reports a healthy status or the deadline passes
func (s *Scheduler) waitForVMReady(ctx context.Context, providerType, vmID string) error {
	p, err := provider.GetFactory().Get(providerType)
	if err != nil {
		return err
	}

	timeout := 5 * time.Minute
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		// The caller's deadline is the real one: a cancelled create (client
		// gone, shutdown) used to keep polling — and sleeping — for the rest of
		// the five-minute window.
		if err := ctx.Err(); err != nil {
			return err
		}
		status, err := p.GetHealthStatus(ctx, vmID)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			log.Printf("[Scheduler] Error getting health status: %v", err)
			if !sleepCtx(ctx, 10*time.Second) {
				return ctx.Err()
			}
			continue
		}

		if status.VMReady {
			return nil
		}

		log.Printf("[Scheduler] VM %s not ready yet, waiting...", vmID)
		if !sleepCtx(ctx, 10*time.Second) {
			return ctx.Err()
		}
	}

	return fmt.Errorf("timeout waiting for VM %s", vmID)
}

// sleepCtx sleeps for d, returning false if ctx is cancelled first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if ctx == nil {
		time.Sleep(d)
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// setupPoderOnVM installs Docker and starts the Poder container on a VM.
// region is the scheduler-facing region (not the AZ) and providerType is
// forwarded so the Poder registers under the same (region, provider_type)
// the scheduler waits on.
func (s *Scheduler) setupPoderOnVM(ctx context.Context, providerType, region string, vm *provider.VMInfo) error {
	p, err := provider.GetFactory().Get(providerType)
	if err != nil {
		return err
	}

	// 1. Install Docker. Wait for cloud-init to finish first: GCE Ubuntu images
	// rewrite the apt mirror in /etc/apt/sources.list during early boot, and
	// running apt-get (inside the Docker install) mid-rewrite hits a torn file
	// ("Type '...' is not known on line N"). The wait is BOUNDED: on some
	// clouds (observed on DigitalOcean) first-boot vendor tasks can leave
	// cloud-init in "running" indefinitely, and an unbounded
	// `cloud-init status --wait` hangs the whole bootstrap. The GCE apt race
	// clears well within 3 minutes; past that, proceed and let a real apt
	// error surface with diagnostics instead of hanging silently.
	// The install has to prove itself. `curl … | sh` reports the exit status of
	// sh, not of curl: a failed download becomes an empty script, sh exits 0, and
	// the next step fails with "docker: command not found" on a VM that has just
	// been terminated. Download to a file, run it, then ask docker whether it is
	// there — the last command's status is what the caller sees.
	installDocker := `set -u
timeout 180 cloud-init status --wait >/dev/null 2>&1 || true
if ! command -v docker >/dev/null 2>&1; then
  if curl -fsSL https://get.docker.com -o /tmp/get-docker.sh 2>/tmp/get-docker.err; then
    sh /tmp/get-docker.sh >/tmp/docker-install.log 2>&1 || true
  fi
fi
if ! command -v docker >/dev/null 2>&1; then
  # Fallback for images where get.docker.com did not apply: the distro package.
  # Not every system image is Debian-derived — cn-hongkong defaults to Alibaba
  # Cloud Linux, where this used to end in "apt-get: command not found" and a
  # create that failed on its last step with the VM left running.
  if command -v apt-get >/dev/null 2>&1; then
    (apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq docker.io) >/tmp/docker-install.log 2>&1 || true
  elif command -v dnf >/dev/null 2>&1; then
    (dnf install -y docker || dnf install -y moby-engine || dnf install -y docker-ce) >/tmp/docker-install.log 2>&1 || true
  elif command -v yum >/dev/null 2>&1; then
    (yum install -y docker || yum install -y docker-ce) >/tmp/docker-install.log 2>&1 || true
  fi
fi
systemctl enable --now docker >/dev/null 2>&1 || true
docker --version ||
  { echo "docker still missing"; tail -5 /tmp/get-docker.err /tmp/docker-install.log 2>/dev/null; exit 1; }`
	log.Printf("[Scheduler] Installing Docker on VM %s", vm.ID)

	result, err := p.ExecuteCommand(ctx, vm.ID, installDocker)
	if err != nil {
		return fmt.Errorf("failed to install docker: %w", err)
	}
	if result.ExitCode != 0 {
		// The command's own words beat a summary: "exit code is not zero" is what
		// sent someone reading a scheduler for an hour when the answer was that the
		// image pull was refused.
		return fmt.Errorf("docker install failed (exit %d): %s", result.ExitCode, execOutput(result))
	}

	// 2. Start the Poder container.
	// PROXY_HOST should be the VM's public IP so services inside the container can reach the outside.
	// Single-quote all variable values to prevent shell metacharacter injection.
	// Forward the toolbox image so the remote Poder pulls the same one we use
	// locally; otherwise it falls back to its built-in default.
	toolboxEnv := ""
	if tb := providerEnv("SANDRPOD_TOOLBOX_IMAGE", providerType); tb != "" {
		toolboxEnv = fmt.Sprintf(` -e SANDRPOD_TOOLBOX_IMAGE='%s'`, shellQuoteSingleValue(tb))
	}
	// What this VM's Poder authenticates with. Without a credential a
	// token-protected server rejects the handshake outright; with the platform
	// token it accepts it and hands the machine administrator rights for good.
	// A minted per-VM token is the worker role, scoped to the tenant that asked
	// for the VM, and signed rather than stored.
	workerToken := s.workerTokenFor(vm.ID)
	if workerToken != "" {
		toolboxEnv += fmt.Sprintf(` -e SANDRPOD_TOKEN='%s'`, shellQuoteSingleValue(workerToken))
	}
	// Forward the VM instance ID so the Poder reports it on registration; the
	// server uses it to terminate the underlying cloud VM on poder reclamation.
	if vm.ID != "" {
		toolboxEnv += fmt.Sprintf(` -e VM_INSTANCE_ID='%s'`, shellQuoteSingleValue(vm.ID))
	}

	poderStartCmd := fmt.Sprintf(
		`docker run -d`+
			` --name sandrpod-poder`+
			` --restart=always`+
			` -e API_URL='%s'`+
			` -e PROXY_HOST='%s'`+
			` -e REGION='%s'`+
			` -e PROVIDER_TYPE='%s'`+
			`%s`+
			` -v /var/run/docker.sock:/var/run/docker.sock`+
			` '%s'`,
		shellQuoteSingleValue(s.apiURL),
		shellQuoteSingleValue(vm.PublicIP),
		shellQuoteSingleValue(region),
		shellQuoteSingleValue(providerType),
		toolboxEnv,
		shellQuoteSingleValue(poderImage(providerType)),
	)

	// Pull the sandbox image before the worker can be asked to create anything.
	// On a fresh VM this is 550 MB from a registry — several minutes on a cold
	// cache — and the first create only waits two minutes for the container,
	// so it timed out while the pull was still running and left the container to
	// appear afterwards with no record pointing at it.
	if tb := providerEnv("SANDRPOD_TOOLBOX_IMAGE", providerType); tb != "" {
		log.Printf("[Scheduler] Pre-pulling %s on VM %s", tb, vm.ID)
		pull, perr := p.ExecuteCommand(ctx, vm.ID, "docker pull '"+shellQuoteSingleValue(tb)+"' 2>&1 | tail -3")
		if perr != nil || pull.ExitCode != 0 {
			return fmt.Errorf("pre-pulling %s failed (%s): %w", tb, execOutput(pull), perr)
		}
	}
	// The egress proxy is pulled too, because the first sandbox to ask for a policy
	// needs it and nothing else pulls it: without this the create fails with
	// `No such image: ghcr.io/sandrpod/egress-proxy:latest` on a machine that is
	// otherwise perfectly healthy. A registry blip here is not fatal — a sandbox
	// with no policy does not need the proxy — so it only warns.
	if eg := providerEnv("SANDRPOD_EGRESS_IMAGE", providerType); eg != "" {
		log.Printf("[Scheduler] Pre-pulling %s on VM %s", eg, vm.ID)
		pull, perr := p.ExecuteCommand(ctx, vm.ID, "docker pull '"+shellQuoteSingleValue(eg)+"' 2>&1 | tail -3")
		if perr != nil || pull.ExitCode != 0 {
			log.Printf("[Scheduler] WARNING: could not pre-pull %s on VM %s (%s); sandboxes with an egress policy will fail to create until it is present",
				eg, vm.ID, execOutput(pull))
		}
	}

	log.Printf("[Scheduler] Starting poder container on VM %s", vm.ID)

	result, err = p.ExecuteCommand(ctx, vm.ID, poderStartCmd)
	if err != nil {
		return fmt.Errorf("failed to start poder: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("poder start failed (exit %d): %s", result.ExitCode, execOutput(result))
	}

	log.Printf("[Scheduler] Poder container started on VM %s", vm.ID)
	return nil
}

// atCapacity counts ONLINE poders matching region/providerType that have hit
// their container limit. SelectBest rejects a matching online poder for exactly
// one reason — that limit — so a non-zero count here is the whole explanation
// for why it found nothing.
func (s *Scheduler) atCapacity(providerType, region, tenant string) int {
	n := 0
	for _, p := range s.poderStore.List() {
		if p.State != PoderStateOnline {
			continue
		}
		if region != "" && p.Region != region {
			continue
		}
		if providerType != "" && p.ProviderType != providerType {
			continue
		}
		// Same eligibility as placement: another tenant's full worker is not
		// this caller's reason to give up, and counting it told the tenant its
		// fleet was full with someone else's machines.
		if tenant != "" && p.Workspace != "" && p.Workspace != tenant {
			continue
		}
		if p.Usage.Containers >= p.Resources.MaxContainers {
			n++
		}
	}
	return n
}

// waitForPoderRegistration polls poderStore until a Poder of the matching type comes online
// or the timeout expires.
func (s *Scheduler) waitForPoderRegistration(ctx context.Context, providerType, region string, timeout, interval time.Duration,
	require []string, tenant string) *PoderInfo {
	deadline := time.Now().Add(timeout)

	var reported bool
	for time.Now().Before(deadline) {
		// A cancelled request (client gone, shutdown) must not keep a goroutine
		// waiting out an eight-minute window for a worker nobody wants now.
		if ctx != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
			}
		}
		// Same filters as the first attempt: waiting for capacity must not be a
		// way around placement rules. (It was: the fallback used SelectBest,
		// which knows nothing about tenants or capabilities, so a workspace's
		// sandbox could land on another workspace's worker after the grace
		// period.)
		poder, err := s.poderStore.SelectBestFor(region, providerType, require, tenant)
		if err == nil && poder != nil {
			return poder
		}
		// A query that fails is not the same fact as a fleet with no room, and it
		// used to look identical: the error was dropped and the loop waited out
		// the full timeout before blaming worker registration. That is how a
		// Postgres-only SQL bug ("function instr does not exist") presented as
		// "no worker registered within 30s".
		if err != nil && !reported {
			log.Printf("[Scheduler] poder selection failed (will keep waiting): %v", err)
			reported = true
		}

		log.Printf("[Scheduler] Waiting for poder registration (provider=%s, region=%s)...", providerType, region)
		if ctx != nil {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(interval):
			}
		} else {
			time.Sleep(interval)
		}
	}

	return nil
}

// pendingVMTenant remembers which workspace asked for a VM that is still
// bootstrapping. The worker on it dials in with the platform token, which carries
// no tenant — so without this the machine registers unscoped: invisible in the
// workspace that paid for it, and eligible for every other tenant's sandboxes.
var pendingVMTenant sync.Map // vmID -> entry{tenant, at}

type vmTenantEntry struct {
	tenant string
	at     time.Time
}

// vmTenantTTL bounds how long a record is kept, so a VM that never registers does
// not accumulate.
const vmTenantTTL = 30 * time.Minute

// RecordVMTenant notes the workspace that provisioned vmID. Called by the
// scheduler, consumed once by the registration handler.
func RecordVMTenant(vmID, tenant string) {
	if vmID == "" || tenant == "" {
		return
	}
	pendingVMTenant.Store(vmID, vmTenantEntry{tenant: tenant, at: time.Now()})
}

// VMTenant returns the workspace recorded for vmID, keeping the record.
//
// It used to be consumed on first read, which broke the case it exists for: the
// worker on a provisioned VM registers, drops its tunnel (a control-plane restart, a
// network blip) and registers again — and the second registration inherited nothing,
// so the machine vanished from the workspace that was paying for it while its
// sandboxes kept running.
func VMTenant(vmID string) (string, bool) {
	v, ok := pendingVMTenant.Load(vmID)
	if !ok {
		return "", false
	}
	e, ok := v.(vmTenantEntry)
	if !ok || time.Since(e.at) > vmTenantTTL {
		return "", false
	}
	// Refresh on use: a worker that stays connected keeps its claim.
	pendingVMTenant.Store(vmID, vmTenantEntry{tenant: e.tenant, at: time.Now()})
	return e.tenant, true
}

// createJobForPoder builds a Job targeting the specified Poder
func (s *Scheduler) createJobForPoder(req *CreateSandboxRequest, poder *PoderInfo) (*Job, error) {
	job := &Job{
		ID:           GenerateJobID(),
		Type:         JobTypeCreateSandbox,
		Status:       JobStatusPending,
		SandboxName:  req.Name,
		Region:       req.Region,
		ProviderType: req.ProviderType,
		PoderID:      poder.ID,
		PoderURL:     poder.URL,
		InstanceType: req.InstanceType,
		ImageID:      req.ImageID,
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}

	log.Printf("[Scheduler] Created job %s for poder %s (url=%s, provider=%s)",
		job.ID, poder.ID, poder.URL, req.ProviderType)

	return job, nil
}

// shellQuoteSingleValue escapes a value for safe use inside a shell single-quoted string.
// Single quotes are replaced with the '\” pattern so the string can be embedded without shell injection.
// vmNetworkConfig builds the network configuration for provisioned cloud VMs
// of the given provider. Each value is read from a provider-scoped env var
// (e.g. SANDRPOD_VM_SUBNET_ID_AWS) first and falls back to the unscoped form
// (SANDRPOD_VM_SUBNET_ID), so a single server can drive several clouds at once
// without their subnet/SG values colliding. A public IP is enabled by default
// so the VM can reach the API Server and pull images; disable with
// SANDRPOD_VM_PUBLIC_IP[_<PROVIDER>]=false for NAT/private-subnet setups.
func vmNetworkConfig(providerType string) *provider.NetworkConfig {
	return &provider.NetworkConfig{
		PublicIP:      providerEnvBool("SANDRPOD_VM_PUBLIC_IP", providerType, true),
		SubnetID:      providerEnv("SANDRPOD_VM_SUBNET_ID", providerType),
		SecurityGroup: providerEnv("SANDRPOD_VM_SECURITY_GROUP", providerType),
	}
}

// providerEnv returns a provider-scoped env var (KEY_<PROVIDER>, e.g.
// SANDRPOD_VM_SUBNET_ID_ALIYUN), falling back to the unscoped KEY. providerType
// is upper-cased for the suffix. This lets one server configure different
// networks/images per cloud while keeping the unscoped form as a shared default.
func providerEnv(key, providerType string) string {
	if providerType != "" {
		if v := strings.TrimSpace(os.Getenv(key + "_" + strings.ToUpper(providerType))); v != "" {
			return v
		}
	}
	return strings.TrimSpace(os.Getenv(key))
}

// providerEnvBool parses a provider-scoped boolean env var (KEY_<PROVIDER>),
// then the unscoped KEY, returning def when neither is set/recognized.
// providerEnvFloat reads a provider-scoped float (KEY_<PROVIDER> first), 0 when
// unset or unparseable.
func providerEnvFloat(key, providerType string) float64 {
	raw := providerEnv(key, providerType)
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < 0 {
		log.Printf("[Scheduler] ignoring %s=%q: %v", key, raw, err)
		return 0
	}
	return v
}

func providerEnvBool(key, providerType string, def bool) bool {
	if providerType != "" {
		switch strings.ToLower(strings.TrimSpace(os.Getenv(key + "_" + strings.ToUpper(providerType)))) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	return envBoolDefault(key, def)
}

// envBoolDefault parses a boolean env var, returning def when unset/unrecognized.
func envBoolDefault(key string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

// poderImage returns the Poder container image to run on a provisioned cloud
// VM of the given provider. Override via SANDRPOD_PODER_IMAGE[_<PROVIDER>]
// (e.g. a region-local ACR repo for Aliyun, TCR for Tencent); defaults to the
// public GHCR release image.
func poderImage(providerType string) string {
	if img := providerEnv("SANDRPOD_PODER_IMAGE", providerType); img != "" {
		return img
	}
	return "ghcr.io/sandrpod/poder:latest"
}

func shellQuoteSingleValue(s string) string {
	result := ""
	for _, r := range s {
		if r == '\'' {
			result += "'\\''"
		} else {
			result += string(r)
		}
	}
	return result
}

// capabilityDescription names the request in human terms: "a GPU" reads better
// than "gpu", and a create that asked for both should say both.
func capabilityDescription(require []string) string {
	parts := make([]string, 0, len(require))
	for _, c := range require {
		switch c {
		case CapabilityGPU:
			parts = append(parts, "a GPU")
		case CapabilityEgress:
			parts = append(parts, "an egress policy")
		case CapabilityGVisor:
			parts = append(parts, "the gVisor runtime")
		default:
			parts = append(parts, c)
		}
	}
	if len(parts) == 0 {
		return "a capability"
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// capabilityRequirement maps a create request to the worker capabilities it
// needs. Only per-pod egress lives here today: everything else is enforced
// inside the toolbox, which every worker has.
func capabilityRequirement(req *CreateSandboxRequest) []string {
	require := []string{}
	if req.Network != nil {
		require = append(require, CapabilityEgress)
	}
	// A GPU sandbox on a worker without the nvidia runtime would run on the CPU
	// and fail somewhere deep inside CUDA, so demand the capability up front and
	// let placement answer "no capable worker" instead.
	if req.GPU > 0 {
		require = append(require, CapabilityGPU)
	}
	// A worker without runsc would run the sandbox under runc while the record
	// says gvisor. Demand the capability up front so placement can answer
	// "no capable worker" instead of silently weakening the boundary.
	if req.Runtime == SandboxRuntimeGVisor {
		require = append(require, CapabilityGVisor)
	}
	return require
}

// onlineWithoutCapability counts workers that are online and match the region
// and provider but lack every capability in require — the case where waiting
// cannot help.
func (s *Scheduler) onlineWithoutCapability(providerType, region string, require []string, tenant string) int {
	n := 0
	for _, p := range s.poderStore.List() {
		if p.State != PoderStateOnline {
			continue
		}
		if region != "" && p.Region != region {
			continue
		}
		if providerType != "" && p.ProviderType != providerType {
			continue
		}
		// Another tenant's worker cannot be this sandbox's home, so its
		// capabilities are not a reason to refuse this create outright; the
		// caller should wait for its own worker instead.
		if tenant != "" && p.Workspace != "" && p.Workspace != tenant {
			continue
		}
		ok := true
		for _, cap := range require {
			if !p.HasCapability(cap) {
				ok = false
				break
			}
		}
		if !ok {
			n++
		}
	}
	return n
}

// execOutput joins what a remote command said, so a failure on a VM that has
// already been terminated still explains itself.
func execOutput(r *provider.CommandResult) string {
	if r == nil {
		return "(no result)"
	}
	parts := []string{}
	if v := strings.TrimSpace(r.Output); v != "" {
		parts = append(parts, "output: "+truncate(v, 500))
	}
	if v := strings.TrimSpace(r.Stderr); v != "" {
		parts = append(parts, "stderr: "+truncate(v, 500))
	}
	if len(parts) == 0 {
		return "(the command printed nothing)"
	}
	return strings.Join(parts, " | ")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// orDefault keeps log lines readable when the region is empty.
func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
