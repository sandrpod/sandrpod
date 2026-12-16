// Copyright 2026 SandrPod Contributors
// Combined Proxy + Poder Agent service.
// Deployed on every worker node to join the sandrpod network.

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"github.com/sandrpod/sandrpod/pkg/egress"
	"github.com/sandrpod/sandrpod/pkg/poder"
	podpkg "github.com/sandrpod/sandrpod/pkg/sandpod"
	"github.com/sandrpod/sandrpod/pkg/tunnel"
)

// envBool parses a boolean env var, defaulting to false.
func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func env(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}

// streamProxyClient proxies toolbox responses that may stream for a long time
// (process event streams, PTY, background commands). It has no overall timeout —
// cancellation rides on the request context, which the API server cancels when
// it closes its side — so long-lived streams aren't cut off mid-flight.
//
// It never follows redirects: a sandbox controls the Location it answers with,
// and following it would re-issue the request from the poder to another
// sandbox or a poder-internal address. The 3xx is relayed as-is.
var streamProxyClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// flushingCopy relays a streaming response body to w, flushing after every
// chunk so events reach the client in real time (E2B's connect streams depend
// on incremental delivery). It returns on EOF or the first write error (client
// gone).
func flushingCopy(w http.ResponseWriter, r io.Reader) {
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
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

var (
	apiURL   = flag.String("api-url", env("API_URL", "http://localhost:8080"), "API Server URL")
	apiToken = flag.String("token", env("SANDRPOD_TOKEN", ""), "API Server bearer token")
	region   = flag.String("region", env("REGION", "local"), "Region")
	// TEST ONLY: advertise nothing, the way a build from before per-pod egress
	// did. It reduces what this worker claims it can do, so it cannot widen
	// anything — the control plane simply refuses to put a policy on it.
	emulateLegacy = flag.Bool("emulate-legacy", envBool("EMULATE_LEGACY", false),
		"TEST ONLY: do not advertise capabilities (behaves like an older worker)")
	// workspace, when set, scopes this worker to one tenant: the control plane
	// only places that tenant's sandboxes here. Empty = unscoped (self-hosted).
	workspace = flag.String("workspace", env("SANDRPOD_WORKSPACE", ""),
		"Tenant that owns this worker; the control plane will not place other tenants' sandboxes here (env: SANDRPOD_WORKSPACE)")
	providerType      = flag.String("provider-type", env("PROVIDER_TYPE", "local"), "Provider type: local, docker, aws, aliyun, azure, gcp, tencent, digitalocean, hetzner, oracle")
	vmInstanceID      = flag.String("vm-instance-id", env("VM_INSTANCE_ID", ""), "Cloud VM instance ID this Poder runs on (used for VM reclamation)")
	poderIDFlag       = flag.String("poder-id", env("PODER_ID", ""), "Poder ID (auto-generated if not set)")
	networkName       = flag.String("network", env("SANDRPOD_NETWORK", ""), "Docker network name for sandbox containers (empty = Docker default bridge)")
	heartbeatInterval = flag.Duration("heartbeat-interval", 10*time.Second, "Heartbeat interval")
	help              = flag.Bool("help", false, "Show help")
	showVersion       = flag.Bool("version", false, "Print the build version and exit")
)

// version is stamped at release time via -ldflags "-X main.version=v…".
var version = "dev"

// poderCapabilities is what this build can enforce inside a sandbox pod. It is
// advertised on the tunnel handshake so the control plane can refuse to put a
// policy on a worker that would ignore it (an older worker silently did).
// poderCapabilities is what this worker can enforce or expose, filled once the
// pod executor exists (GPU support is a property of the docker daemon, which
// only the executor can ask).
var poderCapabilities = []string{podpkg.CapabilityEgress}

func main() {
	flag.Parse()

	if *help {
		flag.Usage()
		os.Exit(0)
	}
	// Images are tagged by release, but a running container can be older than its
	// tag suggests (a hand-built image, a `latest` someone forgot to pull). Asking
	// the binary is the only answer that is not an inference.
	if *showVersion {
		fmt.Println(version)
		os.Exit(0)
	}

	log.Printf("Starting SandrPod Poder %s", version)
	log.Printf("API Server: %s, Region: %s", *apiURL, *region)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p, err := poder.NewDockerPoder(*region, *networkName)
	if err != nil {
		log.Fatalf("Failed to create Docker Poder: %v", err)
	}
	// A worker without the nvidia runtime would accept a GPU sandbox and run it
	// on the CPU, which is worse than refusing placement.
	if p.HasGPU(ctx) {
		poderCapabilities = append(poderCapabilities, podpkg.CapabilityGPU)
		log.Printf("GPU support detected (nvidia container runtime registered)")
	}
	// gVisor is advertised only when the daemon actually has runsc registered:
	// a sandbox that asks for it must not be placed on a worker that would run
	// it under runc while the record says gvisor.
	if p.HasGVisor(ctx) {
		poderCapabilities = append(poderCapabilities, podpkg.CapabilityGVisor)
		log.Printf("gVisor support detected (runsc container runtime registered)")
	}

	poderID, err := resolvePoderID(*poderIDFlag)
	if err != nil {
		log.Fatalf("Failed to resolve Poder ID: %v", err)
	}

	// The invitation becomes a key, once. Everything after this uses token():
	// the tunnel handshake and the heartbeat. Work is pushed down the tunnel.
	if resolved := resolveWorkerToken(*apiURL, *apiToken, poderID); resolved != *apiToken {
		*apiToken = resolved
	}
	currentToken.Store(*apiToken)

	// Enrolment is retried in the background until it succeeds. It fails for
	// reasons that come and go — a connection reset while the control plane is
	// reachable a second later — and without a retry the worker keeps running on an
	// invitation that expires within the hour, then stops being able to reconnect at
	// all. That is a node that dies quietly an hour after it was set up.
	go retryEnrolment(ctx, *apiURL, poderID)

	mux := http.NewServeMux()

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"status":  "ok",
			"version": version,
			"mode":    "tunnel",
		})
	})

	// GET /snapshots — images this worker produced with sandbox_snapshot. The
	// console needs a list to offer "create from snapshot"; without it a
	// snapshot is a one-way door you can only use if you remember its name.
	mux.HandleFunc("/snapshots", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			image := r.URL.Query().Get("image")
			if image == "" {
				http.Error(w, "image is required", http.StatusBadRequest)
				return
			}
			if err := p.RemoveSnapshot(ctx, image); err != nil {
				http.Error(w, fmt.Sprintf("remove snapshot: %v", err), http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"status": "removed", "image": image})
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		imgs, err := p.SnapshotImages(ctx)
		if err != nil {
			http.Error(w, fmt.Sprintf("list snapshots: %v", err), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"snapshots": imgs})
	})

	mux.HandleFunc("/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req poder.CreatePodRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		log.Printf("Creating sandbox: %s", req.Name)

		podInfo, err := p.CreatePod(ctx, &req)
		if err != nil {
			log.Printf("Failed to create sandbox: %v", err)
			http.Error(w, fmt.Sprintf("Failed to create sandbox: %v", err), http.StatusInternalServerError)
			return
		}

		if err := p.WaitUntilRunning(ctx, podInfo.ID, 5*time.Minute); err != nil {
			log.Printf("Failed to wait for sandbox running: %v", err)
			http.Error(w, fmt.Sprintf("Failed to wait for sandbox: %v", err), http.StatusInternalServerError)
			return
		}

		// The error was dropped here and the value dereferenced below: a pod the
		// daemon no longer knows about (removed between the wait and the read)
		// returned nil, and the handler panicked instead of answering.
		refreshed, err := p.GetPod(ctx, podInfo.ID)
		if err != nil || refreshed == nil {
			http.Error(w, fmt.Sprintf("Failed to read sandbox state: %v", err), http.StatusInternalServerError)
			return
		}
		podInfo = refreshed

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"id":    podInfo.ID,
			"name":  podInfo.Name,
			"ip":    podInfo.IP,
			"state": podInfo.State,
		})
	})

	mux.HandleFunc("/sandboxes/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path[len("/sandboxes/"):]
		if path == "" {
			http.Error(w, "sandbox name is required", http.StatusBadRequest)
			return
		}

		parts := strings.SplitN(path, "/", 2)
		sandboxName := parts[0]
		action := ""
		if len(parts) > 1 {
			action = parts[1]
		}

		log.Printf("Sandbox operation: method=%s, name=%s, action=%s", r.Method, sandboxName, action)

		switch r.Method {
		case http.MethodGet:
			pod, err := p.FindPodByName(ctx, sandboxName)
			if err != nil {
				http.Error(w, fmt.Sprintf("Sandbox %s not found", sandboxName), http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"id":    pod.ID,
				"name":  pod.Name,
				"ip":    pod.IP,
				"state": pod.State,
			})

		case http.MethodPut:
			if action != "egress" {
				http.Error(w, "Action not allowed", http.StatusMethodNotAllowed)
				return
			}
			pod, err := p.FindPodByName(ctx, sandboxName)
			if err != nil {
				http.Error(w, fmt.Sprintf("Sandbox %s not found", sandboxName), http.StatusNotFound)
				return
			}
			var policy egress.Policy
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&policy); err != nil {
				http.Error(w, "invalid egress policy: "+err.Error(), http.StatusBadRequest)
				return
			}
			if err := p.UpdateEgress(ctx, pod.ID, &policy); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusNoContent)

		case http.MethodPost:
			if action == "start" {
				pod, err := p.FindPodByName(ctx, sandboxName)
				if err != nil {
					http.Error(w, fmt.Sprintf("Sandbox %s not found", sandboxName), http.StatusNotFound)
					return
				}
				// Resume whenever it is not running: an ERROR/STOPPED/created pod is
				// all the same to docker start, and gating on one state meant a
				// stopped-by-SIGKILL container could never come back.
				if pod.State != poder.PodStateRunning {
					if err := p.UnpausePod(ctx, pod.ID); err != nil {
						http.Error(w, fmt.Sprintf("Failed to start sandbox: %v", err), http.StatusInternalServerError)
						return
					}
				}
				if err := p.WaitUntilRunning(ctx, pod.ID, 5*time.Minute); err != nil {
					http.Error(w, fmt.Sprintf("Failed to wait for sandbox: %v", err), http.StatusInternalServerError)
					return
				}
				refreshed, err := p.GetPod(ctx, pod.ID)
				if err != nil || refreshed == nil {
					http.Error(w, fmt.Sprintf("Failed to read sandbox state: %v", err), http.StatusInternalServerError)
					return
				}
				pod = refreshed
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{
					"id":    pod.ID,
					"name":  pod.Name,
					"ip":    pod.IP,
					"state": pod.State,
				})
				return
			}
			if action == "snapshot" {
				pod, err := p.FindPodByName(ctx, sandboxName)
				if err != nil {
					http.Error(w, fmt.Sprintf("Sandbox %s not found", sandboxName), http.StatusNotFound)
					return
				}
				imageName := r.URL.Query().Get("image")
				if imageName == "" {
					imageName = "sandrpod-snapshot/" + sandboxName + ":latest"
				}
				// The control plane sets owner; it is not the caller's to choose.
				ref, err := p.SnapshotPod(ctx, pod.ID, imageName, r.URL.Query().Get("owner"))
				if err != nil {
					http.Error(w, fmt.Sprintf("Failed to snapshot sandbox: %v", err), http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{"image": ref, "sandbox": sandboxName})
				return
			}
			if action == "stop" {
				pod, err := p.FindPodByName(ctx, sandboxName)
				if err != nil {
					http.Error(w, fmt.Sprintf("Sandbox %s not found", sandboxName), http.StatusNotFound)
					return
				}
				if err := p.PausePod(ctx, pod.ID); err != nil {
					http.Error(w, fmt.Sprintf("Failed to stop sandbox: %v", err), http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{
					"id":    pod.ID,
					"name":  pod.Name,
					"ip":    pod.IP,
					"state": poder.PodStateStopped,
				})
				return
			}
			http.Error(w, "Action not allowed", http.StatusMethodNotAllowed)

		case http.MethodDelete:
			pod, err := p.FindPodByName(ctx, sandboxName)
			if err != nil {
				http.Error(w, fmt.Sprintf("Sandbox %s not found", sandboxName), http.StatusNotFound)
				return
			}
			if err := p.DeletePod(ctx, pod.ID); err != nil {
				http.Error(w, fmt.Sprintf("Failed to delete sandbox: %v", err), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"status": "deleted"})

		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	mux.HandleFunc("/execute", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		sandboxName := r.URL.Query().Get("sandbox")
		if sandboxName == "" {
			http.Error(w, "sandbox name is required", http.StatusBadRequest)
			return
		}
		pod, err := p.FindPodByName(ctx, sandboxName)
		if err != nil {
			http.Error(w, fmt.Sprintf("Sandbox %s not found", sandboxName), http.StatusNotFound)
			return
		}
		if pod.IP == "" {
			http.Error(w, "Sandbox IP not available", http.StatusInternalServerError)
			return
		}
		toolboxURL := fmt.Sprintf("http://%s:8080/process", pod.IP)
		// Bound the body: a code payload is large but not unbounded, and reading
		// it all with no cap lets a caller exhaust this worker's memory before
		// the toolbox ever sees the request.
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPoderRequestBody))
		if err != nil {
			http.Error(w, "Failed to read request body", http.StatusBadRequest)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, toolboxURL, bytes.NewReader(body))
		if err != nil {
			http.Error(w, "Failed to create request", http.StatusInternalServerError)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		// No client-side deadline: the request carries the caller's context and
		// the code's own timeout. A hard 60s here cut every longer execution
		// (an install, a compile) at a minute and answered 500 even though the
		// toolbox was still working.
		resp, err := streamProxyClient.Do(req)
		if err != nil {
			log.Printf("Failed to call toolbox: %v", err)
			http.Error(w, "Failed to execute code", http.StatusInternalServerError)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	})

	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		sandboxName := r.URL.Query().Get("sandbox")
		if sandboxName == "" {
			http.Error(w, "sandbox name is required", http.StatusBadRequest)
			return
		}
		pod, err := p.FindPodByName(r.Context(), sandboxName)
		if err != nil {
			http.Error(w, fmt.Sprintf("Sandbox %s not found", sandboxName), http.StatusNotFound)
			return
		}
		toolboxURL := fmt.Sprintf("http://%s:8080/stream", pod.IP)
		if r.URL.RawQuery != "" {
			toolboxURL += "?" + r.URL.RawQuery
		}
		var toolboxReq *http.Request
		if r.Method == http.MethodPost {
			toolboxReq, err = http.NewRequestWithContext(r.Context(), http.MethodPost, toolboxURL, r.Body)
		} else {
			toolboxReq, err = http.NewRequestWithContext(r.Context(), http.MethodGet, toolboxURL, nil)
		}
		if err != nil {
			http.Error(w, "Failed to create request", http.StatusInternalServerError)
			return
		}
		for k, v := range r.Header {
			if k != "Host" {
				toolboxReq.Header[k] = v
			}
		}
		resp, err := streamProxyClient.Do(toolboxReq)
		if err != nil {
			log.Printf("Failed to call toolbox stream: %v", err)
			http.Error(w, "Failed to execute code", http.StatusInternalServerError)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		// Flush each chunk so streamed execution output reaches the client in
		// real time — the toolbox /stream flushes per-event, but a plain io.Copy
		// here would re-buffer it. (Same fix as the /toolbox/ proxy.)
		flushingCopy(w, resp.Body)
	})

	mux.HandleFunc("/logs", func(w http.ResponseWriter, r *http.Request) {
		sandboxName := r.URL.Query().Get("sandbox")
		if sandboxName == "" {
			http.Error(w, "sandbox name is required", http.StatusBadRequest)
			return
		}
		tail := r.URL.Query().Get("tail")
		pod, err := p.FindPodByName(r.Context(), sandboxName)
		if err != nil {
			http.Error(w, fmt.Sprintf("Sandbox %s not found", sandboxName), http.StatusNotFound)
			return
		}
		logs, err := p.GetPodLogs(r.Context(), pod.ID, tail)
		if err != nil {
			log.Printf("Failed to get pod logs: %v", err)
			http.Error(w, "Failed to get logs", http.StatusInternalServerError)
			return
		}
		// Without the charset a Go/Python client falls back to ISO-8859-1 per
		// RFC 2616 and double-encodes every non-ASCII byte, so a log line in
		// Chinese — or one containing an em dash — arrives as mojibake.
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(logs))
	})

	mux.HandleFunc("/process/session/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path[len("/process/session/"):]
		if path == "" {
			http.Error(w, "sandbox name is required", http.StatusBadRequest)
			return
		}
		parts := bytes.Split([]byte(path), []byte("/"))
		sandboxName := string(parts[0])
		var toolboxPath string
		if len(parts) >= 2 {
			toolboxPath = "/" + string(bytes.Join(parts[1:], []byte("/")))
		}
		log.Printf("Session proxy for sandbox: %s, path: %s", sandboxName, toolboxPath)
		pod, err := p.FindPodByName(r.Context(), sandboxName)
		if err != nil {
			http.Error(w, "Sandbox not found", http.StatusNotFound)
			return
		}
		if pod.IP == "" {
			http.Error(w, "Sandbox IP not available", http.StatusInternalServerError)
			return
		}
		var toolboxURL string
		if toolboxPath != "" {
			if r.URL.RawQuery != "" {
				toolboxURL = fmt.Sprintf("http://%s:8080/process/session%s?%s", pod.IP, toolboxPath, r.URL.RawQuery)
			} else {
				toolboxURL = fmt.Sprintf("http://%s:8080/process/session%s", pod.IP, toolboxPath)
			}
		} else {
			if r.URL.RawQuery != "" {
				toolboxURL = fmt.Sprintf("http://%s:8080/process/session?%s", pod.IP, r.URL.RawQuery)
			} else {
				toolboxURL = fmt.Sprintf("http://%s:8080/process/session", pod.IP)
			}
		}
		log.Printf("Proxying to: %s %s", r.Method, toolboxURL)
		req, err := http.NewRequestWithContext(r.Context(), r.Method, toolboxURL, r.Body)
		if err != nil {
			http.Error(w, "Failed to create request", http.StatusInternalServerError)
			return
		}
		for k, v := range r.Header {
			req.Header[k] = v
		}
		// See /execute: the deadline belongs to the caller, not to a constant
		// here. A long-running session command was cut at 60s with a 500.
		resp, err := streamProxyClient.Do(req)
		if err != nil {
			log.Printf("Failed to call toolbox session: %v", err)
			http.Error(w, "Failed to proxy request", http.StatusInternalServerError)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	})

	mux.HandleFunc("/toolbox/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path[len("/toolbox/"):]
		if path == "" {
			http.Error(w, "sandbox name is required", http.StatusBadRequest)
			return
		}
		parts := bytes.Split([]byte(path), []byte("/"))
		if len(parts) < 2 {
			http.Error(w, "invalid path, expected /toolbox/{sandboxName}/*", http.StatusBadRequest)
			return
		}
		sandboxName := string(parts[0])
		toolboxPath := string(bytes.Join(parts[1:], []byte("/")))
		log.Printf("Toolbox proxy for sandbox: %s, path: %s", sandboxName, toolboxPath)
		pod, err := p.FindPodByName(r.Context(), sandboxName)
		if err != nil {
			http.Error(w, "Sandbox not found", http.StatusNotFound)
			return
		}
		if pod.IP == "" {
			http.Error(w, "Sandbox IP not available", http.StatusInternalServerError)
			return
		}
		targetPath := toolboxPath
		if r.Method == http.MethodDelete && toolboxPath == "files" {
			targetPath = "files/delete"
		}
		var toolboxURL string
		if r.URL.RawQuery != "" {
			toolboxURL = fmt.Sprintf("http://%s:8080/%s?%s", pod.IP, targetPath, r.URL.RawQuery)
		} else {
			toolboxURL = fmt.Sprintf("http://%s:8080/%s", pod.IP, targetPath)
		}
		log.Printf("Proxying to: %s %s", r.Method, toolboxURL)
		// A WebSocket upgrade is not a request/response: the HTTP client would
		// return the 101 with a body it cannot stream back and the browser hangs.
		// Relay raw bytes on a hijacked connection instead.
		if isUpgradeRequest(r) {
			proxyUpgradeTo(w, r, toolboxURL)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, toolboxURL, r.Body)
		if err != nil {
			http.Error(w, "Failed to create request", http.StatusInternalServerError)
			return
		}
		for k, v := range r.Header {
			req.Header[k] = v
		}
		// No client timeout: toolbox responses may stream indefinitely (E2B
		// background commands, PTY, process event streams). Cancellation rides
		// on r.Context(), which fires when the API server closes its side.
		resp, err := streamProxyClient.Do(req)
		if err != nil {
			log.Printf("Failed to call toolbox: %v", err)
			http.Error(w, "Failed to proxy request", http.StatusInternalServerError)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		flushingCopy(w, resp.Body)
	})

	mux.HandleFunc("/pty/", func(w http.ResponseWriter, r *http.Request) {
		log.Printf("PTY handler called with path: %s", r.URL.Path)
		path := r.URL.Path[len("/pty/"):]
		if path == "" {
			http.Error(w, "sandbox name is required", http.StatusBadRequest)
			return
		}
		parts := bytes.Split([]byte(path), []byte("/connect"))
		if len(parts) < 2 {
			http.Error(w, "invalid path, expected /pty/{sandboxName}/connect", http.StatusBadRequest)
			return
		}
		sandboxName := string(parts[0])
		log.Printf("PTY handler for sandbox: %s", sandboxName)
		pod, err := p.FindPodByName(r.Context(), sandboxName)
		if err != nil {
			http.Error(w, "Sandbox not found", http.StatusNotFound)
			return
		}
		if pod.IP == "" {
			http.Error(w, "Sandbox IP not available", http.StatusInternalServerError)
			return
		}
		createURL := fmt.Sprintf("http://%s:8080/pty/create?width=80&height=24", pod.IP)
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, createURL, nil)
		if err != nil {
			http.Error(w, "Failed to create request", http.StatusInternalServerError)
			return
		}
		client := &http.Client{Timeout: 10 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			log.Printf("Failed to create PTY session: %v", err)
			http.Error(w, "Failed to create PTY session", http.StatusInternalServerError)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			log.Printf("PTY create failed: %s", string(body))
			http.Error(w, "Failed to create PTY session", http.StatusInternalServerError)
			return
		}
		var createResp struct {
			SessionID string `json:"session_id"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&createResp); err != nil {
			http.Error(w, "Invalid response from Toolbox", http.StatusInternalServerError)
			return
		}
		sessionID := createResp.SessionID
		log.Printf("Created PTY session: %s for sandbox: %s", sessionID, sandboxName)
		upgrader := websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return true },
		}
		toolboxWSURL := fmt.Sprintf("ws://%s:8080/pty/%s", pod.IP, sessionID)
		// DialContext, so a client that goes away (or a shutdown) cancels the
		// handshake instead of leaving it to the default (no) deadline.
		toolboxConn, _, err := websocket.DefaultDialer.DialContext(r.Context(), toolboxWSURL, nil)
		if err != nil {
			log.Printf("Failed to connect to Toolbox WebSocket: %v", err)
			http.Error(w, "Failed to connect to PTY session", http.StatusInternalServerError)
			return
		}
		defer toolboxConn.Close()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			log.Printf("WebSocket upgrade failed: %v", err)
			return
		}
		defer conn.Close()
		log.Printf("PTY WebSocket connected for session: %s", sessionID)
		done := make(chan struct{})
		closeOnce := sync.Once{}
		go func() {
			for {
				_, message, err := toolboxConn.ReadMessage()
				if err != nil {
					if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
						log.Printf("Toolbox WebSocket read error: %v", err)
					}
					closeOnce.Do(func() { close(done) })
					return
				}
				if err := conn.WriteMessage(websocket.BinaryMessage, message); err != nil {
					log.Printf("Client write error: %v", err)
					closeOnce.Do(func() { close(done) })
					return
				}
			}
		}()
		go func() {
			for {
				msgType, message, err := conn.ReadMessage()
				if err != nil {
					if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
						log.Printf("Client read error: %v", err)
					}
					closeOnce.Do(func() { close(done) })
					return
				}
				if msgType == websocket.CloseMessage {
					closeOnce.Do(func() { close(done) })
					return
				}
				if err := toolboxConn.WriteMessage(websocket.BinaryMessage, message); err != nil {
					log.Printf("Toolbox write error: %v", err)
					closeOnce.Do(func() { close(done) })
					return
				}
			}
		}()
		<-done
		log.Printf("PTY WebSocket session ended: %s", sessionID)
	})

	go connectTunnel(ctx, poderID, mux, p)
	go heartbeatLoop(ctx, poderID, p)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	log.Println("Shutting down Poder...")
	cancel()
}

// connectTunnel dials API Server via WebSocket, establishes a yamux session,
// and serves the existing mux over yamux streams. Reconnects on disconnect.
func connectTunnel(ctx context.Context, poderID string, mux http.Handler, p *poder.DockerPoder) {
	wsURL := *apiURL
	switch {
	case strings.HasPrefix(wsURL, "https://"):
		wsURL = "wss://" + wsURL[len("https://"):]
	case strings.HasPrefix(wsURL, "http://"):
		wsURL = "ws://" + wsURL[len("http://"):]
	}
	wsURL += "/ws/poder/connect"

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		resources, err := getHostResources()
		if err != nil {
			resources = podpkg.PoderResources{
				CPUCores:      4,
				MemoryBytes:   8 * 1024 * 1024 * 1024,
				MaxContainers: 10,
			}
		}

		headers := http.Header{}
		if tok := token(); tok != "" {
			headers.Set("Authorization", "Bearer "+tok)
		}
		headers.Set("X-Poder-ID", poderID)
		headers.Set("X-Poder-Name", p.Name())
		headers.Set("X-Poder-Region", *region)
		headers.Set("X-Poder-Provider-Type", *providerType)
		// What this build can enforce. The control plane will not schedule a
		// sandbox that asks for a capability onto a worker that has not
		// advertised it, because the alternative is a sandbox reported as
		// walled while running with no route policy.
		if *emulateLegacy {
			log.Printf("WARNING: -emulate-legacy is set — this worker advertises no capabilities; " +
				"the control plane will refuse to create sandboxes with an egress policy on it")
		} else {
			headers.Set("X-Poder-Capabilities", strings.Join(poderCapabilities, ","))
			if *workspace != "" {
				headers.Set("X-Poder-Workspace", *workspace)
			}
		}
		headers.Set("X-Poder-VM-ID", *vmInstanceID)
		headers.Set("X-Poder-CPU-Cores", strconv.Itoa(resources.CPUCores))
		headers.Set("X-Poder-Memory-Bytes", strconv.FormatInt(resources.MemoryBytes, 10))
		headers.Set("X-Poder-Max-Containers", strconv.Itoa(resources.MaxContainers))
		headers.Set("X-Poder-Arch", resources.Arch)
		headers.Set("X-Poder-OS", resources.OS)
		headers.Set("X-Poder-OS-Version", resources.OSVersion)
		headers.Set("X-Poder-Kernel-Version", resources.KernelVersion)

		wsConn, resp, err := websocket.DefaultDialer.DialContext(ctx, wsURL, headers)
		if err != nil {
			// "bad handshake" is what the library says for every rejection, and it
			// sent this deployment to the wrong place for half an hour: the status
			// code says whether the credential is revoked (401/403) or the sandbox
			// was deleted (410), and those need different answers.
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			switch status {
			case http.StatusUnauthorized, http.StatusForbidden:
				log.Printf("Tunnel rejected (HTTP %d): this worker's credential is expired, revoked or unknown — "+
					"issue a new one in the console (节点 → 添加节点) and restart with it (retrying in 5s)", status)
			case http.StatusGone:
				log.Printf("Tunnel rejected (HTTP %d): this worker was deleted from the platform; "+
					"re-attach it with a new join token (retrying in 5s)", status)
			default:
				log.Printf("Tunnel dial failed (HTTP %d): %v (retrying in 5s)", status, err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		log.Printf("Tunnel connected to API Server as %s", poderID)

		cfg := yamux.DefaultConfig()
		session, err := yamux.Server(tunnel.NewWSConn(wsConn), cfg)
		if err != nil {
			log.Printf("yamux.Server failed: %v", err)
			wsConn.Close()
			// The dial succeeded but the session did not: without a pause the
			// loop redials instantly, which is a busy loop against a control
			// plane that answers but cannot start a session.
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}

		httpSrv := &http.Server{Handler: mux}
		serveDone := make(chan struct{})
		go func() {
			defer close(serveDone)
			if err := httpSrv.Serve(session); err != nil && err != http.ErrServerClosed {
				log.Printf("yamux HTTP serve ended: %v", err)
			}
		}()

		select {
		case <-ctx.Done():
			httpSrv.Close()
			return
		case <-serveDone:
		}
		httpSrv.Close()
		log.Printf("Tunnel disconnected, reconnecting in 3s...")
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

// heartbeatLoop sends periodic heartbeats to API Server via HTTP.
func heartbeatLoop(ctx context.Context, poderID string, p *poder.DockerPoder) {
	ticker := time.NewTicker(*heartbeatInterval)
	defer ticker.Stop()
	// Consecutive failures, so a persistent one is logged once instead of every
	// tick. Reset on success.
	beatFailures := 0

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Query Docker directly for the authoritative list of running containers.
			// This is correct even after a Poder restart (BasePoder.ListPods only
			// knows about containers created in the current process lifetime).
			containerNames, err := p.ListRunningSandboxNames(ctx)
			if err != nil {
				log.Printf("Heartbeat: ListRunningSandboxNames failed: %v", err)
				containerNames = nil // send nil → server skips reconcile this tick
			}
			containerCount := len(containerNames)
			cpuUsage, memUsage := getHostUsage()

			url := fmt.Sprintf("%s/api/v1/poders/%s/heartbeat", *apiURL, poderID)
			reqBody := podpkg.HeartbeatRequest{
				Containers:     containerCount,
				CPUUsage:       cpuUsage,
				MemoryUsage:    memUsage,
				ContainerNames: containerNames,
			}
			body, _ := json.Marshal(reqBody)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
			if err != nil {
				continue
			}
			req.Header.Set("Content-Type", "application/json")
			if tok := token(); tok != "" {
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			client := &http.Client{Timeout: 5 * time.Second}
			resp, err := client.Do(req)
			if err != nil {
				// One failure is news; the same failure every ten seconds for an
				// hour is noise that buries everything else in the log — and it is
				// what a broken local proxy looks like, while the worker keeps
				// serving sandboxes over its tunnel. Say it once, then rarely, and
				// say what it probably means.
				beatFailures++
				if beatFailures == 1 || beatFailures%30 == 0 {
					log.Printf("Heartbeat failed (%d in a row): %v", beatFailures, err)
					if beatFailures == 1 {
						log.Printf("  The tunnel is separate and may be fine — sandboxes can keep working while this fails. " +
							"If it persists, check that the control plane's host resolves to its real address here " +
							"(a local proxy or DNS override is the usual cause).")
					}
				}
				continue
			}
			resp.Body.Close()
			// A response is not a success. A revoked credential answers 401 and
			// a deleted worker 404; both used to reset the failure counter and
			// log nothing, so the node went silently unmonitored.
			if resp.StatusCode >= 300 {
				beatFailures++
				if beatFailures == 1 || beatFailures%30 == 0 {
					log.Printf("Heartbeat rejected (HTTP %d, %d in a row): this worker's credential is expired or revoked, "+
						"or the worker was deleted from the platform", resp.StatusCode, beatFailures)
				}
				continue
			}
			if beatFailures > 0 {
				log.Printf("Heartbeat recovered after %d failure(s)", beatFailures)
				beatFailures = 0
			}
		}
	}
}

func getHostResources() (podpkg.PoderResources, error) {
	cpuCount := 0
	data, err := os.ReadFile("/proc/cpuinfo")
	if err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "processor") {
				cpuCount++
			}
		}
	}
	if cpuCount == 0 {
		cpuCount = 4
	}

	memTotal := int64(0)
	memData, err := os.ReadFile("/proc/meminfo")
	if err == nil {
		for _, line := range strings.Split(string(memData), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					memTotal, _ = strconv.ParseInt(fields[1], 10, 64)
					memTotal *= 1024
				}
				break
			}
		}
	}
	if memTotal == 0 {
		memTotal = 8 * 1024 * 1024 * 1024
	}

	osVersion := getOSVersion()
	kernelVersion := getKernelVersion()

	return podpkg.PoderResources{
		CPUCores:      cpuCount,
		MemoryBytes:   memTotal,
		MaxContainers: 10,
		Arch:          runtime.GOARCH,
		OS:            runtime.GOOS,
		OSVersion:     osVersion,
		KernelVersion: kernelVersion,
	}, nil
}

// getOSVersion reads /etc/os-release for a human-readable OS version string.
// Falls back to runtime.GOOS on failure.
func getOSVersion() string {
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return runtime.GOOS
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			val := strings.TrimPrefix(line, "PRETTY_NAME=")
			return strings.Trim(val, `"`)
		}
	}
	return runtime.GOOS
}

