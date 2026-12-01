// Copyright 2026 SandrPod Contributors
package tencent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	sdkerrors "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/errors"
)

func TestCVMTags_ReserveProviderKey(t *testing.T) {
	tags := cvmTags(map[string]string{
		tagKey: "false",
		"Team": "infra",
	})
	seen := map[string]string{}
	for _, tag := range tags {
		k := strVal(tag.Key)
		if _, dup := seen[k]; dup {
			t.Fatalf("duplicate tag key %q", k)
		}
		seen[k] = strVal(tag.Value)
	}
	if seen[tagKey] != "true" || seen["Team"] != "infra" {
		t.Fatalf("tags = %+v", seen)
	}
}

// A delete of an instance that is already gone is a success, and the check
// must see through wrapping (isOperationInProgress already did).
func TestIsNotFound(t *testing.T) {
	nf := &sdkerrors.TencentCloudSDKError{Code: "InvalidInstanceId.NotFound"}
	if !isNotFound(fmt.Errorf("wrapped: %w", nf)) {
		t.Fatal("a wrapped not-found error was not recognised")
	}
	if isNotFound(&sdkerrors.TencentCloudSDKError{Code: "OperationDenied.InstanceOperationInProgress"}) {
		t.Fatal("an in-progress error was treated as gone")
	}
	if isNotFound(fmt.Errorf("plain")) {
		t.Fatal("a plain error was treated as gone")
	}
}

// The TAT poll must outlive the command's own budget, or a long install is
// reported as a local timeout the remote task never hit.
func TestTATTimeoutOrdering(t *testing.T) {
	if tatExecTimeout <= tatCommandTimeout {
		t.Fatalf("tatExecTimeout (%v) must exceed tatCommandTimeout (%v)", tatExecTimeout, tatCommandTimeout)
	}
}

func TestNewClientTokenIsUnique(t *testing.T) {
	a, b := newClientToken(), newClientToken()
	if a == b || len(a) < 16 || !strings.HasPrefix(a, "sandrpod-") {
		t.Fatalf("tokens = %q / %q", a, b)
	}
	if s := strVal(common.StringPtr(a)); s != a {
		t.Fatalf("strVal round trip = %q", s)
	}
}
