// Copyright 2026 SandrPod Contributors
// Egress enforcement for container pods.
//
// A sandbox in a container has the same problem as one on a laptop, with a
// better toolkit: Docker can take the container's route to the world away, so
// the proxy stops being advisory. The shape is:
//
//		sandbox ── (internal network) ── sidecar proxy ── (bridge) ── internet
//
//	  - a per-pod bridge network created with Internal: true. Docker installs no
//	    masquerade rule for it, so a container attached to it has no route off
//	    the machine;
//	  - the sandbox container is attached to that network and nothing else;
//	  - a sidecar container runs the egress proxy, attached to the internal
//	    network (so the sandbox can reach it by name) and to an ordinary network
//	    (so it can reach the internet). It is the sandbox's only exit.
//
// Why a sidecar and not the poder itself: on Linux the poder could bind the
// bridge gateway address, but on Docker Desktop (macOS/Windows) that address
// lives inside the Docker VM and the host cannot bind it at all. A container
// that joins the network is the one arrangement that behaves identically on
// every platform.
//
// What this does NOT cover, said here rather than discovered later: the sandbox
// can still reach anything else that joins the same internal network — today
// only the proxy — and on Linux it can reach services the host itself exposes
// on the bridge subnet. Closing that last one needs host-level iptables rules
// (a DOCKER-USER chain, root on the host) and is not in this build.
//
// Refusing beats degrading: if the proxy never reports itself listening, the
// pod is not created. A sandbox asking for a policy and silently not getting
// one is worse than one that was never created.
package poder

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	imagetypes "github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/sandrpod/sandrpod/pkg/egress"
)

// Fixed ports: the sandbox's environment is built before the proxy container
// exists, so it cannot be told a port the kernel picked.
const (
	egressHTTPPort  = 8080
	egressSOCKSPort = 1080
)

// egressImage is the sidecar image. Overridable because an air-gapped install
// mirrors it, and because the integration test builds one locally.
func egressImage() string {
	if img := os.Getenv("SANDRPOD_EGRESS_IMAGE"); img != "" {
		return img
	}
	return "ghcr.io/sandrpod/egress-proxy:latest"
}

// podEgress is the per-pod enforcement state, so DeletePod can put back what
// CreatePod created.
type podEgress struct {
	network   string // internal network ID
	sidecar   string // sidecar container ID
	token     string // proxy token, reused across policy updates
	env       []string
	httpAddr  string
	socksAddr string
	// proxyIP is the sidecar's address on the internal network. gVisor's
	// netstack does not use Docker's embedded DNS (127.0.0.11), so a gVisor
	// sandbox needs an /etc/hosts entry mapping the sidecar name to this IP.
	proxyIP string
}

func egressNetworkName(podID string) string { return "sandrpod-egress-" + podID }
func egressSidecarName(podID string) string { return "sandrpod-egress-proxy-" + podID }

// ensureEgressImage pulls the sidecar image when the daemon does not have it.
// A worker only pulls the *sandbox* image in CreatePod; without this, the first
// create carrying a policy on a fresh worker fails with "No such image" even
// though the registry is reachable and configured.
func (p *DockerPoder) ensureEgressImage(ctx context.Context, image string) error {
	if _, _, err := p.dockerClient.ImageInspectWithRaw(ctx, image); err == nil {
		return nil
	}
	opts := imagetypes.PullOptions{}
	if reg := registryFromEnv(); reg.Host != "" && strings.HasPrefix(image, reg.Host) {
		encoded, _ := json.Marshal(reg.auth())
		opts.RegistryAuth = base64.URLEncoding.EncodeToString(encoded)
	}
	pullCtx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	rc, err := p.dockerClient.ImagePull(pullCtx, image, opts)
	if err != nil {
		return fmt.Errorf("pull egress image %q: %w", image, err)
	}
	defer rc.Close()
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return fmt.Errorf("pull egress image %q: %w", image, err)
	}
	return nil
}