// getKernelVersion reads /proc/version for the kernel version string.
func getKernelVersion() string {
	data, err := os.ReadFile("/proc/version")
	if err != nil {
		return ""
	}
	// /proc/version is one line; extract up to "version X.Y.Z"
	line := strings.TrimSpace(string(data))
	fields := strings.Fields(line)
	// Format: "Linux version 5.15.0-91-generic ..."
	if len(fields) >= 3 && strings.EqualFold(fields[0], "linux") {
		return fields[2]
	}
	return line
}

// dockerSockClient talks to the local Docker socket. One for the process: an
// http.Transport owns a connection pool, and building one per call is the shape
// that leaked a descriptor every ten seconds in the tray and a yamux stream per
// request in the tunnel. This particular caller happened to escape that — it
// never reads the response body, so Go closes the connection instead of pooling
// it — but that is a property of the caller, not of the pattern, and it stops
// being true the moment someone decodes the payload.
var dockerSockClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		Dial: func(_, _ string) (net.Conn, error) {
			return net.Dial("unix", "/var/run/docker.sock")
		},
	},
}

func getHostUsage() (cpuUsage, memUsage float64) {
	// /proc is the source. This used to gate on a docker API call first, so a
	// worker running in a container without a reachable docker socket reported
	// nothing — even though /proc was right there and readable. Ask the thing
	// that knows.
	return getCPUUsage(), getMemoryUsage()
}

