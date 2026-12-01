// Copyright 2026 SandrPod Contributors
// GCP remote execution over SSH.
//
// GCP has no managed run-command service, so ExecuteCommand connects to the VM
// over SSH using the ephemeral key generated at CreateVM time. This is the
// project's second execution backend (the other three clouds use agent-based
// managed APIs), kept behind the same Provider.ExecuteCommand interface.

package gcp

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/sandrpod/sandrpod/pkg/provider"
	"github.com/sandrpod/sandrpod/pkg/provider/sshexec"
)

// sshCred is the per-VM SSH identity: the Linux user and the private-key signer.
type sshCred struct {
	user   string
	signer ssh.Signer
}

// ExecuteCommand runs a shell command on the VM over SSH and returns its output
// and real exit code, matching the managed-agent providers. It delegates to the
// shared sshexec implementation (the same one DigitalOcean and Hetzner use), so
// key persistence (SANDRPOD_SSH_KEY_DIR), context-aware dialing and retry
// behaviour are identical across SSH-based providers.
func (p *GCPProvider) ExecuteCommand(ctx context.Context, vmID, command string) (*provider.CommandResult, error) {
	p.mu.RLock()
	cred, ok := p.sshCreds[vmID]
	p.mu.RUnlock()
	if !ok {
		// A control-plane restart loses the in-memory map; the persisted key is
		// what keeps an already-provisioned VM reachable.
		if signer, found, err := p.keys.Load("gcp", vmID); err == nil && found {
			cred = &sshCred{user: p.adminUsername, signer: signer}
			ok = true
		}
	}
	if !ok {
		return nil, fmt.Errorf("no ssh credential for %s (VM created by a different process and no persisted key)", vmID)
	}

	vm, err := p.GetVM(ctx, vmID)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve VM address: %w", err)
	}
	if vm.PublicIP == "" {
		return nil, fmt.Errorf("VM %s has no public IP to SSH to", vmID)
	}

	// Bootstrap commands require root; a metadata-provisioned GCP user is a
	// passwordless sudoer (google-sudoers), so sshexec pipes the command into
	// `sudo -n bash`.
	res, err := sshexec.Run(ctx, vm.PublicIP, sshexec.Config{User: cred.user, Signer: cred.signer, Sudo: true}, command)
	if err != nil {
		return nil, err
	}
	return &provider.CommandResult{
		Output:     res.Stdout,
		Stderr:     res.Stderr,
		ExitCode:   res.ExitCode,
		ExecutedAt: time.Now(),
	}, nil
}