// setupEgress creates the internal network and the proxy sidecar, and returns
// the state plus the environment the sandbox container needs.
func (p *DockerPoder) setupEgress(ctx context.Context, podID string, policy *egress.Policy) (*podEgress, error) {
	compiled, err := egress.Parse(*policy)
	if err != nil {
		return nil, fmt.Errorf("egress policy: %w", err)
	}
	policyJSON, err := json.Marshal(compiled.Policy())
	if err != nil {
		return nil, fmt.Errorf("marshal egress policy: %w", err)
	}
	token, err := egressToken()
	if err != nil {
		return nil, err
	}

	image := egressImage()
	if err := p.ensureEgressImage(ctx, image); err != nil {
		return nil, err
	}
	netName := egressNetworkName(podID)
	created, err := p.dockerClient.NetworkCreate(ctx, netName, network.CreateOptions{
		Driver:   "bridge",
		Internal: true,
		Labels: map[string]string{
			"sandrpod/egress":      "true",
			"sandrpod/sandbox-pod": podID,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create egress network %s: %w", netName, err)
	}
	cleanup := func() { _ = p.dockerClient.NetworkRemove(ctx, created.ID) }

	sidecarName := egressSidecarName(podID)
	resp, err := p.dockerClient.ContainerCreate(ctx,
		&container.Config{
			Image: image,
			Cmd: []string{
				"-listen", fmt.Sprintf("0.0.0.0:%d", egressHTTPPort),
				"-socks", fmt.Sprintf("0.0.0.0:%d", egressSOCKSPort),
				"-token", token,
				"-policy-json", string(policyJSON),
			},
			Labels: map[string]string{
				"sandrpod/egress":      "true",
				"sandrpod/sandbox-pod": podID,
			},
		},
		&container.HostConfig{
			NetworkMode: container.NetworkMode(netName),
			// The proxy holds the sandbox's only route out; if it dies there is
			// nothing to fall back to, and restarting it does not widen
			// anything. `no` keeps a crash loud in `docker ps` instead of
			// silently cycling.
			RestartPolicy: container.RestartPolicy{Name: "no"},
		},
		nil, nil, sidecarName)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("create egress proxy container: %w", err)
	}
	removeSidecar := func() {
		_ = p.dockerClient.ContainerRemove(ctx, resp.ID, container.RemoveOptions{Force: true})
	}

	// Give the proxy a way out: attach it to an ordinary network. The internal
	// network alone would leave it as trapped as the sandbox.
	outside := p.networkName
	if outside == "" {
		outside = "bridge"
	}
	if err := p.dockerClient.NetworkConnect(ctx, outside, resp.ID, nil); err != nil {
		removeSidecar()
		cleanup()
		return nil, fmt.Errorf("attach egress proxy to %q: %w", outside, err)
	}

	if err := p.dockerClient.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		removeSidecar()
		cleanup()
		return nil, fmt.Errorf("start egress proxy: %w", err)
	}

	// Wait for the proxy to say it is listening. Starting the sandbox first
	// would give it a few hundred milliseconds of "connection refused" that
	// looks, from inside, exactly like a network outage.
	if err := p.waitForEgressReady(ctx, resp.ID, sidecarName, 15*time.Second); err != nil {
		removeSidecar()
		cleanup()
		return nil, err
	}

	// The sandbox is now on an internal network, so the toolbox URL the poder
	// dials (http://<pod IP>:8080) only resolves if the poder itself is on
	// that network. A poder running as a container joins it here; a poder on
	// the host reaches the bridge directly (Linux) and needs nothing.
	if err := p.attachSelfToNetwork(ctx, created.ID); err != nil {
		removeSidecar()
		cleanup()
		return nil, err
	}

	host := sidecarName // resolved by the internal network's embedded DNS
	// Record the sidecar's IP for gVisor sandboxes, which cannot use that DNS.
	proxyIP := ""
	if sidecarInfo, ierr := p.dockerClient.ContainerInspect(ctx, resp.ID); ierr == nil {
		if net, ok := sidecarInfo.NetworkSettings.Networks[netName]; ok {
			proxyIP = net.IPAddress
		}
	}
	proxyURL := fmt.Sprintf("http://sandbox:%s@%s:%d", token, host, egressHTTPPort)
	socksURL := fmt.Sprintf("socks5://sandbox:%s@%s:%d", token, host, egressSOCKSPort)
	env := egressEnv(proxyURL, socksURL)

	allow, deny := compiled.Strings()
	log.Printf("poder: egress for %s via %s (internal net %s) allow=%v deny=%v",
		podID, sidecarName, netName, allow, deny)

	return &podEgress{
		network:   created.ID,
		sidecar:   resp.ID,
		token:     token,
		env:       env,
		httpAddr:  fmt.Sprintf("%s:%d", host, egressHTTPPort),
		socksAddr: fmt.Sprintf("%s:%d", host, egressSOCKSPort),
		proxyIP:   proxyIP,
	}, nil
}

