// Copyright 2026 SandrPod Contributors
// Docker Poder implementation - for local development and testing

package poder

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	imagetypes "github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	registry "github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// DockerPoder is the Docker-backed implementation of Poder.
type DockerPoder struct {
	*BasePoder
	dockerClient *client.Client
	networkName  string
	// gvisorDNS is written into DNS for runsc containers. gVisor's netstack
	// does not use Docker's embedded resolver at 127.0.0.11, so without a real
	// upstream resolver remote MCP servers and direct DNS lookups fail inside
	// the sandbox.
	gvisorDNS []string

	// Per-pod egress enforcement state (see egress.go). Guarded because
	// CreatePod and DeletePod can run concurrently on different pods.
	egressMu sync.Mutex
	egress   map[string]*podEgress

	// createLocks serialises creates for the same sandbox name. Delivery is
	// at-least-once: a slow create (image pull, gVisor boot) can outlive the
	// resumer's claim timeout and be delivered twice. Without this lock both
	// deliveries passed the "no existing container" check and created two
	// containers with the same sandbox label.
	createLocksMu sync.Mutex
	createLocks   map[string]*sync.Mutex
}

// lockSandboxCreate serialises CreatePod for one sandbox name. The map is
// intentionally not pruned on every delete: a lock is tiny, the number of
// names a worker ever sees is bounded by its lifetime, and pruning races with
// waiters that already hold the pointer.
func (p *DockerPoder) lockSandboxCreate(name string) func() {
	p.createLocksMu.Lock()
	if p.createLocks == nil {
		p.createLocks = make(map[string]*sync.Mutex)
	}
	l := p.createLocks[name]
	if l == nil {
		l = &sync.Mutex{}
		p.createLocks[name] = l
	}
	p.createLocksMu.Unlock()

	l.Lock()
	return l.Unlock
}

// NewDockerPoder creates a Docker-backed Poder.
// networkName specifies the Docker network that sandbox containers join. If empty,
// it falls back to the SANDRPOD_NETWORK environment variable. If still empty,
// no network is specified and containers use Docker's default bridge network.
func NewDockerPoder(region, networkName string) (*DockerPoder, error) {
	// WithAPIVersionNegotiation pings the daemon and downgrades to the highest
	// API version it actually supports. Without it the SDK sends whatever
	// version it was compiled against, and any daemon older than that rejects
	// every call with "client version X is too new". DOCKER_API_VERSION still
	// wins if set — FromEnv marks it a manual override and skips negotiation.
	dockerClient, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("failed to create docker client: %w", err)
	}

	base := NewBasePoder("docker", "Docker Provider", region)

	if networkName == "" {
		networkName = os.Getenv("SANDRPOD_NETWORK")
	}
	// networkName is still empty → use Docker's default network, no explicit override

	gvisorDNS := gvisorResolverList()
	if len(gvisorDNS) == 0 {
		log.Printf("poder: no usable upstream DNS for gVisor sandboxes; set SANDRPOD_GVISOR_DNS (gVisor does not use Docker's 127.0.0.11 resolver)")
	}

	pode := &DockerPoder{
		BasePoder:    base,
		dockerClient: dockerClient,
		networkName:  networkName,
		gvisorDNS:    gvisorDNS,
	}
	// Reconnect to tenant networks created before this poder restarted. Do it
	// off the startup path; a slow Docker daemon must not delay the tunnel.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		pode.reconnectManagedNetworks(ctx)
	}()

	// Clean up egress sidecars whose sandbox died with the host. Off the startup
	// path: a pode that cannot list containers should still serve.
	go pode.sweepOrphanedEgress(context.Background())

	return pode, nil
}

// EnsureNetwork ensures the configured Docker network exists, creating it if needed.
func (p *DockerPoder) EnsureNetwork(ctx context.Context) error {
	// Check whether the network already exists
	networks, err := p.dockerClient.NetworkList(ctx, network.ListOptions{})
	if err != nil {
		return err
	}

	for _, net := range networks {
		if net.Name == p.networkName {
			return nil
		}
	}

	// Create the network
	_, err = p.dockerClient.NetworkCreate(ctx, p.networkName, network.CreateOptions{
		Driver: "bridge",
	})
	return err
}