// cpuSample keeps the previous /proc/stat counters so a heartbeat reports the
// utilisation *since the last one*. The single-sample ratio is the average
// since boot, which on a worker up for a week never moves.
var cpuSample struct {
	mu          sync.Mutex
	total, idle int64
	valid       bool
}

func getCPUUsage() float64 {
	total, idle, ok := readCPUTimes()
	if !ok {
		// 0, not -1: this number is a term in the placement score
		// (… + cpu*0.2 + memory*0.2), and a negative one made a worker that
		// simply lacks /proc look less loaded than an idle one.
		return 0
	}
	cpuSample.mu.Lock()
	defer cpuSample.mu.Unlock()
	if !cpuSample.valid {
		cpuSample.total, cpuSample.idle, cpuSample.valid = total, idle, true
		return 0 // no interval yet
	}
	dTotal := total - cpuSample.total
	dIdle := idle - cpuSample.idle
	cpuSample.total, cpuSample.idle = total, idle
	if dTotal <= 0 {
		return 0
	}
	usage := float64(dTotal-dIdle) / float64(dTotal)
	if usage < 0 {
		return 0
	}
	if usage > 1 {
		return 1
	}
	return usage
}

// readCPUTimes parses the aggregate "cpu" line of /proc/stat.
func readCPUTimes() (total, idle int64, ok bool) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "cpu ") {
			fields := strings.Fields(line)
			if len(fields) < 5 {
				return 0, 0, false
			}
			for i := 1; i < len(fields); i++ {
				v, _ := strconv.ParseInt(fields[i], 10, 64)
				total += v
				if i == 4 {
					idle = v
				}
			}
			return total, idle, total > 0
		}
	}
	return 0, 0, false
}

