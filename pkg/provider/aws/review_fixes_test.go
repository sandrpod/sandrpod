// Copyright 2026 SandrPod Contributors
package aws

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// A request may carry its own tags, but not redefine the two the provider
// owns: a duplicate key makes RunInstances reject the whole create, and both
// reserved keys are how the instance is found and named.
func TestEC2Tags_ReserveProviderKeys(t *testing.T) {
	tags := ec2Tags("my-box", map[string]string{
		"sandrpod": "false",
		"Name":     "hijacked",
		"Team":     "infra",
	})
	seen := map[string]string{}
	for _, tag := range tags {
		k := aws.ToString(tag.Key)
		if _, dup := seen[k]; dup {
			t.Fatalf("duplicate tag key %q", k)
		}
		seen[k] = aws.ToString(tag.Value)
	}
	if seen["sandrpod"] != "true" {
		t.Fatalf("ownership tag = %q, want true", seen["sandrpod"])
	}
	if seen["Name"] != "my-box" {
		t.Fatalf("Name tag = %q, want the sandbox name", seen["Name"])
	}
	if seen["Team"] != "infra" {
		t.Fatalf("caller tag was dropped: %+v", seen)
	}
}

// DescribeInstances can omit fields this mapping dereferenced unguarded.
func TestMapEC2ToVMInfo_NilSafe(t *testing.T) {
	vm := mapEC2ToVMInfo(types.Instance{
		InstanceId: aws.String("i-1"),
		// State nil, no tags, no IPs, no launch time.
	}, "us-east-1")
	if vm.ID != "i-1" {
		t.Fatalf("ID = %q", vm.ID)
	}
	// The exact state is not the point; not panicking on the nil State is.
	t.Logf("state for a nil instance state = %v", vm.State)
}