// CreatePod creates a new sandbox container pod.
func (p *DockerPoder) CreatePod(ctx context.Context, req *CreatePodRequest) (pod *PodInfo, retErr error) {
	// Resolve the runtime before creating networks or pulling images: a gVisor
	// request on a host without runsc must fail without leaving resources
	// behind, and must never silently fall back to runc.
	runtimeName, rtErr := dockerRuntimeName(req.Runtime)
	if rtErr != nil {
		return nil, rtErr
	}
	if runtimeName == "runsc" && !p.HasGVisor(ctx) {
		return nil, fmt.Errorf("gvisor requested, but the Docker daemon has no %q runtime; install gVisor on this worker and register it with Docker", "runsc")
	}
	// A duplicate delivery must not race with the first delivery's container
	// creation. Hold this through the whole create, including the image pull.
	unlockCreate := p.lockSandboxCreate(req.Name)
	defer unlockCreate()

	// Only ensure the network exists when a custom network is specified
	if p.networkName != "" {
		if err := p.EnsureNetwork(ctx); err != nil {
			return nil, fmt.Errorf("failed to ensure network: %w", err)
		}
	}

	// A create for a sandbox that already has a container is a retry, not a second
	// sandbox: the delivery promise is at-least-once, so the same request can
	// arrive twice. If the first delivery finished, return the running pod
	// instead of replacing it (replacing would restart a healthy sandbox on every
	// retry). If it exists but is not running, remove it and continue.
	if existing, err := p.findContainerBySandboxName(ctx, req.Name); err == nil && existing != "" {
		if info, ierr := p.GetPod(ctx, existing); ierr == nil && info != nil && info.State == PodStateRunning {
			log.Printf("poder: create for %s is a retry; container %s is already running", req.Name, existing)
			return info, nil
		}
		log.Printf("poder: replacing existing container %s for sandbox %s (retry of a create)", existing, req.Name)
		// Keep the workspace volume. This is a retry of the same create — the
		// name is derived from the sandbox precisely so a retried create
		// reattaches the same data — and the full delete below would wipe the
		// user's /workspace because the previous container happened to be
		// stopped or crashed.
		if err := p.deletePod(ctx, existing, false); err != nil {
			log.Printf("poder: could not remove the previous container %s for %s: %v", existing, req.Name, err)
		}
	}

	// Generate a unique Pod ID
	podID := fmt.Sprintf("sp-%d-%s", time.Now().Unix(), randomString(8))

	// Resolve image name
	imageName := req.ImageID
	if imageName == "" {
		imageName = os.Getenv("SANDRPOD_TOOLBOX_IMAGE")
		if imageName == "" {
			imageName = "ghcr.io/sandrpod/toolbox:latest"
		}
	}

	// Build container labels. Copy the caller's map: writing into it mutated the
	// request object held by the caller (and by anything that logs it), and the
	// create may run twice with the same request.
	labels := make(map[string]string, len(req.Labels)+4)
	for k, v := range req.Labels {
		labels[k] = v
	}
	// The ownership marker Cleanup uses to remove this worker's containers. It
	// was never written, so Cleanup matched nothing and removed nothing.
	labels["sandrpod"] = "true"
	labels["sandrpod/sandbox-name"] = req.Name
	if runtimeName == "runsc" {
		labels["sandrpod/runtime"] = "gvisor"
	} else {
		labels["sandrpod/runtime"] = "runc"
	}

	// ContainerCreate (unlike `docker run`) does not pull a missing image, so a
	// fresh host needs an explicit pull — but only then. Calling ImagePull
	// unconditionally costs a registry round-trip on every create: measured at
	// 1.8s against a local image, which was the single largest component of a
	// 4.2s cold start.
	if _, _, ierr := p.dockerClient.ImageInspectWithRaw(ctx, imageName); ierr != nil {
		pullOpts := imagetypes.PullOptions{}
		if reg := registryFromEnv(); reg.Host != "" && strings.HasPrefix(imageName, reg.Host) {
			encoded, _ := json.Marshal(reg.auth())
			pullOpts.RegistryAuth = base64.URLEncoding.EncodeToString(encoded)
		}
		// The pull stream must be bounded: without its own deadline a registry that
		// accepts the connection and then stalls leaves io.Copy blocked forever, and
		// the create hangs with no log line and no error — observed as a sandbox
		// stuck in PENDING for 20 minutes while the pode's goroutine sat in
		// CreatePod. A big image over a slow link needs minutes, not forever.
		pullCtx, cancel := context.WithTimeout(ctx, pullTimeout)
		// The image is not present locally (inspect above failed). A failed pull
		// used to be logged and swallowed, so ContainerCreate answered "No such
		// image" and buried a registry 401, a wrong tag or a timeout. It is fatal
		// unless the image turns out to be usable anyway (the inspect above can
		// fail for a transient daemon reason).
		imageUsable := func() bool {
			_, _, ierr := p.dockerClient.ImageInspectWithRaw(ctx, imageName)
			return ierr == nil
		}
		rc, perr := p.dockerClient.ImagePull(pullCtx, imageName, pullOpts)
		if perr != nil {
			cancel()
			if !imageUsable() {
				return nil, fmt.Errorf("pull image %q: %w", imageName, perr)
			}
			log.Printf("poder: pull image %q reported an error (%v), but the image is present; continuing", imageName, perr)
		} else {
			_, cerr := io.Copy(io.Discard, rc)
			_ = rc.Close()
			cancel()
			if cerr != nil && !imageUsable() {
				return nil, fmt.Errorf("pull image %q (interrupted after %v): %w", imageName, pullTimeout, cerr)
			}
		}
	}

	// Egress enforcement, when the sandbox was created with a policy: a
	// per-pod internal network plus a proxy on its gateway. This runs before
	// the container exists so a sandbox never starts on a network it should
	// not have had; if it fails, the create fails (see egress.go).
	containerNetwork := p.networkName
	// Per-sandbox isolation: a shared bridge lets any sandbox reach every other
	// sandbox's toolbox on :8080 (the toolbox has no auth by default), including
	// sandboxes in the same workspace. Put each container on its own bridge; the
	// poder joins that bridge so the tunnel proxy still reaches it, while no
	// other sandbox shares the segment. An egress policy keeps its existing
	// per-pod network below.
	if req.Network == nil {
		sandboxNet, err := p.ensureSandboxNetwork(ctx, req.Name)
		if err != nil {
			return nil, err
		}
		containerNetwork = sandboxNet
		// A failed create must not leave an unused bridge behind: each one
		// consumes an address pool slot even with no container on it.
		defer func() {
			if retErr != nil {
				p.removeSandboxNetwork(ctx, req.Name)
			}
		}()
	}
	// Caller-supplied env first, then the toolbox's own: on a duplicate key the
	// later entry wins, and internal wiring (API URL, sandbox name) must not be
	// overridable by a sandbox-level E2B env var.
	env := make([]string, 0, len(req.EnvVars)+4)
	envKeys := make([]string, 0, len(req.EnvVars))
	for k := range req.EnvVars {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			continue // not a valid environment variable name
		}
		value := strings.ReplaceAll(req.EnvVars[k], "\x00", "")
		env = append(env, k+"="+value)
	}
	env = append(env,
		"TOOLBOX_API_URL="+req.APIURL,
		"PODER_VERSION="+req.PoderVersion,
		"LOG_LEVEL="+req.LogLevel,
		// The sandbox name drives the OAuth redirect_uri: the bridge constructs
		// "https://7099-{name}.{domain}/callback" from it, so a browser's OAuth
		// redirect reaches this sandbox's bridge through the E2B gateway's port
		// proxy. Without the name the bridge would build a loopback URL that no
		// browser can reach.
		"SANDRPOD_SANDBOX_NAME="+req.Name,
	)
	// The wildcard domain comes from the worker's own env (operators set it once
	// on the worker container; the pode forwards it to every sandbox it creates).
	if dom := os.Getenv("SANDRPOD_E2B_DOMAIN"); dom != "" {
		env = append(env, "SANDRPOD_E2B_DOMAIN="+dom)
	}
	if req.Network != nil {
		enforced, eerr := p.setupEgress(ctx, podID, req.Network)
		if eerr != nil {
			return nil, eerr
		}
		containerNetwork = egressNetworkName(podID)
		env = append(env, enforced.env...)
		p.putEgress(podID, enforced)
		// A failure past this point must not leave the proxy and the network
		// behind; every early return below tears them down.
		defer func() {
			if retErr != nil {
				p.teardownEgress(ctx, podID)
			}
		}()
	}

	containerConfig := &container.Config{
		Image:  imageName,
		Env:    env,
		Labels: labels,
	}

	hostConfig := &container.HostConfig{}
	if runtimeName != "" {
		hostConfig.Runtime = runtimeName
	}
	if runtimeName == "runsc" && len(p.gvisorDNS) > 0 {
		hostConfig.DNS = append([]string(nil), p.gvisorDNS...)
	}
	if enforced := p.getEgress(podID); enforced != nil && enforced.proxyIP != "" && runtimeName == "runsc" {
		// gVisor's netstack does not implement Docker's embedded DNS at
		// 127.0.0.11, so the proxy hostname must be resolvable through
		// /etc/hosts. Docker writes ExtraHosts into that file.
		hostConfig.ExtraHosts = append(hostConfig.ExtraHosts, egressSidecarName(podID)+":"+enforced.proxyIP)
	}
	// A named volume rather than a bind mount: it survives container removal
	// (image upgrades, create retries) and Docker keeps it out of the host
	// namespace. The name is derived from the sandbox so a retried create
	// reattaches the same data instead of starting from scratch.
	if req.PersistData {
		wsVol := WorkspaceVolumeName(req.Name)
		// A sandbox created from a snapshot inherits the image layers but not the
		// source's volume (docker commit excludes mounts). Copy it so a "fork"
		// actually carries the working state it was forked from.
		if src := p.snapshotSource(ctx, imageName); src != "" {
			if err := p.copyVolume(ctx, imageName, WorkspaceVolumeName(src), wsVol); err != nil {
				log.Printf("poder: copy snapshot workspace %s -> %s failed (fork starts with an empty /workspace): %v", src, req.Name, err)
			} else {
				log.Printf("poder: forked workspace from %s into volume %s", src, wsVol)
			}
		}
		hostConfig.Mounts = append(hostConfig.Mounts, mount.Mount{
			Type:   mount.TypeVolume,
			Source: wsVol,
			Target: "/workspace",
		})
		log.Printf("poder: sandbox %s persists /workspace in volume %s", req.Name, wsVol)
	}
	if containerNetwork != "" {
		hostConfig.NetworkMode = container.NetworkMode(containerNetwork)
	}
	// Per-sandbox resource limits (noisy-neighbor isolation). NanoCPUs is CPU
	// cores × 1e9; Memory is in bytes. A zero from an older caller means
	// "unset", not "unlimited": Docker would otherwise let one sandbox take the
	// whole host. The server fills these in; this is the belt-and-braces check
	// for a direct poder create.
	if req.CPUCores > 0 {
		hostConfig.NanoCPUs = int64(req.CPUCores * 1e9)
	} else {
		hostConfig.NanoCPUs = 1e9
	}
	if req.MemoryMB > 0 {
		hostConfig.Memory = req.MemoryMB * 1024 * 1024
	} else {
		hostConfig.Memory = 1024 * 1024 * 1024
	}
	// A sandbox is untrusted code. Cap process count even when the caller did
	// not ask for a resource limit: a fork bomb otherwise takes the whole host
	// (and every other tenant) down. Operators can tune the cap.
	if pids := pidsLimit(); pids > 0 {
		hostConfig.PidsLimit = &pids
	}
	if req.GPU > 0 {
		// The nvidia container runtime injects the driver and maps /dev/nvidia*.
		// Count -1 would mean "all"; we allocate exactly what was asked for so
		// two GPU sandboxes cannot collide on the same device.
		hostConfig.DeviceRequests = []container.DeviceRequest{{
			Driver:       "nvidia",
			Count:        req.GPU,
			Capabilities: [][]string{{"gpu"}},
		}}
	}

	resp, err := p.dockerClient.ContainerCreate(ctx, containerConfig, hostConfig, nil, nil, podID)
	if err != nil {
		retErr = fmt.Errorf("failed to create container: %w", err)
		return nil, retErr
	}
	// From here on a failure must not leave a container behind: it is attached
	// to the per-pod network, so leaving it would also make that network
	// impossible to remove, and the next CreatePod with the same name would
	// fail on a name collision. Registered after the egress teardown so it
	// runs first (defers are LIFO) and the network can actually go away.
	defer func() {
		if retErr != nil {
			_ = p.dockerClient.ContainerRemove(ctx, resp.ID, container.RemoveOptions{Force: true})
		}
	}()

	// Start the container
	if err := p.dockerClient.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		retErr = fmt.Errorf("failed to start container: %w", err)
		return nil, retErr
	}

	// gVisor's netstack does not implement Docker's embedded resolver at
	// 127.0.0.11. Docker still writes that address into /etc/resolv.conf on a
	// user-defined network, so remote DNS (MCP servers, direct lookups) fails
	// until the file names a real upstream. Rewrite it inside the sandbox.
	if runtimeName == "runsc" && len(p.gvisorDNS) > 0 {
		if err := p.configureGVisorDNS(ctx, resp.ID, p.gvisorDNS); err != nil {
			retErr = fmt.Errorf("configure gVisor DNS: %w", err)
			return nil, retErr
		}
	}

	// Inspect the container to get runtime details
	containerInfo, err := p.dockerClient.ContainerInspect(ctx, resp.ID)
	if err != nil {
		retErr = fmt.Errorf("failed to inspect container: %w", err)
		return nil, retErr
	}

	// Resolve container IP: prefer the network the container actually joined
	// (the per-pod egress network when one was created); fall back to the
	// first available network IP.
	ip := ""
	if containerNetwork != "" {
		if netSettings, ok := containerInfo.NetworkSettings.Networks[containerNetwork]; ok {
			ip = netSettings.IPAddress
		}
	}
	if ip == "" {
		for _, netSettings := range containerInfo.NetworkSettings.Networks {
			if netSettings.IPAddress != "" {
				ip = netSettings.IPAddress
				break
			}
		}
	}

	// Build PodInfo
	pod = &PodInfo{
		ID:           podID,
		Name:         req.Name,
		Region:       req.Region,
		Provider:     "docker",
		InstanceType: req.InstanceType,
		State:        PodStateStarting,
		IP:           ip,
		CreatedAt:    time.Now(),
	}

	p.RegisterPod(pod)

	// The state is not forced to RUNNING on a timer here: the container may
	// have failed to start, and a goroutine that wrote the state five seconds
	// later both lied about it and raced every reader (GetPod, the HTTP
	// response being marshalled). GetPod reads the live state from Docker and
	// records it in the registry; WaitUntilRunning polls that.
	return pod, nil
}