func getMemoryUsage() float64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0 // see getCPUUsage: never a negative term in the score
	}
	var memTotal, memAvailable int64
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				memTotal, _ = strconv.ParseInt(fields[1], 10, 64)
			}
		}
		if strings.HasPrefix(line, "MemAvailable:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				memAvailable, _ = strconv.ParseInt(fields[1], 10, 64)
			}
		}
	}
	if memTotal == 0 {
		return 0
	}
	usage := float64(memTotal-memAvailable) / float64(memTotal)
	if usage < 0 {
		return 0
	}
	if usage > 1 {
		return 1
	}
	return usage
}

// resolvePoderID returns a stable Poder ID across restarts.
//
// Priority:
//  1. Explicit flag / env PODER_ID  — always wins, no persistence needed
//  2. Persisted ID in $PODER_DATA_DIR/poder-id (default: /var/lib/sandrpod/poder-id)
//  3. Auto-generate a random ID, persist it for next boot
//
// This ensures the Poder keeps the same ID after container restarts so that
// the API Server can reassociate existing sandbox records to the reconnected Poder.
func resolvePoderID(explicit string) (string, error) {
	if explicit != "" {
		log.Printf("Poder ID (explicit): %s", explicit)
		return explicit, nil
	}

	dataDir := env("PODER_DATA_DIR", "/var/lib/sandrpod")
	idFile := filepath.Join(dataDir, "poder-id")

	// Try reading persisted ID.
	if data, err := os.ReadFile(idFile); err == nil {
		id := strings.TrimSpace(string(data))
		if id != "" {
			log.Printf("Poder ID (persisted): %s", id)
			return id, nil
		}
	}

	// Generate a new random ID.
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random poder id: %w", err)
	}
	id := "poder-" + hex.EncodeToString(buf)

	// Persist it so subsequent restarts use the same ID.
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		// Non-fatal: log and continue without persistence.
		log.Printf("Warning: cannot create data dir %s: %v — ID will not be persisted", dataDir, err)
	} else if err := os.WriteFile(idFile, []byte(id+"\n"), 0o644); err != nil {
		log.Printf("Warning: cannot write poder-id file %s: %v — ID will not be persisted", idFile, err)
	} else {
		log.Printf("Poder ID (generated, persisted to %s): %s", idFile, id)
	}

	return id, nil
}