// UpdateEgress replaces the sidecar with one carrying a new policy while
// keeping the sandbox container and its proxy token. Existing connections are
// cut when the old sidecar is removed; new ones use the new policy. The old
// sidecar is renamed back if the replacement cannot start, so a failed update
// leaves the previous policy in force rather than an unreachable sandbox.
func (p *DockerPoder) UpdateEgress(ctx context.Context, containerRef string, policy *egress.Policy) error {
	if policy == nil {
		return fmt.Errorf("egress: UpdateEgress needs a policy")
	}
	compiled, err := egress.Parse(*policy)
	if err != nil {
		return fmt.Errorf("egress policy: %w", err)
	}
	policyJSON, err := json.Marshal(compiled.Policy())
	if err != nil {
		return fmt.Errorf("marshal egress policy: %w", err)
	}
	info, err := p.dockerClient.ContainerInspect(ctx, containerRef)
	if err != nil {
		return fmt.Errorf("inspect sandbox %s: %w", containerRef, err)
	}
	name := strings.TrimPrefix(info.Name, "/")
	p.egressMu.Lock()
	old := p.egress[name]
	p.egressMu.Unlock()
	if old == nil || old.sidecar == "" {
		return fmt.Errorf("sandbox has no egress proxy; recreate it with the new policy")
	}
	if old.token == "" {
		return fmt.Errorf("egress proxy token is unavailable after a poder restart; recreate the sandbox")
	}
	image := egressImage()
	if err := p.ensureEgressImage(ctx, image); err != nil {
		return err
	}
	canonical := egressSidecarName(name)
	oldName := canonical + "-old-" + randomString(6)
	if err := p.dockerClient.ContainerRename(ctx, old.sidecar, oldName); err != nil {
		return fmt.Errorf("park old egress proxy: %w", err)
	}
	restore := func() { _ = p.dockerClient.ContainerRename(ctx, old.sidecar, canonical) }

	resp, err := p.dockerClient.ContainerCreate(ctx,
		&container.Config{
			Image: image,
			Cmd: []string{
				"-listen", fmt.Sprintf("0.0.0.0:%d", egressHTTPPort),
				"-socks", fmt.Sprintf("0.0.0.0:%d", egressSOCKSPort),
				"-token", old.token,
				"-policy-json", string(policyJSON),
			},
			Labels: map[string]string{
				"sandrpod/egress":      "true",
				"sandrpod/sandbox-pod": name,
			},
		},
		&container.HostConfig{
			NetworkMode:   container.NetworkMode(old.network),
			RestartPolicy: container.RestartPolicy{Name: "no"},
		}, nil, nil, canonical)
	if err != nil {
		restore()
		return fmt.Errorf("create replacement egress proxy: %w", err)
	}
	removeNew := func() {
		_ = p.dockerClient.ContainerRemove(ctx, resp.ID, container.RemoveOptions{Force: true})
	}
	outside := p.networkName
	if outside == "" {
		outside = "bridge"
	}
	if err := p.dockerClient.NetworkConnect(ctx, outside, resp.ID, nil); err != nil {
		removeNew()
		restore()
		return fmt.Errorf("attach replacement egress proxy: %w", err)
	}
	if err := p.dockerClient.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		removeNew()
		restore()
		return fmt.Errorf("start replacement egress proxy: %w", err)
	}
	if err := p.waitForEgressReady(ctx, resp.ID, canonical, 15*time.Second); err != nil {
		removeNew()
		restore()
		return err
	}
	// gVisor sandboxes resolve the sidecar through /etc/hosts (Docker's embedded
	// DNS is unreachable from netstack). A replacement gets a new IP, so update
	// that entry before retiring the old proxy.
	newIP := old.proxyIP
	if si, ierr := p.dockerClient.ContainerInspect(ctx, resp.ID); ierr == nil {
		// old.network stores the network ID, while NetworkSettings.Networks is
		// keyed by network name; match on NetworkID.
		for _, net := range si.NetworkSettings.Networks {
			if net.NetworkID == old.network && net.IPAddress != "" {
				newIP = net.IPAddress
			}
		}
	}
	if info.HostConfig.Runtime == "runsc" && newIP != "" {
		if err := p.setGVisorProxyHost(ctx, info.ID, canonical, newIP); err != nil {
			removeNew()
			restore()
			return fmt.Errorf("update gVisor proxy host entry: %w", err)
		}
	}
	// The replacement is healthy; retire the old sidecar. If that fails the
	// new one still enforces the new policy, so keep it and report the leak.
	if err := p.dockerClient.ContainerRemove(ctx, old.sidecar, container.RemoveOptions{Force: true}); err != nil && !client.IsErrNotFound(err) {
		log.Printf("poder: remove old egress proxy for %s: %v", name, err)
	}
	p.putEgress(name, &podEgress{network: old.network, sidecar: resp.ID, token: old.token,
		env: old.env, httpAddr: old.httpAddr, socksAddr: old.socksAddr, proxyIP: newIP})
	log.Printf("poder: egress policy updated for %s (allow=%v)", name, compiled.Policy().AllowedDomains)
	return nil
}