// DeletePod stops and removes the container for the given pod, then releases
// the pod's egress proxy and internal network (if it had them). This is the
// explicit delete: the sandbox's workspace volume goes too.
func (p *DockerPoder) DeletePod(ctx context.Context, podID string) error {
	return p.deletePod(ctx, podID, true)
}

// deletePod is DeletePod with control over the workspace volume. A retried
// create replaces the previous container and must keep the data; an explicit
// delete removes it.
func (p *DockerPoder) deletePod(ctx context.Context, podID string, removeVolume bool) error {
	// Egress objects are named after the container's *name* (sp-<ts>-<rand>,
	// assigned before the daemon handed back an ID), while the control plane
	// deletes by container ID. Resolve the name before removal — afterwards there
	// is nothing left to inspect — or the sidecar and its bridge network survive
	// every delete, silently, because "not found" was the expected outcome.
	egressKey := podID
	if info, err := p.dockerClient.ContainerInspect(ctx, podID); err == nil && info.Name != "" {
		egressKey = strings.TrimPrefix(info.Name, "/")
	}

	// The workspace volume and the per-sandbox bridge are named after the
	// sandbox, and the sandbox name lives on the container label — resolve both
	// before the container is gone.
	wsVol, sandboxForNet := "", ""
	if info, err := p.dockerClient.ContainerInspect(ctx, podID); err == nil {
		if name := info.Config.Labels["sandrpod/sandbox-name"]; name != "" {
			wsVol = WorkspaceVolumeName(name)
			sandboxForNet = name
		}
	}

	// Stop the container gracefully
	_ = p.dockerClient.ContainerStop(ctx, podID, container.StopOptions{Timeout: ptr(10)})

	// Remove the container
	if err := p.dockerClient.ContainerRemove(ctx, podID, container.RemoveOptions{Force: true}); err != nil {
		// The network cannot be removed while a container is attached, and
		// the proxy is useless without its container: still try to release
		// both, then report the container failure.
		p.teardownEgress(ctx, egressKey)
		return fmt.Errorf("failed to remove container: %w", err)
	}

	p.teardownEgress(ctx, egressKey)
	if sandboxForNet != "" {
		p.removeSandboxNetwork(ctx, sandboxForNet)
	}
	// An explicit delete removes the data too: a kept volume with no sandbox is
	// exactly the leak the cloud sweep exists to prevent, one layer down. A
	// retried create keeps it (removeVolume == false).
	if removeVolume && wsVol != "" && wsVol != WorkspaceVolumeName("") {
		if err := p.dockerClient.VolumeRemove(ctx, wsVol, true); err != nil {
			if !os.IsNotExist(err) {
				log.Printf("poder: remove workspace volume %s: %v", wsVol, err)
			}
		} else {
			log.Printf("poder: removed workspace volume %s", wsVol)
		}
	}
	// The registry is keyed by the generated pod ID, but callers address the
	// container by Docker's ID. Drop both spellings, or the entry (and the
	// PodInfo it holds) survives every delete.
	_ = p.UnregisterPod(podID)
	if sandboxForNet != "" {
		_ = p.UnregisterPodByName(sandboxForNet)
	}
	return nil
}