// isUpgradeRequest reports whether the caller wants a protocol switch (websocket).
func isUpgradeRequest(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

// proxyUpgradeTo relays a protocol upgrade to targetURL on a hijacked client
// connection. The tunnel path carries WebSockets for sandbox previews: every
// hop must hand the raw stream through, an HTTP client cannot.
func proxyUpgradeTo(w http.ResponseWriter, r *http.Request, targetURL string) {
	log.Printf("ws relay start (pode): %s conn=%q upgrade=%q", targetURL, r.Header.Get("Connection"), r.Header.Get("Upgrade"))
	u, err := url.Parse(targetURL)
	if err != nil {
		http.Error(w, "bad upstream url", http.StatusInternalServerError)
		return
	}
	conn, err := net.DialTimeout("tcp", u.Host, 10*time.Second)
	if err != nil {
		http.Error(w, "upstream dial failed", http.StatusBadGateway)
		return
	}
	defer conn.Close()

	var head strings.Builder
	head.WriteString(r.Method + " " + u.RequestURI() + " HTTP/1.1\r\n")
	head.WriteString("Host: " + u.Host + "\r\n")
	for k, vals := range r.Header {
		if strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vals {
			head.WriteString(k + ": " + v + "\r\n")
		}
	}
	head.WriteString("\r\n")
	if _, err := io.WriteString(conn, head.String()); err != nil {
		http.Error(w, "upstream write failed", http.StatusBadGateway)
		return
	}

	br := bufio.NewReader(conn)
	respHead, statusLine, err := readResponseHead(br)
	if err != nil {
		http.Error(w, "upstream read failed", http.StatusBadGateway)
		return
	}
	switching := strings.Contains(statusLine, " 101 ")
	if !switching {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "proxying upgrades requires a hijackable connection", http.StatusInternalServerError)
			return
		}
		cc, cb, err := hj.Hijack()
		if err != nil {
			return
		}
		defer cc.Close()
		_, _ = cb.Write(respHead)
		_ = cb.Flush()
		_, _ = io.Copy(cc, br)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "proxying upgrades requires a hijackable connection", http.StatusInternalServerError)
		return
	}
	cc, cb, err := hj.Hijack()
	if err != nil {
		return
	}
	defer cc.Close()

	if _, err := cb.Write(respHead); err != nil {
		return
	}
	if err := cb.Flush(); err != nil {
		return
	}

	done := make(chan struct{}, 2)
	go func() {
		n, err := io.Copy(conn, cb)
		log.Printf("ws relay to toolbox: %d bytes, err=%v", n, err)
		done <- struct{}{}
	}()
	go func() {
		n, err := io.Copy(cc, br)
		log.Printf("ws relay to client: %d bytes, err=%v", n, err)
		done <- struct{}{}
	}()
	<-done
}