// setGVisorProxyHost updates the /etc/hosts entry that lets a gVisor sandbox
// reach its egress sidecar by name. Host is generated (sandrpod-egress-proxy-…),
// IP is validated; the sandbox runs as root and owns this file.
func (p *DockerPoder) setGVisorProxyHost(ctx context.Context, containerID, host, ip string) error {
	if net.ParseIP(ip) == nil {
		return fmt.Errorf("invalid proxy IP %q", ip)
	}
	// /etc/hosts is a bind mount inside the sandbox; `sed -i` fails with
	// "Resource busy" because it replaces the file by rename. Truncate in place
	// through a temp file instead.
	script := fmt.Sprintf("grep -v sandrpod-egress-proxy- /etc/hosts > /tmp/hosts.new; cat /tmp/hosts.new > /etc/hosts; echo '%s %s' >> /etc/hosts", ip, host)
	res, err := p.ExecuteCommand(ctx, containerID, script)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("write /etc/hosts exited %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// waitForEgressReady polls the sidecar's log for its ready line.
func (p *DockerPoder) waitForEgressReady(ctx context.Context, containerID, sidecarName string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		logs, err := p.dockerClient.ContainerLogs(ctx, containerID, container.LogsOptions{
			ShowStdout: true, ShowStderr: true, Tail: "20",
		})
		if err == nil {
			raw, _ := io.ReadAll(io.LimitReader(logs, 64<<10))
			_ = logs.Close()
			if strings.Contains(string(raw), "egress proxy listening") {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("egress proxy did not become ready within %s (check `docker logs %s`)",
				timeout, sidecarName)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// teardownEgress removes the sidecar and the internal network. Safe for a pod
// that never had one.
// egressCleanupTargets reports which objects belong to podID. The in-memory map
// is a convenience, not the authority: it is empty after a pode restart, and
// trusting it alone leaked one container and one bridge network for every egress
// sandbox created before that restart (measured: restart the worker, delete the
// sandbox, `docker ps` still lists sandrpod-egress-proxy-<id>).
func egressCleanupTargets(e *podEgress, podID string) (sidecar, network string) {
	sidecar, network = egressSidecarName(podID), egressNetworkName(podID)
	if e == nil {
		return sidecar, network
	}
	if e.sidecar != "" {
		sidecar = e.sidecar
	}
	if e.network != "" {
		network = e.network
	}
	return sidecar, network
}

func (p *DockerPoder) teardownEgress(ctx context.Context, podID string) {
	sidecar, network := egressCleanupTargets(p.takeEgress(podID), podID)

	if err := p.dockerClient.ContainerRemove(ctx, sidecar, container.RemoveOptions{Force: true}); err != nil &&
		!client.IsErrNotFound(err) {
		log.Printf("poder: remove egress proxy for %s: %v", podID, err)
	}
	p.detachSelfFromNetwork(ctx, network)
	// Removing a network with a container still attached fails; by now the sandbox
	// container is gone (DeletePod removes it first) or the whole thing is being
	// abandoned, so a failure here is noise, not a leak of reachability.
	if err := p.dockerClient.NetworkRemove(ctx, network); err != nil && !client.IsErrNotFound(err) {
		log.Printf("poder: remove egress network for %s: %v", podID, err)
	}
}

// sweepOrphanedEgress removes egress sidecars and networks whose sandbox
// container no longer exists. Deletion covers the normal path, but a pod that
// died with its host never gets a delete call — and each leftover holds a
// bridge network and a container that nothing will ever reference again.
//
// Runs once at startup, in the background: a pode that cannot list its own
// containers should still serve.
func (p *DockerPoder) sweepOrphanedEgress(ctx context.Context) {
	containers, err := p.dockerClient.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", "sandrpod/egress=true")),
	})
	if err != nil {
		log.Printf("poder: egress sweep: list containers: %v", err)
		return
	}
	removed := 0
	for _, c := range containers {
		podID := c.Labels["sandrpod/sandbox-pod"]
		if podID == "" {
			continue
		}
		if _, err := p.dockerClient.ContainerInspect(ctx, podID); err == nil {
			continue // the sandbox is still there; this sidecar is in use
		} else if !client.IsErrNotFound(err) {
			continue // cannot tell; leave it alone rather than break a live sandbox
		}
		sidecar, network := egressCleanupTargets(nil, podID)
		if err := p.dockerClient.ContainerRemove(ctx, sidecar, container.RemoveOptions{Force: true}); err != nil &&
			!client.IsErrNotFound(err) {
			log.Printf("poder: egress sweep: remove %s: %v", sidecar, err)
			continue
		}
		// A containerised poder is attached to the network (that is how it
		// reaches the toolbox); Docker refuses to remove a network in use, and
		// the old code dropped that error — so the bridge held its subnet pool
		// slot forever.
		p.detachSelfFromNetwork(ctx, network)
		if err := p.dockerClient.NetworkRemove(ctx, network); err != nil && !client.IsErrNotFound(err) {
			log.Printf("poder: egress sweep: remove network %s: %v", shortID(network), err)
		}
		removed++
	}
	if removed > 0 {
		log.Printf("poder: egress sweep: removed %d orphaned sidecar(s)", removed)
	}

	// Networks without a sidecar: the sidecar can be gone (removed by hand, a
	// failed create) while its internal bridge remains. Scanning the sidecars
	// alone never found these.
	nets, err := p.dockerClient.NetworkList(ctx, network.ListOptions{
		Filters: filters.NewArgs(filters.Arg("label", "sandrpod/egress=true")),
	})
	if err != nil {
		log.Printf("poder: egress sweep: list networks: %v", err)
		return
	}
	netsRemoved := 0
	for _, n := range nets {
		podID := n.Labels["sandrpod/sandbox-pod"]
		if podID == "" {
			continue
		}
		if _, err := p.dockerClient.ContainerInspect(ctx, podID); err == nil {
			continue // the sandbox still exists; its network may be the only route
		} else if !client.IsErrNotFound(err) {
			continue
		}
		p.detachSelfFromNetwork(ctx, n.ID)
		if err := p.dockerClient.NetworkRemove(ctx, n.ID); err != nil && !client.IsErrNotFound(err) {
			log.Printf("poder: egress sweep: remove orphan network %s: %v", shortID(n.ID), err)
			continue
		}
		netsRemoved++
	}
	if netsRemoved > 0 {
		log.Printf("poder: egress sweep: removed %d orphaned network(s)", netsRemoved)
	}
}

// shortID shortens an id for a log line. Slicing blind panicked on any id
// shorter than the slice bound (a network name passed where an id was
// expected, or a daemon that answers with a short id).
func shortID(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

func (p *DockerPoder) takeEgress(podID string) *podEgress {
	p.egressMu.Lock()
	defer p.egressMu.Unlock()
	e := p.egress[podID]
	delete(p.egress, podID)
	return e
}

func (p *DockerPoder) getEgress(podID string) *podEgress {
	p.egressMu.Lock()
	defer p.egressMu.Unlock()
	return p.egress[podID]
}

func (p *DockerPoder) putEgress(podID string, e *podEgress) {
	p.egressMu.Lock()
	defer p.egressMu.Unlock()
	if p.egress == nil {
		p.egress = make(map[string]*podEgress)
	}
	p.egress[podID] = e
}

// selfContainerID returns the ID of the container this process runs in, or ""
// when it runs on the host. Docker sets a container's hostname to its short ID
// by default, which is enough to look itself up.
//
// The distinction matters: a poder in a container has to join each pod's
// internal network to reach the toolbox, while a poder on the host (Linux)
// already routes to the bridge.
func (p *DockerPoder) selfContainerID(ctx context.Context) string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return ""
	}
	info, err := p.dockerClient.ContainerInspect(ctx, host)
	if err != nil || info.ID == "" || info.Config == nil {
		return ""
	}
	// A host whose name happens to match a container ID would be a coincidence
	// we cannot rule out; require the container to be running and to be the
	// one whose network namespace we are not otherwise in.
	if !info.State.Running {
		return ""
	}
	return info.ID
}

// attachSelfToNetwork joins the poder's own container to a pod's internal
// network. A no-op (and not an error) when the poder runs on the host.
func (p *DockerPoder) attachSelfToNetwork(ctx context.Context, networkID string) error {
	self := p.selfContainerID(ctx)
	if self == "" {
		return nil
	}
	if err := p.dockerClient.NetworkConnect(ctx, networkID, self, nil); err != nil {
		return fmt.Errorf("attach the poder container to the pod's egress network "+
			"(without it the toolbox is unreachable): %w", err)
	}
	log.Printf("poder: joined pod egress network %s so the toolbox stays reachable", shortID(networkID))
	return nil
}

// detachSelfFromNetwork undoes attachSelfToNetwork. Best effort: the network is
// about to be removed, and a poder that cannot leave it is not a security
// problem, only a leftover.
func (p *DockerPoder) detachSelfFromNetwork(ctx context.Context, networkID string) {
	self := p.selfContainerID(ctx)
	if self == "" || networkID == "" {
		return
	}
	if err := p.dockerClient.NetworkDisconnect(ctx, networkID, self, true); err != nil {
		// Two outcomes are normal, not failures: the pod never had an egress
		// network (so we were never connected) and the network was already
		// removed. Logging those made every sandbox delete look broken.
		msg := err.Error()
		if strings.Contains(msg, "is not connected to") || strings.Contains(msg, "not found") {
			return
		}
		log.Printf("poder: leave pod egress network %s: %v", shortID(networkID), err)
	}
}

// egressToken mints the per-pod proxy password: 128 bits, so a neighbouring
// sandbox cannot guess its way onto another pod's allow-list.
func egressToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate egress token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// egressEnv is the proxy wiring appended after the caller's env: on a duplicate
// key the later entry wins, so these are the values the sandbox actually sees.
//
// NO_PROXY / no_proxy are deliberately included: without them a
// caller-supplied NO_PROXY=* survives the merge and every request skips the
// proxy. The proxy is also the credential-masking boundary, so a bypassed
// connection is an unmasked one.
//
// They are pinned to loopback, not emptied. Loopback is this container's own
// network namespace — a dev server, a kernel, the toolbox — and never leaves
// it, so it has nothing to mask. Sent through the proxy instead (which runs in
// another container and refuses loopback), `curl localhost:3000` inside a
// walled sandbox failed.
const egressNoProxy = "localhost,127.0.0.1,::1"

func egressEnv(proxyURL, socksURL string) []string {
	return []string{
		"HTTP_PROXY=" + proxyURL, "http_proxy=" + proxyURL,
		"HTTPS_PROXY=" + proxyURL, "https_proxy=" + proxyURL,
		"ALL_PROXY=" + socksURL, "all_proxy=" + socksURL,
		"NO_PROXY=" + egressNoProxy, "no_proxy=" + egressNoProxy,
		"NODE_USE_ENV_PROXY=1",
	}
}
