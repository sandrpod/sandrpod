// Copyright 2026 SandrPod Contributors
// AWS Provider registration

package aws

import (
	"context"
	"log"
	"time"

	"github.com/sandrpod/sandrpod/pkg/provider"
)

// Register registers the AWS Provider with the global factory.
//
// Registration is skipped (not an error) when no credential resolves. Unlike
// the other drivers, this can't be decided from environment variables: the AWS
// default chain may take the credential from a shared file, a container
// endpoint or an instance role. config.LoadDefaultConfig resolves lazily, so a
// deployment with no AWS access at all used to register the provider anyway —
// advertising "aws" in /api/v1/capabilities and failing every cloud sweep with
// an auth error. The probe is bounded so an unreachable metadata service cannot
// hold up startup.
func Register() error {
	cfg := LoadConfig()

	p, err := NewAWSProvider(cfg)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cred, err := p.creds.Retrieve(ctx)
	if err != nil || cred.AccessKeyID == "" {
		log.Printf("AWS not configured (%v); skipping registration", err)
		return nil
	}

	return provider.GetFactory().Register(p)
}