// PausePod releases the container's CPU and memory by stopping it. It used to
// call ContainerPause, which freezes the processes but keeps every byte of
// memory resident — the opposite of what "stop an idle sandbox" is for. The
// container and its /workspace volume stay, so UnpausePod resumes in place with
// the data intact.
func (p *DockerPoder) PausePod(ctx context.Context, podID string) error {
	if err := p.dockerClient.ContainerStop(ctx, podID, container.StopOptions{Timeout: ptr(10)}); err != nil {
		return fmt.Errorf("failed to stop container: %w", err)
	}
	return nil
}

// UnpausePod resumes a stopped pod (docker start), reattaching its volume.
func (p *DockerPoder) UnpausePod(ctx context.Context, podID string) error {
	if err := p.dockerClient.ContainerStart(ctx, podID, container.StartOptions{}); err != nil {
		return fmt.Errorf("failed to start container: %w", err)
	}
	return nil
}

// snapshotSource returns the sandbox name an image was committed from, if the
// image carries the snapshot label.
func (p *DockerPoder) snapshotSource(ctx context.Context, imageName string) string {
	info, _, err := p.dockerClient.ImageInspectWithRaw(ctx, imageName)
	if err != nil || info.Config == nil {
		return ""
	}
	return info.Config.Labels["sandrpod.snapshot-of"]
}

// snapshotOwnerLabel records who owned the sandbox a snapshot was taken from.
const snapshotOwnerLabel = "sandrpod.snapshot-owner"

// SnapshotInfo describes one snapshot image as the console needs it.
type SnapshotInfo struct {
	Image  string `json:"image"`
	Tag    string `json:"tag"`
	Source string `json:"source"` // sandbox it was committed from
	// Owner is the source sandbox's owner when the snapshot was taken (empty
	// for snapshots committed before this was recorded).
	Owner     string `json:"owner,omitempty"`
	CreatedAt int64  `json:"created_at"`
	SizeBytes int64  `json:"size_bytes"`
}