// readResponseHead reads one HTTP response head without touching the bytes that
// follow it, and returns those bytes for the upgrade to stream. http.ReadResponse
// wraps a 101's following bytes in a body reader, which loses the websocket
// framing — the sandbox preview needs that framing untouched.
// maxPoderRequestBody caps a request body the poder buffers in memory.
const maxPoderRequestBody = 64 << 20

// maxResponseHeadBytes bounds the upstream response head this proxy buffers.
// An id could previously stream an endless "header" and grow the buffer until
// the process died.
const maxResponseHeadBytes = 64 << 10

func readResponseHead(br *bufio.Reader) (head []byte, statusLine string, err error) {
	var buf bytes.Buffer
	for {
		// ReadSlice, not ReadString: ReadString allocates the whole line before
		// returning, so a peer that never sends '\n' exhausts memory before any
		// length check can run. ReadSlice returns ErrBufferFull on a long line
		// and we stop once the accumulated head crosses the cap.
		frag, rerr := br.ReadSlice('\n')
		buf.Write(frag)
		if buf.Len() > maxResponseHeadBytes {
			return nil, "", fmt.Errorf("response head exceeds %d bytes", maxResponseHeadBytes)
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		if rerr != nil {
			return nil, "", rerr
		}
		if b := buf.Bytes(); bytes.HasSuffix(b, []byte("\r\n\r\n")) || bytes.HasSuffix(b, []byte("\n\n")) {
			if i := bytes.IndexByte(b, '\n'); i >= 0 {
				statusLine = strings.TrimSpace(string(b[:i]))
			}
			return b, statusLine, nil
		}
	}
}