// SnapshotImages lists the images SandrPod committed with SnapshotPod, newest
// first. The label is what makes them OURS: a host may carry unrelated images.
func (p *DockerPoder) SnapshotImages(ctx context.Context) ([]SnapshotInfo, error) {
	list, err := p.dockerClient.ImageList(ctx, imagetypes.ListOptions{All: true})
	if err != nil {
		return nil, err
	}
	out := make([]SnapshotInfo, 0, len(list))
	for _, img := range list {
		src := img.Labels["sandrpod.snapshot-of"]
		if src == "" {
			continue
		}
		for _, tag := range img.RepoTags {
			if strings.HasPrefix(tag, "<none>") {
				continue
			}
			out = append(out, SnapshotInfo{
				Image: tag, Tag: tag, Source: src, Owner: img.Labels[snapshotOwnerLabel],
				CreatedAt: img.Created, SizeBytes: img.Size,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out, nil
}

// RemoveSnapshot deletes one snapshot image this worker committed. Refuses an
// image that is not ours or is still in use — docker's own error explains the
// latter, and the caller surfaces it.
func (p *DockerPoder) RemoveSnapshot(ctx context.Context, image string) error {
	info, _, err := p.dockerClient.ImageInspectWithRaw(ctx, image)
	if err != nil {
		return fmt.Errorf("image %s not found: %w", image, err)
	}
	if info.Config == nil || info.Config.Labels["sandrpod.snapshot-of"] == "" {
		return fmt.Errorf("%s is not a SandrPod snapshot", image)
	}
	_, err = p.dockerClient.ImageRemove(ctx, image, imagetypes.RemoveOptions{Force: false, PruneChildren: true})
	return err
}

// HasGPU reports whether this docker daemon can allocate NVIDIA GPUs: the nvidia
// container runtime must be registered. The pode usually runs in a container of
// its own, so /dev/nvidia0 is not visible from inside it — the daemon's runtime
// list is the view that actually predicts whether --gpus will work.
func (p *DockerPoder) HasGPU(ctx context.Context) bool {
	info, err := p.dockerClient.Info(ctx)
	if err != nil || info.Runtimes == nil {
		return false
	}
	_, ok := info.Runtimes["nvidia"]
	return ok
}

// HasGVisor reports whether the daemon has the runsc runtime registered. This
// is the same view an operator gets from `docker info`; /proc or a binary on
// the PATH is not enough because Docker daemon configuration decides whether
// HostConfig.Runtime="runsc" works.
func (p *DockerPoder) HasGVisor(ctx context.Context) bool {
	info, err := p.dockerClient.Info(ctx)
	if err != nil || info.Runtimes == nil {
		return false
	}
	_, ok := info.Runtimes["runsc"]
	return ok
}

// dockerRuntimeName maps the API's runtime spelling to the Docker runtime name.
// Empty means "leave HostConfig.Runtime alone" (Docker's default).
func dockerRuntimeName(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "runc":
		return "", nil
	case "gvisor", "runsc":
		return "runsc", nil
	default:
		return "", fmt.Errorf("unsupported container runtime %q: use runc or gvisor", raw)
	}
}

// gvisorResolverList returns the DNS servers runsc containers should use.
// Docker writes 127.0.0.11 into /etc/resolv.conf for ordinary containers; that
// listener is not reachable through gVisor's netstack. Operators can set
// SANDRPOD_GVISOR_DNS explicitly; otherwise read the host's real upstream list
// (systemd-resolved's stub is loopback and is filtered out).
func gvisorResolverList() []string {
	if raw := strings.TrimSpace(os.Getenv("SANDRPOD_GVISOR_DNS")); raw != "" {
		out := make([]string, 0)
		for _, part := range strings.Split(raw, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	for _, path := range []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		out := make([]string, 0, 2)
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 || fields[0] != "nameserver" {
				continue
			}
			ns := fields[1]
			if strings.HasPrefix(ns, "127.") || ns == "::1" {
				continue
			}
			out = append(out, ns)
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// registryConfig is the optional image registry snapshots are pushed to. Without
// it a snapshot is a container-commit on one worker only: usable for a fork on
// that machine, invisible everywhere else.
type registryConfig struct {
	Host     string
	User     string
	Password string
}

func registryFromEnv() registryConfig {
	return registryConfig{
		Host:     strings.TrimSpace(os.Getenv("SANDRPOD_REGISTRY")),
		User:     os.Getenv("SANDRPOD_REGISTRY_USER"),
		Password: os.Getenv("SANDRPOD_REGISTRY_PASSWORD"),
	}
}

// ref builds the repository reference a snapshot image is pushed to.
func (r registryConfig) ref(sandbox, tag string) string {
	host := strings.TrimSuffix(r.Host, "/")
	return host + "/sandrpod-snapshots/" + sandbox + ":" + tag
}

func (r registryConfig) auth() registry.AuthConfig {
	return registry.AuthConfig{Username: r.User, Password: r.Password}
}

// pushSnapshot tags the locally committed image into the registry reference and
// pushes it, so any worker can create from it.
func (p *DockerPoder) pushSnapshot(ctx context.Context, localImage, sandbox, tag string) (string, error) {
	reg := registryFromEnv()
	if reg.Host == "" {
		return localImage, nil
	}
	ref := reg.ref(sandbox, tag)
	if err := p.dockerClient.ImageTag(ctx, localImage, ref); err != nil {
		return localImage, fmt.Errorf("tag %s -> %s: %w", localImage, ref, err)
	}
	// RegistryAuth must be base64url(JSON); handing the raw JSON over is silently
	// treated as "no credentials" and the push is rejected.
	encoded, _ := json.Marshal(reg.auth())
	rc, err := p.dockerClient.ImagePush(ctx, ref, imagetypes.PushOptions{
		RegistryAuth: base64.URLEncoding.EncodeToString(encoded),
	})
	if err != nil {
		return localImage, fmt.Errorf("push %s: %w", ref, err)
	}
	defer rc.Close()
	// The push stream reports failures inside the JSON body, not in the error.
	var lastErr string
	dec := json.NewDecoder(rc)
	for {
		var msg struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&msg); err != nil {
			break
		}
		if msg.Error != "" {
			lastErr = msg.Error
		}
	}
	if lastErr != "" {
		return localImage, fmt.Errorf("push %s: %s", ref, lastErr)
	}
	return ref, nil
}

// pullTimeout bounds an image pull. Generous enough for a 2 GB desktop image on a
// slow link, short enough that a stalled registry cannot wedge a create.
const pullTimeout = 10 * time.Minute

// toolboxImage is the image used for one-shot helper containers (volume copies).
func (p *DockerPoder) toolboxImage() string {
	if img := os.Getenv("SANDRPOD_TOOLBOX_IMAGE"); img != "" {
		return img
	}
	return "sandrpod-toolbox:v2"
}

// copyVolume copies one docker volume into another using a throwaway container
// from the toolbox image (already present on a worker; no registry round-trip).
// It is best-effort: a fork with an empty workspace is still a usable sandbox.
func (p *DockerPoder) copyVolume(ctx context.Context, helperImage, from, to string) error {
	if helperImage == "" {
		helperImage = p.toolboxImage()
	}
	// Entrypoint, not Cmd: the toolbox image's entrypoint IS the toolbox binary,
	// so a Cmd rode along with it and the helper container never exited — the
	// copy waited forever and the create hung in PENDING.
	resp, err := p.dockerClient.ContainerCreate(ctx,
		&container.Config{
			Image:      helperImage,
			Entrypoint: []string{"sh", "-c", "cp -a /from/. /to/ 2>/dev/null || true"},
		},
		&container.HostConfig{Mounts: []mount.Mount{
			{Type: mount.TypeVolume, Source: from, Target: "/from", ReadOnly: true},
			{Type: mount.TypeVolume, Source: to, Target: "/to"},
		}},
		nil, nil, "")
	if err != nil {
		return err
	}
	defer func() {
		_ = p.dockerClient.ContainerRemove(context.Background(), resp.ID, container.RemoveOptions{Force: true})
	}()
	if err := p.dockerClient.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		return err
	}
	copyCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	statusCh, errCh := p.dockerClient.ContainerWait(copyCtx, resp.ID, container.WaitConditionNotRunning)
	select {
	case <-copyCtx.Done():
		return fmt.Errorf("volume copy timed out")
	case err := <-errCh:
		return err
	case st := <-statusCh:
		if st.StatusCode != 0 {
			return fmt.Errorf("volume copy exited %d", st.StatusCode)
		}
	}
	return nil
}

// sandboxNetworkName maps a sandbox to a stable, short Docker network name. The
// sandbox id itself is not exposed in the network name.
func sandboxNetworkName(sandbox string) string {
	sum := sha256.Sum256([]byte(sandbox))
	return "sandrpod-s-" + hex.EncodeToString(sum[:6])
}

// ensureSandboxNetwork creates (or finds) the sandbox's private bridge and makes
// sure this poder container is attached to it. A poder running as a host binary
// (cloud VM) needs no self-attach: the host routes to every bridge.
func (p *DockerPoder) ensureSandboxNetwork(ctx context.Context, sandbox string) (string, error) {
	name := sandboxNetworkName(sandbox)
	_, err := p.dockerClient.NetworkInspect(ctx, name, network.InspectOptions{})
	if err != nil {
		_, createErr := p.dockerClient.NetworkCreate(ctx, name, network.CreateOptions{
			Driver: "bridge",
			Labels: map[string]string{"sandrpod/managed": "true"},
		})
		if createErr != nil {
			// Another create raced us; if the network exists now, use it.
			if _, inspectErr := p.dockerClient.NetworkInspect(ctx, name, network.InspectOptions{}); inspectErr != nil {
				return "", fmt.Errorf("create sandbox network %s: %w", name, createErr)
			}
		}
	}
	if err := p.attachSelf(ctx, name); err != nil {
		return "", err
	}
	return name, nil
}

// attachSelf connects this poder's own container to the network. selfContainerID
// returns "" for a host process and for a host-network container (whose
// hostname is the machine's, not a container id) — both can already reach the
// bridge and must not be treated as a container name.
func (p *DockerPoder) attachSelf(ctx context.Context, networkName string) error {
	host := p.selfContainerID(ctx)
	if host == "" {
		return nil
	}
	if err := p.dockerClient.NetworkConnect(ctx, networkName, host, nil); err != nil {
		if strings.Contains(err.Error(), "already exists") || strings.Contains(err.Error(), "already connected") {
			return nil
		}
		return fmt.Errorf("sandbox network %s: attach poder %s: %w", networkName, host, err)
	}
	return nil
}

// removeSandboxNetwork detaches this poder and removes the bridge. Docker
// refuses to remove a network that still has an endpoint, and a leaked bridge
// consumes one of the daemon's finite address pools.
func (p *DockerPoder) removeSandboxNetwork(ctx context.Context, sandbox string) {
	name := sandboxNetworkName(sandbox)
	if self := p.selfContainerID(ctx); self != "" {
		_ = p.dockerClient.NetworkDisconnect(ctx, name, self, true)
	}
	if err := p.dockerClient.NetworkRemove(ctx, name); err != nil && !os.IsNotExist(err) {
		log.Printf("poder: remove sandbox network %s: %v", name, err)
	}
}

// reconnectManagedNetworks re-attaches this poder to every managed network after
// a container restart. Without it, existing sandboxes would become unreachable
// because the poder's extra network attachments live in the container's network
// namespace, not in the Docker volume.
func (p *DockerPoder) reconnectManagedNetworks(ctx context.Context) {
	nets, err := p.dockerClient.NetworkList(ctx, network.ListOptions{
		Filters: filters.NewArgs(filters.Arg("label", "sandrpod/managed=true")),
	})
	if err != nil {
		log.Printf("poder: list tenant networks: %v", err)
		return
	}
	host := p.selfContainerID(ctx)
	for _, n := range nets {
		// List results do not carry endpoints; inspect, or a live bridge looks
		// empty and we detach the poder from it (breaking every sandbox on it)
		// before the remove fails.
		detail, ierr := p.dockerClient.NetworkInspect(ctx, n.ID, network.InspectOptions{})
		if ierr != nil {
			log.Printf("poder: inspect managed network %s: %v", n.Name, ierr)
			continue
		}
		// Drop a bridge that survived a crash but has no sandbox endpoint left.
		// Each one holds an address-pool slot, and per-sandbox bridges make
		// leaks expensive: the daemon runs out of subnets, not memory.
		other := false
		for id := range detail.Containers {
			if host == "" || !(strings.HasPrefix(id, host) || strings.HasPrefix(host, id)) {
				other = true
				break
			}
		}
		if !other {
			if host != "" {
				_ = p.dockerClient.NetworkDisconnect(ctx, n.ID, host, true)
			}
			if err := p.dockerClient.NetworkRemove(ctx, n.ID); err != nil && !os.IsNotExist(err) {
				log.Printf("poder: remove orphan network %s: %v", n.Name, err)
				// The remove failed (an endpoint we do not control); put the
				// poder back so the network stays reachable.
				_ = p.attachSelf(ctx, n.ID)
			}
			continue
		}
		if err := p.attachSelf(ctx, n.ID); err != nil {
			log.Printf("poder: reconnect managed network %s: %v", n.Name, err)
		}
	}
}

// pidsLimit is the per-container process cap. SANDRPOD_PIDS_LIMIT=0 disables it
// for an operator who deliberately wants no cap; the default protects the host.
func pidsLimit() int64 {
	raw := strings.TrimSpace(os.Getenv("SANDRPOD_PIDS_LIMIT"))
	if raw == "" {
		return 2048 // Chrome/XFCE desktops need headroom; still bounds a fork bomb
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 2048
	}
	return n
}

// WorkspaceVolumeName is the volume a sandbox's /workspace lives in. Derived
// from the sandbox name so a retried create reattaches the same data, and so
// DeletePod can remove exactly the right volume.
func WorkspaceVolumeName(sandboxName string) string {
	repl := strings.NewReplacer("/", "-", " ", "-", ":", "-")
	return "sandrpod-ws-" + repl.Replace(sandboxName)
}

// SnapshotPod commits the pod's container to a new image (docker commit) and
// returns the resulting image reference. imageName may be "repo:tag"; if it has
// no tag, Docker applies :latest.
func (p *DockerPoder) SnapshotPod(ctx context.Context, podID, imageName, owner string) (string, error) {
	if imageName == "" {
		return "", fmt.Errorf("snapshot image name is required")
	}
	// Docker commit reads the container's rootfs diff; under runsc the writes
	// live in gVisor's own overlay and commit silently produces an image
	// without them. Refuse rather than hand back a snapshot that looks valid.
	if info, err := p.dockerClient.ContainerInspect(ctx, podID); err == nil && info.HostConfig.Runtime == "runsc" {
		return "", fmt.Errorf("snapshot is not supported for gVisor containers: docker commit does not capture runsc filesystem writes")
	}
	ref, err := reference.ParseNormalizedNamed(imageName)
	if err != nil {
		return "", fmt.Errorf("invalid snapshot image name %q: %w", imageName, err)
	}
	ref = reference.TagNameOnly(ref)
	// Docker stores a namespace-qualified Docker Hub name without the
	// "docker.io/" prefix. Committing with ref.String() creates an image whose
	// familiar tag the daemon can list but not resolve for a later create; use
	// the familiar spelling consistently.
	localRef := reference.FamiliarString(ref)
	// Record which sandbox this image came from: docker commit does not include
	// mounted volumes, so a fork from this image starts with an EMPTY /workspace
	// unless the create path copies the source volume across. The label is how
	// it knows which one to copy.
	// The owner label is how the control plane keeps a snapshot visible to its
	// tenant after the sandbox it came from is deleted (the usual reason to
	// take one). It is always written, empty when unknown: a committed image
	// inherits its base image's labels, and a base image carrying someone
	// else's owner must not pass that on.
	changes := []string{"LABEL " + snapshotOwnerLabel + "=" + strconv.Quote(owner)}
	if info, err := p.dockerClient.ContainerInspect(ctx, podID); err == nil {
		if src := info.Config.Labels["sandrpod/sandbox-name"]; src != "" {
			changes = append(changes, "LABEL sandrpod.snapshot-of="+src)
		}
	}
	if _, err := p.dockerClient.ContainerCommit(ctx, podID, container.CommitOptions{
		Reference: localRef,
		Comment:   "sandrpod snapshot",
		Changes:   changes,
	}); err != nil {
		return "", fmt.Errorf("failed to commit container %s: %w", podID, err)
	}
	// Push to the registry when one is configured: a commit is local to this
	// worker, and a snapshot nobody else can pull is a fork that only works on
	// one machine.
	sandbox := ""
	tag := "latest"
	if i := strings.LastIndex(imageName, ":"); i > 0 && !strings.Contains(imageName[i:], "/") {
		tag = imageName[i+1:]
	}
	if info, err := p.dockerClient.ContainerInspect(ctx, podID); err == nil {
		sandbox = info.Config.Labels["sandrpod/sandbox-name"]
	}
	if sandbox != "" {
		pushed, perr := p.pushSnapshot(ctx, localRef, sandbox, tag)
		if perr != nil {
			log.Printf("poder: snapshot %s stays local (push failed): %v", ref.String(), perr)
			return localRef, nil
		}
		if pushed != localRef {
			log.Printf("poder: snapshot pushed to %s", pushed)
			return pushed, nil
		}
	}
	return localRef, nil
}

// GetPod returns information about a pod, consulting the internal registry first
// and falling back to a direct Docker inspect if the pod is not registered.
func (p *DockerPoder) GetPod(ctx context.Context, podID string) (*PodInfo, error) {
	// Try the internal registry first
	pod, ok := p.GetPodByID(podID)
	if !ok {
		// Not in registry, query Docker directly
		info, err := p.dockerClient.ContainerInspect(ctx, podID)
		if err != nil {
			return nil, fmt.Errorf("pod %s not found", podID)
		}
		// Build PodInfo from the Docker inspect response
		pod = &PodInfo{
			ID:    info.ID,
			Name:  info.Name,
			State: PodStateStopped,
		}
		// Resolve IP from network settings
		if p.networkName != "" {
			if net, ok := info.NetworkSettings.Networks[p.networkName]; ok {
				pod.IP = net.IPAddress
			}
		}
		if pod.IP == "" {
			for _, net := range info.NetworkSettings.Networks {
				if net.IPAddress != "" {
					pod.IP = net.IPAddress
					break
				}
			}
		}
	}

	// Query live container state from Docker
	info, err := p.dockerClient.ContainerInspect(ctx, podID)
	if err != nil {
		return pod, nil // Return cached state if Docker inspect fails
	}

	// Paused must be checked before Running, since paused containers have Running=true
	if info.State.Paused {
		pod.State = PodStateStopped
	} else if info.State.Running {
		pod.State = PodStateRunning
	} else if info.State.ExitCode == 137 || info.State.ExitCode == 143 {
		// docker stop terminates with SIGKILL(137)/SIGTERM(143) when the
		// entrypoint has no trap. That is a normal stop, not a crash: treating it
		// as ERROR made "stop then start" impossible, because the start path only
		// resumes a STOPPED pod and then waited out its five-minute timeout.
		pod.State = PodStateStopped
	} else if info.State.ExitCode != 0 {
		pod.State = PodStateError
	} else {
		pod.State = PodStateStopped
	}

	// Record the observed state for the registry (ListPods, DefaultWaitUntilRunning).
	// The returned value is a copy, so this is the only way the transition
	// reaches storage. Guarded by the registry lock inside UpdatePodState.
	if ok {
		p.UpdatePodState(podID, pod.State)
	}

	return pod, nil
}

// ListRunningSandboxNames returns the sandbox names of all running SandrPod-managed
// containers by querying Docker directly. This is the authoritative source: it
// reflects reality even after a Poder restart (unlike BasePoder.ListPods which
// only knows about containers created in the current process lifetime).
func (p *DockerPoder) ListRunningSandboxNames(ctx context.Context) ([]string, error) {
	containers, err := p.dockerClient.ContainerList(ctx, container.ListOptions{
		Filters: filters.NewArgs(
			filters.Arg("status", "running"),
			filters.Arg("label", "sandrpod/sandbox-name"),
		),
	})
	if err != nil {
		return nil, fmt.Errorf("docker ContainerList: %w", err)
	}
	names := make([]string, 0, len(containers))
	for _, c := range containers {
		if name := c.Labels["sandrpod/sandbox-name"]; name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// FindPodByName finds a pod by its sandbox name via a direct Docker container list query.
func (p *DockerPoder) FindPodByName(ctx context.Context, sandboxName string) (*PodInfo, error) {
	// Filter in Docker: this runs on every execute, stream and toolbox proxy
	// request, and a full container list is O(all containers on the host).
	containers, err := p.dockerClient.ContainerList(ctx, container.ListOptions{
		All: true,
		Filters: filters.NewArgs(
			filters.Arg("label", "sandrpod/sandbox-name="+sandboxName),
		),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	for _, c := range containers {
		if c.Labels["sandrpod/sandbox-name"] == sandboxName {
			return p.GetPod(ctx, c.ID)
		}
	}

	return nil, fmt.Errorf("pod with sandbox name %s not found", sandboxName)
}

// GetPodLogs retrieves logs from a container.
func (p *DockerPoder) GetPodLogs(ctx context.Context, podID string, tail string) (string, error) {
	if tail == "" {
		tail = "100"
	}

	options := container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Timestamps: true,
		Tail:       tail,
	}

	resp, err := p.dockerClient.ContainerLogs(ctx, podID, options)
	if err != nil {
		return "", fmt.Errorf("failed to get container logs: %w", err)
	}
	defer resp.Close()

	// Decode the log stream (Docker logs use multiplexed format)
	var stdout, stderr bytes.Buffer
	_, err = stdcopy.StdCopy(&stdout, &stderr, resp)
	if err != nil {
		return "", fmt.Errorf("failed to copy logs: %w", err)
	}

	// Combine stdout and stderr
	logs := stdout.String()
	if stderr.Len() > 0 {
		logs += stderr.String()
	}

	return logs, nil
}

// configureGVisorDNS replaces the sandbox's resolv.conf with the upstream
// resolvers. Values are validated as IPs so a malformed SANDRPOD_GVISOR_DNS
// cannot become shell syntax; the sandbox is already running by this point.
func (p *DockerPoder) configureGVisorDNS(ctx context.Context, containerID string, dns []string) error {
	valid := make([]string, 0, len(dns))
	for _, ns := range dns {
		if net.ParseIP(ns) != nil {
			valid = append(valid, ns)
		}
	}
	if len(valid) == 0 {
		return fmt.Errorf("no valid nameserver in SANDRPOD_GVISOR_DNS")
	}
	script := "printf 'nameserver %s\\n' " + strings.Join(valid, " ") + " > /etc/resolv.conf"
	res, err := p.ExecuteCommand(ctx, containerID, script)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("write /etc/resolv.conf exited %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// ExecuteCommand runs a shell command inside the container and returns the output.
func (p *DockerPoder) ExecuteCommand(ctx context.Context, podID, command string) (*CommandResult, error) {
	execResp, err := p.dockerClient.ContainerExecCreate(ctx, podID, container.ExecOptions{
		Cmd:          []string{"/bin/sh", "-c", command},
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create exec: %w", err)
	}

	resp, err := p.dockerClient.ContainerExecAttach(ctx, execResp.ID, container.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to attach exec: %w", err)
	}
	defer resp.Close()

	var stdout, stderr bytes.Buffer
	_, err = stdcopy.StdCopy(&stdout, &stderr, resp.Reader)
	if err != nil {
		return nil, fmt.Errorf("failed to copy output: %w", err)
	}

	// Retrieve the exit code
	info, err := p.dockerClient.ContainerExecInspect(ctx, execResp.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect exec: %w", err)
	}

	return &CommandResult{
		Output:     stdout.String(),
		Stderr:     stderr.String(),
		ExitCode:   int(info.ExitCode),
		ExecutedAt: time.Now(),
	}, nil
}

// ExecWithPty creates a PTY-attached exec session and returns the exec ID.
func (p *DockerPoder) ExecWithPty(ctx context.Context, podID string, width, height int) (string, error) {
	shell := "/bin/bash"

	execResp, err := p.dockerClient.ContainerExecCreate(ctx, podID, container.ExecOptions{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          true,
		Cmd:          []string{shell},
	})
	if err != nil {
		return "", fmt.Errorf("failed to create exec: %w", err)
	}

	// Start exec in the background (ContainerExecStart blocks until the session ends)
	go func() {
		err := p.dockerClient.ContainerExecStart(context.Background(), execResp.ID, container.ExecStartOptions{
			Tty: true,
		})
		if err != nil {
			// Normal error when the session ends or is aborted; log at debug level only
			_ = err
		}
	}()

	// Wait briefly for the exec process to initialize
	time.Sleep(200 * time.Millisecond)

	// Apply the requested window size. Without this the shell came up at the
	// default 80x24 and the caller's width/height were silently ignored, so a
	// full-screen TUI drew into the wrong grid.
	if width > 0 && height > 0 {
		if err := p.dockerClient.ContainerExecResize(ctx, execResp.ID, container.ResizeOptions{
			Width:  uint(width),
			Height: uint(height),
		}); err != nil {
			log.Printf("poder: resize pty exec %s: %v", execResp.ID, err)
		}
	}

	return execResp.ID, nil
}

// AttachExec attaches to a running exec process and returns a HijackedResponse.
func (p *DockerPoder) AttachExec(ctx context.Context, execID string) (*types.HijackedResponse, error) {
	resp, err := p.dockerClient.ContainerExecAttach(ctx, execID, container.ExecAttachOptions{Tty: true})
	if err != nil {
		return nil, fmt.Errorf("failed to attach to exec: %w", err)
	}

	return &resp, nil
}

// InspectExec returns status information about an exec process.
func (p *DockerPoder) InspectExec(ctx context.Context, execID string) (*container.ExecInspect, error) {
	info, err := p.dockerClient.ContainerExecInspect(ctx, execID)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect exec: %w", err)
	}
	return &info, nil
}

// GetHealthStatus returns the health status of a pod.
func (p *DockerPoder) GetHealthStatus(ctx context.Context, podID string) (*HealthStatus, error) {
	pod, err := p.GetPod(ctx, podID)
	if err != nil {
		return nil, err
	}

	status := &HealthStatus{
		PodReady:     pod.State == PodStateRunning,
		DockerReady:  true,
		ToolboxReady: pod.State == PodStateRunning,
	}

	return status, nil
}

// WaitUntilRunning blocks until the pod reaches the Running state or the timeout expires.
func (p *DockerPoder) WaitUntilRunning(ctx context.Context, podID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for pod %s to be running", podID)
		}

		pod, err := p.GetPod(ctx, podID)
		if err == nil && pod != nil && pod.State == PodStateRunning {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Cleanup removes all SandrPod-managed containers.
func (p *DockerPoder) Cleanup(ctx context.Context) error {
	// List all containers
	containers, err := p.dockerClient.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return err
	}

	// Remove all containers tagged as SandrPod-managed. The sandbox-name label
	// is checked too: containers created before the `sandrpod=true` marker was
	// written (it never was, until this fix) still carry it.
	for _, c := range containers {
		if c.Labels["sandrpod"] == "true" || c.Labels["sandrpod/sandbox-name"] != "" {
			_ = p.dockerClient.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true})
		}
	}

	return nil
}

// randomString generates a cryptographically random hex string from n bytes (resulting length is 2n).
func randomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// ptr returns a pointer to the given value.
func ptr[T any](v T) *T {
	return &v
}

// findContainerBySandboxName returns the ID of the container that already serves
// req.Name, if any. The label is what CreatePod stamps, so it survives restarts.
func (p *DockerPoder) findContainerBySandboxName(ctx context.Context, name string) (string, error) {
	containers, err := p.dockerClient.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", "sandrpod/sandbox-name="+name)),
	})
	if err != nil {
		return "", err
	}
	if len(containers) == 0 {
		return "", nil
	}
	return containers[0].ID, nil
}
